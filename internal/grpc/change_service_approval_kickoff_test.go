// change_service_approval_kickoff_test.go pins the R4 approval routing:
// PlanChange starts the approval chain (previously nobody created the
// pending record the ApproveChange flow needs), the tier is
// max(workflow declaration, plan risk floor) — the floor can raise but
// never lower — and a re-plan supersedes the earlier pending record.

package grpc

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/approval"
	"github.com/nexus/levee/internal/dsl"
	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/plan"
	"github.com/nexus/levee/internal/state"
)

// kickoffStoreAdapter adapts the state store to approval.Store for the
// kickoff tests. The kickoff path only exercises Create (plus the
// service's own read-modify-write through Get/UpdateIfPending during
// supersession); decisions flows stay out of scope here. Approvers and
// the quorum are serialised into Comment so assertions can verify the
// routing inputs even though the state row has no dedicated columns.
type kickoffStoreAdapter struct {
	store state.Store
}

// kickoffMeta is the Comment JSON schema shared by Create/Get/Update:
// the state row has no columns for these, so they round-trip through
// Comment. ALL fields must survive (Decisions included) or decide()'s
// read-modify-write loses votes between decisions.
type kickoffMeta struct {
	Approvers        []string            `json:"approvers,omitempty"`
	MinApprovers     int                 `json:"min_approvers,omitempty"`
	Decisions        []approval.Decision `json:"decisions,omitempty"`
	Initiator        string              `json:"initiator,omitempty"`
	ExcludeInitiator bool                `json:"exclude_initiator,omitempty"`
}

// encodeKickoffMeta serialises ap's chain state into the Comment blob.
func encodeKickoffMeta(ap *approval.Approval) string {
	raw, _ := json.Marshal(kickoffMeta{
		Approvers:        ap.Approvers,
		MinApprovers:     ap.MinApprovers,
		Decisions:        ap.Decisions,
		Initiator:        ap.Initiator,
		ExcludeInitiator: ap.ExcludeInitiator,
	})
	return string(raw)
}

// The kickoff adapter's Create/Get/Update delegate to internal/approval's row
// mapping (approval/staterow.go) instead of carrying their own encoding: two
// copies of the row mapping is how a production change to it becomes invisible
// to the tests that seed rows the production code reads.
func (a *kickoffStoreAdapter) Create(ctx context.Context, ap *approval.Approval) error {
	sa, err := approval.StateApproval(ap)
	if err != nil {
		return err
	}
	return a.store.CreateApproval(ctx, sa)
}

func (a *kickoffStoreAdapter) Get(ctx context.Context, id string) (*approval.Approval, error) {
	row, err := a.store.GetApproval(ctx, id)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, approval.ErrNotFound
	}
	return approval.ApprovalFromState(row)
}

func (a *kickoffStoreAdapter) Update(ctx context.Context, ap *approval.Approval) error {
	sa, err := approval.StateApproval(ap)
	if err != nil {
		return err
	}
	return a.store.UpdateApproval(ctx, sa)
}

func (a *kickoffStoreAdapter) UpdateIfPending(ctx context.Context, ap *approval.Approval) (bool, error) {
	sa, err := approval.StateApproval(ap)
	if err != nil {
		return false, err
	}
	return a.store.UpdateApprovalIfPending(ctx, sa)
}

func (a *kickoffStoreAdapter) ListPending(ctx context.Context) ([]*approval.Approval, error) {
	rows, err := a.store.ListApprovals(ctx, state.ApprovalFilter{Status: "pending"})
	if err != nil {
		return nil, err
	}
	out := make([]*approval.Approval, 0, len(rows))
	for _, r := range rows {
		// Map through ApprovalFromState (same as Get) so the
		// expiry round-trips: a manual mapping that drops
		// ExpiresAt makes every pending record look
		// unexpiring to CheckExpiry.
		ap, err := approval.ApprovalFromState(r)
		if err != nil {
			return nil, err
		}
		out = append(out, ap)
	}
	return out, nil
}

// ListByRun returns the run's records newest first through the SAME row
// mapping Get uses (not the lossy projection ListPending settles for): the
// evidence read on top of it needs the decisions, the approver list and the
// creation times, not just the ids.
func (a *kickoffStoreAdapter) ListByRun(ctx context.Context, runID string) ([]*approval.Approval, error) {
	rows, err := a.store.ListApprovals(ctx, state.ApprovalFilter{RunID: runID})
	if err != nil {
		return nil, err
	}
	out := make([]*approval.Approval, 0, len(rows))
	for _, r := range rows {
		ap, err := approval.ApprovalFromState(r)
		if err != nil {
			continue // skip malformed records, like the production adapter
		}
		out = append(out, ap)
	}
	// The state store orders by timeout (the approval's own TTL), which says
	// nothing about which record is newest.
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}

// newKickoffService wires a service with a REAL approval service over
// the state store (the standard newTestChangeServiceWithEngine passes
// approval=nil, which would skip the kickoff entirely).
func newKickoffService(t *testing.T, engine *EngineAdapter) (*ChangeService, state.Store) {
	t.Helper()
	store := newTestStore(t)
	svc := NewChangeService(store, engine, approval.NewService(&kickoffStoreAdapter{store: store}), nil)
	return svc, store
}

// planWithFloor builds a StoredPlan whose artifact carries the given
// approval floor (simulating the risk assessor's stamp).
func planWithFloor(t *testing.T, floor string) *StoredPlan {
	t.Helper()
	return planWithGovernance(t, floor, nil)
}

func planWithGovernance(t *testing.T, floor string, approvalSpec *dsl.ApprovalSpec) *StoredPlan {
	t.Helper()
	p := testPlan()
	p.ApprovalFloor = floor
	p.RiskScore = 45
	p.Approval = approvalSpec
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	return &StoredPlan{JSON: string(raw), Hash: plan.ComputeHash(p)}
}

func TestPlanChange_KicksOffApprovalChain(t *testing.T) {
	// Two reviewers who are not the creator: a high-tier chain cannot be
	// satisfied by the author alone (that refusal is pinned by
	// TestPlanChange_RefusesHighTierWithoutIndependentApprovers).
	sp := planWithGovernance(t, "high", &dsl.ApprovalSpec{
		Approvers: []string{"bob", "carol"}, MinApprovers: 2,
	})
	engine := &recordingEngine{plan: &pb.Plan{ChangeId: "x"}, stored: sp}
	svc, store := newKickoffService(t, engine.adapter())
	created, err := svc.CreateChange(ContextWithActor(context.Background(), "alice"), &pb.CreateChangeRequest{
		Label: "kickoff",
	})
	require.NoError(t, err)

	_, err = svc.PlanChange(context.Background(), &pb.PlanChangeRequest{
		ChangeId:    created.GetId(),
		TargetHosts: []string{"web-1"},
	})
	require.NoError(t, err)

	// The pending approval exists — the chain is finally started by
	// the system itself.
	approvals, err := store.ListApprovals(context.Background(), state.ApprovalFilter{
		RunID: created.GetId(), Status: "pending",
	})
	require.NoError(t, err)
	require.Len(t, approvals, 1, "planning must kick off exactly one pending approval")
	assert.Equal(t, "high", approvals[0].Level, "floor high routes the tier to high")

	// The run's ApprovalLevel reflects the effective tier.
	run, err := store.GetRun(context.Background(), created.GetId())
	require.NoError(t, err)
	assert.Equal(t, "high", run.ApprovalLevel)

	// The kickoff audit row records the token, NOT the derived tier: the
	// column has no detail field to hold it (the chain hashes a fixed
	// field set), and it is not lost — this row's Target is the approval
	// id, whose row carries `level`, and the run carries ApprovalLevel.
	// Asserted as an equality so a writer folding the tier (or anything
	// else) back into Result fails here.
	logs, err := store.ListAudits(context.Background(), state.AuditFilter{
		RunID: created.GetId(), Action: state.AuditActionApprovalKickoff,
	})
	require.NoError(t, err)
	require.Len(t, logs, 1, "planning must leave exactly one kickoff audit row")
	assert.Equal(t, state.AuditResultSuccess, logs[0].Result)
	assert.Equal(t, approvals[0].ID, logs[0].Target,
		"the Target must name the approval row that carries the tier")
}

func TestApprovalRouting_DeclaredEmergencyWinsOverHighFloor(t *testing.T) {
	// The v2 artifact carries the declaration. Use a path-shaped workflow
	// source to prove kickoff consumes the hash-bound artifact rather than
	// re-parsing inline source.
	sp := planWithGovernance(t, "high", &dsl.ApprovalSpec{
		Level: "emergency", Approvers: []string{"alice", "bob"}, MinApprovers: 2,
	})
	engine := &recordingEngine{plan: &pb.Plan{ChangeId: "x"}, stored: sp}
	svc, store := newKickoffService(t, engine.adapter())
	created, err := svc.CreateChange(ContextWithActor(context.Background(), "alice"), &pb.CreateChangeRequest{
		Label: "decl-em",
	})
	require.NoError(t, err)

	// A path-shaped source cannot be parsed by the legacy fallback.
	ctx := context.Background()
	run, err := store.GetRun(ctx, created.GetId())
	require.NoError(t, err)
	run.WorkflowName = `C:\workflows\approval.levee.yaml`
	require.NoError(t, store.UpdateRun(ctx, run))

	_, err = svc.PlanChange(ctx, &pb.PlanChangeRequest{
		ChangeId: created.GetId(), TargetHosts: []string{"web-1"},
	})
	require.NoError(t, err)

	approvals, err := store.ListApprovals(ctx, state.ApprovalFilter{
		RunID: created.GetId(), Status: "pending",
	})
	require.NoError(t, err)
	require.Len(t, approvals, 1)
	assert.Equal(t, "emergency", approvals[0].Level, "max(declared emergency, floor high) = emergency")
}

func TestApprovalRouting_LegacyInlineFallback(t *testing.T) {
	sp := planWithFloor(t, "high")
	engine := &recordingEngine{plan: &pb.Plan{ChangeId: "x"}, stored: sp}
	svc, store := newKickoffService(t, engine.adapter())
	created, err := svc.CreateChange(ContextWithActor(context.Background(), "alice"), &pb.CreateChangeRequest{Label: "legacy-inline"})
	require.NoError(t, err)

	ctx := context.Background()
	run, err := store.GetRun(ctx, created.GetId())
	require.NoError(t, err)
	run.WorkflowName = "name: legacy\ntargets:\n  - name: web\n    hosts: [web-1]\nsteps:\n  - name: s\n    action: shell.exec\n    args:\n      cmd: uname\napproval:\n  level: emergency\n  approvers: [alice, bob]\n  min_approvers: 2\n"
	require.NoError(t, store.UpdateRun(ctx, run))
	_, err = svc.PlanChange(ctx, &pb.PlanChangeRequest{ChangeId: created.GetId(), TargetHosts: []string{"web-1"}})
	require.NoError(t, err)

	approvals, err := store.ListApprovals(ctx, state.ApprovalFilter{RunID: created.GetId(), Status: "pending"})
	require.NoError(t, err)
	require.Len(t, approvals, 1)
	assert.Equal(t, "emergency", approvals[0].Level)
}

func TestApprovalRouting_RePlanSupersedesPending(t *testing.T) {
	sp := planWithGovernance(t, "high", &dsl.ApprovalSpec{
		Approvers: []string{"bob", "carol"}, MinApprovers: 2,
	})
	engine := &recordingEngine{plan: &pb.Plan{ChangeId: "x"}, stored: sp}
	svc, store := newKickoffService(t, engine.adapter())
	created, err := svc.CreateChange(ContextWithActor(context.Background(), "alice"), &pb.CreateChangeRequest{
		Label: "replan",
	})
	require.NoError(t, err)

	ctx := context.Background()
	_, err = svc.PlanChange(ctx, &pb.PlanChangeRequest{
		ChangeId: created.GetId(), TargetHosts: []string{"web-1"},
	})
	require.NoError(t, err)
	_, err = svc.PlanChange(ctx, &pb.PlanChangeRequest{
		ChangeId: created.GetId(), TargetHosts: []string{"web-1"},
	})
	require.NoError(t, err)

	pending, err := store.ListApprovals(ctx, state.ApprovalFilter{
		RunID: created.GetId(), Status: "pending",
	})
	require.NoError(t, err)
	require.Len(t, pending, 1, "exactly one pending row after re-plan")

	expired, err := store.ListApprovals(ctx, state.ApprovalFilter{
		RunID: created.GetId(), Status: "expired",
	})
	require.NoError(t, err)
	require.Len(t, expired, 1, "the superseded row is expired, not deleted")

	// The reason is recorded inside the chain JSON, so the row still decodes:
	// writing it onto the `comment` column would make the whole chain
	// unreadable (see approval/staterow.go).
	chain, err := approval.ApprovalFromState(expired[0])
	require.NoError(t, err, "a superseded row must stay readable")
	assert.NotEmpty(t, chain.Approvers, "superseding must not erase who was asked")
	assert.Equal(t, "superseded by re-plan", chain.SupersededReason)
}

func TestKickoffSkipsPlanHashMismatch(t *testing.T) {
	sp := planWithFloor(t, "high")
	sp.Hash = "v2:" + strings.Repeat("0", 64)
	engine := &recordingEngine{plan: &pb.Plan{ChangeId: "x"}, stored: sp}
	svc, store := newKickoffService(t, engine.adapter())
	created, err := svc.CreateChange(ContextWithActor(context.Background(), "alice"), &pb.CreateChangeRequest{Label: "bad-hash"})
	require.NoError(t, err)

	_, err = svc.PlanChange(context.Background(), &pb.PlanChangeRequest{
		ChangeId: created.GetId(), TargetHosts: []string{"web-1"},
	})
	require.NoError(t, err)
	approvals, err := store.ListApprovals(context.Background(), state.ApprovalFilter{RunID: created.GetId()})
	require.NoError(t, err)
	assert.Empty(t, approvals, "hash-bound approval routing must not consume a drifted artifact")
}

func TestKickoffSkippedWithoutApprovalService(t *testing.T) {
	// Status-only deployment (no approval service): kickoff is a no-op
	// and planning still succeeds.
	sp := planWithFloor(t, "high")
	engine := &recordingEngine{plan: &pb.Plan{ChangeId: "x"}, stored: sp}
	svc, store := newTestChangeServiceWithEngine(t, engine.adapter())
	created, err := svc.CreateChange(ContextWithActor(context.Background(), "alice"), &pb.CreateChangeRequest{
		Label: "no-appr",
	})
	require.NoError(t, err)

	_, err = svc.PlanChange(context.Background(), &pb.PlanChangeRequest{
		ChangeId: created.GetId(), TargetHosts: []string{"web-1"},
	})
	require.NoError(t, err)

	approvals, err := store.ListApprovals(context.Background(), state.ApprovalFilter{
		RunID: created.GetId(), Status: "pending",
	})
	require.NoError(t, err)
	assert.Empty(t, approvals)
}

func TestKickoffDefaultsToCreatorWhenNoApproversDeclared(t *testing.T) {
	sp := planWithFloor(t, "standard")
	engine := &recordingEngine{plan: &pb.Plan{ChangeId: "x"}, stored: sp}
	svc, store := newKickoffService(t, engine.adapter())
	created, err := svc.CreateChange(ContextWithActor(context.Background(), "bob"), &pb.CreateChangeRequest{
		Label: "creator-default",
	})
	require.NoError(t, err)

	_, err = svc.PlanChange(context.Background(), &pb.PlanChangeRequest{
		ChangeId: created.GetId(), TargetHosts: []string{"web-1"},
	})
	require.NoError(t, err)

	approvals, err := store.ListApprovals(context.Background(), state.ApprovalFilter{
		RunID: created.GetId(), Status: "pending",
	})
	require.NoError(t, err)
	require.Len(t, approvals, 1)
	assert.Equal(t, "standard", approvals[0].Level)
	// 24h expiry was set on the created record.
	require.NotNil(t, approvals[0].TimeoutAt)
	assert.WithinDuration(t, time.Now().UTC().Add(24*time.Hour), *approvals[0].TimeoutAt, 5*time.Minute)
}
