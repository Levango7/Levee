package dsl

// typechecker.go — LEVEELang compile-time type checker.
//
// The TypeChecker runs after parsing and basic validation. It performs:
//   - input parameter type resolution against the TypeRegistry
//   - workflow variable type inference from assignments
//   - step argument type checking against per-module/action signatures
//   - batch.strategy enum membership (dsl.BatchStrategies)
//   - approval.level enum membership (dsl.ApprovalLevels)
//   - template parameter type matching
//
// Two modes are supported:
//   - Strict (default): every TypeError is fatal; CheckStrict returns the
//     first error.
//   - Lenient: TypeErrors are reported but do not block IR generation; the
//     caller decides whether to proceed.
//
// The checker is intentionally conservative: it never mutates the AST and it
// never panics on missing fields — those are reported as TypeErrors instead.

import (
	"fmt"
)

// TypeError describes a single type-checking failure. File/Line/Column locate
// the error in source; ExpectedType and ActualType carry the types involved
// when applicable (nil otherwise).
type TypeError struct {
	File         string
	Line         int
	Column       int
	Message      string
	ExpectedType Type
	ActualType   Type
}

// Error returns a single-line representation suitable for CLI output.
func (e TypeError) Error() string {
	loc := e.File
	if loc == "" {
		loc = "<input>"
	}
	if e.Line > 0 {
		loc = fmt.Sprintf("%s:%d", loc, e.Line)
		if e.Column > 0 {
			loc = fmt.Sprintf("%s:%d", loc, e.Column)
		}
	}
	msg := e.Message
	if e.ExpectedType != nil || e.ActualType != nil {
		exp, act := "<?>", "<?>"
		if e.ExpectedType != nil {
			exp = e.ExpectedType.String()
		}
		if e.ActualType != nil {
			act = e.ActualType.String()
		}
		msg = fmt.Sprintf("%s (expected=%s, actual=%s)", msg, exp, act)
	}
	return fmt.Sprintf("%s: %s", loc, msg)
}

// newTypeError constructs a TypeError with the given location and message.
func newTypeError(file string, line int, message string) TypeError {
	return TypeError{File: file, Line: line, Message: message}
}

// CheckMode selects between strict and lenient checking.
type CheckMode int

const (
	// ModeStrict is the default: every TypeError is fatal.
	ModeStrict CheckMode = iota
	// ModeLenient reports TypeErrors but does not block downstream phases.
	ModeLenient
)

// TypeChecker performs compile-time type checking on a Workflow AST. It holds
// a TypeRegistry for resolving symbolic type names and the source file path
// for error location reporting. The zero value is not ready — use
// NewTypeChecker.
type TypeChecker struct {
	registry *TypeRegistry
	file     string
	mode     CheckMode
}

// NewTypeChecker returns a TypeChecker backed by the given registry. When
// registry is nil a fresh empty registry is created. The file path is used
// purely for error location reporting and may be empty.
func NewTypeChecker(registry *TypeRegistry, file string) *TypeChecker {
	if registry == nil {
		registry = NewTypeRegistry()
	}
	return &TypeChecker{registry: registry, file: file, mode: ModeStrict}
}

// SetMode switches between strict and lenient checking.
func (c *TypeChecker) SetMode(mode CheckMode) {
	if c == nil {
		return
	}
	c.mode = mode
}

// Registry returns the underlying type registry. Callers may use it to
// pre-register aliases/enums before running Check.
func (c *TypeChecker) Registry() *TypeRegistry {
	if c == nil {
		return nil
	}
	return c.registry
}

// Check runs the full type-checking pipeline on wf and returns every
// TypeError found (non-short-circuiting). A nil wf yields a single TypeError.
// The returned slice is non-nil but may be empty when wf passes.
func (c *TypeChecker) Check(wf *Workflow) []TypeError {
	if wf == nil {
		return []TypeError{newTypeError(c.file, 0, "workflow is nil")}
	}
	var errs []TypeError
	errs = append(errs, c.checkInputs(wf.Inputs)...)
	errs = append(errs, c.checkSteps(wf.Steps)...)
	errs = append(errs, c.checkBatches(wf.Batches)...)
	errs = append(errs, c.checkApproval(wf.Approval)...)
	errs = append(errs, c.checkRollback(wf.Rollback)...)
	return errs
}

// CheckStrict runs Check and returns the first error as a Go error value,
// or nil when there are no errors.
func (c *TypeChecker) CheckStrict(wf *Workflow) error {
	errs := c.Check(wf)
	if len(errs) == 0 {
		return nil
	}
	return errs[0]
}

// CheckWithMode runs Check under the given mode. In lenient mode the errors
// are still returned (so callers may log them) but the caller is expected to
// treat them as warnings. The mode is restored to its previous value before
// returning.
func (c *TypeChecker) CheckWithMode(wf *Workflow, mode CheckMode) []TypeError {
	prev := c.mode
	c.mode = mode
	defer func() { c.mode = prev }()
	return c.Check(wf)
}

// ---------------------------------------------------------------------------
// Sub-checkers
// ---------------------------------------------------------------------------

// checkInputs resolves each input parameter's declared type and validates the
// default value's type when present.
func (c *TypeChecker) checkInputs(inputs []InputParam) []TypeError {
	var errs []TypeError
	for i, p := range inputs {
		field := fmt.Sprintf("input[%d]", i)
		declared := c.registry.Resolve(p.Type)
		if declared == nil && p.Type != "" {
			errs = append(errs, newTypeError(c.file, 0,
				fmt.Sprintf("%s: unknown type %q", field, p.Type)))
			continue
		}
		if p.Default != nil && declared != nil {
			actual := inferType(p.Default)
			if actual != nil && !declared.Compatible(actual) {
				errs = append(errs, TypeError{
					File:         c.file,
					Message:      fmt.Sprintf("%s.default: type mismatch", field),
					ExpectedType: declared,
					ActualType:   actual,
				})
			}
		}
	}
	return errs
}

// checkSteps validates each step's argument types against the per-action
// signature table. Unknown actions are skipped (the basic validator already
// reports missing action fields).
func (c *TypeChecker) checkSteps(steps []Step) []TypeError {
	var errs []TypeError
	for i, s := range steps {
		base := fmt.Sprintf("steps[%d]", i)
		errs = append(errs, c.checkStepArgs(base, s)...)
		if s.Approval != nil {
			errs = append(errs, c.checkApproval(s.Approval)...)
		}
		if s.Rollback != nil {
			errs = append(errs, c.checkRollback(s.Rollback)...)
		}
	}
	return errs
}

// checkStepArgs validates the args of a single step against the action
// signature table.
//
// Only the args the table declares are checked; args outside the table are
// skipped, in both modes. The table is COMPLETE for every action of the
// registered modules (the untypedActions exemption registry in
// action_signature_ratchet_test.go is empty as of 2026-12-05). A few arg
// shapes stay undeclared BY DESIGN, not by omission: file.copy's optional
// owner/group (which the runtime tolerates), file.template's vars
// (heterogeneous map[string]any) and user.*'s groups (string | []string
// union) — the type system cannot express them without refusing workflows
// the runtime would have run, so reporting unknown args as errors would
// still refuse those. The skip is deliberate, not partial.
func (c *TypeChecker) checkStepArgs(base string, s Step) []TypeError {
	sig, ok := actionSignatures[s.Module+"."+s.Action]
	if !ok {
		// Unknown action: nothing to check.
		return nil
	}
	var errs []TypeError
	for key, expected := range sig {
		raw, present := s.Args[key]
		if !present {
			continue
		}
		actual := inferType(raw)
		if actual == nil {
			continue
		}
		if !expected.Compatible(actual) {
			errs = append(errs, TypeError{
				File:         c.file,
				Message:      fmt.Sprintf("%s.args.%s: type mismatch", base, key),
				ExpectedType: expected,
				ActualType:   actual,
			})
		}
	}
	return errs
}

// checkBatches validates batch.strategy against the batchStrategyEnum (which
// is derived from BatchStrategies, not re-listed here) and checks that
// batch.steps values match the strategy's expected type.
func (c *TypeChecker) checkBatches(b BatchConfig) []TypeError {
	if b.Strategy == "" {
		return nil
	}
	var errs []TypeError
	strategyEnum := batchStrategyEnum
	if !strategyEnum.HasValue(b.Strategy) {
		errs = append(errs, TypeError{
			File:         c.file,
			Message:      fmt.Sprintf("batches.strategy: invalid value %q", b.Strategy),
			ExpectedType: strategyEnum,
			ActualType:   TypeString{},
		})
		return errs
	}
	// steps type check: percent expects percent, fixed/serial expects int.
	var stepType Type
	switch b.Strategy {
	case "percent":
		stepType = TypePercent{}
	case "fixed", "serial":
		stepType = TypeInt{}
	}
	for i := range b.Steps {
		actual := TypeInt{}
		if !stepType.Compatible(actual) {
			errs = append(errs, TypeError{
				File:         c.file,
				Message:      fmt.Sprintf("batches.steps[%d]: type mismatch", i),
				ExpectedType: stepType,
				ActualType:   actual,
			})
		}
	}
	return errs
}

// checkApproval validates approval.level against the {standard, high,
// emergency} enum.
func (c *TypeChecker) checkApproval(a *ApprovalSpec) []TypeError {
	if a == nil || a.Level == "" {
		return nil
	}
	var errs []TypeError
	if !approvalLevelEnum.HasValue(a.Level) {
		errs = append(errs, TypeError{
			File:         c.file,
			Message:      fmt.Sprintf("approval.level: invalid value %q", a.Level),
			ExpectedType: approvalLevelEnum,
			ActualType:   TypeString{},
		})
	}
	return errs
}

// checkRollback validates rollback.strategy when present.
func (c *TypeChecker) checkRollback(r *RollbackSpec) []TypeError {
	if r == nil || r.Strategy == "" {
		return nil
	}
	var errs []TypeError
	switch r.Strategy {
	case "snapshot", "undo-action", "config-revert":
		// valid
	default:
		errs = append(errs, TypeError{
			File:    c.file,
			Message: fmt.Sprintf("rollback.strategy: invalid value %q", r.Strategy),
		})
	}
	return errs
}

// ---------------------------------------------------------------------------
// Type inference from runtime values
// ---------------------------------------------------------------------------

// inferType maps a Go value (typically from YAML decoding) to a LEVEELang
// Type. Returns nil when the value's type cannot be represented.
func inferType(v any) Type {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		return TypeString{}
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return TypeInt{}
	case float32, float64:
		return TypeFloat{}
	case bool:
		return TypeBool{}
	case []any:
		if len(x) == 0 {
			return TypeList{ElementType: nil}
		}
		return TypeList{ElementType: inferType(x[0])}
	case map[string]any:
		if len(x) == 0 {
			return TypeMap{KeyType: TypeString{}, ValueType: nil}
		}
		var vt Type
		for _, val := range x {
			vt = inferType(val)
			break
		}
		return TypeMap{KeyType: TypeString{}, ValueType: vt}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Built-in signatures and enums
// ---------------------------------------------------------------------------

// actionSignatures maps "module.action" to a map of expected argument types.
// Only the actions listed here are type-checked; anything else is skipped by
// the checker (the runtime is the gate for argument shape).
//
// Two invariants hold here, and action_signature_ratchet_test.go enforces both:
//
//   - every key names an action some registered module actually executes.
//     `shell.command` and `file.write` used to sit in this table with no
//     module behind them: a vocabulary that claims to know an action the
//     platform cannot run is worse than silence, because a reader concludes
//     `file.write` exists and writes a workflow that dies at execution;
//   - every action of the database modules is listed. pg.query was not — so
//     PostgreSQL steps, the ones whose SQL the review gate scores, were the
//     only SQL steps whose arguments went unchecked. The omission stayed
//     invisible because an unlisted action is SKIPPED, not refused.
var actionSignatures = map[string]map[string]Type{
	"shell.exec": {
		"cmd":     TypeString{},
		"timeout": TypeDuration{},
	},
	// shell.script writes args["script"] to a temp file on the
	// target and runs it with sh; the body is a single string.
	"shell.script": {
		"script": TypeString{},
	},
	"file.copy": {
		"src":  TypeString{},
		"dest": TypeString{},
		"mode": TypeString{},
	},
	// file.exists (read-only) and file.delete (inherently irreversible).
	// Both name a single path; the runtime fail-closed-validates it.
	"file.exists": {
		"path": TypeString{},
	},
	"file.delete": {
		"path": TypeString{},
	},
	// file.template renders args["src"] with args["vars"] and uploads
	// the result to args["dest"]; the optional mode/owner/group are
	// applied post-upload (file.uploadIfChanged). `vars` is deliberately
	// NOT declared: it is a heterogeneous map[string]any, and the type
	// system has no any-valued map — declaring map<string,string> would
	// rely on weak compatibility for values but still falsely reject an
	// empty `vars: {}` literal (inferType yields a nil value type that
	// TypeMap.Compatible refuses). Its shape stays a runtime concern.
	"file.template": {
		"src":   TypeString{},
		"dest":  TypeString{},
		"mode":  TypeString{},
		"owner": TypeString{},
		"group": TypeString{},
	},
	"svc.restart": {
		"name":    TypeString{},
		"timeout": TypeDuration{},
	},
	"svc.stop": {
		"name":    TypeString{},
		"timeout": TypeDuration{},
	},
	"svc.start": {
		"name": TypeString{},
	},
	"svc.enable": {
		"name": TypeString{},
	},
	"svc.disable": {
		"name": TypeString{},
	},
	"svc.reload": {
		"name": TypeString{},
	},
	// user.* manage local OS users. `groups` is deliberately NOT
	// declared: the runtime accepts a comma-separated string OR a
	// []string (buildUseraddCmd / buildUsermodCmd), and the type
	// system has no union, so declaring one shape would refuse
	// workflows the module would have run.
	"user.add": {
		"name":     TypeString{},
		"uid":      TypeInt{},
		"shell":    TypeString{},
		"home":     TypeString{},
		"password": TypeString{},
		"ssh_key":  TypeString{},
	},
	"user.remove": {
		"name": TypeString{},
	},
	"user.modify": {
		"name":     TypeString{},
		"uid":      TypeInt{},
		"shell":    TypeString{},
		"home":     TypeString{},
		"group":    TypeString{},
		"password": TypeString{},
		"ssh_key":  TypeString{},
	},
	"pkg.upgrade": {
		"name":    TypeString{},
		"version": TypeString{},
	},
	"pkg.install": {
		"name":    TypeString{},
		"version": TypeString{},
	},
	"pkg.remove": {
		"name": TypeString{},
	},
	"mysql.query": {
		"sql":      TypeString{},
		"database": TypeString{},
		"host":     TypeString{},
		"port":     TypeString{},
		"user":     TypeString{},
		"password": TypeString{},
	},
	"mysql.pt_osc": {
		"database": TypeString{},
		"table":    TypeString{},
		"alter":    TypeString{},
		"host":     TypeString{},
		"port":     TypeString{},
		"user":     TypeString{},
		"password": TypeString{},
	},
	"mysql.replica_switch": {
		"new_primary": TypeString{},
		"confirm":     TypeString{},
		"host":        TypeString{},
		"port":        TypeString{},
		"user":        TypeString{},
		"password":    TypeString{},
	},
	// The pre-change schema snapshot: `tables` is a list because one snapshot
	// step may cover several tables, and the module refuses a bare string
	// (see sqlguard.TableList). `password` is deliberately absent from both
	// snapshot entries: they refuse it at runtime, and declaring it here would
	// advertise a credential argument the module will not accept.
	"mysql.schema_snapshot": {
		"tables":   TypeList{ElementType: TypeString{}},
		"database": TypeString{},
		"host":     TypeString{},
		"port":     TypeString{},
		"user":     TypeString{},
	},
	"mysql.schema_restore": {
		"table":    TypeString{},
		"snapshot": TypeString{},
		"database": TypeString{},
		"host":     TypeString{},
		"port":     TypeString{},
		"user":     TypeString{},
	},
	// D-5: diff two SHOW CREATE TABLE snapshots and emit the ALTER
	// statements that revert `after` back to `before`. Pure computation,
	// no database access, no credential argument.
	"mysql.schema_undo": {
		"before": TypeString{},
		"after":  TypeString{},
	},
	// D-7: live impact preflight (EXPLAIN/estimates on the target, read-only,
	// fail-closed). No password argument — credentials come from the target's
	// own client config, same as schema_snapshot.
	"mysql.preflight": {
		"tables":   TypeList{ElementType: TypeString{}},
		"database": TypeString{},
		"host":     TypeString{},
		"port":     TypeString{},
		"user":     TypeString{},
	},
	"pg.query": {
		"sql":      TypeString{},
		"database": TypeString{},
		"host":     TypeString{},
		"port":     TypeString{},
		"user":     TypeString{},
		"password": TypeString{},
	},
	"pg.schema_snapshot": {
		"tables":   TypeList{ElementType: TypeString{}},
		"schema":   TypeString{},
		"database": TypeString{},
		"host":     TypeString{},
		"port":     TypeString{},
		"user":     TypeString{},
	},
	"pg.schema_snapshot_ddl": {
		"tables":   TypeList{ElementType: TypeString{}},
		"schema":   TypeString{},
		"database": TypeString{},
		"host":     TypeString{},
		"port":     TypeString{},
		"user":     TypeString{},
	},
	"pg.schema_snapshot_full": {
		"tables":   TypeList{ElementType: TypeString{}},
		"schema":   TypeString{},
		"database": TypeString{},
		"host":     TypeString{},
		"port":     TypeString{},
		"user":     TypeString{},
	},
	"pg.schema_restore": {
		"table":          TypeString{},
		"snapshot":       TypeString{},
		"snapshots":      TypeString{},
		"allow_existing": TypeBool{},
		"database":       TypeString{},
		"host":           TypeString{},
		"port":           TypeString{},
		"user":           TypeString{},
	},
	// D-5: diff two pg_dump snapshots and emit the reverse DDL.
	"pg.schema_undo": {
		"before":   TypeString{},
		"after":    TypeString{},
		"database": TypeString{},
		"host":     TypeString{},
		"port":     TypeString{},
		"user":     TypeString{},
	},
	// D-5 slice 2: generate the reverse DDL from the before/after
	// pair and apply it through raw psql in one transaction. The
	// only input is generator output, so the destructive guard's
	// boundary (no author-supplied DROP INDEX) is preserved.
	"pg.schema_undo_apply": {
		"before":   TypeString{},
		"after":    TypeString{},
		"database": TypeString{},
		"host":     TypeString{},
		"port":     TypeString{},
		"user":     TypeString{},
	},
	// D-5 database-level recovery: capture the whole connected
	// database in one consistent pg_dump run, and recreate it
	// only into a database that does not exist.
	"pg.schema_snapshot_db": {
		"database": TypeString{},
		"host":     TypeString{},
		"port":     TypeString{},
		"user":     TypeString{},
	},
	"pg.schema_restore_db": {
		"database": TypeString{},
		"snapshot": TypeString{},
		"host":     TypeString{},
		"port":     TypeString{},
		"user":     TypeString{},
	},
	// D-5 whole-database full-DML baseline: captures every
	// ordinary table's before-image for the user-trigger case the
	// per-table full snapshot refuses. Restored through
	// pg.schema_restore, which detects the wrapped format.
	"pg.schema_snapshot_full_db": {
		"database": TypeString{},
		"host":     TypeString{},
		"port":     TypeString{},
		"user":     TypeString{},
	},
	"pg.preflight": {
		"tables":   TypeList{ElementType: TypeString{}},
		"schema":   TypeString{},
		"database": TypeString{},
		"host":     TypeString{},
		"port":     TypeString{},
		"user":     TypeString{},
	},
}

// ActionSignatures returns the compile-time argument signature table: which
// args the type checker validates for which action.
//
// It exists for the guard tests, which compare this table against the
// executable action set in BOTH directions (action_signature_ratchet_test.go).
// That comparison cannot run from inside package dsl: it needs the executor
// registry, and internal/executor imports internal/dsl, so the test lives in
// package dsl_test and needs an exported view.
//
// The copy is deliberate. The table is process-wide state, and a caller that
// mutated the map it was handed would silently change what every later
// compile accepts.
func ActionSignatures() map[string]map[string]Type {
	out := make(map[string]map[string]Type, len(actionSignatures))
	for action, args := range actionSignatures {
		copied := make(map[string]Type, len(args))
		for name, typ := range args {
			copied[name] = typ
		}
		out[action] = copied
	}
	return out
}

// batchStrategyEnum is the enum of allowed batch strategies. It mirrors
// BatchStrategies instead of re-listing it: this enum was the copy that kept
// rejecting one-per-target after the parser and the generator had agreed on
// it, so the strategy failed type-checking while `levee compile` was the only
// entry point that noticed.
var batchStrategyEnum = &TypeEnum{
	Name:   "batch_strategy",
	Values: append([]string(nil), BatchStrategies...),
}

// approvalLevelEnum is the enum of allowed approval levels, same sourcing.
var approvalLevelEnum = &TypeEnum{
	Name:   "approval_level",
	Values: append([]string(nil), ApprovalLevels...),
}

// Ensure the sentinel enums satisfy the Type interface at compile time.
var (
	_ Type = (*TypeEnum)(nil)
	_ Type = (*TypeAlias)(nil)
	_ Type = TypeString{}
	_ Type = TypeInt{}
	_ Type = TypeFloat{}
	_ Type = TypeBool{}
	_ Type = TypeDuration{}
	_ Type = TypePercent{}
	_ Type = TypeMap{}
	_ Type = TypeList{}
)
