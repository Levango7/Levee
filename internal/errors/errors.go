// Package errors defines LEVEE's structured error model. Every error
// produced inside the engine is a *LEVEEError carrying a stable machine-readable
// code (LE001-LE097, see LEVEELang spec appendix C), a human-readable message,
// a runtime failure-severity tier (the five-tier model from design doc 4.4.9)
// and an optional wrapped cause.
//
// The five failure-severity tiers drive the closed-loop control flow:
//
//	Retryable   — transient failure (e.g. network jitter); auto-retry.
//	ManualRetry — non-transient but recoverable (e.g. host temporarily down);
//	              do not auto-retry, wait for human retry.
//	Rollback    — failure requires rollback (e.g. SLO gate failed); trigger
//	              automatic rollback.
//	Escalate    — failure requires human intervention (e.g. rollback itself
//	              failed); escalate alert, stop automatic actions.
//	Fatal       — unrecoverable (e.g. snapshot corruption, audit write failed);
//	              emergency alert, stop all automatic actions.
//
// The package also exposes the full catalogue of compile-time error codes as
// typed constants so that callers never pass magic strings.
package errors

import (
	"errors"
	"fmt"
	"strings"
)

// Severity is the runtime failure-semantics tier. It uses the five-tier model
// from design document section 4.4.9.
type Severity int

const (
	// Retryable indicates a transient failure that the engine may automatically
	// retry (default 3 attempts). Example: SSH connection timed out.
	Retryable Severity = iota

	// ManualRetry indicates a non-transient but recoverable failure. The engine
	// must not auto-retry; it waits for a human to issue an explicit retry.
	// Example: target host temporarily unreachable.
	ManualRetry

	// Rollback indicates a failure that requires rolling back already-applied
	// changes. Example: SLO verification gate failed post-batch.
	Rollback

	// Escalate indicates a failure that requires human intervention before any
	// further automatic action. Example: rollback itself failed.
	Escalate

	// Fatal indicates an unrecoverable failure. The engine must stop all
	// automatic actions and raise an emergency alert. Example: audit log write
	// failed, snapshot corrupted.
	Fatal
)

// String returns the lower-case identifier of the severity tier, matching the
// vocabulary used in the design document (e.g. "retryable", "fatal").
func (s Severity) String() string {
	switch s {
	case Retryable:
		return "retryable"
	case ManualRetry:
		return "manual_retry"
	case Rollback:
		return "rollback"
	case Escalate:
		return "escalate"
	case Fatal:
		return "fatal"
	default:
		return fmt.Sprintf("unknown(%d)", int(s))
	}
}

// ParseSeverity converts a string tier name to a Severity. Unknown values map
// to Fatal so that an unrecognised tier is treated as the safest (most
// conservative) option.
func ParseSeverity(s string) Severity {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "retryable":
		return Retryable
	case "manual_retry", "manualretry":
		return ManualRetry
	case "rollback":
		return Rollback
	case "escalate":
		return Escalate
	case "fatal":
		return Fatal
	default:
		return Fatal
	}
}

// LEVEEError is the structured error type used throughout LEVEE. It carries a
// stable error code, a human-readable message, a runtime severity tier and an
// optional wrapped cause. It implements the error interface and supports
// errors.Is / errors.As / errors.Unwrap.
type LEVEEError struct {
	// Code is the stable machine-readable error code (e.g. "LE001").
	Code string

	// Message is a human-readable description of the failure.
	Message string

	// Severity is the runtime failure-semantics tier.
	Severity Severity

	// Cause is the underlying error that triggered this one, or nil when this
	// error is a root cause.
	Cause error
}

// Error returns a single-line representation suitable for logging and CLI
// output. The format is: "LE###: <severity> <message>: <cause>".
func (e *LEVEEError) Error() string {
	if e == nil {
		return "<nil>"
	}
	base := fmt.Sprintf("%s: %s %s", e.Code, e.Severity, e.Message)
	if e.Cause != nil {
		return base + ": " + e.Cause.Error()
	}
	return base
}

// Unwrap returns the wrapped cause, enabling errors.Is and errors.As to
// traverse the error chain.
func (e *LEVEEError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is reports whether this error matches the target. Two LEVEEErrors match when
// their Code fields are equal, allowing callers to use errors.Is(err,
// &errors.LEVEEError{Code: errors.LE001}) regardless of the message or cause.
func (e *LEVEEError) Is(target error) bool {
	if e == nil {
		return false
	}
	var t *LEVEEError
	if errors.As(target, &t) {
		return e.Code == t.Code
	}
	return false
}

// New creates a root LEVEEError with no wrapped cause.
func New(code, message string, severity Severity) *LEVEEError {
	return &LEVEEError{
		Code:     code,
		Message:  message,
		Severity: severity,
	}
}

// Wrap creates a LEVEEError that wraps an existing error as its cause. The
// message is derived from the cause when the provided message is empty.
func Wrap(err error, code string, severity Severity) *LEVEEError {
	if err == nil {
		return nil
	}
	msg := err.Error()
	return &LEVEEError{
		Code:     code,
		Message:  msg,
		Severity: severity,
		Cause:    err,
	}
}

// WrapWith is like Wrap but allows the caller to supply a custom message that
// describes the wrapping context, in addition to preserving the original error
// as the cause.
func WrapWith(err error, code, message string, severity Severity) *LEVEEError {
	if err == nil {
		return nil
	}
	return &LEVEEError{
		Code:     code,
		Message:  message,
		Severity: severity,
		Cause:    err,
	}
}

// --- Severity predicates ----------------------------------------------------

// IsRetryable reports whether err is a LEVEEError with Retryable severity.
func IsRetryable(err error) bool {
	var le *LEVEEError
	if errors.As(err, &le) {
		return le.Severity == Retryable
	}
	return false
}

// IsManualRetry reports whether err is a LEVEEError with ManualRetry severity.
func IsManualRetry(err error) bool {
	var le *LEVEEError
	if errors.As(err, &le) {
		return le.Severity == ManualRetry
	}
	return false
}

// IsRollback reports whether err is a LEVEEError with Rollback severity.
func IsRollback(err error) bool {
	var le *LEVEEError
	if errors.As(err, &le) {
		return le.Severity == Rollback
	}
	return false
}

// IsEscalate reports whether err is a LEVEEError with Escalate severity.
func IsEscalate(err error) bool {
	var le *LEVEEError
	if errors.As(err, &le) {
		return le.Severity == Escalate
	}
	return false
}

// IsFatal reports whether err is a LEVEEError with Fatal severity.
func IsFatal(err error) bool {
	var le *LEVEEError
	if errors.As(err, &le) {
		return le.Severity == Fatal
	}
	return false
}

// SeverityOf extracts the Severity from a LEVEEError. For non-LEVEE errors it
// returns Fatal (conservative default).
func SeverityOf(err error) Severity {
	var le *LEVEEError
	if errors.As(err, &le) {
		return le.Severity
	}
	return Fatal
}

// CodeOf extracts the error code from a LEVEEError. For non-LEVEE errors it
// returns an empty string.
func CodeOf(err error) string {
	var le *LEVEEError
	if errors.As(err, &le) {
		return le.Code
	}
	return ""
}

// --- Compile-time error codes (LE001-LE097) ---------------------------------
//
// These constants are the stable identifiers defined in LEVEELang spec
// appendix C. They are grouped by category for readability.

const (
	// Type errors (LE001-LE003)
	LE001 = "LE001" // type mismatch
	LE002 = "LE002" // required field missing or name duplicated
	LE003 = "LE003" // enum value illegal
	// LE004 (input parameters declared/referenced but unresolved) was WITHDRAWN
	// when input resolution shipped: the condition it described no longer exists.
	// The two real failure cases are plan-time errors under dsl.ErrInputMissing /
	// ErrInputUndeclared / ErrInputType, not a compile-time code.

	// Window errors (LE020-LE021)
	LE020 = "LE020" // time format illegal or window empty (start == end)
	LE021 = "LE021" // timezone not a valid IANA name

	// Batch errors (LE031-LE034)
	LE031 = "LE031" // percentage array not non-decreasing
	LE032 = "LE032" // percentage array does not end at 100
	LE033 = "LE033" // first batch exceeds 5% (canary principle) [warning]
	LE034 = "LE034" // strategy / steps type mismatch

	// Approval errors (LE044)
	LE044 = "LE044" // approval level illegal (not one of three tiers)

	// Gate errors (LE051-LE052)
	LE051 = "LE051" // verify / gate expression syntax error
	LE052 = "LE052" // batches missing post_batch gate [warning]

	// Dependency errors (LE071, LE104) — step-level depends_on ordering.
	// LE071 was withdrawn on 2026-10-12 for lack of a producer and came back on
	// 2026-10-31 when dsl.OrderStepsByDependsOn began producing it (see the
	// withdrawn-codes note below).
	LE071 = "LE071" // step depends_on forms a cycle
	LE104 = "LE104" // step depends_on references a step that does not exist

	// Target-group size bounds (plan phase) — see plan/targetcaps.go.
	LE105 = "LE105" // target group resolved fewer hosts than min_count
	LE106 = "LE106" // target group resolved more hosts than max_count
	// LE107 withdrawn (2026-10-31): validation layer (validateTargetCaps in dsl)
	// not implemented in current scope. No pending blocked-items row tracks it
	// — the former E-3 designation was re-used on 2026-11-07 for the delivered
	// plugin action three-state classification (docs/blocked-items.md 已交付段).

	// Rollback errors (LE082)
	LE082 = "LE082" // irreversible action not in allow_irreversible

	// Structure errors (LE092-LE097)
	LE092 = "LE092" // missing target block
	LE093 = "LE093" // missing step block
	LE094 = "LE094" // missing approval block (uses default standard) [warning]
	LE095 = "LE095" // missing window block (no window constraint) [warning]
	LE096 = "LE096" // missing batches block (single batch full) [warning]
	LE097 = "LE097" // workflow-level rollback carries unattributable compensation content (strategy / steps / snapshot_paths) — declare it on the step
	// Run-level snapshot baseline (see dsl/run_snapshot.go). These are a
	// separate primitive from the step-level strategy, not a looser form of
	// it: one capture for the whole run, one restore.
	LE098 = "LE098" // run snapshot scope must be "run"
	LE099 = "LE099" // run snapshot declares no paths
	LE100 = "LE100" // invalid run snapshot type
	LE101 = "LE101" // run snapshot path must be absolute

	// Structural errors (LE102)
	LE102 = "LE102" // fixed step (batch steps) count is not positive

	// Safety advisories (LE103, LE108) — CompileWarning, see dsl.Advise
	LE103 = "LE103" // undo step does not declare idempotent: true [warning]
	// LE108: a step the author marked irreversible declares no compensation.
	// R2 says a change must be reversible; some genuinely are not, and the
	// author's `irreversible: true` is how they say so. What this advisory adds
	// is that the absence of a rollback pair becomes VISIBLE at compile time
	// instead of being discovered when the change fails halfway and there is
	// nothing to run.
	LE108 = "LE108" // irreversible step declares no rollback compensation [warning]
)

// CompileSeverity is the compile-time severity of an error code: either "error"
// (blocks plan) or "warning" (passes through with a notice).
type CompileSeverity int

const (
	// CompileError blocks entry into the plan phase.
	CompileError CompileSeverity = iota
	// CompileWarning passes compilation but emits a notice for the approver.
	CompileWarning
)

func (cs CompileSeverity) String() string {
	if cs == CompileWarning {
		return "warning"
	}
	return "error"
}

// CodeInfo describes a single error-code entry in the catalogue.
type CodeInfo struct {
	Code        string
	Category    string
	Description string
	Compile     CompileSeverity
}

// codeCatalogue is the authoritative lookup table for all error codes.
var codeCatalogue = []CodeInfo{
	{LE001, "type", "type mismatch", CompileError},
	{LE002, "structure", "required field missing or name duplicated", CompileError},
	{LE003, "type", "enum value illegal", CompileError},
	{LE020, "window", "time format illegal or window empty (start == end)", CompileError},
	{LE021, "window", "timezone not a valid IANA name", CompileError},
	{LE031, "batch", "percentage array not non-decreasing", CompileError},
	{LE032, "batch", "percentage array does not end at 100", CompileError},
	{LE033, "batch", "first batch exceeds 5% (canary principle)", CompileWarning},
	{LE034, "batch", "strategy / steps type mismatch", CompileError},
	{LE044, "approval", "approval level illegal (not one of three tiers)", CompileError},
	{LE051, "gate", "verify / gate expression syntax error", CompileError},
	{LE052, "gate", "batches missing post_batch gate", CompileWarning},
	{LE071, "dependency", "step depends_on forms a cycle", CompileError},
	{LE104, "dependency", "step depends_on references a step that does not exist", CompileError},
	{LE105, "target", "target group resolved fewer hosts than min_count", CompileError},
	{LE106, "target", "target group resolved more hosts than max_count", CompileError},
	// LE107 withdrawn (2026-10-31): see errors.go note. No pending
	// blocked-items row tracks it — the former E-3 designation was re-used
	// on 2026-11-07 for the delivered plugin action three-state
	// classification (docs/blocked-items.md 已交付段).
	{LE082, "rollback", "irreversible action not in allow_irreversible", CompileError},
	{LE092, "structure", "missing target block", CompileError},
	{LE093, "structure", "missing step block", CompileError},
	{LE094, "structure", "missing approval block (uses default standard)", CompileWarning},
	{LE095, "structure", "missing window block (no window constraint)", CompileWarning},
	{LE096, "structure", "missing batches block (single batch full)", CompileWarning},
	{LE097, "structure", "workflow-level rollback carries unattributable compensation content (strategy / steps / snapshot_paths)", CompileError},
	{LE098, "snapshot", "run snapshot scope must be \"run\" (per-step / per-batch scopes have no compensation basis)", CompileError},
	{LE099, "snapshot", "run snapshot declares no paths (nothing to capture)", CompileError},
	{LE100, "snapshot", "invalid run snapshot type (allowed: file, config)", CompileError},
	{LE101, "snapshot", "run snapshot path must be absolute", CompileError},
	{LE102, "batch", "fixed step count is not positive", CompileError},
	{LE103, "safety", "undo step does not declare idempotent: true", CompileWarning},
	{LE108, "safety", "irreversible step declares no rollback compensation", CompileWarning},
}

// Lookup returns the CodeInfo for the given code, or false if the code is not
// registered in the catalogue.
func Lookup(code string) (CodeInfo, bool) {
	for _, ci := range codeCatalogue {
		if ci.Code == code {
			return ci, true
		}
	}
	return CodeInfo{}, false
}

// AllCodes returns the full catalogue slice. The returned slice is a copy and
// may be safely modified by the caller.
func AllCodes() []CodeInfo {
	out := make([]CodeInfo, len(codeCatalogue))
	copy(out, codeCatalogue)
	return out
}

// --- Withdrawn codes --------------------------------------------------------
//
// LE102 was withdrawn once (a code with no producer is worse than no code:
// it shows up in the catalogue as something the compiler can emit, and it
// cannot) and then came BACK, because internal/dsl/validator.go had begun
// emitting it for a fixed step count that is not positive. That round trip
// is the reason TestEveryCatalogueCodeHasAProducer exists: the catalogue and
// the emitters drifted apart in BOTH directions independently.
//
// The codes below were registered for LEVEELang features that were never
// implemented (label expressions, step output references, a required rollback
// block, approval-level compile checks). They are withdrawn rather than kept:
// the spec still documents the FUTURE features (marked 尚未实现), and a feature
// lands with its code when its emitter lands. Re-adding a withdrawn code
// without an emitter re-creates the exact drift this registry exists to
// prevent.
//
// LE071 came BACK on 2026-10-31, the same round-trip LE102 had: depends_on was
// parsed, carried on the AST/IR, emitted and used by shipped examples, but no
// code consumed it, so a workflow could declare a dependency its declaration
// order silently violated. dsl.OrderStepsByDependsOn now orders the steps and
// produces LE071 (cycle) and the new LE104 (unknown reference) — an emitter
// landed, so the code is re-registered.
//
//   LE010, LE011, LE012  label expressions (no parser, no emitter)
//   LE041, LE042, LE043  action / approval compile checks (the runtime
//                        approval service enforces its own rules; nothing
//                        rejects at compile time)
//   LE061               step output references (nothing in the pipeline
//                        resolves `{{step.x.output}}`; unlike workflow inputs,
//                        which plan-time resolution now substitutes, outputs
//                        have no producer at all)
//   LE081, LE083        rollback whitelist / irreversible-vs-level checks
//                        (LE082 survives: allow_irreversible is wired)
//   LE091               a required rollback block (the model is per-step
//                        compensation; LE097 rejects workflow-level content)
