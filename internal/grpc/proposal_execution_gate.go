package grpc

// AI 提案执行前的治理门禁(契约 contracts/ai-change/v1 §6.2 末条)。
//
// ADR-009 §2.3(4) 规定 AI 不得跳过 plan/approval/apply 任一阶段, 而 §3 表
// 把 L2(plan hash 绑定、审批、分批、验证和回滚)列为当前最高自动化等级,
// 因此本门禁属于 L2 既有链路, 不提升自动化等级。
//
// 四条判据, 全部读持久状态而非本次请求, 因此构造请求无法绕过:
//
//  1. store 不具备治理快照能力时放行 —— 这样的部署不可能产生 AI 提案(它
//     连快照都存不下), 该 Change 必然来自手工/既有路径; 拒绝反而会误伤
//     非 AI 路径上的每一次 apply, 这正是回归测试暴露的问题;
//  2. 该 change 没有 manifest 时放行 —— 范围是 AI intake, 手工变更与
//     存量部署不受影响;
//  3. 有 manifest 时校验未过期 + 审批链已批准、绑定当前 manifest_digest、
//     且去重后的 approve 人数仍满足快照的最小审批数;
//  4. 有 manifest 时还会对验收快照的原始载荷按 apply 时钟重跑契约 parse:
//     单条证据的过期时间允许早于提案窗口(契约只要求 observed_at <= 提案
//     expires_at), 因此"manifest 未过期"不蕴含"证据未过期"; 载荷损坏则
//     fail closed 交给运维。
//
// 拒绝一律用 FailedPrecondition 且发生在状态 CAS 之前: 被拒的 apply 不改
// 变运行态, 这与计划哈希校验、状态守卫的相对位置一致。

import (
	"context"
	"errors"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	aichange "github.com/nexus/levee/contracts/ai-change/v1"
	"github.com/nexus/levee/internal/approval"
	"github.com/nexus/levee/internal/state"
	"github.com/nexus/levee/internal/tenant"
)

// verifyAIProposalGovernance 在 apply 前校验该 change 的治理快照。
func (s *ChangeService) verifyAIProposalGovernance(ctx context.Context, run *state.Run) error {
	// 租户解析与 intake 侧同一口径(proposalCredentialTenant): 凭据绑定的
	// 租户优先, 未绑定时回落 DefaultTenantID。不用 run.TenantID —— 该字段
	// 在部分创建路径上可能为空, 用它查快照会把一次真实的治理绑定读成
	// "没有 manifest" 而放行, 这正是本门禁要防的事。
	tenantID := state.DefaultTenantID
	if bound, terr := tenant.TenantFromContext(ctx); terr == nil && bound != "" {
		tenantID = bound
	}

	// 1. 能力缺失即放行: 一个不实现治理快照能力的 store(例如包了租约的
	// TenantStore)不可能存下 AI 提案的快照, 因此这个 Change 不可能来自
	// intake; 对它调用本门禁是空转。这里若改成拒绝, 就会把 quota 之类的
	// 既有拒绝码挤掉 —— 实测正是如此, 见修复说明。
	manifestStore, ok := s.store.(state.AIProposalManifestStore)
	if !ok {
		return nil
	}

	// 2. 没有 manifest 就不是 AI intake: 放行, 且不做多余读取。
	manifests, err := manifestStore.ListAIProposalManifestsForChange(ctx, tenantID, run.ID)
	if err != nil {
		return status.Errorf(codes.Internal, "read AI proposal governance snapshot: %v", err)
	}
	if len(manifests) == 0 {
		// "No manifest" is not proof of a manual Change: AI intake persists the
		// plan before the manifest write, and kickoff/manifest failures leave a
		// run carrying the AI risk-floor marker with no snapshot. Applying that
		// would skip every governance check, including the high-tier ban on
		// auto-approval, so the marker fails closed.
		if aiRiskFloorFromRun(run) != "" {
			return status.Errorf(codes.FailedPrecondition,
				"AI-origin change has no governance snapshot: intake did not complete "+
					"manifest/approval binding; repair the proposal acceptance before applying")
		}
		return nil
	}

	// 同一 change 可能有多个 revision 的快照; 治理绑定以最新 revision 为准。
	m := manifests[len(manifests)-1]

	// 3a. 快照必须仍绑定当前计划: 计划在 intake 之后被重新生成/替换时,
	// 旧快照与旧审批都不能再授权新计划。PlanHash 不等即拒绝, 让调用方
	// 重新走 intake/revision, 而不是拿一张描述旧计划的快照放行。
	if m.PlanHash != run.PlanHash {
		return status.Errorf(codes.FailedPrecondition,
			"AI proposal governance snapshot binds plan %s but the change now runs plan %s: "+
				"plan changed after approval; re-submit the proposal revision and re-approve",
			shortDigest(m.PlanHash), shortDigest(run.PlanHash))
	}

	// 3b. 过期即失效: 一张没有边界的快照会让"审批仍有效"无限期成立。
	if !m.ManifestExpiresAt.After(time.Now().UTC()) {
		return status.Errorf(codes.FailedPrecondition,
			"AI proposal governance snapshot expired at %s: the approval bound to this "+
				"change is no longer current; re-plan and re-approve before applying",
			m.ManifestExpiresAt.UTC().Format(time.RFC3339))
	}

	// 3c. 审批必须"已批准 + 绑定当前 manifest_digest + 达到快照最小人数"。
	// 只统计 approved 的 chain：pending/rejected/expired 都不是票；只统计
	// digest 与 plan_hash 都匹配的 chain：新 revision 的 manifest 会让旧审批
	// 自然失配，无需依赖调用方交回旧 digest。人数按 chain 内去重后的
	// approve 决策算，而不是按 approvals 行数 —— 一条 chain 才是真实模型，
	// 行数会把"一条两人批"误读成"两个人各一行"。
	approvals, err := s.store.ListApprovals(ctx, state.ApprovalFilter{
		RunID:  run.ID,
		Status: string(approval.StatusApproved),
	})
	if err != nil {
		return status.Errorf(codes.Internal, "read approvals for governance snapshot: %v", err)
	}
	bestApprovers := 0
	for _, row := range approvals {
		if row.PlanHash != m.PlanHash {
			continue
		}
		chain, cerr := approval.ApprovalFromState(row)
		if cerr != nil {
			return status.Errorf(codes.FailedPrecondition,
				"AI proposal approval %q has unreadable governance metadata: %v",
				row.ID, cerr)
		}
		if chain.ManifestDigest != m.ManifestDigest {
			continue
		}
		// A chain that outlived its own timeout cannot authorise execution,
		// even if the sweeper has not marked it expired yet (the sweep can be
		// disabled) and the manifest itself is still valid.
		if !chain.ExpiresAt.IsZero() && !chain.ExpiresAt.After(time.Now().UTC()) {
			continue
		}
		if n := approvedApproverCount(chain); n > bestApprovers {
			bestApprovers = n
		}
	}
	if bestApprovers < m.MinApprovers {
		return status.Errorf(codes.FailedPrecondition,
			"AI proposal governance snapshot requires %d distinct approved approvers "+
				"bound to manifest %s but only %d are recorded: pending or stale-digest "+
				"approvals do not count; re-approve under the current revision",
			m.MinApprovers, shortDigest(m.ManifestDigest), bestApprovers)
	}

	// 4. 证据仍满足策略(契约 §6.2 第三项): manifest 的过期时间取自提案
	// 自身窗口(aiProposalManifestExpiry), 而单条证据的 ExpiresAt 允许早于
	// 提案窗口到期, 所以 manifest 未过期不代表证据未过期。对验收快照的
	// 原始载荷按当前时钟重跑 parse, 让证据过期/提案窗口失效在执行前现形;
	// 载荷损坏则是存储层故障, fail closed 让运维去查, 而不是放行一次
	// 无法复核治理输入的执行。能力缺失放行的理由与判据 1 相同: 能存下
	// manifest 的 store 必然走过 intake, 反之缺验收能力的部署不可能产生
	// 本快照。
	acceptanceStore, ok := s.store.(state.ProposalAcceptanceStore)
	if !ok {
		return nil
	}
	record, err := acceptanceStore.GetProposalAcceptance(ctx, tenantID, m.ProposalID, m.Revision)
	if err != nil {
		return status.Errorf(codes.Internal, "read accepted AI proposal payload: %v", err)
	}
	if _, perr := aichange.ParseChangeProposalForLEVEE([]byte(record.ProposalPayload), time.Now().UTC()); perr != nil {
		switch {
		case errors.Is(perr, aichange.ErrEvidenceExpired):
			return status.Errorf(codes.FailedPrecondition,
				"AI proposal evidence expired: the evidence bound to this governance snapshot "+
					"is no longer current; re-plan and re-approve before applying")
		case errors.Is(perr, aichange.ErrProposalExpired):
			return status.Errorf(codes.FailedPrecondition,
				"AI proposal validity window lapsed: the accepted proposal is no longer within "+
					"its declared window; re-plan and re-approve before applying")
		default:
			return status.Errorf(codes.Internal, "stored AI proposal payload no longer parses: %v", perr)
		}
	}

	return nil
}

// approvedApproverCount counts distinct approvers with an approve decision in
// one chain. It mirrors the approval service's quorum rule (distinct approvers,
// not decision rows) so the gate cannot disagree with the service that settled
// the chain.
func approvedApproverCount(a *approval.Approval) int {
	if a == nil {
		return 0
	}
	seen := make(map[string]struct{}, len(a.Decisions))
	for _, d := range a.Decisions {
		if d.Action == approval.ActionApprove && d.Approver != "" {
			seen[d.Approver] = struct{}{}
		}
	}
	return len(seen)
}

func shortDigest(d string) string {
	if len(d) <= 12 {
		return d
	}
	return d[:12]
}
