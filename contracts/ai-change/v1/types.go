package aichange

import "time"

const (
	SchemaVersion = "ai-change/v1"

	FinalSucceeded          = "succeeded"
	FinalFailed             = "failed"
	FinalPartiallyCompleted = "partially_completed"
	FinalRolledBack         = "rolled_back"
	FinalCancelled          = "cancelled"

	AlertResolved    = "resolved"
	AlertMitigated   = "mitigated"
	AlertNotResolved = "not_resolved"
	AlertUnknown     = "unknown"

	VerificationPassed  = "passed"
	VerificationFailed  = "failed"
	VerificationNotRun  = "not_run"
	VerificationUnknown = "unknown"

	RollbackNotNeeded = "not_needed"
	RollbackSucceeded = "succeeded"
	RollbackFailed    = "failed"
	RollbackPartial   = "partial"
)

type Digest struct {
	Alg   string `json:"alg"`
	Value string `json:"value"`
}

type EvidenceRef struct {
	EvidenceID     string    `json:"evidence_id"`
	SourceSystem   string    `json:"source_system"`
	Kind           string    `json:"kind"`
	Resource       string    `json:"resource"`
	ObservedAt     time.Time `json:"observed_at"`
	ExpiresAt      time.Time `json:"expires_at"`
	Digest         Digest    `json:"digest"`
	Trust          string    `json:"trust"`
	Classification string    `json:"classification,omitempty"`
}

type Execution struct {
	StepsTotal       int     `json:"steps_total"`
	StepsSucceeded   int     `json:"steps_succeeded"`
	StepsFailed      int     `json:"steps_failed"`
	TargetsTotal     int     `json:"targets_total"`
	TargetsSucceeded int     `json:"targets_succeeded"`
	TargetsFailed    int     `json:"targets_failed"`
	DurationSeconds  float64 `json:"duration_seconds"`
}

type Check struct {
	Name     string `json:"name"`
	Status   string `json:"status"`
	Observed string `json:"observed,omitempty"`
	Expected string `json:"expected,omitempty"`
}

type Verification struct {
	Status string  `json:"status"`
	Checks []Check `json:"checks"`
}

type Rollback struct {
	Status       string        `json:"status"`
	Summary      string        `json:"summary,omitempty"`
	EvidenceRefs []EvidenceRef `json:"evidence_refs,omitempty"`
}

type Audit struct {
	ChainID    string `json:"chain_id"`
	RecordHash string `json:"record_hash"`
	Verified   bool   `json:"verified"`
}

type ErrorItem struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Field     string `json:"field,omitempty"`
	Retryable bool   `json:"retryable"`
}

// ChangeResolution is the only LEVEE→OpsMesh result shape. Execution success,
// business verification, rollback and audit verification are independent facts.
type ChangeResolution struct {
	SchemaVersion    string        `json:"schema_version"`
	ResolutionID     string        `json:"resolution_id"`
	TenantID         string        `json:"tenant_id"`
	ChangeID         string        `json:"change_id"`
	ProposalID       string        `json:"proposal_id"`
	AlertID          string        `json:"alert_id"`
	SourceSystem     string        `json:"source_system"`
	Sequence         int64         `json:"sequence"`
	FinalState       string        `json:"final_state"`
	AlertResolution  string        `json:"alert_resolution"`
	Execution        Execution     `json:"execution"`
	Verification     Verification  `json:"verification"`
	Rollback         Rollback      `json:"rollback"`
	EvidenceRefs     []EvidenceRef `json:"evidence_refs"`
	Audit            Audit         `json:"audit"`
	Summary          string        `json:"summary"`
	Error            *ErrorItem    `json:"error,omitempty"`
	StartedAt        time.Time     `json:"started_at"`
	CompletedAt      time.Time     `json:"completed_at"`
	LearningEligible bool          `json:"learning_eligible"`
	ContentDigest    Digest        `json:"content_digest"`
	IdempotencyKey   string        `json:"idempotency_key"`
}
