package grpc

// AI 提案执行前的治理门禁(契约 contracts/ai-change/v1 §6.2 末条)。
//
// ADR-009 §2.3(4) 规定 AI 不得跳过 plan/approval/apply 任一阶段, 而 §3 表
// 把 L2(plan hash 绑定、审批、分批、验证和回滚)列为当前最高自动化等级,
// 因此本门禁属于 L2 既有链路, 不提升自动化等级。
//
// 三条判据, 全部读持久状态而非本次请求, 因此构造请求无法绕过:
//
//  1. store 不具备治理快照能力时放行 —— 这样的部署不可能产生 AI 提案(它
//     连快照都存不下), 该 Change 必然来自手工/既有路径; 拒绝反而会误伤
//     非 AI 路径上的每一次 apply, 这正是回归测试暴露的问题;
//  2. 该 change 没有 manifest 时放行 —— 范围是 AI intake, 手工变更与
//     存量部署不受影响;
//  3. 有 manifest 时校验未过期 + 审批人数仍满足快照绑定的最小审批数。
//
// 拒绝一律用 FailedPrecondition 且发生在状态 CAS 之前: 被拒的 apply 不改
// 变运行态, 这与计划哈希校验、状态守卫的相对位置一致。

import (
	"context"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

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
		return nil
	}

	// 同一 change 可能有多个 revision 的快照; 治理绑定以最新 revision 为准。
	m := manifests[len(manifests)-1]

	// 3a. 过期即失效: 一张没有边界的快照会让"审批仍有效"无限期成立。
	if !m.ManifestExpiresAt.After(time.Now().UTC()) {
		return status.Errorf(codes.FailedPrecondition,
			"AI proposal governance snapshot expired at %s: the approval bound to this "+
				"change is no longer current; re-plan and re-approve before applying",
			m.ManifestExpiresAt.UTC().Format(time.RFC3339))
	}

	// 3b. 审批人数不足即失效: 快照绑定了最小审批数, 现实审批链塌到该线
	// 以下时旧审批不可复用。
	approvals, err := s.store.ListApprovals(ctx, state.ApprovalFilter{RunID: run.ID})
	if err != nil {
		return status.Errorf(codes.Internal, "read approvals for governance snapshot: %v", err)
	}
	if len(approvals) < m.MinApprovers {
		return status.Errorf(codes.FailedPrecondition,
			"AI proposal governance snapshot requires %d approvers but only %d are "+
				"recorded: the approval chain no longer satisfies the bound snapshot",
			m.MinApprovers, len(approvals))
	}

	return nil
}
