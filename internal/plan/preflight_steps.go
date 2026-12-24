package plan

// preflight_steps.go implements the D-7 "mandatory pre-apply preflight"
// decision: an authored mysql.query / pg.query step gets a read-only
// <module>.preflight step immediately before it, derived from the same
// static impact surface the SQL review gate already computed.
//
// The preflight step is a normal PlanStep, not a hidden hook: it is in the
// plan, covered by plan_hash, shown to approvers and recorded with its own
// stdout evidence. Because it precedes the query step in the same target's
// step sequence, a failed preflight aborts the closure before the query is
// dispatched. Authors cannot omit it; the only way to change it is to change
// the plan and re-approve (which is the point).
//
// Tables created or renamed by the same batch are deliberately left out: they
// do not exist before the change, so an EXPLAIN against them would fail a
// legitimate migration. When the static impact is incomplete, no table list
// is invented (the SR-01 warning remains the visible gap).

import (
	"fmt"
	"sort"

	"github.com/nexus/levee/internal/dsl"
	"github.com/nexus/levee/internal/sqlreview"
)

const autoPreflightSuffix = "__levee_preflight"

// injectMandatoryPreflight returns a new step slice with one generated
// preflight step before every reviewable query step that has at least one
// pre-existing affected table. Steps that carry no reviewable SQL (or whose
// only affected tables are created/renamed by the batch) pass through
// unchanged.
func injectMandatoryPreflight(steps []dsl.Step) ([]dsl.Step, error) {
	taken := make(map[string]bool, len(steps)*2)
	for _, s := range steps {
		taken[s.Name] = true
	}
	out := make([]dsl.Step, 0, len(steps)*2)
	for _, step := range steps {
		sql, ok := ReviewableSQL(step.Module, step.Action, step.Args)
		if !ok {
			out = append(out, step)
			continue
		}
		tables, err := preflightTables(step.Module, sql)
		if err != nil {
			return nil, fmt.Errorf("mandatory preflight for step %q: %w", step.Name, err)
		}
		if len(tables) == 0 {
			out = append(out, step)
			continue
		}
		name := step.Name + autoPreflightSuffix
		for taken[name] {
			name += "_"
		}
		taken[name] = true

		args := map[string]any{"tables": tables}
		// Pass through only connection-routing arguments the preflight action
		// accepts. Never copy password: preflight explicitly rejects it and
		// credentials come from the target's client config.
		carry := []string{"database", "host", "port", "user"}
		if step.Module == "pg" {
			carry = append(carry, "schema")
		}
		for _, key := range carry {
			if v, exists := step.Args[key]; exists {
				args[key] = v
			}
		}
		out = append(out, dsl.Step{
			Name:       name,
			Module:     step.Module,
			Action:     "preflight",
			Args:       args,
			Idempotent: true,
			ReadOnly:   true,
		})
		out = append(out, step)
	}
	return out, nil
}

// preflightTables derives the table list for a query step's live preflight
// from the static SQL impact. It refuses to guess when the review engine
// reports an incomplete parse.
func preflightTables(module, batch string) ([]string, error) {
	var res *sqlreview.ReviewResult
	var err error
	if module == "pg" {
		res, err = sqlreview.ReviewPostgres(batch)
	} else {
		res, err = sqlreview.Review(batch)
	}
	if err != nil {
		return nil, err
	}
	if res.Impact.Incomplete {
		return nil, nil
	}
	seen := make(map[string]bool, len(res.Impact.Tables))
	tables := make([]string, 0, len(res.Impact.Tables))
	for _, t := range res.Impact.Tables {
		skip := false
		for _, op := range t.Operations {
			// A table the batch itself creates or renames does not exist under
			// that name before the change; EXPLAIN on it would fail a valid
			// migration. Skip it rather than fabricate a preflight failure.
			if op == "create" || op == "rename" {
				skip = true
				break
			}
		}
		if skip || seen[t.Table] {
			continue
		}
		seen[t.Table] = true
		tables = append(tables, t.Table)
	}
	sort.Strings(tables)
	return tables, nil
}
