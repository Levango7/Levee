package rollback

import (
	"github.com/nexus/levee/internal/plan"
)

// This file is the single place that says what a step's rollback declaration
// actually asks the runtime to do. It is deliberately about the PLAN, not
// about whether the target ended up back where it started: a plan can declare
// an undo step that fails, and a snapshot can be missing at restore time.
//
// The distinction that is easy to get wrong — and that the recovery matrix in
// docs/recovery-capability-matrix.md exists to make plain — is:
//
//   - Author-declared undo (step.Rollback.Strategy != "snapshot" with
//     rollback.steps): universal in the language; correctness is the
//     author's, not the platform's.
//   - Snapshot (step.Rollback.Strategy == "snapshot"): the manager restores
//     the captured before-image INSTEAD of running rollback.steps. What the
//     runtime can capture on its own is action-specific and very narrow:
//     only mysql.query (DDL-only schema capture) and pg.query (per-table
//     schema/full/DDL capture). Every other action gets payloads only from
//     the step's own rollback.snapshot_paths.
//   - Irreversible: the step's Irreversible verdict (explicit or inherent)
//     drives the allow_irreversible compile gate and approval elevation. It
//     does NOT make rollback skip the step: the manager does not consult it,
//     and wiring installs WithWhitelistAll. A step with a rollback spec is
//     attempted whatever its Irreversible flag says; a step without one is a
//     compensation gap.

// BuiltinSnapshotDomain names the automatic before-image capture the remote
// snapshotter knows for an action when the step declares rollback strategy
// "snapshot". An empty result means the snapshot can only carry payloads from
// the step's own rollback.snapshot_paths.
//
// internal/wiring/snapshotter.go calls this function to decide whether to
// invoke mysql.schema_snapshot / pg.schema_snapshot*, so the matrix generated
// from it cannot claim a capture the runtime does not perform.
func BuiltinSnapshotDomain(module, action string) string {
	switch module + "." + action {
	case "mysql.query":
		return SnapshotDomainMySQL
	case "pg.query":
		return SnapshotDomainPostgres
	}
	return ""
}

const (
	// SnapshotDomainMySQL is mysql.query's automatic schema capture. The
	// capture is DDL-only; row changes, DBDDL and unreadable SQL fail the
	// capture before apply starts (internal/wiring/snapshotter.go
	// captureMySQLSchema).
	SnapshotDomainMySQL = "mysql"
	// SnapshotDomainPostgres is pg.query's automatic capture: schema-only for
	// affected DDL tables, DDL+rows for DML tables, both for mixed statements
	// (capturePGSchema). DBDDL and incomplete review are refused.
	SnapshotDomainPostgres = "postgres"
)

// RecoveryMode is how one executed plan step can be compensated, read from
// its own rollback declaration.
type RecoveryMode string

const (
	// RecoveryNone: the step declares no rollback at all. The manager records
	// a "no rollback spec" compensation gap — a failed run is not a clean
	// rollback.
	RecoveryNone RecoveryMode = "none"
	// RecoveryUndo: the manager runs the step's declared undo steps (all
	// strategies other than "snapshot" fall here).
	RecoveryUndo RecoveryMode = "undo"
	// RecoverySnapshot: the manager restores the captured before-image and
	// does NOT run declared undo steps.
	RecoverySnapshot RecoveryMode = "snapshot"
)

// StepRecovery is what one plan step's rollback declaration asks for.
type StepRecovery struct {
	Mode          RecoveryMode
	UndoSteps     int
	SnapshotPaths int
	// BuiltinSnapshot is the action-level automatic capture that applies when
	// Mode is RecoverySnapshot (see BuiltinSnapshotDomain); "" means only
	// SnapshotPaths can supply payloads.
	BuiltinSnapshot string
	Irreversible    bool
}

// StepRecoveryFor classifies one plan step from its own rollback declaration.
func StepRecoveryFor(ps plan.PlanStep) StepRecovery {
	out := StepRecovery{Mode: RecoveryNone, Irreversible: ps.Irreversible}
	if ps.Rollback == nil {
		return out
	}
	if ps.Rollback.Strategy == "snapshot" {
		out.Mode = RecoverySnapshot
		out.SnapshotPaths = len(ps.Rollback.SnapshotPaths)
		out.BuiltinSnapshot = BuiltinSnapshotDomain(ps.Module, ps.Action)
		return out
	}
	out.Mode = RecoveryUndo
	out.UndoSteps = len(ps.Rollback.Steps)
	return out
}

// RecoverySummary counts the compensation declarations across all
// (batch, step) occurrences in a plan. A step copied into several batches is
// counted once per occurrence — each is an independent execution to recover.
type RecoverySummary struct {
	Steps                           int `json:"steps"`
	UndoSteps                       int `json:"undo_steps"`
	SnapshotSteps                   int `json:"snapshot_steps"`
	WithoutCompensation             int `json:"without_compensation"`
	IrreversibleWithoutCompensation int `json:"irreversible_without_compensation"`
}

// SummarizeRecovery counts what a plan's steps actually declare. It reads the
// plan artifact; it never infers a compensation from a strategy name alone
// (an undo strategy with zero steps is still counted as UndoSteps — the
// author declared it; whether it changes anything is a separate question the
// runtime verdict answers).
func SummarizeRecovery(steps []plan.PlanStep) RecoverySummary {
	var s RecoverySummary
	for _, ps := range steps {
		s.Steps++
		switch StepRecoveryFor(ps).Mode {
		case RecoverySnapshot:
			s.SnapshotSteps++
		case RecoveryUndo:
			s.UndoSteps++
		default:
			s.WithoutCompensation++
			if ps.Irreversible {
				s.IrreversibleWithoutCompensation++
			}
		}
	}
	return s
}
