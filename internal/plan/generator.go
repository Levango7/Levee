// Package plan transforms a parsed Workflow AST into an executable Plan
// structure. The Plan divides the resolved target hosts into batches
// according to the workflow's BatchConfig strategy (percent / fixed /
// serial) and orchestrates the workflow steps into each batch.
//
// The Generator is the entry point: given a parsed *dsl.Workflow and a
// prechecked list of reachable targets, it produces a *Plan ready for
// the apply phase. Empty target lists are rejected. Batch division is
// total: every resolved target appears in exactly one batch, no target
// is dropped and no target is duplicated.
package plan

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/nexus/levee/internal/dsl"
	"github.com/nexus/levee/internal/errors"
	"github.com/nexus/levee/internal/executor"
)

// Plan is the executable plan structure produced by the Generator. It
// divides the resolved targets into ordered batches and assigns the
// workflow steps to each batch. The apply phase consumes a Plan to
// drive execution batch by batch.
type Plan struct {
	// ID is the plan unique identifier, generated at creation time.
	ID string

	// WorkflowName is the name of the source workflow.
	WorkflowName string

	// Batches is the ordered list of execution batches. Batches run
	// sequentially; targets within a batch run concurrently up to
	// MaxConcurrency.
	Batches []Batch

	// TotalTargets is the total number of resolved targets across all
	// batches.
	TotalTargets int

	// CreatedAt is the plan creation timestamp (UTC).
	CreatedAt time.Time

	// RiskScore is the plan's danger score (0-100) computed at plan
	// time. It ships inside the plan artifact so the approved change's
	// score is exactly the executed one (the plan_hash binds them).
	RiskScore int `json:"risk_score,omitempty"`

	// RiskFactors is the explainable breakdown behind RiskScore (one
	// entry per contributing rule). Serialised into the artifact for
	// the CLI / audit report. The assessor (internal/risk) produces the
	// values; the plan package mirrors the entry shape so it can live
	// in the artifact without an import cycle.
	RiskFactors []RiskFactor `json:"risk_factors,omitempty"`

	// ApprovalFloor is the minimum approval tier the plan demands
	// (R4: any irreversible step ⇒ at least high). The approval
	// routing takes max(workflow declaration, ApprovalFloor) — the
	// floor can raise but never lower the tier.
	ApprovalFloor string `json:"approval_floor,omitempty"`

	// Approval, Rollback and Gate preserve workflow-level governance
	// declarations in the approved artifact. ChangeService consumes
	// Approval directly for kickoff routing.
	//
	// Rollback is run-level policy only (spec §7.1, LE097): on_failure and
	// verify_after describe what happens when the whole run fails. The
	// compensation contract — strategy, undo steps, snapshot_paths — lives
	// on the step (PlanStep.Rollback), because the compensation ledger
	// attributes every compensation to a (host, forward step) pair and the
	// generator refuses plan-level compensation content outright.
	Approval *dsl.ApprovalSpec `json:"approval,omitempty"`
	Rollback *dsl.RollbackSpec `json:"rollback,omitempty"`
	Gate     *dsl.GateSpec     `json:"gate,omitempty"`

	// RunSnapshot carries the run-level baseline into the approved artifact
	// (dsl.Workflow.Snapshot, validated by LE098–LE102). It lives on the plan
	// rather than on any step because it is captured once for the whole run:
	// the engine reads it before the first batch and restores it after the
	// compensations, and a plan that does not carry it would lose the
	// declaration between approval and execution.
	RunSnapshot *dsl.RunSnapshotSpec `json:"run_snapshot,omitempty"`

	// SQLReview is the plan-time SQL review verdict (sqlreview_gate.go in
	// wiring). nil = no reviewable SQL surface, never "reviewed and clean".
	// Inside the v2 canonical hash: the verdict is governance evidence, and
	// an artifact whose hash did not cover it could be swapped after approval.
	SQLReview *SQLReviewSummary `json:"sql_review,omitempty"`
}

// RiskFactor mirrors risk.Factor (rule / points / detail) as a plan
// artifact type. Kept structurally identical so the wiring layer can
// copy entries over field by field without reflection.
type RiskFactor struct {
	Rule   string `json:"rule"`
	Points int    `json:"points"`
	Detail string `json:"detail"`
}

// Batch is a single execution batch. It contains a subset of the
// resolved targets and the steps to execute on each target in the
// batch. Targets within a batch run concurrently up to
// MaxConcurrency; batches themselves run sequentially.
type Batch struct {
	// Index is the 0-based batch ordinal.
	Index int

	// Targets is the list of target hosts in this batch.
	Targets []string

	// Steps is the ordered list of steps to execute on each target in
	// the batch. Every batch receives the same step sequence.
	Steps []PlanStep

	// MaxConcurrency caps the in-batch parallelism. Zero means
	// unlimited (the apply phase decides its own default).
	MaxConcurrency int

	// Gate preserves the workflow's post_batch gate declaration. Current
	// execution still consumes gates from PlanStep; persisting this keeps
	// declared batch-boundary governance inside the approved hash.
	Gate *dsl.GateSpec `json:"gate,omitempty"`
}

// PlanStep is a single step in a plan, derived from a dsl.Step. It
// carries the module/action to invoke, the action arguments and optional
// step-level rollback / approval / gate declarations. Execution consumes
// these step declarations directly; workflow-level declarations are retained
// at the Plan level for approval routing and hash identity.
//
// Irreversible / IrreversibleReason record the verdict of the executor's
// IrreversibleChecker at plan time (explicit author declaration or
// whitelist match). Downstream consumers (approval tier routing per R4,
// automatic-rollback gating per R2) read these fields instead of
// re-deriving the verdict, so the plan artifact is the single source of
// truth for what was judged irreversible when the plan was approved.
type PlanStep struct {
	Name               string
	Module             string
	Action             string
	Args               map[string]any
	Rollback           *dsl.RollbackSpec
	Approval           *dsl.ApprovalSpec
	Gate               *dsl.GateSpec
	Irreversible       bool
	IrreversibleReason string

	// ReadOnly marks a generated step that only inspects target state
	// (the D-7 auto-injected <module>.preflight EXPLAIN step). It is
	// carried into the persisted plan artifact so the rollback engine
	// can tell "ran but changed nothing" from "ran and changed state":
	// a read-only step's rollback skip is benign, not a compensation
	// gap.
	ReadOnly bool
}

// Generator transforms a parsed Workflow AST into an executable Plan.
// The zero value is not ready — use NewGenerator. A Generator is
// stateless and safe for concurrent use.
type Generator struct {
	// irreversible judges each step's reversibility at plan time. The
	// verdict is persisted onto PlanStep so approval tier routing (R4)
	// and rollback gating (R2) consume the plan artifact rather than
	// re-deriving the verdict.
	irreversible *executor.IrreversibleChecker

	// pluginPolicy is the deployment's plugin action classification (declared
	// destructive actions, declared reversible actions, installed module
	// names). It is separate from the built-in dsl.DefaultIrreversibleActions
	// because it is a deployment fact, not language knowledge. Callers read it
	// from the plugin registry (a stable install-time artifact), never by
	// executing a plugin, so the verdict — and the plan hash that carries it —
	// is identical wherever the plan is produced.
	pluginPolicy dsl.PluginActionPolicy
}

// NewGenerator returns a ready-to-use Generator with an IrreversibleChecker
// populated with the engine's default destructive-action whitelist. The
// whitelist registers the actions that are irreversible by nature so that
// workflow authors do not have to repeat irreversible: true on every such
// step; an explicit author declaration still takes priority (checked
// first).
// extraInherent names additional "<module>.<action>" pairs that are
// irreversible by nature for this deployment — the destructive actions that
// installed plugins declared in their manifests (see
// plugin.DeclaredDestructivePairs). They are registered on the same checker as
// the built-in vocabulary, so a plugin's destructive step is judged exactly
// like `pkg.remove`: refused unless the workflow lists it in
// allow_irreversible, and stamped irreversible into the plan artifact.
//
// It is the destructive-only shorthand for NewGeneratorWithPluginPolicy;
// callers that have the installed plugins' reversible declarations or module
// names should use that constructor so plan time judges them exactly as the
// compile gate does.
func NewGenerator(extraInherent ...string) *Generator {
	return NewGeneratorWithPluginPolicy(dsl.NewPluginActionPolicy(extraInherent, nil, nil))
}

// NewGeneratorWithPluginPolicy returns a Generator whose plan-time
// irreversibility verdict follows policy: declared destructive pairs are
// whitelisted (irreversible), installed module plugins' unclassified actions
// are judged irreversible, and declared reversible pairs opt out of that
// default. The checker is the same type the executor uses, so the verdict
// stamped into the plan cannot drift from it.
//
// The built-in vocabulary (dsl.DefaultIrreversibleActions) is always
// registered — the dsl compile gate (V14/LE082) judges steps against the same
// list, so compile time and plan time cannot disagree about what is
// irreversible by nature.
func NewGeneratorWithPluginPolicy(policy dsl.PluginActionPolicy) *Generator {
	c := executor.NewIrreversibleChecker()
	for _, key := range dsl.DefaultIrreversibleActions() {
		module, action, _ := strings.Cut(key, ".")
		c.RegisterWhitelist(module, action)
	}
	c.RegisterPolicy(policy)
	return &Generator{irreversible: c, pluginPolicy: policy}
}

// Generate builds a Plan from the given Workflow and resolved target
// list. The resolved targets are the hosts that passed precheck and are
// confirmed reachable. Generate divides them into batches according to
// wf.Batches.Strategy and orchestrates wf.Steps into each batch.
//
// Returns an error when:
//   - wf is nil;
//   - resolvedTargets is empty;
//   - the batch strategy is unknown;
//   - a declared target-group size bound (min_count / max_count) is not met.
//
// The division is total: every resolved target appears in exactly one
// batch.
func (g *Generator) Generate(wf *dsl.Workflow, resolvedTargets []string) (*Plan, error) {
	if wf == nil {
		return nil, errors.New(errors.LE002, "workflow is nil", errors.Fatal)
	}
	if len(resolvedTargets) == 0 {
		return nil, errors.New(errors.LE092, "resolved targets is empty", errors.Fatal)
	}

	// Workflow-level rollback is run-level policy only (spec §7.1): strategy,
	// undo steps and snapshot_paths there are unattributable — the
	// compensation ledger keys on (host, forward step) — so this boundary
	// refuses them (LE097) instead of persisting governance that no
	// execution path can honour. dsl.Validator reports the same violation
	// for the `levee compile` path; this gate is what protects the server
	// path, because wiring.GeneratePlan parses the workflow document and
	// calls the generator directly, without the validator in between.
	if verrs := dsl.ValidateRunLevelRollback(wf.Rollback, "rollback"); len(verrs) > 0 {
		return nil, errors.New(verrs[0].Code,
			fmt.Sprintf("workflow %q: %s", wf.Meta.Name, verrs[0].Message), errors.Fatal)
	}

	// V14/LE082 plan-time enforcement — the same defense-in-depth shape as
	// the LE097 gate above: `levee compile` refuses workflows whose
	// irreversible steps are not whitelisted in allow_irreversible, but the
	// server path (wiring.GeneratePlan) parses the workflow document and
	// calls this generator directly, without the validator in between. An
	// absent whitelist authorizes nothing, not everything.
	allowed := make(map[string]struct{}, len(wf.AllowIrreversible))
	for _, key := range wf.AllowIrreversible {
		allowed[key] = struct{}{}
	}
	for _, s := range wf.Steps {
		key := s.Module + "." + s.Action
		if !s.Irreversible && !dsl.IsInherentIrreversible(s.Module, s.Action) &&
			!g.pluginPolicy.JudgesIrreversible(s.Module, s.Action) {
			continue
		}
		if _, ok := allowed[key]; !ok {
			return nil, errors.New(errors.LE082,
				fmt.Sprintf("workflow %q: step %q runs irreversible action %s which is not listed in the workflow-level allow_irreversible whitelist",
					wf.Meta.Name, s.Name, key),
				errors.Fatal)
		}
	}

	// Divide targets into batches according to the strategy.
	batchTargets, err := splitBatches(resolvedTargets, wf.Batches)
	if err != nil {
		return nil, err
	}

	// Step dependencies (depends_on): order the steps so every dependency
	// precedes its dependent, and fail closed on an unknown reference or a
	// cycle. This is the same defense-in-depth shape as the LE097/LE082 gates
	// above and below: `levee compile` reports these through the validator,
	// but wiring.GeneratePlan parses the document and calls the generator
	// directly, without the validator in between.
	orderedSteps, depErrs := dsl.OrderStepsByDependsOn(wf.Steps)
	if len(depErrs) > 0 {
		return nil, errors.New(depErrs[0].Code,
			fmt.Sprintf("workflow %q: %s", wf.Meta.Name, depErrs[0].Message), errors.Fatal)
	}

	// Target-group size bounds (min_count / max_count, LE105/LE106). Same
	// defense-in-depth shape as the gates around it: the validator refuses a
	// meaningless DECLARATION, but only the generator knows the resolved set,
	// and wiring.GeneratePlan reaches it without the validator in between.
	if err := checkTargetCaps(wf, resolvedTargets); err != nil {
		return nil, err
	}

	// Convert workflow steps to plan steps once; every batch shares
	// the same step sequence. The conversion also stamps the
	// irreversible verdict onto each step.
	preflightSteps, preflightErr := injectMandatoryPreflight(orderedSteps)
	if preflightErr != nil {
		return nil, preflightErr
	}
	planSteps := g.convertSteps(preflightSteps)

	// Build batches with consecutive 0-based indices.
	//
	// The change window may cap concurrency for the whole run. Batches execute
	// sequentially, so clamping each batch's cap bounds how many targets may be
	// changed in parallel at any moment inside the window — which is what
	// `window.max_concurrency` declares ("caps the number of targets that may
	// be changed in parallel within the window").
	//
	// The field used to be accepted by the parser and emitted into the IR
	// without a reader: the plan's per-batch cap came only from
	// `batches.max_concurrency`, so declaring it on the window was a no-op. A
	// zero (or negative) window cap means "no additional cap" — it must not
	// silently turn an unlimited batch configuration serial.
	batchMax := wf.Batches.MaxConcurrency
	if wf.Window.MaxConcurrency > 0 && (batchMax <= 0 || batchMax > wf.Window.MaxConcurrency) {
		batchMax = wf.Window.MaxConcurrency
	}
	batches := make([]Batch, 0, len(batchTargets))
	for i, targets := range batchTargets {
		batches = append(batches, Batch{
			Index:          i,
			Targets:        targets,
			Steps:          planSteps,
			MaxConcurrency: batchMax,
			Gate:           wf.Batches.Gate,
		})
	}

	planID, err := newPlanID()
	if err != nil {
		return nil, err
	}
	plan := &Plan{
		ID:           planID,
		WorkflowName: wf.Meta.Name,
		Batches:      batches,
		TotalTargets: len(resolvedTargets),
		CreatedAt:    time.Now().UTC(),
		Approval:     wf.Approval,
		Rollback:     wf.Rollback,
		Gate:         wf.Gate,
		// The run-level baseline rides along into the approved artifact.
		// It MUST be here rather than re-read from the workflow at execute
		// time: the artifact is what gets approved and hashed, and a plan
		// that dropped the declaration would run (and be re-planned) against
		// a different restore surface than the one that was approved.
		RunSnapshot: wf.Snapshot,
	}
	return plan, nil
}

// splitBatches divides targets into batches according to the batch
// config strategy. An empty strategy defaults to dsl.BatchStrategySerial (all
// targets in a single batch), matching the LEVEELang spec default.
//
// The accepted vocabulary is dsl.BatchStrategies — the parser validates
// against the same list, so the two layers cannot disagree. The error message
// is built from that list rather than a hand-copied literal so it cannot fall
// out of date either.
func splitBatches(targets []string, cfg dsl.BatchConfig) ([][]string, error) {
	strategy := cfg.Strategy
	if strategy == "" {
		strategy = dsl.BatchStrategySerial
	}
	switch strategy {
	case dsl.BatchStrategyPercent:
		return splitPercent(targets, cfg.Steps), nil
	case dsl.BatchStrategyFixed:
		return splitFixed(targets, cfg.Steps), nil
	case dsl.BatchStrategySerial:
		return [][]string{targets}, nil
	case dsl.BatchStrategyOnePerTarget:
		return splitOnePerTarget(targets), nil
	default:
		return nil, errors.New(errors.LE034,
			fmt.Sprintf("unknown batch strategy %q (allowed: %s)",
				strategy, strings.Join(dsl.BatchStrategies, ", ")),
			errors.Fatal)
	}
}

// splitOnePerTarget puts exactly one target in each batch, so the executor
// walks the target list strictly serially. It is the documented strategy for
// rolling database primaries over one at a time, where concurrent batches
// would mean two simultaneous DDL windows on the same cluster.
//
// The parser has always accepted this strategy (and examples/gate-templates/
// mysql.yaml uses it) but the generator had no case for it, so planning such a
// workflow died with a Fatal LE034. batches.steps is unused here by design —
// the spec says one-per-target needs no steps.
func splitOnePerTarget(targets []string) [][]string {
	if len(targets) == 0 {
		return [][]string{targets}
	}
	batches := make([][]string, len(targets))
	for i, t := range targets {
		batches[i] = []string{t}
	}
	return batches
}

// splitPercent divides targets into batches by percentage milestones.
// steps is a strictly increasing array ending at 100, e.g.
// [1, 10, 50, 100]. The first batch is total*steps[0]/100 targets,
// subsequent batches are total*(steps[i]-steps[i-1])/100 targets.
//
// To avoid rounding loss (integer division can drop targets when
// total*percent < 100), the last batch takes all remaining targets.
// Empty batches (when a percentage milestone rounds to the same
// cumulative count as the previous one) are skipped so that batch
// indices stay consecutive and every batch has at least one target.
func splitPercent(targets []string, steps []int) [][]string {
	total := len(targets)
	if total == 0 || len(steps) == 0 {
		return [][]string{targets}
	}

	var batches [][]string
	prev := 0
	for i, step := range steps {
		var end int
		if i == len(steps)-1 {
			// Last milestone: take all remaining targets to absorb
			// rounding error and guarantee total coverage.
			end = total
		} else {
			end = total * step / 100
		}
		if end > total {
			end = total
		}
		if end < prev {
			// Defensive: steps should be non-decreasing (validated
			// upstream), but clamp to avoid negative slices.
			end = prev
		}
		if end > prev {
			batches = append(batches, targets[prev:end])
		}
		prev = end
	}

	// Fallback: if no non-empty batches were produced (e.g. all
	// milestones rounded to 0 and the last milestone was also 0,
	// which cannot happen when steps ends at 100, but guard anyway),
	// return a single batch with all targets.
	if len(batches) == 0 {
		return [][]string{targets}
	}
	return batches
}

// splitFixed divides targets into batches of fixed sizes. steps is an
// array of batch sizes, e.g. [2, 3, 5] produces batches of 2, 3 and 5
// targets. The last declared batch may be smaller than its size when
// targets run out. Any leftover targets beyond the sum of steps are
// placed in a final trailing batch so that no target is dropped.
//
// Non-positive step values are skipped. Empty batches are never
// produced.
func splitFixed(targets []string, steps []int) [][]string {
	total := len(targets)
	if total == 0 {
		return nil
	}
	if len(steps) == 0 {
		return [][]string{targets}
	}

	var batches [][]string
	pos := 0
	for _, step := range steps {
		if step <= 0 {
			continue
		}
		end := pos + step
		if end > total {
			end = total
		}
		if end > pos {
			batches = append(batches, targets[pos:end])
		}
		pos = end
		if pos >= total {
			break
		}
	}

	// Leftover targets beyond the declared steps go into a final batch.
	if pos < total {
		batches = append(batches, targets[pos:total])
	}

	if len(batches) == 0 {
		return [][]string{targets}
	}
	return batches
}

// convertSteps converts workflow steps to plan steps, preserving the
// module/action reference, arguments and the optional rollback /
// approval / gate overrides. The output slice is always non-nil when
// the input is non-nil, so that batches carry an explicit (possibly
// empty) step sequence.
// convertSteps converts dsl steps to plan steps, stamping each with the
// IrreversibleChecker verdict. An explicit author declaration
// (irreversible: true) wins over the whitelist; both routes record a
// human-readable reason on the step for the audit trail.
func (g *Generator) convertSteps(steps []dsl.Step) []PlanStep {
	out := make([]PlanStep, len(steps))
	for i, s := range steps {
		verdict := g.irreversible.Check(executor.Step{
			Module:       s.Module,
			Action:       s.Action,
			Irreversible: s.Irreversible,
		})
		out[i] = PlanStep{
			Name:               s.Name,
			Module:             s.Module,
			Action:             s.Action,
			Args:               s.Args,
			Rollback:           s.Rollback,
			Approval:           s.Approval,
			Gate:               s.Gate,
			Irreversible:       verdict.Irreversible,
			IrreversibleReason: verdict.Reason,
			ReadOnly:           s.ReadOnly,
		}
	}
	return out
}

// newPlanID generates a unique plan identifier using crypto/rand. The
// ID has the form "plan-<16-hex-chars>". Plan IDs are uniqueness-critical,
// so a rand.Read failure is returned as an error — no timestamp fallback
// (SA-012).
func newPlanID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("plan: generate plan id: %w", err)
	}
	return "plan-" + hex.EncodeToString(b), nil
}
