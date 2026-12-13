package grpc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	aichange "github.com/nexus/levee/contracts/ai-change/v1"
	"github.com/nexus/levee/internal/approval"
	"github.com/nexus/levee/internal/dsl"
	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/permission"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/state"
	"github.com/nexus/levee/internal/tenant"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// AIProposalServiceSubject is the only authenticated identity allowed to
// submit an OpsMesh proposal. It is satisfied by either a named static bearer
// token bound to this subject or a verified mTLS client certificate whose URI
// SAN names /tenant/<id>/service/opsmesh (credentialSourceMTLS). Ordinary user
// JWTs, OIDC/session subjects and header-asserted names cannot satisfy it.
const AIProposalServiceSubject = "service:opsmesh"

var (
	// ErrAIProposalForbidden means the caller is authenticated but is not the
	// dedicated OpsMesh service identity, or the asserted tenant disagrees
	// with the credential binding. It is never a 404/500 ambiguity.
	ErrAIProposalForbidden = errors.New("ai proposal service identity or tenant is not accepted")
	// ErrAIProposalConflict means the supplied idempotency key/revision was
	// already accepted with different content. Reusing it would make the
	// acceptance a false statement, so it is refused rather than overwritten.
	ErrAIProposalConflict = errors.New("ai proposal conflicts with an accepted revision")
	// ErrAIProposalUnavailable means the configured store lacks durable
	// proposal-acceptance support. Refusing is the honest alternative to
	// in-process idempotency that disappears on restart.
	ErrAIProposalUnavailable = errors.New("ai proposal intake is unavailable: store lacks durable support")
	// ErrAIProposalNotFound means this tenant has no accepted revision with the
	// requested proposal_id. It is not a cross-tenant reveal.
	ErrAIProposalNotFound = errors.New("ai proposal revision not found")
)

const proposalCompileLease = 5 * time.Minute

// aiRiskFloorParam is the reserved run parameter that carries the intake
// decision into every later PlanChange. Without it, a direct re-plan can use
// the same weak draft outside the intake endpoint.
const aiRiskFloorParam = "__ai_change_risk_floor"

// AcceptAIProposal receives one ai-change/v1 proposal, durably reserves the
// proposal revision, compiles it into a real draft Change and persists the
// plan. It never approves or executes. A replay returns the current state of
// the Change reserved by the first accepted submission.
func (s *ChangeService) AcceptAIProposal(ctx context.Context, raw []byte, assertedTenant string) (*aichange.ProposalAcceptance, error) {
	if !aiProposalServiceIdentity(ctx) {
		return nil, fmt.Errorf("%w: a static %s token or a verified mTLS certificate claim is required", ErrAIProposalForbidden, AIProposalServiceSubject)
	}
	digest, err := aichange.ComputeProposalDigest(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: compute digest: %v", aichange.ErrInvalidProposal, err)
	}
	tenantID, err := s.proposalCredentialTenant(ctx, assertedTenant)
	if err != nil {
		return nil, err
	}
	store, ok := s.store.(state.ProposalAcceptanceStore)
	if !ok {
		return nil, ErrAIProposalUnavailable
	}

	proposal, err := aichange.ParseChangeProposalForLEVEE(raw, time.Now().UTC())
	if err != nil {
		// An accepted revision stays accepted after its expiry: a retry must
		// return the original receipt, not retroactively turn a successful
		// intake into a 422. The digest match is what makes this safe.
		if errors.Is(err, aichange.ErrProposalExpired) || errors.Is(err, aichange.ErrEvidenceExpired) {
			replay, rerr := s.replayExpiredProposal(ctx, store, raw, digest, tenantID)
			if rerr != nil {
				return nil, rerr
			}
			if replay != nil {
				return replay, nil
			}
		}
		return nil, err
	}
	if proposal.TenantID != tenantID {
		return nil, fmt.Errorf("%w: payload tenant %q does not match credential tenant %q", ErrAIProposalForbidden, proposal.TenantID, tenantID)
	}
	if err := authorizeResource(ctx, s.authz, proposal.TargetScope.Environment, permission.ActionPlan, "AcceptAIProposal"); err != nil {
		return nil, err
	}
	// The draft is compiled by LEVEE itself. A syntactically broken draft is a
	// producer bug, not a Change to be created and left unplannable.
	wf, err := dsl.NewParser().ParseBytes([]byte(proposal.ProposedChange.WorkflowDraft))
	if err != nil {
		return nil, fmt.Errorf("%w: workflow_draft does not parse: %v", aichange.ErrProposalSemantic, err)
	}
	rec, err := s.reserveProposal(ctx, store, proposal, digest, tenantID, raw)
	if err != nil {
		return nil, err
	}
	if rec.ProposalDigest != digest || rec.IdempotencyKey != proposal.IdempotencyKey {
		return nil, fmt.Errorf("%w: proposal_id=%s revision=%d", ErrAIProposalConflict, proposal.ProposalID, proposal.Revision)
	}

	// Terminal snapshots need no compiler: read the authoritative run/approval
	// state and answer from it. received/compiling/needs_repair may still need
	// work (a crash can leave received with a reserved run that was never
	// created).
	if proposalStateIsTerminal(rec.State) {
		return s.acceptanceSnapshot(ctx, rec)
	}
	return s.compileReservedProposal(ctx, store, rec, proposal, wf, tenantID)
}

// replayExpiredProposal returns the previously accepted snapshot for an exact
// digest match. It is only reached after the strict parser has established the
// payload WAS structurally a proposal but is now expired; the digest+keys
// comparison then proves this is the same already-validated content.
func (s *ChangeService) replayExpiredProposal(ctx context.Context, store state.ProposalAcceptanceStore,
	raw []byte, digest, tenantID string) (*aichange.ProposalAcceptance, error) {
	var identity struct {
		ProposalID     string `json:"proposal_id"`
		Revision       int    `json:"revision"`
		TenantID       string `json:"tenant_id"`
		IdempotencyKey string `json:"idempotency_key"`
	}
	if err := json.Unmarshal(raw, &identity); err != nil {
		return nil, nil
	}
	if identity.ProposalID == "" || identity.Revision < 1 || identity.TenantID != tenantID {
		return nil, nil
	}
	rec, err := store.GetProposalAcceptance(ctx, tenantID, identity.ProposalID, identity.Revision)
	if err != nil {
		return nil, fmt.Errorf("look up expired proposal replay: %w", err)
	}
	if rec == nil {
		return nil, nil
	}
	if rec.ProposalDigest != digest || rec.IdempotencyKey != identity.IdempotencyKey {
		return nil, fmt.Errorf("%w: proposal_id=%s revision=%d", ErrAIProposalConflict, identity.ProposalID, identity.Revision)
	}
	return s.acceptanceSnapshot(ctx, rec)
}

// aiProposalServiceIdentity accepts only the provisioned static token. OIDC,
// session and dev-mode asserted subjects share the same string namespace, so
// subject equality alone would let a user whose IdP name is "service:opsmesh"
// impersonate the machine credential.
func aiProposalServiceIdentity(ctx context.Context) bool {
	if SubjectFromContext(ctx) != AIProposalServiceSubject {
		return false
	}
	switch credentialSourceFromContext(ctx) {
	case credentialSourceStatic, credentialSourceMTLS:
		return true
	default:
		return false
	}
}

// aiRiskFloorFromRun reads the intake decision persisted on the run.
func aiRiskFloorFromRun(run *state.Run) string {
	if run == nil || run.Params == "" {
		return ""
	}
	var params map[string]string
	if err := json.Unmarshal([]byte(run.Params), &params); err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(params[aiRiskFloorParam]))
}

// proposalCredentialTenant resolves the only trustworthy tenant: the one bound
// to the credential. An asserted header is checked for agreement, never used as
// a selector.
func (s *ChangeService) proposalCredentialTenant(ctx context.Context, asserted string) (string, error) {
	tenantID := state.DefaultTenantID
	if bound, terr := tenant.TenantFromContext(ctx); terr == nil {
		tenantID = bound
	}
	if strings.TrimSpace(asserted) != "" && asserted != tenantID {
		return "", fmt.Errorf("%w: X-Tenant-ID %q does not match credential tenant %q", ErrAIProposalForbidden, asserted, tenantID)
	}
	return tenantID, nil
}

func proposalStateIsTerminal(state string) bool {
	switch state {
	case aichange.AcceptanceDraftCreated, aichange.AcceptanceAwaitingApproval,
		aichange.AcceptanceApproved, aichange.AcceptanceExecuting,
		aichange.AcceptanceCompleted, aichange.AcceptanceFailed, aichange.AcceptanceCancelled,
		aichange.AcceptanceRolledBack, aichange.AcceptanceRolledBackPartial,
		aichange.AcceptanceRollbackIncomplete, aichange.AcceptanceInterrupted,
		aichange.AcceptanceArchived:
		return true
	default:
		return false
	}
}

func (s *ChangeService) compileReservedProposal(ctx context.Context, store state.ProposalAcceptanceStore,
	rec *state.ProposalAcceptanceRecord, proposal *aichange.ChangeProposal, wf *dsl.Workflow,
	tenantID string) (*aichange.ProposalAcceptance, error) {
	now := time.Now().UTC()
	owner := newID("proposal-")
	claimed, err := store.ClaimProposalCompilation(ctx, tenantID, rec.ProposalID, rec.Revision, owner, now, now.Add(proposalCompileLease))
	if err != nil {
		return nil, fmt.Errorf("claim proposal compilation: %w", err)
	}
	if !claimed {
		current, gerr := store.GetProposalAcceptance(ctx, tenantID, rec.ProposalID, rec.Revision)
		if gerr != nil {
			return nil, gerr
		}
		if current == nil {
			return nil, fmt.Errorf("proposal acceptance disappeared after lease race")
		}
		return s.acceptanceSnapshot(ctx, current)
	}

	run, rerr := s.ensureProposalRun(ctx, rec, proposal)
	if rerr != nil {
		code, retryable := proposalPlanFailure(rerr)
		return s.finishProposalCompilation(ctx, store, rec, owner, aichange.AcceptanceNeedsRepair,
			aichange.ApprovalNotCompiled, "", []aichange.ErrorItem{{
				Code:      code,
				Message:   truncateProposalError(rerr.Error()),
				Retryable: retryable,
			}})
	}

	// The producer's risk floor is a governance input, not a suggestion. A
	// high-risk proposal whose draft declares a weaker approval tier must not
	// be planned into a one-person standard approval; stop at the draft.
	if issue := proposalApprovalFloorIssue(wf); issue != nil {
		return s.finishProposalCompilation(ctx, store, rec, owner, aichange.AcceptanceNeedsRepair,
			aichange.ApprovalNotCompiled, "", []aichange.ErrorItem{*issue})
	}

	// LEV-P1-01: MySQL 复制延迟提案模板门槛。无证据不编译、候选/确认缺失
	// 拒绝 —— 运行时前置已由 executor 的 replicaSwitch 自身拒绝, 这里只拦
	// 结构上就不该被计划的提案。详见 proposal_replica_template.go。
	if issue := proposalReplicaTemplateIssue(wf, proposal); issue != nil {
		return s.finishProposalCompilation(ctx, store, rec, owner, aichange.AcceptanceNeedsRepair,
			aichange.ApprovalNotCompiled, "", []aichange.ErrorItem{*issue})
	}

	if run.PlanHash == "" {
		_, perr := s.PlanChange(ctx, &pb.PlanChangeRequest{
			ChangeId:    rec.ChangeID,
			TargetHosts: proposalTargetHosts(proposal),
		})
		if perr != nil {
			// PlanChange persists the artifact BEFORE kicking off approval, so
			// an approval refusal can leave a real plan on the run. Read it
			// back and record that digest with needs_repair.
			if latest, gerr := s.store.GetRun(ctx, rec.ChangeID); gerr == nil && latest != nil {
				run = latest
			}
			code, retryable := proposalPlanFailure(perr)
			return s.finishProposalCompilation(ctx, store, rec, owner, aichange.AcceptanceNeedsRepair,
				aichange.ApprovalNotCompiled, proposalPlanContentDigest(run), []aichange.ErrorItem{{
					Code:      code,
					Message:   truncateProposalError(perr.Error()),
					Retryable: retryable,
				}})
		}
		run, rerr = s.store.GetRun(ctx, rec.ChangeID)
		if rerr != nil {
			return nil, fmt.Errorf("read planned proposal run: %w", rerr)
		}
	}
	if run == nil || strings.TrimSpace(run.PlanHash) == "" {
		item := aichange.ErrorItem{
			Code: "plan_unavailable", Retryable: false,
			Message: "LEVEE created the draft Change but this deployment produced no persisted plan; no approval was fabricated",
		}
		return s.finishProposalCompilation(ctx, store, rec, owner, aichange.AcceptanceNeedsRepair,
			aichange.ApprovalNotCompiled, "", []aichange.ErrorItem{item})
	}

	approvals, aerr := s.store.ListApprovals(ctx, state.ApprovalFilter{RunID: rec.ChangeID})
	if aerr != nil {
		return nil, fmt.Errorf("read proposal approvals: %w", aerr)
	}
	planDigest := proposalPlanContentDigest(run)
	if planDigest == "" {
		item := aichange.ErrorItem{
			Code: "plan_artifact_missing", Retryable: false,
			Message: "LEVEE recorded a plan hash but has no persisted plan artifact to bind in the acceptance",
		}
		return s.finishProposalCompilation(ctx, store, rec, owner, aichange.AcceptanceNeedsRepair,
			aichange.ApprovalNotCompiled, "", []aichange.ErrorItem{item})
	}
	// The governance snapshot is written before the approval chain so the
	// chain can carry its digest. change_id + plan_hash are already persisted,
	// which is what the contract requires for a non-forged manifest_digest;
	// writing it after kickoff would leave the first chain unbound. Replays
	// remain idempotent: the same revision always recomputes the same digest.
	manifestDigest, merr := s.persistAIProposalManifest(ctx, store, rec, proposal, run, wf)
	if merr != nil {
		item := aichange.ErrorItem{
			Code: "manifest_binding_failed", Retryable: false,
			Message: truncateProposalError(merr.Error()),
		}
		return s.finishProposalCompilation(ctx, store, rec, owner, aichange.AcceptanceNeedsRepair,
			aichange.ApprovalNotCompiled, planDigest, []aichange.ErrorItem{item})
	}
	// planChange already kicked off the chain before the manifest existed, so
	// the freshly-created pending rows still carry an empty digest. Bind them
	// now; approved rows from earlier revisions are deliberately left alone
	// (they must fail the digest match, not be retroactively re-authorised).
	if berr := s.bindPendingApprovalsToManifest(ctx, rec.ChangeID, run.PlanHash, manifestDigest); berr != nil {
		item := aichange.ErrorItem{
			Code: "approval_binding_failed", Retryable: false,
			Message: truncateProposalError(berr.Error()),
		}
		return s.finishProposalCompilation(ctx, store, rec, owner, aichange.AcceptanceNeedsRepair,
			aichange.ApprovalNotCompiled, planDigest, []aichange.ErrorItem{item})
	}
	// A crash or a failed kickoff can leave a persisted plan with no approval
	// chain. Replaying must repair that state (or keep reporting needs_repair),
	// never "wash" it into draft_created just because PlanHash is non-empty.
	if len(approvals) == 0 && s.approval != nil {
		if kerr := s.kickoffApproval(ctx, run, manifestDigest, ""); kerr != nil {
			item := aichange.ErrorItem{
				Code: "approval_kickoff_failed", Retryable: false,
				Message: truncateProposalError(kerr.Error()),
			}
			return s.finishProposalCompilation(ctx, store, rec, owner, aichange.AcceptanceNeedsRepair,
				aichange.ApprovalNotCompiled, planDigest, []aichange.ErrorItem{item})
		}
		approvals, aerr = s.store.ListApprovals(ctx, state.ApprovalFilter{RunID: rec.ChangeID})
		if aerr != nil {
			return nil, fmt.Errorf("read repaired proposal approvals: %w", aerr)
		}
	}
	if len(approvals) == 0 && s.approval != nil {
		item := aichange.ErrorItem{
			Code: "approval_missing", Retryable: true,
			Message: "plan is persisted but no approval record exists; the approval subsystem may be degraded",
		}
		return s.finishProposalCompilation(ctx, store, rec, owner, aichange.AcceptanceNeedsRepair,
			aichange.ApprovalNotCompiled, planDigest, []aichange.ErrorItem{item})
	}
	stateName, approvalState := proposalLifecycle(run, approvals)
	return s.finishProposalCompilation(ctx, store, rec, owner, stateName, approvalState, planDigest, nil)
}

// persistAIProposalManifest records the governance snapshot for one accepted
// proposal revision. It is a no-op on stores that lack the capability: the
// intake already gates on ProposalAcceptanceStore, so a degraded deployment
// fails at identity/tenant checks rather than silently skipping the binding.
//
// Every governance input comes from the deterministic path: tier and approvers
// from the compiled workflow (already floor-checked by
// proposalApprovalFloorIssue), targets from proposalTargetHosts, plan_hash from
// PlanChange, digests from the proposal and the compiled plan. Nothing is taken
// from the model's self-reported risk or routing hints, which is ADR-009
// 2.3(3) applied to storage.
func (s *ChangeService) persistAIProposalManifest(ctx context.Context, store state.ProposalAcceptanceStore, rec *state.ProposalAcceptanceRecord, proposal *aichange.ChangeProposal, run *state.Run, wf *dsl.Workflow) (string, error) {
	manifestStore, ok := store.(state.AIProposalManifestStore)
	if !ok {
		return "", nil
	}
	// Resolve the credential dependencies before anything is written: a
	// manifest naming a credential that does not exist would put an approval
	// on the footing of "this change needs credential X" when X is not there.
	credentialRefs := aiProposalCredentialRefs(proposal)
	if err := s.verifyAIProposalCredentialRefs(ctx, rec.TenantID, credentialRefs); err != nil {
		return "", err
	}
	digests, err := aiProposalManifestDigests(proposal, run)
	if err != nil {
		return "", fmt.Errorf("compute governance snapshot digests: %w", err)
	}
	approvers, tier, minApprovers := aiProposalApprovalTerms(wf)
	m := &state.AIProposalManifest{
		TenantID:          rec.TenantID,
		ProposalID:        rec.ProposalID,
		Revision:          rec.Revision,
		ChangeID:          rec.ChangeID,
		PlanHash:          run.PlanHash,
		TargetDigest:      digests.target,
		WorkflowDigest:    digests.workflow,
		RollbackDigest:    digests.rollback,
		EvidenceDigest:    digests.evidence,
		PolicyRiskLevel:   aiProposalRiskFloor(proposal, wf),
		ApprovalTier:      tier,
		MinApprovers:      minApprovers,
		Approvers:         approvers,
		TargetHosts:       proposalTargetHosts(proposal),
		ExcludeInitiator:  aiProposalExcludeInitiator(wf),
		ManifestExpiresAt: aiProposalManifestExpiry(proposal),
		CredentialRefs:    credentialRefs,
	}
	// The manifest digest is computed LAST, over the assembled body with the
	// digest field absent, exactly as contracts/ai-change/v1 section 5
	// specifies: manifest_digest = SHA-256(JCS(manifest without
	// manifest_digest)). Ordering matters -- computing it from the components
	// instead would not bind the approval terms, targets or expiry into the
	// snapshot, which are precisely the fields ADR-009 2.3(3) takes off the
	// model.
	digest, err := aiProposalManifestDigest(m)
	if err != nil {
		return "", fmt.Errorf("digest governance snapshot: %w", err)
	}
	m.ManifestDigest = digest
	if err := manifestStore.PutAIProposalManifest(ctx, m); err != nil {
		return "", err
	}
	return m.ManifestDigest, nil
}

// bindPendingApprovalsToManifest attaches the just-persisted digest to the
// pending chain PlanChange created moments earlier. Only empty digests are
// filled: a non-empty digest belongs to another revision and must keep
// failing the gate, and an approved chain is never retroactively re-bound.
func (s *ChangeService) bindPendingApprovalsToManifest(ctx context.Context, changeID, planHash, manifestDigest string) error {
	if manifestDigest == "" {
		return nil
	}
	rows, err := s.store.ListApprovals(ctx, state.ApprovalFilter{
		RunID:  changeID,
		Status: string(approval.StatusPending),
	})
	if err != nil {
		return fmt.Errorf("list pending approvals: %w", err)
	}
	for _, row := range rows {
		if row.PlanHash != planHash {
			continue
		}
		chain, cerr := approval.ApprovalFromState(row)
		if cerr != nil {
			return fmt.Errorf("decode approval %q: %w", row.ID, cerr)
		}
		if chain.ManifestDigest != "" {
			continue
		}
		chain.ManifestDigest = manifestDigest
		sa, serr := approval.StateApproval(chain)
		if serr != nil {
			return fmt.Errorf("encode approval %q: %w", row.ID, serr)
		}
		// CAS on the revision we read: a concurrent approve/reject in the bind
		// window must not be overwritten back to pending (that would erase a
		// veto or a partial approval). A lost CAS is surfaced as needs_repair;
		// the chain stays unbound and the gate fails closed until re-intake.
		sa.Revision = row.Revision
		ok, uerr := s.store.UpdateApprovalIfPending(ctx, sa)
		if uerr != nil {
			return fmt.Errorf("bind approval %q: %w", row.ID, uerr)
		}
		if !ok {
			return fmt.Errorf("approval %q changed while binding the governance snapshot; retry intake", row.ID)
		}
	}
	return nil
}

// GetAIProposalAcceptance returns the current acceptance snapshot for one
// accepted revision. It is the read twin of AcceptAIProposal: same service
// identity and tenant binding, no mutation, no Change creation.
func (s *ChangeService) GetAIProposalAcceptance(ctx context.Context, proposalID string, revision int, assertedTenant string) (*aichange.ProposalAcceptance, error) {
	if !aiProposalServiceIdentity(ctx) {
		return nil, fmt.Errorf("%w: a static %s token or a verified mTLS certificate claim is required", ErrAIProposalForbidden, AIProposalServiceSubject)
	}
	if proposalID == "" || revision < 1 {
		return nil, fmt.Errorf("%w: proposal_id and revision are required", aichange.ErrProposalSemantic)
	}
	tenantID := state.DefaultTenantID
	if bound, terr := tenant.TenantFromContext(ctx); terr == nil {
		tenantID = bound
	}
	if strings.TrimSpace(assertedTenant) != "" && assertedTenant != tenantID {
		return nil, fmt.Errorf("%w: X-Tenant-ID %q does not match credential tenant %q", ErrAIProposalForbidden, assertedTenant, tenantID)
	}
	store, ok := s.store.(state.ProposalAcceptanceStore)
	if !ok {
		return nil, ErrAIProposalUnavailable
	}
	rec, err := store.GetProposalAcceptance(ctx, tenantID, proposalID, revision)
	if err != nil {
		return nil, fmt.Errorf("read proposal acceptance: %w", err)
	}
	if rec == nil {
		return nil, ErrAIProposalNotFound
	}
	return s.acceptanceSnapshot(ctx, rec)
}

func (s *ChangeService) reserveProposal(ctx context.Context, store state.ProposalAcceptanceStore, proposal *aichange.ChangeProposal, digest, tenantID string, raw []byte) (*state.ProposalAcceptanceRecord, error) {
	existing, err := store.GetProposalAcceptance(ctx, tenantID, proposal.ProposalID, proposal.Revision)
	if err != nil {
		return nil, fmt.Errorf("look up proposal acceptance: %w", err)
	}
	if existing == nil {
		byKey, kerr := store.GetProposalAcceptanceByKey(ctx, tenantID, proposal.IdempotencyKey)
		if kerr != nil {
			return nil, fmt.Errorf("look up proposal idempotency key: %w", kerr)
		}
		if byKey != nil {
			if byKey.ProposalID == proposal.ProposalID && byKey.Revision == proposal.Revision {
				// The two lookups raced with a concurrent insert of this exact
				// revision: by-ID ran just before it landed, by-key just after.
				// It is the winner's record, not a key collision.
				return byKey, nil
			}
			return nil, fmt.Errorf("%w: idempotency_key already belongs to proposal_id=%s revision=%d",
				ErrAIProposalConflict, byKey.ProposalID, byKey.Revision)
		}
	}
	if existing != nil {
		return existing, nil
	}

	now := time.Now().UTC()
	rec := &state.ProposalAcceptanceRecord{
		TenantID:        tenantID,
		ProposalID:      proposal.ProposalID,
		Revision:        proposal.Revision,
		IdempotencyKey:  proposal.IdempotencyKey,
		ProposalDigest:  digest,
		ProposalPayload: string(raw),
		ChangeID:        newID("run-"),
		State:           aichange.AcceptanceReceived,
		ApprovalState:   aichange.ApprovalNotCompiled,
		ErrorsJSON:      "[]",
		ReceivedAt:      now,
		UpdatedAt:       now,
	}
	existing, _, err = store.ReserveProposalAcceptance(ctx, rec)
	if err != nil {
		return nil, fmt.Errorf("reserve proposal acceptance: %w", err)
	}
	if existing == nil {
		return nil, fmt.Errorf("reserve proposal acceptance returned no record")
	}
	return existing, nil
}

func (s *ChangeService) ensureProposalRun(ctx context.Context, rec *state.ProposalAcceptanceRecord,
	proposal *aichange.ChangeProposal) (*state.Run, error) {
	run, err := s.store.GetRun(ctx, rec.ChangeID)
	if err != nil {
		return nil, fmt.Errorf("read reserved proposal run: %w", err)
	}
	if run != nil {
		return run, nil
	}
	req := &pb.CreateChangeRequest{
		Label:        proposal.Intent.Summary,
		Priority:     state.PriorityNormal,
		WorkflowFile: proposal.ProposedChange.WorkflowDraft,
		Environment:  proposal.TargetScope.Environment,
		Params:       map[string]string{aiRiskFloorParam: "high"},
	}
	return s.createChange(ctx, req, rec.ChangeID)
}

func (s *ChangeService) finishProposalCompilation(ctx context.Context, store state.ProposalAcceptanceStore,
	rec *state.ProposalAcceptanceRecord, owner, stateName, approvalState, planHash string,
	items []aichange.ErrorItem) (*aichange.ProposalAcceptance, error) {
	if items == nil {
		items = []aichange.ErrorItem{}
	}
	rawErrors, err := json.Marshal(items)
	if err != nil {
		return nil, fmt.Errorf("encode proposal errors: %w", err)
	}
	rec.State = stateName
	rec.ApprovalState = approvalState
	rec.PlanHash = planHash
	rec.ErrorsJSON = string(rawErrors)
	rec.UpdatedAt = time.Now().UTC()
	updated, err := store.UpdateProposalAcceptance(ctx, rec, owner)
	if err != nil {
		return nil, fmt.Errorf("persist proposal acceptance: %w", err)
	}
	if !updated {
		current, gerr := store.GetProposalAcceptance(ctx, rec.TenantID, rec.ProposalID, rec.Revision)
		if gerr != nil {
			return nil, fmt.Errorf("proposal compile lease lost and reread failed: %w", gerr)
		}
		if current == nil {
			return nil, fmt.Errorf("proposal compile lease lost and record disappeared")
		}
		return s.acceptanceSnapshot(ctx, current)
	}
	return s.acceptanceSnapshot(ctx, rec)
}

func (s *ChangeService) acceptanceSnapshot(ctx context.Context, rec *state.ProposalAcceptanceRecord) (*aichange.ProposalAcceptance, error) {
	run, err := s.store.GetRun(ctx, rec.ChangeID)
	if err != nil {
		return nil, fmt.Errorf("read proposal change: %w", err)
	}
	var approvals []*state.Approval
	if run != nil {
		approvals, err = s.store.ListApprovals(ctx, state.ApprovalFilter{RunID: rec.ChangeID})
		if err != nil {
			return nil, fmt.Errorf("read proposal approvals: %w", err)
		}
	}
	return acceptanceFromRecord(rec, run, approvals), nil
}

func acceptanceFromRecord(rec *state.ProposalAcceptanceRecord, run *state.Run, approvals []*state.Approval) *aichange.ProposalAcceptance {
	stateName, approvalState := rec.State, rec.ApprovalState
	planHash := rec.PlanHash
	changeMissing := false
	planArtifactMissing := false
	if run != nil {
		planHash = proposalPlanContentDigest(run)
		if run.PlanHash != "" && planHash == "" {
			planArtifactMissing = true
			stateName = aichange.AcceptanceNeedsRepair
			approvalState = aichange.ApprovalNotCompiled
		}
		if run.PlanHash != "" && planHash != "" && stateName != aichange.AcceptanceNeedsRepair {
			stateName, approvalState = proposalLifecycle(run, approvals)
		} else if stateName == aichange.AcceptanceDraftCreated || stateName == aichange.AcceptanceAwaitingApproval {
			// A terminal snapshot without its plan cannot claim compilation.
			stateName = aichange.AcceptanceReceived
		}
	} else if acceptanceClaimsChange(rec.State) {
		// The recorded Change is gone (tenant purge, manual deletion). A stale
		// "awaiting_approval" must not survive its Change.
		changeMissing = true
		stateName = aichange.AcceptanceNeedsRepair
		approvalState = aichange.ApprovalNotCompiled
		planHash = ""
	}
	items := []aichange.ErrorItem{}
	if rec.ErrorsJSON != "" {
		_ = json.Unmarshal([]byte(rec.ErrorsJSON), &items)
		if items == nil {
			items = []aichange.ErrorItem{}
		}
	}
	if changeMissing {
		items = append(items, aichange.ErrorItem{
			Code: "change_missing", Retryable: false,
			Message: "the reserved Change no longer exists; the acceptance cannot claim its previous lifecycle state",
		})
	}
	if planArtifactMissing {
		items = append(items, aichange.ErrorItem{
			Code: "plan_artifact_missing", Retryable: false,
			Message: "the run records a plan hash but no persisted artifact; no plan_hash is reported",
		})
	}
	return &aichange.ProposalAcceptance{
		SchemaVersion:  aichange.SchemaVersion,
		ProposalID:     rec.ProposalID,
		Revision:       rec.Revision,
		TenantID:       rec.TenantID,
		ProposalDigest: aichange.Digest{Alg: "sha256", Value: rec.ProposalDigest},
		State:          stateName,
		ChangeID:       rec.ChangeID,
		PlanHash:       planHash,
		ApprovalState:  approvalState,
		Errors:         items,
		ReceivedAt:     rec.ReceivedAt.UTC(),
	}
}

func acceptanceClaimsChange(stateName string) bool {
	switch stateName {
	case aichange.AcceptanceDraftCreated, aichange.AcceptanceAwaitingApproval,
		aichange.AcceptanceApproved, aichange.AcceptanceExecuting,
		aichange.AcceptanceCompleted, aichange.AcceptanceFailed, aichange.AcceptanceCancelled,
		aichange.AcceptanceRolledBack, aichange.AcceptanceRolledBackPartial,
		aichange.AcceptanceRollbackIncomplete, aichange.AcceptanceInterrupted,
		aichange.AcceptanceArchived:
		return true
	default:
		return false
	}
}

func proposalLifecycle(run *state.Run, approvals []*state.Approval) (string, string) {
	approvalState := aichange.ApprovalNotCompiled
	var pending, approved, rejected int
	for _, a := range approvals {
		switch a.Status {
		case "pending":
			pending++
		case "approved":
			approved++
		case "rejected":
			rejected++
		}
	}
	switch {
	case rejected > 0:
		approvalState = aichange.ApprovalRejected
	case pending > 0:
		approvalState = aichange.ApprovalPending
	case approved > 0:
		approvalState = aichange.ApprovalApproved
	}

	switch run.Status {
	case runstatus.StatusApproved:
		return aichange.AcceptanceApproved, aichange.ApprovalApproved
	case runstatus.StatusRunning, runstatus.StatusPaused:
		return aichange.AcceptanceExecuting, approvalState
	case runstatus.StatusCompleted:
		return aichange.AcceptanceCompleted, approvalState
	case runstatus.StatusCancelled:
		return aichange.AcceptanceCancelled, approvalState
	case runstatus.StatusRejected:
		return aichange.AcceptanceFailed, aichange.ApprovalRejected
	case runstatus.StatusRolledBack:
		return aichange.AcceptanceRolledBack, approvalState
	case runstatus.StatusRolledBackPartial:
		return aichange.AcceptanceRolledBackPartial, approvalState
	case runstatus.StatusRollbackIncomplete:
		return aichange.AcceptanceRollbackIncomplete, approvalState
	case runstatus.StatusInterrupted:
		return aichange.AcceptanceInterrupted, approvalState
	case runstatus.StatusArchived:
		return aichange.AcceptanceArchived, approvalState
	case runstatus.StatusFailed:
		return aichange.AcceptanceFailed, approvalState
	}
	if pending > 0 {
		return aichange.AcceptanceAwaitingApproval, aichange.ApprovalPending
	}
	return aichange.AcceptanceDraftCreated, approvalState
}

// proposalPlanContentDigest is the ai-change/v1 plan_hash: SHA-256 over the
// exact persisted plan artifact. LEVEE's internal runs.plan_hash carries its
// own version prefix ("v2:<sha256>"), which is deliberately NOT emitted here:
// the cross-product contract fixed plan_hash to a bare sha256_hex. Both bind
// the same artifact; only the internal execution gate consumes the prefixed
// form.
func proposalPlanContentDigest(run *state.Run) string {
	if run == nil || run.PlanJSON == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(run.PlanJSON))
	return hex.EncodeToString(sum[:])
}

func proposalApprovalFloorIssue(wf *dsl.Workflow) *aichange.ErrorItem {
	// The parser already refused anything except route=levee, so this intake is
	// by definition the high-governance lane. The floor is derived from the
	// ROUTE, not from producer-supplied routing_context.risk_floor: a proposal
	// that calls itself "low" must not thereby earn a weaker approval chain.
	required := "high"
	declared := ""
	if wf != nil && wf.Approval != nil {
		declared = strings.ToLower(strings.TrimSpace(wf.Approval.Level))
	}
	if declared == "" {
		return &aichange.ErrorItem{
			Code: "approval_floor_unmet", Retryable: false,
			Message: "route=levee proposals require an explicit workflow approval.level=high" +
				"; the draft declares none, so LEVEE stopped at the draft rather than creating a weaker approval",
		}
	}
	// Exact tier match, not MaxLevel: emergency is a faster single-approver
	// lane, so letting an AI proposal declare emergency would be a downgrade
	// dressed as an escalation.
	if declared != required {
		return &aichange.ErrorItem{
			Code: "approval_floor_unmet", Retryable: false,
			Message: "route=levee proposals require workflow approval.level=high" +
				"; got " + declared + " (AI cannot choose a weaker or faster approval lane)",
		}
	}
	for _, approver := range wf.Approval.Approvers {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(approver)), "service:") {
			return &aichange.ErrorItem{
				Code: "approval_identity_invalid", Retryable: false,
				Message: "AI proposals require human approvers; service identities cannot appear in approval.approvers",
			}
		}
	}
	return nil
}

func proposalTargetHosts(proposal *aichange.ChangeProposal) []string {
	seen := map[string]struct{}{}
	hosts := make([]string, 0, len(proposal.TargetScope.Targets))
	for _, target := range proposal.TargetScope.Targets {
		host := strings.TrimSpace(target.Address)
		if host == "" {
			host = target.TargetID
		}
		if _, dup := seen[host]; dup || host == "" {
			continue
		}
		seen[host] = struct{}{}
		hosts = append(hosts, host)
	}
	return hosts
}

func proposalPlanFailure(err error) (string, bool) {
	switch status.Code(err) {
	case codes.InvalidArgument:
		return "plan_rejected", false
	case codes.FailedPrecondition:
		return "plan_refused", false
	case codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted, codes.Aborted:
		return "plan_temporarily_unavailable", true
	default:
		return "plan_failed", true
	}
}

func truncateProposalError(message string) string {
	const max = 2000
	if len(message) > max {
		return message[:max]
	}
	if message == "" {
		return "proposal compilation failed without an error message"
	}
	return message
}
