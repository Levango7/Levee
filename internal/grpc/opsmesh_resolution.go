package grpc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	aichange "github.com/nexus/levee/contracts/ai-change/v1"
	"github.com/nexus/levee/internal/audit"
	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/state"
)

// buildOpsMeshResolution returns nil for a pre-proposal Run so the caller can
// use the legacy compatibility endpoint. A present proposal_id opts into v1;
// malformed v1 data fails closed instead of silently falling back to legacy.
func (s *ChangeService) buildOpsMeshResolution(ctx context.Context, run *state.Run, status string, steps []*state.Step) (*aichange.ChangeResolution, error) {
	proposalID := runParam(run, "proposal_id")
	if proposalID == "" {
		return nil, nil
	}
	tenantID := run.TenantID
	if tenantID == "" {
		tenantID = state.DefaultTenantID
	}
	if run.CreatedAt.IsZero() || run.UpdatedAt.IsZero() || run.UpdatedAt.Before(run.CreatedAt) || run.UpdatedAt.UnixNano() < 1 {
		return nil, fmt.Errorf("opsmesh: run timestamps cannot form a v1 resolution")
	}
	identityHash := sha256.Sum256([]byte(fmt.Sprintf("%s\x1f%s\x1f%s\x1f%d", tenantID, run.ID, status, run.UpdatedAt.UnixNano())))
	resolutionID := "resolution-" + hex.EncodeToString(identityHash[:])[:32]
	finalState, rollbackStatus := opsMeshOutcome(status)
	evidence, err := opsMeshEvidence(run, status, steps)
	if err != nil {
		return nil, err
	}
	resolution := &aichange.ChangeResolution{
		SchemaVersion: aichange.SchemaVersion, ResolutionID: resolutionID, TenantID: tenantID,
		ChangeID: run.ID, ProposalID: proposalID, AlertID: runParam(run, "alert_id"), SourceSystem: "levee",
		Sequence: run.UpdatedAt.UnixNano(), FinalState: finalState,
		// Run/step completion is execution evidence, not an independent business
		// verification verdict. P0-5 will add explicit deterministic checks.
		AlertResolution: aichange.AlertUnknown,
		Execution:       opsMeshExecution(run, steps),
		Verification:    aichange.Verification{Status: aichange.VerificationUnknown, Checks: []aichange.Check{}},
		Rollback:        aichange.Rollback{Status: rollbackStatus},
		EvidenceRefs:    []aichange.EvidenceRef{evidence},
		Audit:           s.opsMeshAuditEvidence(ctx, run, tenantID),
		Summary:         fmt.Sprintf("workflow %s settled as %s", run.WorkflowName, status),
		StartedAt:       run.CreatedAt.UTC(), CompletedAt: run.UpdatedAt.UTC(), IdempotencyKey: resolutionID,
	}
	if finalState == aichange.FinalFailed {
		resolution.Error = &aichange.ErrorItem{Code: "change_failed", Message: "workflow settled as " + status, Retryable: false}
	}
	if err := resolution.Finalize(); err != nil {
		return nil, fmt.Errorf("opsmesh: finalize v1 resolution: %w", err)
	}
	return resolution, nil
}

func opsMeshExecution(run *state.Run, steps []*state.Step) aichange.Execution {
	execution := aichange.Execution{StepsTotal: len(steps), DurationSeconds: run.UpdatedAt.Sub(run.CreatedAt).Seconds()}
	type hostOutcome struct{ completed, failed bool }
	hosts := make(map[string]hostOutcome)
	for _, step := range steps {
		if step == nil {
			continue
		}
		outcome := hosts[step.Host]
		switch step.Status {
		case runstatus.StatusCompleted:
			execution.StepsSucceeded++
			outcome.completed = true
		case runstatus.StatusFailed:
			execution.StepsFailed++
			outcome.failed = true
		}
		if step.Host != "" {
			hosts[step.Host] = outcome
		}
	}
	for _, outcome := range hosts {
		execution.TargetsTotal++
		if outcome.failed {
			execution.TargetsFailed++
		} else if outcome.completed {
			execution.TargetsSucceeded++
		}
	}
	return execution
}

func opsMeshOutcome(status string) (finalState, rollbackStatus string) {
	finalState = aichange.FinalPartiallyCompleted
	rollbackStatus = aichange.RollbackNotNeeded
	switch status {
	case runstatus.StatusCompleted:
		finalState = aichange.FinalSucceeded
	case runstatus.StatusFailed, runstatus.StatusInterrupted, runstatus.StatusRejected:
		finalState = aichange.FinalFailed
	case runstatus.StatusCancelled:
		finalState = aichange.FinalCancelled
	case runstatus.StatusRolledBack:
		finalState = aichange.FinalRolledBack
		rollbackStatus = aichange.RollbackSucceeded
	case runstatus.StatusRolledBackPartial:
		finalState = aichange.FinalRolledBack
		rollbackStatus = aichange.RollbackPartial
	case runstatus.StatusRollbackIncomplete:
		finalState = aichange.FinalFailed
		rollbackStatus = aichange.RollbackFailed
	}
	return finalState, rollbackStatus
}

type opsMeshEvidenceStep struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	ExitCode   *int   `json:"exit_code,omitempty"`
	DurationMs int    `json:"duration_ms"`
}

func opsMeshEvidence(run *state.Run, status string, steps []*state.Step) (aichange.EvidenceRef, error) {
	evidenceSteps := make([]opsMeshEvidenceStep, 0, len(steps))
	for _, step := range steps {
		if step != nil {
			evidenceSteps = append(evidenceSteps, opsMeshEvidenceStep{ID: step.ID, Status: step.Status, ExitCode: step.ExitCode, DurationMs: step.DurationMs})
		}
	}
	// Params, stdout, stderr and credentials are deliberately outside both the
	// evidence payload and its digest input. Only stable execution facts are used.
	evidenceJSON, err := json.Marshal(struct {
		RunID     string                `json:"run_id"`
		PlanHash  string                `json:"plan_hash"`
		Status    string                `json:"status"`
		UpdatedAt int64                 `json:"updated_at_unix_nano"`
		Steps     []opsMeshEvidenceStep `json:"steps"`
	}{RunID: run.ID, PlanHash: run.PlanHash, Status: status, UpdatedAt: run.UpdatedAt.UnixNano(), Steps: evidenceSteps})
	if err != nil {
		return aichange.EvidenceRef{}, err
	}
	evidenceHash := sha256.Sum256(evidenceJSON)
	evidenceHashHex := hex.EncodeToString(evidenceHash[:])
	return aichange.EvidenceRef{
		EvidenceID: "ev-" + evidenceHashHex[:32], SourceSystem: "levee", Kind: "change_history",
		Resource: "levee://change/" + run.ID, ObservedAt: run.UpdatedAt.UTC(), ExpiresAt: run.UpdatedAt.UTC().Add(24 * time.Hour),
		Digest: aichange.Digest{Alg: "sha256", Value: evidenceHashHex}, Trust: "machine_observed", Classification: "internal",
	}, nil
}

func (s *ChangeService) opsMeshAuditEvidence(ctx context.Context, run *state.Run, tenantID string) aichange.Audit {
	evidence := aichange.Audit{ChainID: auditResolutionChainID(tenantID), RecordHash: strings.Repeat("0", 64), Verified: false}
	entries, err := s.store.ListAudits(ctx, state.AuditFilter{RunID: run.ID, TenantID: tenantID, Limit: 1})
	if err != nil {
		log.Warn("opsmesh: audit evidence unavailable; reporting unverified", "run_id", run.ID, "error", err)
		return evidence
	}
	if len(entries) == 0 || entries[0] == nil || entries[0].CurrHash == "" {
		return evidence
	}
	evidence.RecordHash = entries[0].CurrHash
	builder, err := audit.NewAuditChainBuilder(s.store)
	if err != nil {
		return evidence
	}
	chainResult, err := builder.Verify(ctx)
	evidence.Verified = err == nil && chainResult != nil && chainResult.Valid
	return evidence
}

func auditResolutionChainID(tenantID string) string {
	sum := sha256.Sum256([]byte(tenantID))
	return "audit-tenant-" + hex.EncodeToString(sum[:])[:16]
}
