// plan.go implements plan generation and persistence artifacts: resolve the
// run's workflow source, verify the requested hosts exist in inventory,
// generate the canonical plan and hand back both the client-facing pb.Plan
// and the StoredPlan artifact ChangeService persists on the run.

package wiring

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/nexus/levee/internal/dsl"
	"github.com/nexus/levee/internal/engine"
	"github.com/nexus/levee/internal/grpc"
	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/plan"
	"github.com/nexus/levee/internal/risk"
	"github.com/nexus/levee/internal/state"
)

// GeneratePlan builds the plan for changeID over targetHosts and returns
// the client-facing pb.Plan plus the canonical StoredPlan artifact to
// persist (JSON = encoding/json of the plan.Plan; Hash = plan.ComputeHash).
//
// The workflow source is run.WorkflowName, which carries either the
// rendered workflow YAML (InstantiateTemplate) or a workflow file path
// (CreateChange). Targets must exist in the inventory; frozen hosts are
// rejected upstream (ChangeService.PlanChange) and re-checked at execution.
func (e *Engine) GeneratePlan(ctx context.Context, changeID string, targetHosts []string) (*pb.Plan, *grpc.StoredPlan, error) {
	run, err := e.store.GetRun(ctx, changeID)
	if err != nil {
		return nil, nil, fmt.Errorf("wiring: get run: %w", err)
	}
	if run == nil {
		return nil, nil, fmt.Errorf("wiring: change %q not found", changeID)
	}

	wf, err := resolveWorkflow(run)
	if err != nil {
		return nil, nil, err
	}

	// Change-window gate (spec §4.2: "plan 时刻不在窗口内则阻断，不进审批").
	// It sits here rather than in the RPC layer because this is the one path
	// every plan takes — gRPC PlanChange, `levee plan --local`, and the
	// re-plan inside apply — so no entry point can produce an artifact outside
	// a closed window. Rollback never comes through here, which is what keeps
	// "回滚不受窗口约束" true: a failed change must always be recoverable.
	// An unusable declaration refuses too; "cannot judge" is not "allowed".
	if open, werr := wf.Window.OpenAt(time.Now()); !open {
		if werr == nil {
			werr = fmt.Errorf("now is %s, outside %s",
				time.Now().UTC().Format(time.RFC3339), wf.Window.Describe())
		}
		return nil, nil, fmt.Errorf("%w: %v", dsl.ErrWindowClosed, werr)
	}

	// SQL review gate (same funnel argument as the window gate above): every
	// mysql.query batch is scored by the rule engine before anything is
	// written, so no entry point can produce an approved artifact over SQL
	// that never went through review. A fail refuses the plan; a warn passes
	// but rides into the artifact below, where plan_hash binds it. Rollback
	// never comes through here, which keeps recovery unblocked.
	review, err := reviewWorkflowSQL(wf)
	if err != nil {
		return nil, nil, err
	}

	targets, err := e.validateTargets(ctx, targetHosts)
	if err != nil {
		return nil, nil, err
	}
	hosts := make([]string, 0, len(targets))
	for _, t := range targets {
		hosts = append(hosts, t.Hostname)
	}

	// Change-calendar freeze gate: an organisation-wide freeze period refusing
	// this change before anything is written. Sits in the same funnel as the
	// window gate for the same reason — every plan comes through here, so no
	// entry point can produce an artifact that ignores the calendar.
	if err := e.assertCalendarAllows(ctx, changeID, targets, wf); err != nil {
		return nil, nil, err
	}

	// The generator judges irreversibility against the built-in vocabulary
	// PLUS this deployment's plugin action classification
	// (WithPluginActionPolicy: declared destructive actions, declared
	// reversible actions, and installed module names). Passing the same
	// classification here on every plan path is what keeps the LE082 verdict —
	// and the plan hash that carries it — identical whether the plan came from
	// gRPC PlanChange, `levee plan --local`, or the re-plan inside apply.
	p, err := plan.NewGeneratorWithPluginPolicy(e.pluginActionPolicy).Generate(wf, hosts)
	if err != nil {
		return nil, nil, fmt.Errorf("wiring: generate plan: %w", err)
	}

	// The review verdict is stamped before the hash is computed so the
	// approved artifact carries exactly the verdict the approval attests to
	// (plan_hash binds them, like RiskScore above).
	p.SQLReview = review

	// Executable-gate gate: a workflow may declare `human` or `slo` checks that
	// this process has no transport for (no approver wired, no Prometheus URL).
	// The engine already refuses to materialise such a gate rather than let it
	// silently pass — but that happens in RunPhase, i.e. after the batches that
	// precede the declaration have already modified targets. Refusing here moves
	// the same verdict to before anything is touched, in the one funnel every
	// plan goes through. Rollback never comes through here (it reloads the stored
	// plan), which is what keeps a failed change always recoverable.
	if blockers := engine.PlanGateBlockers(p, e.gateRuntime()); len(blockers) > 0 {
		return nil, nil, fmt.Errorf("%w: %s — fix by wiring the named capability "+
			"(--engine-gate-prometheus or verify.prometheus_url, or a human-gate approver), "+
			"or by removing the declaration",
			engine.ErrGateNotExecutable, strings.Join(blockers, "; "))
	}

	// Risk scoring (R4): score the generated plan and stamp the verdict
	// onto the artifact — the approved change's score is exactly the
	// executed one (plan_hash binds them). The floor feeds the approval
	// tier routing on the PlanChange side (max of the workflow's own
	// declaration and this floor).
	assessPlanRisk(p)

	// plan_json is deliberately the Go struct's direct JSON — mixed spelling
	// (PascalCase for untagged fields, snake_case where tags happen to exist).
	// It is an INTERNAL artifact: every reader unmarshals it back into plan.Plan,
	// and plan_hash is computed from the separate canonical structure, so the
	// spelling is invisible on the wire and lossless today. Do NOT "tidy" it by
	// adding json tags: that changes the persisted bytes and breaks cross-version
	// reads during a rolling upgrade (tagged code can no longer read the old
	// PascalCase rows, and old code cannot read the new snake_case ones) for no
	// consumer's benefit. If a non-Go consumer ever needs plan_json, add tags
	// AND a dual-key UnmarshalJSON that still accepts PascalCase — not tags
	// alone. Decision recorded in docs/blocked-items.md (原 G-3).
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, nil, fmt.Errorf("wiring: marshal plan: %w", err)
	}
	hash := plan.ComputeHash(p)
	if hash == "" {
		return nil, nil, fmt.Errorf("wiring: plan hash computation failed")
	}
	return grpc.PlanToPB(changeID, p), &grpc.StoredPlan{JSON: string(raw), Hash: hash}, nil
}

// assessPlanRisk scores the plan with risk.Assessor and stamps the
// verdict (score, explainable factors, approval floor) onto the plan
// artifact. The blast-radius band comes from the plan package's own
// ImpactAnalyzer so the risk package stays plan-free (cycle avoidance).
func assessPlanRisk(p *plan.Plan) {
	if p == nil {
		return
	}
	in := risk.Input{BatchCount: len(p.Batches)}
	for _, b := range p.Batches {
		for _, s := range b.Steps {
			in.Steps = append(in.Steps, risk.Step{
				Name:         s.Name,
				Action:       s.Action,
				Irreversible: s.Irreversible,
				HasRollback:  s.Rollback != nil,
			})
		}
	}
	if report := plan.NewImpactAnalyzer().Analyze(p); report != nil {
		in.DirectTargets = len(report.DirectTargets)
		in.IndirectTargets = len(report.IndirectTargets)
		in.BlastHigh = report.RiskLevel == plan.RiskLevelHigh
	}
	assessment := risk.NewAssessor().Assess(in)
	p.RiskScore = assessment.Score
	p.ApprovalFloor = assessment.ApprovalFloor
	if len(assessment.Factors) > 0 {
		p.RiskFactors = make([]plan.RiskFactor, 0, len(assessment.Factors))
		for _, f := range assessment.Factors {
			p.RiskFactors = append(p.RiskFactors, plan.RiskFactor{
				Rule: f.Rule, Points: f.Points, Detail: f.Detail,
			})
		}
	}
}

// resolveWorkflow parses the run's workflow source. WorkflowName holds the
// rendered YAML inline for template-instantiated runs and a file path for
// CreateChange runs; inline parse is attempted first, then (if the source
// also looks like an existing path) the file is parsed and its error is
// surfaced — so a corrupt inline document reports the parse failure, not a
// misleading "not a file".
func resolveWorkflow(run *state.Run) (*dsl.Workflow, error) {
	wf, err := parseWorkflowSource(run)
	if err != nil {
		return nil, err
	}
	return resolveRunInputs(run, wf)
}

// parseWorkflowSource parses the run's workflow source without resolving inputs.
func parseWorkflowSource(run *state.Run) (*dsl.Workflow, error) {
	src := strings.TrimSpace(run.WorkflowName)
	if src == "" {
		return nil, fmt.Errorf("wiring: change %q has no workflow source", run.ID)
	}
	parser := dsl.NewParser()
	if wf, err := parser.ParseBytes([]byte(src)); err == nil {
		return wf, nil
	} else if !looksLikeWorkflowPath(src) {
		return nil, fmt.Errorf("wiring: parse inline workflow for change %q: %w", run.ID, err)
	}
	if _, statErr := os.Stat(src); statErr != nil {
		// Path-shaped but unreadable: report the inline parse failure and
		// the stat outcome so the operator sees both candidates.
		return nil, fmt.Errorf("wiring: change %q workflow source %q is neither valid inline YAML nor a readable file (inline: %v; stat: %v)",
			run.ID, src, statErr, statErr)
	}
	wf, err := parser.ParseFile(src)
	if err != nil {
		return nil, fmt.Errorf("wiring: parse workflow file %q for change %q: %w", src, run.ID, err)
	}
	return wf, nil
}

// resolveRunInputs substitutes the run's parameter values into the workflow's
// `{{input.x}}` references (docs/leveelang-spec.md §2.1).
//
// It runs HERE — inside the one funnel every plan path goes through
// (gRPC PlanChange, `levee plan --local`, and the re-plan inside apply) — on
// purpose: the resolved values end up in the plan's step args, so plan_hash
// binds the exact values that were approved. The same workflow with different
// input values is therefore a DIFFERENT plan that must be approved again, which
// is the semantics a governed change wants.
func resolveRunInputs(run *state.Run, wf *dsl.Workflow) (*dsl.Workflow, error) {
	if run == nil {
		return wf, nil
	}
	params, err := runParamStrings(run.Params)
	if err != nil {
		return nil, fmt.Errorf("wiring: change %q has an unreadable parameter blob: %w", run.ID, err)
	}
	resolved, err := dsl.ResolveInputs(wf, params)
	if err != nil {
		return nil, fmt.Errorf("wiring: resolve inputs for change %q: %w", run.ID, err)
	}
	return resolved, nil
}

// runParamStrings decodes the run's parameter JSON (run.Params, a JSON object)
// into the string map input resolution reads. Non-string scalars are
// stringified: the RPC boundary carries map<string,string>, so anything else
// here was stored locally, and dropping it would silently starve an input that
// actually has a value.
func runParamStrings(raw string) (map[string]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var anyParams map[string]any
	if err := json.Unmarshal([]byte(raw), &anyParams); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(anyParams))
	for k, v := range anyParams {
		if s, ok := v.(string); ok {
			out[k] = s
			continue
		}
		out[k] = fmt.Sprintf("%v", v)
	}
	return out, nil
}

// looksLikeWorkflowPath reports whether the workflow source plausibly
// references a file rather than an inline document: YAML sources contain
// newlines or colon-space mapping markers; paths do not.
func looksLikeWorkflowPath(src string) bool {
	if strings.ContainsAny(src, "\n\r") {
		return false
	}
	// A single line like "steps: []" is YAML, not a path; require a path
	// separator or an extension marker to treat it as a file.
	if strings.ContainsAny(src, `/\`) {
		return true
	}
	i := strings.LastIndex(src, ".")
	return i > 0 && !strings.Contains(src, " ")
}

// validateTargets checks every requested host against the inventory and
// returns the matching entries, de-duplicated and in request order. Unknown
// hosts and retired targets are refused; frozen hosts are handled by the caller
// (inventory.ValidateNotFrozen) and the execution-time host guard.
//
// The inventory entries come back rather than just the names because the
// change-calendar gate needs their labels, and a second full inventory scan per
// plan would be paid by every deployment to serve one comparison.
func (e *Engine) validateTargets(ctx context.Context, hosts []string) ([]*state.Target, error) {
	if len(hosts) == 0 {
		// Malformed request, not a server fault: the caller named no
		// targets at all. Classified so the gateway answers 400 instead of
		// burying it in Internal (see errors.go).
		return nil, invalidArgument(ErrTargetHostsRequired)
	}
	all, err := e.store.ListTargets(ctx, state.TargetFilter{})
	if err != nil {
		return nil, fmt.Errorf("wiring: list inventory targets: %w", err)
	}
	byHost := make(map[string]*state.Target, len(all))
	for _, t := range all {
		if _, dup := byHost[t.Hostname]; !dup {
			byHost[t.Hostname] = t
		}
	}
	var unknown, retired []string
	out := make([]*state.Target, 0, len(hosts))
	seen := make(map[string]bool, len(hosts))
	for _, h := range hosts {
		if seen[h] {
			continue
		}
		seen[h] = true
		t, ok := byHost[h]
		if !ok {
			unknown = append(unknown, h)
			continue
		}
		if t.Status == "retired" {
			retired = append(retired, h)
			continue
		}
		out = append(out, t)
	}
	if len(unknown) > 0 {
		// The request names hosts that do not exist. Malformed input: no
		// state change makes these names resolvable.
		return nil, invalidArgument(fmt.Errorf("%w: %s", ErrTargetsNotFound, strings.Join(unknown, ", ")))
	}
	if len(retired) > 0 {
		// The hosts exist but were retired — a state refusal. The same
		// request against an active host would plan, so this is
		// FailedPrecondition (412), not InvalidArgument (400).
		return nil, failedPrecondition(fmt.Errorf("%w: %s", ErrTargetsRetired, strings.Join(retired, ", ")))
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("wiring: no usable targets after inventory validation")
	}
	return out, nil
}
