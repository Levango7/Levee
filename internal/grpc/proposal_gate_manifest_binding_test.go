package grpc

// P0 acceptance gate: every AI-intake approval must be bound to the
// manifest_digest it was cast under. The execution gate therefore counts only
// distinct approve decisions inside an approved chain whose PlanHash and
// ManifestDigest both match the current AIProposalManifest. Pending, rejected,
// expired, legacy (empty digest) and stale-digest chains must not satisfy the
// quorum, and a plan replaced after intake must not execute under the old
// snapshot.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/nexus/levee/internal/approval"
	"github.com/nexus/levee/internal/dsl"
	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/plan"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/state"
)

// seedGateChain writes one approval chain for the change. The manifest must
// already exist: its PlanHash/digest are what the gate compares against.
func seedGateChain(t *testing.T, store *state.SQLiteStore, changeID, status, digest string, approvers ...string) {
	t.Helper()
	m := manifestForChange(t, store, changeID)
	require.NotNil(t, m, "前提: 快照已落库")
	now := time.Now().UTC()
	decisions := make([]approval.Decision, 0, len(approvers))
	for _, who := range approvers {
		decisions = append(decisions, approval.Decision{Approver: who, Action: approval.ActionApprove, At: now})
	}
	sa, err := approval.StateApproval(&approval.Approval{
		ID:             "gate-seeded-" + status,
		RunID:          changeID,
		Level:          "high",
		Status:         approval.Status(status),
		Approvers:      approvers,
		MinApprovers:   len(approvers),
		CreatedAt:      now,
		ExpiresAt:      now.Add(time.Hour),
		PlanHash:       m.PlanHash,
		ManifestDigest: digest,
		Decisions:      decisions,
	})
	require.NoError(t, err)
	require.NoError(t, store.CreateApproval(context.Background(), sa))
}

func TestApplyGatePendingChainDoesNotCount(t *testing.T) {
	svc, store, changeID := gateChangeService(t)
	m := manifestForChange(t, store, changeID)
	require.NotNil(t, m)
	seedGateChain(t, store, changeID, string(approval.StatusPending), m.ManifestDigest, "alice", "bob")
	setRunStatus(t, store, changeID, runstatus.StatusApproved)

	_, err := svc.ApplyChange(context.Background(), gateApplyReq(changeID))
	require.Error(t, err, "pending 审批链不是票")
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, err.Error(), "distinct approved approvers")
}

func TestApplyGateStaleManifestDigestDoesNotCount(t *testing.T) {
	svc, store, changeID := gateChangeService(t)
	seedGateChain(t, store, changeID, string(approval.StatusApproved), "stale-manifest-digest", "alice", "bob")
	setRunStatus(t, store, changeID, runstatus.StatusApproved)

	_, err := svc.ApplyChange(context.Background(), gateApplyReq(changeID))
	require.Error(t, err, "旧 revision 的审批不能授权新 manifest")
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, err.Error(), "distinct approved approvers")
}

func TestApplyGateUnboundApprovalDoesNotCount(t *testing.T) {
	svc, store, changeID := gateChangeService(t)
	seedGateChain(t, store, changeID, string(approval.StatusApproved), "", "alice", "bob")
	setRunStatus(t, store, changeID, runstatus.StatusApproved)

	_, err := svc.ApplyChange(context.Background(), gateApplyReq(changeID))
	require.Error(t, err, "没有 digest 的审批不能授权 AI 提案")
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
}

func TestApplyGatePlanDriftRefuses(t *testing.T) {
	svc, store, changeID := gateChangeService(t)
	approveRunForGate(t, svc, store, changeID)

	run, err := store.GetRun(context.Background(), changeID)
	require.NoError(t, err)
	run.PlanHash = "plan-after-intake"
	require.NoError(t, store.UpdateRun(context.Background(), run))

	_, err = svc.ApplyChange(context.Background(), gateApplyReq(changeID))
	require.Error(t, err, "快照绑定旧计划时不得执行新计划")
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, err.Error(), "binds plan")
}

// TestApplyGateAIMarkerWithoutManifestRefuses: intake persists the plan before
// the manifest and can fail afterwards (underprovisioned approval chain or a
// credential ref that does not resolve). The run then carries the AI risk-floor
// marker but no snapshot; treating that as a manual change would skip every
// governance check, including the high-tier ban on auto-approval.
func TestApplyGateAIMarkerWithoutManifestRefuses(t *testing.T) {
	svc, store, changeID := gateChangeService(t)
	dropManifests(t, store)
	setRunStatus(t, store, changeID, runstatus.StatusApproved)

	_, err := svc.ApplyChange(context.Background(), gateApplyReq(changeID))
	require.Error(t, err, "AI-origin change without a snapshot must fail closed")
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, err.Error(), "no governance snapshot")
}

// TestIntakeApprovalChainCarriesManifestDigest proves the ordering: the
// manifest is persisted before kickoff, and the chain created by the real
// approval service carries its digest. Without this, the gate's digest match
// would only be exercised by hand-seeded rows.
func TestIntakeApprovalChainCarriesManifestDigest(t *testing.T) {
	rawStore := newTestStore(t)
	store, ok := rawStore.(*state.SQLiteStore)
	require.True(t, ok)

	p := testPlan()
	p.Approval = &dsl.ApprovalSpec{
		Level: "high", Approvers: []string{"alice", "bob"}, MinApprovers: 2, ExcludeInitiator: true,
	}
	engine := &EngineAdapter{Plan: func(_ context.Context, changeID string, _ []string) (*pb.Plan, *StoredPlan, error) {
		raw, err := json.Marshal(p)
		if err != nil {
			return nil, nil, err
		}
		return &pb.Plan{ChangeId: changeID}, &StoredPlan{JSON: string(raw), Hash: plan.ComputeHash(p)}, nil
	}}
	svc := NewChangeService(store, engine, approval.NewService(&kickoffStoreAdapter{store: store}), nil)
	acc, err := svc.AcceptAIProposal(proposalContext(),
		proposalForTest(t, "gate-binding-1", "gate-binding-1-v1", "default"), "default")
	require.NoError(t, err)
	require.NotEmpty(t, acc.ChangeID)

	m := manifestForChange(t, store, acc.ChangeID)
	require.NotNil(t, m)
	rows, err := store.ListApprovals(context.Background(), state.ApprovalFilter{RunID: acc.ChangeID})
	require.NoError(t, err)
	require.Len(t, rows, 1, "intake 必须创建一条审批链")
	chain, err := approval.ApprovalFromState(rows[0])
	require.NoError(t, err)
	assert.Equal(t, m.ManifestDigest, chain.ManifestDigest, "审批链必须绑定当前 revision 的 manifest_digest")
	assert.Equal(t, m.PlanHash, chain.PlanHash, "审批链仍须绑定 plan_hash")
}
