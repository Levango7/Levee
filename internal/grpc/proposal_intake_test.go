package grpc

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	aichange "github.com/nexus/levee/contracts/ai-change/v1"
	"github.com/nexus/levee/internal/approval"
	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/plan"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/state"
	"github.com/nexus/levee/internal/tenant"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func loadProposalFixture(t *testing.T) *aichange.ChangeProposal {
	t.Helper()
	raw, err := os.ReadFile("../../contracts/ai-change/v1/examples/change-proposal.json")
	require.NoError(t, err)
	var proposal aichange.ChangeProposal
	require.NoError(t, json.Unmarshal(raw, &proposal))
	return &proposal
}

func proposalForTest(t *testing.T, proposalID, key, tenantID string) []byte {
	t.Helper()
	p := loadProposalFixture(t)
	now := time.Now().UTC()
	p.ProposalID = proposalID
	p.Revision = 1
	p.PreviousProposalID = ""
	p.TenantID = tenantID
	p.IdempotencyKey = key
	p.Source.CreatedAt = now.Add(-time.Hour)
	p.ExpiresAt = now.Add(time.Hour)
	p.Inference.GeneratedAt = now.Add(-10 * time.Minute)
	p.Inference.Model.GeneratedAt = now.Add(-10 * time.Minute)
	for i := range p.Evidence {
		p.Evidence[i].ObservedAt = now.Add(-5 * time.Minute)
		p.Evidence[i].ExpiresAt = now.Add(30 * time.Minute)
	}
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	return raw
}

type proposalPlanCounter struct {
	calls atomic.Int32
}

func (c *proposalPlanCounter) engine() *EngineAdapter {
	return &EngineAdapter{Plan: func(_ context.Context, changeID string, _ []string) (*pb.Plan, *StoredPlan, error) {
		c.calls.Add(1)
		p := testPlan()
		raw, err := json.Marshal(p)
		if err != nil {
			return nil, nil, err
		}
		return &pb.Plan{ChangeId: changeID}, &StoredPlan{JSON: string(raw), Hash: plan.ComputeHash(p)}, nil
	}}
}

func proposalContext() context.Context {
	ctx := ContextWithSubject(context.Background(), AIProposalServiceSubject)
	return context.WithValue(ctx, credentialSourceKey{}, credentialSourceStatic)
}

func mtlsProposalContext(tenantID string) context.Context {
	ctx := ContextWithSubject(context.Background(), AIProposalServiceSubject)
	ctx = context.WithValue(ctx, credentialSourceKey{}, credentialSourceMTLS)
	return tenant.ContextWithTenant(ctx, tenantID)
}

func TestAcceptAIProposalAcceptsMTLSCertificateIdentity(t *testing.T) {
	store := newTestStore(t)
	counter := &proposalPlanCounter{}
	svc := NewChangeService(store, counter.engine(), nil, nil)
	raw := proposalForTest(t, "proposal-mtls-1", "proposal-mtls-1-v1", "acme")

	first, err := svc.AcceptAIProposal(mtlsProposalContext("acme"), raw, "acme")
	require.NoError(t, err)
	require.NoError(t, aichange.ValidateProposalAcceptance(first))
	assert.Equal(t, aichange.AcceptanceDraftCreated, first.State)
	assert.Equal(t, "acme", first.TenantID)

	// A certificate bound to acme cannot assert another tenant's header.
	other := proposalForTest(t, "proposal-mtls-2", "proposal-mtls-2-v1", "other")
	_, err = svc.AcceptAIProposal(mtlsProposalContext("acme"), other, "other")
	require.ErrorIs(t, err, ErrAIProposalForbidden)
}

func TestAcceptAIProposalCompilesOnceAndReplaysWithoutDuplicateChange(t *testing.T) {
	store := newTestStore(t)
	counter := &proposalPlanCounter{}
	svc := NewChangeService(store, counter.engine(), nil, nil)
	raw := proposalForTest(t, "proposal-test-1", "proposal-test-1-v1", "default")

	first, err := svc.AcceptAIProposal(proposalContext(), raw, "default")
	require.NoError(t, err)
	require.NoError(t, aichange.ValidateProposalAcceptance(first))
	assert.Equal(t, aichange.AcceptanceDraftCreated, first.State)
	assert.Equal(t, aichange.ApprovalNotCompiled, first.ApprovalState)
	assert.NotEmpty(t, first.ChangeID)
	assert.NotEmpty(t, first.PlanHash)
	assert.Empty(t, first.Errors)
	assert.Equal(t, int32(1), counter.calls.Load())

	run, err := store.GetRun(context.Background(), first.ChangeID)
	require.NoError(t, err)
	require.NotNil(t, run)
	assert.Equal(t, "draft", run.Status)
	assert.NotEmpty(t, run.PlanJSON, "the real planned artifact must be persisted on the Change")
	assert.NotEmpty(t, run.PlanHash)
	assert.Equal(t, proposalPlanContentDigest(run), first.PlanHash,
		"acceptance plan_hash is the bare SHA-256 of the persisted artifact, not the internal v2: hash")

	second, err := svc.AcceptAIProposal(proposalContext(), raw, "default")
	require.NoError(t, err)
	require.NoError(t, aichange.ValidateProposalAcceptance(second))
	assert.Equal(t, first.ChangeID, second.ChangeID)
	assert.Equal(t, first.ReceivedAt, second.ReceivedAt)
	assert.Equal(t, first.PlanHash, second.PlanHash)
	assert.Equal(t, int32(1), counter.calls.Load(), "a replay must not re-plan")

	runs, err := store.ListRuns(context.Background(), state.RunFilter{})
	require.NoError(t, err)
	assert.Len(t, runs, 1, "one proposal revision must reserve one Change")
}

func TestAcceptAIProposalSameRevisionDifferentContentConflicts(t *testing.T) {
	store := newTestStore(t)
	counter := &proposalPlanCounter{}
	svc := NewChangeService(store, counter.engine(), nil, nil)
	raw := proposalForTest(t, "proposal-test-conflict", "proposal-test-conflict-v1", "default")
	first, err := svc.AcceptAIProposal(proposalContext(), raw, "default")
	require.NoError(t, err)

	var p aichange.ChangeProposal
	require.NoError(t, json.Unmarshal(raw, &p))
	p.Intent.Summary += " (changed by a compromised retry)"
	changed, err := json.Marshal(&p)
	require.NoError(t, err)
	_, err = svc.AcceptAIProposal(proposalContext(), changed, "default")
	require.ErrorIs(t, err, ErrAIProposalConflict)

	runs, err := store.ListRuns(context.Background(), state.RunFilter{})
	require.NoError(t, err)
	assert.Len(t, runs, 1, "a conflicting replay must not create a second Change")
	_ = first
}

func TestAcceptAIProposalReusedIdempotencyKeyConflicts(t *testing.T) {
	svc := NewChangeService(newTestStore(t), (&proposalPlanCounter{}).engine(), nil, nil)
	raw := proposalForTest(t, "proposal-key-owner", "shared-proposal-key", "default")
	_, err := svc.AcceptAIProposal(proposalContext(), raw, "default")
	require.NoError(t, err)

	other := proposalForTest(t, "proposal-key-other", "shared-proposal-key", "default")
	_, err = svc.AcceptAIProposal(proposalContext(), other, "default")
	require.ErrorIs(t, err, ErrAIProposalConflict)
}

func TestAcceptAIProposalRequiresServiceIdentityAndMatchingTenant(t *testing.T) {
	store := newTestStore(t)
	svc := NewChangeService(store, nil, nil, nil)
	raw := proposalForTest(t, "proposal-auth", "proposal-auth-v1", "default")

	_, err := svc.AcceptAIProposal(context.Background(), raw, "default")
	require.ErrorIs(t, err, ErrAIProposalForbidden)

	_, err = svc.AcceptAIProposal(ContextWithSubject(context.Background(), "alice"), raw, "default")
	require.ErrorIs(t, err, ErrAIProposalForbidden)

	// A verified OIDC/session identity that happens to use the same subject
	// string is still a user, not the provisioned machine credential.
	oidcNamed := ContextWithSubject(context.Background(), AIProposalServiceSubject)
	oidcNamed = context.WithValue(oidcNamed, credentialSourceKey{}, credentialSourceOIDC)
	_, err = svc.AcceptAIProposal(oidcNamed, raw, "default")
	require.ErrorIs(t, err, ErrAIProposalForbidden)

	_, err = svc.AcceptAIProposal(proposalContext(), raw, "tenant-other")
	require.ErrorIs(t, err, ErrAIProposalForbidden)

	otherTenant := proposalForTest(t, "proposal-auth-tenant", "proposal-auth-tenant-v1", "tenant-other")
	_, err = svc.AcceptAIProposal(proposalContext(), otherTenant, "default")
	require.ErrorIs(t, err, ErrAIProposalForbidden)

	runs, err := store.ListRuns(context.Background(), state.RunFilter{})
	require.NoError(t, err)
	assert.Empty(t, runs, "rejected credentials must not leave a Change")
}

func TestAcceptAIProposalWaitingApprovalRequiresRealApprovalRows(t *testing.T) {
	store := newTestStore(t)
	svc := NewChangeService(store, (&proposalPlanCounter{}).engine(),
		approval.NewService(&kickoffStoreAdapter{store: store}), nil)
	raw := proposalForTest(t, "proposal-approval", "proposal-approval-v1", "default")

	got, err := svc.AcceptAIProposal(proposalContext(), raw, "default")
	require.NoError(t, err)
	require.NoError(t, aichange.ValidateProposalAcceptance(got))
	assert.Equal(t, aichange.AcceptanceAwaitingApproval, got.State)
	assert.Equal(t, aichange.ApprovalPending, got.ApprovalState)
	assert.NotEmpty(t, got.PlanHash)

	rows, err := store.ListApprovals(context.Background(), state.ApprovalFilter{
		RunID: got.ChangeID, Status: "pending",
	})
	require.NoError(t, err)
	require.NotEmpty(t, rows, "awaiting_approval must be backed by a real pending approval row")
	assert.Empty(t, got.ManifestDigest, "no approval manifest has been signed, so none may be invented")
}

func TestAcceptAIProposalPlanFailureKeepsDraftAndReportsNeedsRepair(t *testing.T) {
	store := newTestStore(t)
	svc := NewChangeService(store, &EngineAdapter{
		Plan: func(context.Context, string, []string) (*pb.Plan, *StoredPlan, error) {
			return nil, nil, status.Error(codes.FailedPrecondition, "change window is closed")
		},
	}, nil, nil)
	raw := proposalForTest(t, "proposal-plan-fails", "proposal-plan-fails-v1", "default")

	got, err := svc.AcceptAIProposal(proposalContext(), raw, "default")
	require.NoError(t, err)
	require.NoError(t, aichange.ValidateProposalAcceptance(got))
	assert.Equal(t, aichange.AcceptanceNeedsRepair, got.State)
	assert.Equal(t, aichange.ApprovalNotCompiled, got.ApprovalState)
	require.NotEmpty(t, got.Errors)
	assert.Equal(t, "plan_refused", got.Errors[0].Code)
	require.NotEmpty(t, got.ChangeID)
	run, err := store.GetRun(context.Background(), got.ChangeID)
	require.NoError(t, err)
	require.NotNil(t, run, "the draft Change created before planning is real and inspectable")
	assert.Empty(t, run.PlanHash)
}

func TestAcceptAIProposalRejectsUnparseableWorkflowDraft(t *testing.T) {
	store := newTestStore(t)
	svc := NewChangeService(store, (&proposalPlanCounter{}).engine(), nil, nil)
	p := loadProposalFixture(t)
	now := time.Now().UTC()
	p.TenantID = "default"
	p.ProposalID = "proposal-bad-draft"
	p.IdempotencyKey = "proposal-bad-draft-v1"
	p.Source.CreatedAt = now.Add(-time.Hour)
	p.ExpiresAt = now.Add(time.Hour)
	p.Inference.GeneratedAt = now.Add(-time.Minute)
	p.Inference.Model.GeneratedAt = now.Add(-time.Minute)
	for i := range p.Evidence {
		p.Evidence[i].ObservedAt = now.Add(-5 * time.Minute)
		p.Evidence[i].ExpiresAt = now.Add(30 * time.Minute)
	}
	p.ProposedChange.WorkflowDraft = "name: [unterminated"
	raw, err := json.Marshal(p)
	require.NoError(t, err)

	_, err = svc.AcceptAIProposal(proposalContext(), raw, "default")
	require.ErrorIs(t, err, aichange.ErrProposalSemantic)
	runs, err := store.ListRuns(context.Background(), state.RunFilter{})
	require.NoError(t, err)
	assert.Empty(t, runs, "a draft that cannot parse must not reserve or create a Change")
}

func TestAcceptAIProposalExpiredReplayReturnsOriginalReceipt(t *testing.T) {
	store := newTestStore(t)
	counter := &proposalPlanCounter{}
	svc := NewChangeService(store, counter.engine(), nil, nil)
	raw := proposalForTest(t, "proposal-expiry-replay", "proposal-expiry-replay-v1", "default")
	var p aichange.ChangeProposal
	require.NoError(t, json.Unmarshal(raw, &p))
	short := time.Now().UTC().Add(2 * time.Second)
	p.ExpiresAt = short
	for i := range p.Evidence {
		p.Evidence[i].ExpiresAt = short
	}
	raw, err := json.Marshal(&p)
	require.NoError(t, err)

	first, err := svc.AcceptAIProposal(proposalContext(), raw, "default")
	require.NoError(t, err)
	time.Sleep(2100 * time.Millisecond)
	replay, err := svc.AcceptAIProposal(proposalContext(), raw, "default")
	require.NoError(t, err, "an accepted revision must remain replayable after expiry")
	assert.Equal(t, first.ChangeID, replay.ChangeID)
	assert.Equal(t, first.State, replay.State)
	assert.Equal(t, first.ReceivedAt, replay.ReceivedAt)
}

func TestAcceptAIProposalHighRiskCannotDowngradeItsApprovalFloor(t *testing.T) {
	store := newTestStore(t)
	counter := &proposalPlanCounter{}
	svc := NewChangeService(store, counter.engine(), nil, nil)
	p := loadProposalFixture(t)
	now := time.Now().UTC()
	p.TenantID = "default"
	p.ProposalID = "proposal-floor-downgrade"
	p.IdempotencyKey = "proposal-floor-downgrade-v1"
	p.Source.CreatedAt = now.Add(-time.Hour)
	p.ExpiresAt = now.Add(time.Hour)
	p.Inference.GeneratedAt = now.Add(-time.Minute)
	p.Inference.Model.GeneratedAt = now.Add(-time.Minute)
	for i := range p.Evidence {
		p.Evidence[i].ObservedAt = now.Add(-5 * time.Minute)
		p.Evidence[i].ExpiresAt = now.Add(30 * time.Minute)
	}
	p.RoutingContext.RiskFloor = "high"
	// A high-risk producer must not ship a draft that declares no approval:
	// LEVEE would otherwise plan a weaker standard chain from it.
	p.ProposedChange.WorkflowDraft = strings.Replace(p.ProposedChange.WorkflowDraft,
		"approval:\n  level: high\n  approvers: [alice, bob]\n", "", 1)
	raw, err := json.Marshal(p)
	require.NoError(t, err)

	got, err := svc.AcceptAIProposal(proposalContext(), raw, "default")
	require.NoError(t, err)
	require.NoError(t, aichange.ValidateProposalAcceptance(got))
	assert.Equal(t, aichange.AcceptanceNeedsRepair, got.State)
	require.NotEmpty(t, got.Errors)
	assert.Equal(t, "approval_floor_unmet", got.Errors[0].Code)
	assert.Equal(t, int32(0), counter.calls.Load(), "no plan may be created under a weaker approval")
	run, err := store.GetRun(context.Background(), got.ChangeID)
	require.NoError(t, err)
	require.NotNil(t, run)
	assert.Empty(t, run.PlanHash)
	assert.Empty(t, run.PlanJSON)
	approvals, err := store.ListApprovals(context.Background(), state.ApprovalFilter{RunID: got.ChangeID})
	require.NoError(t, err)
	assert.Empty(t, approvals)
}

func TestAcceptAIProposalHighRiskCannotUseEmergencyLane(t *testing.T) {
	store := newTestStore(t)
	counter := &proposalPlanCounter{}
	svc := NewChangeService(store, counter.engine(), nil, nil)
	p := loadProposalFixture(t)
	now := time.Now().UTC()
	p.TenantID = "default"
	p.ProposalID = "proposal-emergency-downgrade"
	p.IdempotencyKey = "proposal-emergency-downgrade-v1"
	p.Source.CreatedAt = now.Add(-time.Hour)
	p.ExpiresAt = now.Add(time.Hour)
	p.Inference.GeneratedAt = now.Add(-time.Minute)
	p.Inference.Model.GeneratedAt = now.Add(-time.Minute)
	for i := range p.Evidence {
		p.Evidence[i].ObservedAt = now.Add(-5 * time.Minute)
		p.Evidence[i].ExpiresAt = now.Add(30 * time.Minute)
	}
	p.RoutingContext.RiskFloor = "high"
	// Emergency is a single-approver fast lane: declaring it must not let a
	// high-risk AI proposal escape the two-person high approval.
	p.ProposedChange.WorkflowDraft = strings.Replace(p.ProposedChange.WorkflowDraft,
		"approval:\n  level: high\n  approvers: [alice, bob]",
		"approval:\n  level: emergency\n  approvers: [alice]", 1)
	raw, err := json.Marshal(p)
	require.NoError(t, err)

	got, err := svc.AcceptAIProposal(proposalContext(), raw, "default")
	require.NoError(t, err)
	require.NoError(t, aichange.ValidateProposalAcceptance(got))
	assert.Equal(t, aichange.AcceptanceNeedsRepair, got.State)
	require.NotEmpty(t, got.Errors)
	assert.Equal(t, "approval_floor_unmet", got.Errors[0].Code)
	assert.Equal(t, int32(0), counter.calls.Load())
}

func TestAcceptAIProposalUnderprovisionedHighApprovalKeepsPlanButNeedsRepair(t *testing.T) {
	store := newTestStore(t)
	counter := &proposalPlanCounter{}
	svc := NewChangeService(store, counter.engine(),
		approval.NewService(&kickoffStoreAdapter{store: store}), nil)
	p := loadProposalFixture(t)
	now := time.Now().UTC()
	p.TenantID = "default"
	p.ProposalID = "proposal-underprovisioned"
	p.IdempotencyKey = "proposal-underprovisioned-v1"
	p.Source.CreatedAt = now.Add(-time.Hour)
	p.ExpiresAt = now.Add(time.Hour)
	p.Inference.GeneratedAt = now.Add(-time.Minute)
	p.Inference.Model.GeneratedAt = now.Add(-time.Minute)
	for i := range p.Evidence {
		p.Evidence[i].ObservedAt = now.Add(-5 * time.Minute)
		p.Evidence[i].ExpiresAt = now.Add(30 * time.Minute)
	}
	p.RoutingContext.RiskFloor = "high"
	p.ProposedChange.WorkflowDraft = strings.Replace(p.ProposedChange.WorkflowDraft,
		"approvers: [alice, bob]", "approvers: [alice]", 1)
	raw, err := json.Marshal(p)
	require.NoError(t, err)

	got, err := svc.AcceptAIProposal(proposalContext(), raw, "default")
	require.NoError(t, err)
	require.NoError(t, aichange.ValidateProposalAcceptance(got))
	assert.Equal(t, aichange.AcceptanceNeedsRepair, got.State)
	assert.Equal(t, aichange.ApprovalNotCompiled, got.ApprovalState)
	require.NotEmpty(t, got.Errors)
	assert.Equal(t, "plan_refused", got.Errors[0].Code)
	assert.NotEmpty(t, got.PlanHash, "PlanChange persists the artifact before approval kickoff; the digest must be reported")
	run, err := store.GetRun(context.Background(), got.ChangeID)
	require.NoError(t, err)
	require.NotNil(t, run)
	assert.NotEmpty(t, run.PlanJSON)
	assert.Equal(t, proposalPlanContentDigest(run), got.PlanHash)
	approvals, err := store.ListApprovals(context.Background(), state.ApprovalFilter{RunID: got.ChangeID})
	require.NoError(t, err)
	assert.Empty(t, approvals, "an unsatisfiable chain must not create a weak pending approval")

	// A direct PlanChange must not escape the intake floor either: the marker
	// is persisted on the run, so the same weak draft still cannot become a
	// standard one-person approval.
	_, err = svc.PlanChange(context.Background(), &pb.PlanChangeRequest{ChangeId: got.ChangeID, TargetHosts: []string{"a1"}})
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))

	replay, err := svc.AcceptAIProposal(proposalContext(), raw, "default")
	require.NoError(t, err)
	assert.Equal(t, aichange.AcceptanceNeedsRepair, replay.State,
		"replaying a plan-without-approval must not wash it into draft_created")
	latest, err := store.GetRun(context.Background(), got.ChangeID)
	require.NoError(t, err)
	assert.Equal(t, proposalPlanContentDigest(latest), replay.PlanHash)
}

func TestProposalLifecycleMapsEveryTerminalRunStatus(t *testing.T) {
	cases := map[string]string{
		runstatus.StatusRunning:            aichange.AcceptanceExecuting,
		runstatus.StatusCompleted:          aichange.AcceptanceCompleted,
		runstatus.StatusFailed:             aichange.AcceptanceFailed,
		runstatus.StatusCancelled:          aichange.AcceptanceCancelled,
		runstatus.StatusRolledBack:         aichange.AcceptanceRolledBack,
		runstatus.StatusRolledBackPartial:  aichange.AcceptanceRolledBackPartial,
		runstatus.StatusRollbackIncomplete: aichange.AcceptanceRollbackIncomplete,
		runstatus.StatusInterrupted:        aichange.AcceptanceInterrupted,
		runstatus.StatusArchived:           aichange.AcceptanceArchived,
	}
	for status, want := range cases {
		got, _ := proposalLifecycle(&state.Run{Status: status}, nil)
		assert.Equal(t, want, got, "run status %q must not fall through to draft_created", status)
	}
}

func TestAcceptAIProposalRejectsServiceIdentityAsApprover(t *testing.T) {
	store := newTestStore(t)
	counter := &proposalPlanCounter{}
	svc := NewChangeService(store, counter.engine(), nil, nil)
	p := loadProposalFixture(t)
	now := time.Now().UTC()
	p.TenantID = "default"
	p.ProposalID = "proposal-service-approver"
	p.IdempotencyKey = "proposal-service-approver-v1"
	p.Source.CreatedAt = now.Add(-time.Hour)
	p.ExpiresAt = now.Add(time.Hour)
	p.Inference.GeneratedAt = now.Add(-time.Minute)
	p.Inference.Model.GeneratedAt = now.Add(-time.Minute)
	for i := range p.Evidence {
		p.Evidence[i].ObservedAt = now.Add(-5 * time.Minute)
		p.Evidence[i].ExpiresAt = now.Add(30 * time.Minute)
	}
	p.ProposedChange.WorkflowDraft = strings.Replace(p.ProposedChange.WorkflowDraft,
		"approvers: [alice, bob]", "approvers: [service:opsmesh, alice]", 1)
	raw, err := json.Marshal(p)
	require.NoError(t, err)

	got, err := svc.AcceptAIProposal(proposalContext(), raw, "default")
	require.NoError(t, err)
	require.NoError(t, aichange.ValidateProposalAcceptance(got))
	assert.Equal(t, aichange.AcceptanceNeedsRepair, got.State)
	require.NotEmpty(t, got.Errors)
	assert.Equal(t, "approval_identity_invalid", got.Errors[0].Code)
	assert.Equal(t, int32(0), counter.calls.Load())
}

func TestAcceptAIProposalWithoutEngineReportsNeedsRepairHonestly(t *testing.T) {
	store := newTestStore(t)
	svc := NewChangeService(store, nil, nil, nil)
	raw := proposalForTest(t, "proposal-no-engine", "proposal-no-engine-v1", "default")

	got, err := svc.AcceptAIProposal(proposalContext(), raw, "default")
	require.NoError(t, err)
	require.NoError(t, aichange.ValidateProposalAcceptance(got))
	assert.Equal(t, aichange.AcceptanceNeedsRepair, got.State)
	assert.Equal(t, aichange.ApprovalNotCompiled, got.ApprovalState)
	assert.NotEmpty(t, got.ChangeID, "the draft Change is real even though planning is unavailable")
	assert.Empty(t, got.PlanHash)
	assert.Empty(t, got.ManifestDigest)
	require.NotEmpty(t, got.Errors)
	assert.Equal(t, "plan_unavailable", got.Errors[0].Code)

	run, err := store.GetRun(context.Background(), got.ChangeID)
	require.NoError(t, err)
	require.NotNil(t, run)
	assert.Empty(t, run.PlanHash, "no plan exists, so none may be fabricated")
	assert.Empty(t, run.PlanJSON)

	replay, err := svc.AcceptAIProposal(proposalContext(), raw, "default")
	require.NoError(t, err)
	assert.Equal(t, got.ChangeID, replay.ChangeID)
	runs, err := store.ListRuns(context.Background(), state.RunFilter{})
	require.NoError(t, err)
	assert.Len(t, runs, 1)
}

func TestAcceptAIProposalConcurrentSubmissionsReserveOneChange(t *testing.T) {
	store := newTestStore(t)
	counter := &proposalPlanCounter{}
	svc := NewChangeService(store, counter.engine(), nil, nil)
	raw := proposalForTest(t, "proposal-concurrent", "proposal-concurrent-v1", "default")

	const callers = 8
	var wg sync.WaitGroup
	wg.Add(callers)
	ids := make(chan string, callers)
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		go func() {
			defer wg.Done()
			got, err := svc.AcceptAIProposal(proposalContext(), raw, "default")
			if err != nil {
				errs <- err
				return
			}
			if err := aichange.ValidateProposalAcceptance(got); err != nil {
				errs <- err
				return
			}
			ids <- got.ChangeID
		}()
	}
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	want := ""
	for id := range ids {
		if want == "" {
			want = id
		}
		assert.Equal(t, want, id)
	}
	runs, err := store.ListRuns(context.Background(), state.RunFilter{})
	require.NoError(t, err)
	assert.Len(t, runs, 1)
	assert.Equal(t, int32(1), counter.calls.Load(), "only the lease winner may compile the plan")
}

func TestAIProposalServiceCredentialIsScopedToIntakeRoutes(t *testing.T) {
	tokens := AuthTokens{Named: []TokenIdentity{{
		Token: "proposal-secret", Subject: AIProposalServiceSubject, Tenant: "default",
	}}}
	gw := NewGateway(ServeGatewayConfig{AuthTokens: tokens.Named})
	called := false
	h := gw.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "/changes", nil)
	req.Header.Set("Authorization", "Bearer proposal-secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.False(t, called)

	req = httptest.NewRequest(http.MethodPost, "/ai-change/proposals", nil)
	req.Header.Set("Authorization", "Bearer proposal-secret")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.True(t, called)
}

func TestAIProposalServiceCredentialCannotInvokeGRPC(t *testing.T) {
	interceptor := AuthInterceptorFor(AuthTokens{Named: []TokenIdentity{{
		Token: "proposal-secret", Subject: AIProposalServiceSubject, Tenant: "default",
	}}})
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer proposal-secret"))
	_, err := interceptor(ctx, nil, &grpc.UnaryServerInfo{FullMethod: "/levee.ChangeService/CreateChange"},
		func(ctx context.Context, req interface{}) (interface{}, error) { return nil, nil })
	require.Error(t, err)
	assert.Equal(t, codes.PermissionDenied, status.Code(err))
}

func TestAIProposalRESTExpiredIsGone(t *testing.T) {
	svc := NewChangeService(newTestStore(t), (&proposalPlanCounter{}).engine(), nil, nil)
	gw := &Gateway{change: svc}
	p := loadProposalFixture(t)
	now := time.Now().UTC()
	p.TenantID = "default"
	p.ProposalID = "proposal-http-expired"
	p.IdempotencyKey = "proposal-http-expired-v1"
	p.Source.CreatedAt = now.Add(-2 * time.Hour)
	p.ExpiresAt = now.Add(-time.Hour)
	for i := range p.Evidence {
		p.Evidence[i].ObservedAt = now.Add(-3 * time.Hour)
		p.Evidence[i].ExpiresAt = now.Add(-2 * time.Hour)
	}
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/ai-change/proposals", bytes.NewReader(raw))
	req = req.WithContext(proposalContext())
	rec := httptest.NewRecorder()
	gw.dispatchAIChange(rec, req, http.MethodPost, "/ai-change/proposals")
	assert.Equal(t, http.StatusGone, rec.Code, rec.Body.String())
}

func TestAIProposalRESTShapeAndBounds(t *testing.T) {
	store := newTestStore(t)
	svc := NewChangeService(store, (&proposalPlanCounter{}).engine(), nil, nil)
	gw := &Gateway{change: svc}
	raw := proposalForTest(t, "proposal-rest", "proposal-rest-v1", "default")

	req := httptest.NewRequest(http.MethodPost, "/api/v1/ai-change/proposals", bytes.NewReader(raw))
	req = req.WithContext(proposalContext())
	req.Header.Set("X-Tenant-ID", "default")
	rec := httptest.NewRecorder()
	gw.dispatchAIChange(rec, req, http.MethodPost, "/ai-change/proposals")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got aichange.ProposalAcceptance
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.NoError(t, aichange.ValidateProposalAcceptance(&got))
	assert.Equal(t, "proposal-rest", got.ProposalID)

	req = httptest.NewRequest(http.MethodGet, "/api/v1/ai-change/proposals/proposal-rest?revision=1", nil)
	req = req.WithContext(proposalContext())
	req.Header.Set("X-Tenant-ID", "default")
	rec = httptest.NewRecorder()
	gw.dispatchAIChange(rec, req, http.MethodGet, "/ai-change/proposals/proposal-rest")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var readBack aichange.ProposalAcceptance
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &readBack))
	assert.Equal(t, got.ChangeID, readBack.ChangeID)
	assert.Equal(t, got.State, readBack.State)

	req = httptest.NewRequest(http.MethodGet, "/api/v1/ai-change/proposals/missing?revision=1", nil)
	req = req.WithContext(proposalContext())
	rec = httptest.NewRecorder()
	gw.dispatchAIChange(rec, req, http.MethodGet, "/ai-change/proposals/missing")
	assert.Equal(t, http.StatusNotFound, rec.Code)

	req = httptest.NewRequest(http.MethodGet, "/api/v1/ai-change/proposals/proposal-rest?revision=0", nil)
	req = req.WithContext(proposalContext())
	rec = httptest.NewRecorder()
	gw.dispatchAIChange(rec, req, http.MethodGet, "/ai-change/proposals/proposal-rest")
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	req = httptest.NewRequest(http.MethodPost, "/api/v1/ai-change/proposals", bytes.NewReader(raw))
	rec = httptest.NewRecorder()
	gw.dispatchAIChange(rec, req, http.MethodPost, "/ai-change/proposals")
	assert.Equal(t, http.StatusForbidden, rec.Code, "missing verified service subject must be refused")

	req = httptest.NewRequest(http.MethodGet, "/api/v1/ai-change/proposals", nil)
	rec = httptest.NewRecorder()
	gw.dispatchAIChange(rec, req, http.MethodGet, "/ai-change/proposals")
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)

	req = httptest.NewRequest(http.MethodPost, "/api/v1/ai-change/proposals", bytes.NewReader(bytes.Repeat([]byte("x"), maxAIProposalBytes+1)))
	req = req.WithContext(proposalContext())
	rec = httptest.NewRecorder()
	gw.dispatchAIChange(rec, req, http.MethodPost, "/ai-change/proposals")
	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
}
