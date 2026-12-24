// Package dsl parses the LEVEELang YAML subset (MVP stage) into an abstract
// syntax tree (AST). The AST is consumed by downstream phases (plan, apply,
// rollback) and carries enough structure to support basic compile-time
// validation such as required-field checks, enum validation and batch legality.
//
// The structures defined here follow the LEVEELang specification
// (docs/leveelang-spec.md). The MVP YAML subset is described in section 10.3
// of the spec. Fields not present in the MVP subset are accepted when provided
// so that the parser is forward-compatible with V1.
package dsl

import "slices"

// BatchStrategy values accepted in a workflow's `batches.strategy` field.
//
// This is the SINGLE source of truth for the vocabulary. internal/plan
// (splitBatches) switches on the same set, and dsl validation and plan
// generation MUST agree: a document the parser accepts but the generator
// rejects is a workflow that dies with a Fatal error one layer later, which is
// exactly how the two lists drifted apart (the parser carried a second,
// incompatible copy).
//
// Keep internal/plan's switch in sync — TestBatchStrategyVocabulariesAgree
// pins the agreement, so a one-sided edit fails CI rather than production.
const (
	// BatchStrategyPercent divides targets by percentage milestones
	// (batches.steps, e.g. [1, 10, 50, 100]).
	BatchStrategyPercent = "percent"
	// BatchStrategyFixed divides targets into fixed-size groups
	// (batches.steps as group sizes).
	BatchStrategyFixed = "fixed"
	// BatchStrategySerial runs every target in a single batch, one after
	// another. This is the conservative default for generated fixes.
	BatchStrategySerial = "serial"
	// BatchStrategyOnePerTarget puts exactly one target in each batch, so
	// batches run strictly one after another. This is the documented
	// strategy for rolling database primaries over one at a time
	// (docs/leveelang-spec.md: "用于 DB 主库逐个切换") and is what
	// examples/gate-templates/mysql.yaml uses.
	BatchStrategyOnePerTarget = "one-per-target"
)

// BatchStrategies lists every accepted batch strategy.
//
// Every entry here MUST have a matching case in internal/plan's splitBatches.
// A strategy the parser accepts but the generator rejects fails as a Fatal
// LE034 one layer later — which is exactly the defect this list was
// introduced to end (the parser and the generator each carried their own
// incompatible copy).
var BatchStrategies = []string{
	BatchStrategyPercent,
	BatchStrategyFixed,
	BatchStrategySerial,
	BatchStrategyOnePerTarget,
}

// IsBatchStrategy reports whether s is an accepted batch strategy.
func IsBatchStrategy(s string) bool {
	return slices.Contains(BatchStrategies, s)
}

// Approval levels — the same vocabulary discipline as BatchStrategies above.
// This set used to be re-typed in three places inside this package (the
// parser's switch, the validator's map, the type checker's enum) and in four
// more inside internal/approval (a validity switch, the enumeration in
// LevelManager.All, and two "(allowed: …)" error strings). Both halves now read
// this list: internal/approval aliases its tier constants to these and builds
// its accepted-level predicate and error text from them.
const (
	ApprovalLevelStandard  = "standard"
	ApprovalLevelHigh      = "high"
	ApprovalLevelEmergency = "emergency"
)

// ApprovalLevels lists every accepted approval level, in declaration order.
var ApprovalLevels = []string{
	ApprovalLevelStandard,
	ApprovalLevelHigh,
	ApprovalLevelEmergency,
}

// IsApprovalLevel reports whether s is an accepted approval level.
func IsApprovalLevel(s string) bool {
	return slices.Contains(ApprovalLevels, s)
}

// Workflow is the root AST node representing a complete LEVEE change workflow.
// It aggregates all top-level declarations: metadata, inputs, targets, change
// window, batch strategy, steps, rollback plan, approval requirements and
// workflow-level verification gates.
type Workflow struct {
	Meta     WorkflowMeta
	Inputs   []InputParam
	Targets  []TargetGroup
	Window   ChangeWindow
	Batches  BatchConfig
	Steps    []Step
	Rollback *RollbackSpec
	Approval *ApprovalSpec
	// Gate holds workflow-level verification gates keyed by timing
	// (pre_apply / post_apply). post_batch gates live on Batches.Gate.
	Gate *GateSpec

	// Snapshot is the RUN-LEVEL baseline: one capture of the declared paths
	// on every target, taken once before the first batch, restored once if
	// the run rolls back.
	//
	// It is deliberately a separate primitive, not a workflow-level
	// `rollback.snapshot_paths`. That form is rejected outright (LE097): a
	// workflow-level path list has no compensation basis to hang on, because
	// the ledger attributes compensations per (host, forward step).
	// Projecting those paths onto every step would be a semantic lie — it
	// would claim N pre-images for one run and restore whichever one ran
	// last. What a run-level baseline actually wants is a single pre-image
	// of the whole run, which is what this field declares.
	Snapshot *RunSnapshotSpec

	// AllowIrreversible is the workflow-level V14 whitelist: the
	// module.action pairs this workflow authorizes for irreversible work.
	// The compile gate (LE082) refuses any step whose reversibility verdict
	// is irreversible — declared via irreversible: true or inherently
	// destructive (DefaultIrreversibleActions) — unless its
	// module.action is listed here. An absent list authorizes nothing.
	AllowIrreversible []string
}

// RunSnapshotSpec declares the run-level baseline.
//
// Scope exists to make the blast radius explicit at the declaration site.
// "run" is the only accepted value today (validator LE098): a per-step or
// per-batch scope is exactly the semantic that LE097 forbids, and letting it
// be spelled here would reopen the same hole one level down.
type RunSnapshotSpec struct {
	// Scope must be "run".
	Scope string

	// Paths are the absolute target paths to capture, per target, before the
	// first batch. Must be non-empty (LE099).
	Paths []string

	// Type selects the capture semantics: "file" (verbatim copy, the
	// default) or "config" (read as configuration). Mirrors
	// rollback.SnapshotType; unknown values are rejected (LE100).
	Type string
}

// WorkflowMeta carries workflow identification metadata.
type WorkflowMeta struct {
	Name        string
	Version     string
	Description string
}

// InputParam declares a single workflow input parameter with its type, optional
// default value, required flag and validation rule expression.
type InputParam struct {
	Name     string
	Type     string
	Default  any
	Required bool
	Validate string
}

// TargetGroup declares a set of change targets. A target group is either
// static (Hosts populated) or dynamic (Query populated, resolved at plan time).
type TargetGroup struct {
	Name     string
	Hosts    []string
	Query    string
	Type     string
	MinCount int
	MaxCount int
}

// ChangeWindow declares the time window during which the change may be applied.
// MaxConcurrency caps the number of targets that may be changed in parallel
// within the window.
type ChangeWindow struct {
	Start          string
	End            string
	Timezone       string
	MaxConcurrency int
	Days           []string
}

// BatchConfig declares the batching strategy. MaxConcurrency caps in-batch
// parallelism; Serial forces one-target-at-a-time execution.
type BatchConfig struct {
	Strategy       string
	MaxConcurrency int
	Serial         bool
	Steps          []int
	// Gate holds the post_batch gate applied between batches.
	Gate *GateSpec
}

// Step declares a single change step. Module and Action are derived from the
// dotted action reference (e.g. "pkg.upgrade" -> Module=pkg, Action=upgrade).
// Args carries the action parameters. Rollback, Approval and Gate are optional
// step-level overrides. Idempotent and Irreversible annotate the step's
// safety properties.
type Step struct {
	Name           string
	Module         string
	Action         string
	Args           map[string]any
	Rollback       *RollbackSpec
	Approval       *ApprovalSpec
	Gate           *GateSpec
	Idempotent     bool
	Irreversible   bool
	RequiresReboot bool
	DependsOn      []string

	// ReadOnly marks a generated step that only inspects target state
	// (the D-7 auto-injected <module>.preflight EXPLAIN step). A
	// read-only step changes nothing, so a rollback has nothing to
	// compensate for it: its skip is benign, not a compensation gap.
	ReadOnly bool
}

// RollbackSpec declares the rollback plan. Strategy selects the rollback
// mechanism (snapshot / undo-action / config-revert). Steps holds the
// undo steps for the undo-action strategy.
type RollbackSpec struct {
	Steps       []Step
	Strategy    string
	OnFailure   string
	VerifyAfter bool

	// SnapshotPaths declares the target-machine paths that must be
	// captured into a snapshot before apply when Strategy is "snapshot".
	// The snapshot is the rollback basis: restore writes the captured
	// contents back over these paths (spec 4.4.6.3 "白名单 + 快照 +
	// 按批逆序" — the snapshot half of the protocol). Empty means the
	// step snapshot carries no file payloads (an audit-only record);
	// restore is then a no-op. Only meaningful with Strategy ==
	// "snapshot"; ignored for undo-action / config-revert.
	SnapshotPaths []string
}

// RollbackStrategyNames returns the rollback strategy vocabulary in
// declaration order. The result is a copy and may be modified by the caller.
func RollbackStrategyNames() []string {
	return []string{"snapshot", "undo-action", "config-revert"}
}

// ApprovalSpec declares the approval requirement. Level is one of
// standard / high / emergency. Approvers is an explicit list of approver
// identifiers; MinApprovers is the minimum count.
type ApprovalSpec struct {
	Level            string
	Approvers        []string
	Timeout          string
	MinApprovers     int
	ExcludeInitiator bool
}

// GateSpec groups verification checks by timing. Pre runs before the change
// (pre_apply); Post runs after the change or after each batch (post_apply /
// post_batch); Batch holds batch-timing checks that run after every batch
// completes (post_batch) and is populated by batch-level gate declarations.
type GateSpec struct {
	Pre   []GateCheck
	Post  []GateCheck
	Batch []GateCheck
}

// GateCheck declares a single verification check. Type is one of
// cmd / slo / probe / human / plugin / k8spolicy. Command holds the command
// to run (for cmd) or the query expression (for slo). ExpectExit and
// ExpectStdout apply to cmd checks. Source identifies the metric backend for
// slo checks. Plugin names the enabled gate-type plugin to run the check in
// (for plugin). For k8spolicy, Params carries manifests (list of manifest
// documents) or manifest (a single document) seeded from the declaration's
// typed fields. Params is the free-form parameter mapping for parameterised
// checks (probe / slo / human / plugin / k8spolicy): it is passed through
// verbatim by the parser and validated by the gate implementation at
// materialisation / check time (fail-closed).
type GateCheck struct {
	Type         string
	Command      string
	ExpectExit   int
	ExpectStdout string
	Source       string
	Timeout      string
	Plugin       string
	Params       map[string]any
}
