package pg

// undo.go generates the reverse DDL that reverts a PostgreSQL
// table from its post-change definition back to its pre-change
// definition. It is the PG half of D-5: pg.schema_snapshot_ddl
// captures the versioned pg_dump baseline and pg.schema_restore
// rebuilds a missing table, but nothing generated the in-place
// reverse ALTERs for a table that still exists.
//
// The generator is pure computation: it touches no database. It
// is fail-closed by design — only the column add/drop, index
// add/drop/redefinition, constraint add/drop/redefinition,
// owned-sequence add/drop, sequence option modification,
// ownership attach/detach/re-point, trigger definition
// add/drop/redefinition and the in-place column
// nullability/default subsets are inverted; anything else
// (column renames, column type changes, trigger function
// add/drop/redefinition, sequence start-value changes,
// partitions, table-level changes, other ALTER/DROP
// statements) is refused, never guessed. A reverse ALTER that silently
// misses a change would leave the table in a state that differs
// from the snapshot — the exact fake success this product exists
// to prevent.

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	pg_query "github.com/sqlc-dev/oliphant"

	"github.com/nexus/levee/internal/executor"
)

// schemaUndo is the pg.schema_undo action: it diffs the
// before and after pg_dump snapshots given in args and
// returns the DDL statements that revert after back to
// before. Pure computation, no database, Changed=false.
func (m *Module) schemaUndo(input executor.ModuleInput) (*executor.ModuleOutput, error) {
	before, err := stringArg(input.Args, "before")
	if err != nil {
		return nil, fmt.Errorf("pg.schema_undo: %w", err)
	}
	after, err := stringArg(input.Args, "after")
	if err != nil {
		return nil, fmt.Errorf("pg.schema_undo: %w", err)
	}
	ddl, err := GeneratePGUndo(before, after)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	for _, d := range ddl {
		b.WriteString(d)
		b.WriteString("\n")
	}
	return &executor.ModuleOutput{ExitCode: 0, Stdout: b.String(), Changed: false}, nil
}

// GeneratePGUndo diffs two pg_dump schema-only outputs (before,
// after) for a single table and returns the DDL statements that
// revert after back to before. Empty when identical.
func GeneratePGUndo(before, after string) ([]string, error) {
	// The stored snapshot payload is the versioned manifest
	// (schema_snapshot_ddl's stdout), not the raw pg_dump
	// text. Extract the DDL from each; a bare DDL string
	// passes through unchanged.
	before = unwrapManifest(before)
	after = unwrapManifest(after)
	beforeStmts, err := dumpStatements(before)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_undo: before snapshot: %w", err)
	}
	afterStmts, err := dumpStatements(after)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_undo: after snapshot: %w", err)
	}

	beforeDump, err := classifyDump(beforeStmts)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_undo: before snapshot: %w", err)
	}
	afterDump, err := classifyDump(afterStmts)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_undo: after snapshot: %w", err)
	}

	if beforeDump.table != afterDump.table {
		return nil, fmt.Errorf("pg.schema_undo: snapshots are for different tables (%q vs %q)", beforeDump.table, afterDump.table)
	}
	table := beforeDump.table

	// A rename must not be inverted as DROP+ADD: the DROP
	// would destroy the renamed column's data, and there is
	// no way to tell a rename from a genuine drop+add of
	// identically-defined columns from the snapshots alone.
	// When a before-only column's definition matches an
	// after-only column's, refuse instead of guessing.
	if err := refuseProbableRename(beforeDump.cols, afterDump.cols); err != nil {
		return nil, err
	}
	if err := refuseFunctionChange(beforeDump.functions, afterDump.functions); err != nil {
		return nil, err
	}
	var ddl []string
	// Removals run in dependency order: a trigger must go
	// before anything that alters the table it fires on, a
	// constraint before the column it sits on, an index
	// before the column it covers, and a column before the
	// sequence it owns.
	addAll(&ddl, dropAddedTriggers(beforeDump.triggers, afterDump.triggers, table))
	addAll(&ddl, dropAddedConstraints(beforeDump.cons, afterDump.cons, table))
	addAll(&ddl, dropAddedIndexes(beforeDump.idx, afterDump.idx))
	addAll(&ddl, dropAddedColumns(beforeDump.cols, afterDump.cols, table))
	addAll(&ddl, dropAddedSequences(beforeDump.seqs, afterDump.seqs, afterDump.owned, afterDump.cols))
	// Shared columns whose definition changed are reverted in
	// place for the safe subset (nullability, default); type
	// and constraint changes are refused.
	reverted, err := revertSharedColumns(table, beforeDump.cols, afterDump.cols)
	if err != nil {
		return nil, err
	}
	addAll(&ddl, reverted)
	// Recreations run in the reverse dependency order:
	// sequences before the columns that default to them,
	// columns before the constraints and indexes that use
	// them, triggers last (they fire on the rebuilt table),
	// ownership attachment last of all.
	created, err := recreateDroppedSequences(beforeDump.seqs, afterDump.seqs)
	if err != nil {
		return nil, err
	}
	addAll(&ddl, created)
	addAll(&ddl, addDroppedColumns(beforeDump.cols, afterDump.cols, table))
	addAll(&ddl, addDroppedConstraints(beforeDump.cons, afterDump.cons))
	recreated := recreateDroppedIndexes(beforeDump.idx, afterDump.idx)
	addAll(&ddl, recreated)
	recreatedTriggers, err := recreateDroppedTriggers(beforeDump.triggers, afterDump.triggers, beforeDump.functions, afterDump.functions)
	if err != nil {
		return nil, err
	}
	addAll(&ddl, recreatedTriggers)
	defaulted, err := diffDefaults(table, beforeDump.defaults, afterDump.defaults, afterDump.cols)
	if err != nil {
		return nil, err
	}
	addAll(&ddl, defaulted)
	owned, err := diffOwnership(beforeDump.owned, afterDump.owned, beforeDump.seqs)
	if err != nil {
		return nil, err
	}
	addAll(&ddl, owned)
	return ddl, nil
}

func addAll(dst *[]string, src []string) {
	*dst = append(*dst, src...)
}

// dropAddedConstraints emits DROP for constraints present
// only in after, and for constraints present in both but
// redefined (the after definition is dropped so the before
// definition can be re-added in the recreation phase).
func dropAddedConstraints(before, after map[string]string, table string) []string {
	var ddl []string
	for name, stmt := range after {
		beforeStmt, ok := before[name]
		if !ok {
			ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s DROP CONSTRAINT %s;", table, name))
			continue
		}
		if normalizeDumpText(beforeStmt) != normalizeDumpText(stmt) {
			ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s DROP CONSTRAINT %s;", table, name))
		}
	}
	return ddl
}

// dropAddedIndexes emits DROP for indexes present
// only in after, and for indexes present in both but
// redefined (the after definition is dropped so the
// before definition can be re-created in the recreation
// phase).
func dropAddedIndexes(before, after map[string]string) []string {
	var ddl []string
	for name, stmt := range after {
		if _, ok := before[name]; !ok {
			ddl = append(ddl, fmt.Sprintf("DROP INDEX %s;", indexName(stmt)))
			continue
		}
		if normalizeDumpText(before[name]) != normalizeDumpText(stmt) {
			ddl = append(ddl, fmt.Sprintf("DROP INDEX %s;", indexName(stmt)))
		}
	}
	return ddl
}

// dropAddedColumns emits DROP COLUMN for columns present
// only in after.
func dropAddedColumns(before, after map[string]string, table string) []string {
	var ddl []string
	for name := range after {
		if _, ok := before[name]; !ok {
			ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s;", table, name))
		}
	}
	return ddl
}

// dropAddedSequences emits DROP SEQUENCE for sequences
// present only in after, skipping sequences owned by a
// column the change added: dropping that column already
// cascades the owned sequence away.
func dropAddedSequences(beforeSeqs, afterSeqs, afterOwned map[string]string, afterCols map[string]string) []string {
	var ddl []string
	for name := range afterSeqs {
		if _, ok := beforeSeqs[name]; ok {
			continue
		}
		if owner, owned := afterOwned[name]; owned {
			if col := ownedByColumn(owner); col != "" {
				if _, colAdded := afterCols[col]; colAdded {
					continue
				}
			}
		}
		ddl = append(ddl, fmt.Sprintf("DROP SEQUENCE %s;", name))
	}
	return ddl
}

// revertSharedColumns reverts in place the shared columns
// whose definition changed, for the safe subset (nullability,
// default); type and constraint changes are refused.
func revertSharedColumns(table string, beforeCols, afterCols map[string]string) ([]string, error) {
	var ddl []string
	for name, def := range beforeCols {
		afterDef, ok := afterCols[name]
		if !ok {
			continue
		}
		if normalizeDumpText(def) == normalizeDumpText(afterDef) {
			continue
		}
		beforeSpec, err := parseColumnDef(def)
		if err != nil {
			return nil, fmt.Errorf("pg.schema_undo: column %q: %w", name, err)
		}
		afterSpec, err := parseColumnDef(afterDef)
		if err != nil {
			return nil, fmt.Errorf("pg.schema_undo: column %q: %w", name, err)
		}
		rev, err := columnReverseDDL(table, beforeSpec, afterSpec)
		if err != nil {
			return nil, fmt.Errorf("pg.schema_undo: column %q definition changed: %w", name, err)
		}
		ddl = append(ddl, rev...)
	}
	return ddl, nil
}

// recreateDroppedSequences emits CREATE for sequences
// present only in before, with the before statement,
// and an ALTER SEQUENCE restoring the before options
// for a sequence present in both whose options changed.
// A redefinition outside the reversible option subset
// is refused.
func recreateDroppedSequences(beforeSeqs, afterSeqs map[string]string) ([]string, error) {
	var ddl []string
	for name, stmt := range beforeSeqs {
		afterStmt, ok := afterSeqs[name]
		if !ok {
			ddl = append(ddl, ensureTerm(stmt))
			continue
		}
		if normalizeDumpText(stmt) == normalizeDumpText(afterStmt) {
			continue
		}
		alter, err := sequenceOptionReverse(name, stmt, afterStmt)
		if err != nil {
			return nil, err
		}
		if alter != "" {
			ddl = append(ddl, alter)
		}
	}
	return ddl, nil
}

// invertibleSequenceOptions are the sequence options an
// ALTER SEQUENCE can restore without touching the
// sequence's current value. START WITH is excluded: the
// snapshots record the start value, not the current
// position, so restoring it would not restore the value
// the change left behind.
var invertibleSequenceOptions = []string{"increment", "minvalue", "maxvalue", "cache", "cycle"}

// sequenceOptionReverse builds the ALTER SEQUENCE that
// restores the before options for a sequence whose
// CREATE SEQUENCE options changed. It refuses when the
// change touches START WITH, when an option is explicit
// in only one snapshot (the other's effective value is
// an engine default the generator cannot reconstruct),
// or when it cannot parse an option — rather than guess.
func sequenceOptionReverse(name, beforeStmt, afterStmt string) (string, error) {
	before, err := parseSequenceOptions(beforeStmt)
	if err != nil {
		return "", fmt.Errorf("pg.schema_undo: sequence %q: %w", name, err)
	}
	after, err := parseSequenceOptions(afterStmt)
	if err != nil {
		return "", fmt.Errorf("pg.schema_undo: sequence %q: %w", name, err)
	}
	var parts []string
	for _, opt := range invertibleSequenceOptions {
		bv, bok := before[opt]
		av, aok := after[opt]
		if bok != aok {
			return "", refuseSequenceOption(name, opt, bv, av)
		}
		if bok && bv != av {
			parts = append(parts, bv)
		}
	}
	// Options the generator cannot invert must be
	// unchanged; a difference is a refusal, not a guess.
	for _, opt := range sequenceRefusedOptions {
		bv, bok := before[opt]
		av, aok := after[opt]
		if bok != aok || (bok && bv != av) {
			return "", refuseSequenceOption(name, opt, bv, av)
		}
	}
	if len(parts) == 0 {
		return "", fmt.Errorf("pg.schema_undo: sequence %q changed outside the reversible option subset; sequence redefinition is not in the safe subset — author the undo manually", name)
	}
	return fmt.Sprintf("ALTER SEQUENCE %s %s;", name, strings.Join(parts, " ")), nil
}

// sequenceRefusedOptions are parsed but never inverted:
// START WITH changes the recorded start, not the current
// value, and OWNED BY is handled by the ownership diff.
var sequenceRefusedOptions = []string{"start", "owned_by"}

func refuseSequenceOption(name, opt, before, after string) error {
	return fmt.Errorf("pg.schema_undo: sequence %q option %q changed (%q -> %q); sequence option redefinition is not in the safe subset — author the undo manually", name, opt, before, after)
}

// parseSequenceOptions extracts the option clauses from
// a pg_dump CREATE SEQUENCE statement, keyed by a
// normalized option name. Each value is the canonical
// clause text (e.g. "INCREMENT BY 1", "NO MINVALUE",
// "CYCLE") so the inverse can reuse it verbatim. It
// reports an error on any option it cannot read, which
// the caller turns into a refusal.
func parseSequenceOptions(stmt string) (map[string]string, error) {
	stmt = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(stmt), ";"))
	fields := strings.Fields(stmt)
	// Skip "CREATE SEQUENCE <name>".
	i := 0
	if i < len(fields) && strings.EqualFold(fields[i], "CREATE") {
		i++
	}
	if i < len(fields) && strings.EqualFold(fields[i], "SEQUENCE") {
		i++
	}
	if i < len(fields) {
		i++ // the sequence name
	}
	opts := map[string]string{}
	for i < len(fields) {
		w := strings.ToUpper(fields[i])
		switch w {
		case "START":
			if i+2 >= len(fields) || !strings.EqualFold(fields[i+1], "WITH") {
				return nil, fmt.Errorf("unreadable START option")
			}
			opts["start"] = "START WITH " + fields[i+2]
			i += 3
		case "INCREMENT":
			if i+2 >= len(fields) || !strings.EqualFold(fields[i+1], "BY") {
				return nil, fmt.Errorf("unreadable INCREMENT option")
			}
			opts["increment"] = "INCREMENT BY " + fields[i+2]
			i += 3
		case "MINVALUE":
			if i+1 >= len(fields) {
				return nil, fmt.Errorf("unreadable MINVALUE option")
			}
			opts["minvalue"] = "MINVALUE " + fields[i+1]
			i += 2
		case "MAXVALUE":
			if i+1 >= len(fields) {
				return nil, fmt.Errorf("unreadable MAXVALUE option")
			}
			opts["maxvalue"] = "MAXVALUE " + fields[i+1]
			i += 2
		case "CACHE":
			if i+1 >= len(fields) {
				return nil, fmt.Errorf("unreadable CACHE option")
			}
			opts["cache"] = "CACHE " + fields[i+1]
			i += 2
		case "CYCLE":
			opts["cycle"] = "CYCLE"
			i++
		case "NO":
			if i+1 >= len(fields) {
				return nil, fmt.Errorf("unreadable NO option")
			}
			switch strings.ToUpper(fields[i+1]) {
			case "MINVALUE":
				opts["minvalue"] = "NO MINVALUE"
			case "MAXVALUE":
				opts["maxvalue"] = "NO MAXVALUE"
			case "CYCLE":
				opts["cycle"] = "NO CYCLE"
			default:
				return nil, fmt.Errorf("unreadable NO %s option", fields[i+1])
			}
			i += 2
		case "OWNED":
			return nil, fmt.Errorf("owned_by option is handled by the ownership diff")
		default:
			return nil, fmt.Errorf("unrecognized sequence option %q", fields[i])
		}
	}
	return opts, nil
}

// addDroppedColumns emits ADD COLUMN for columns present
// only in before, with the before definition.
func addDroppedColumns(beforeCols, afterCols map[string]string, table string) []string {
	var ddl []string
	for name, def := range beforeCols {
		if _, ok := afterCols[name]; !ok {
			ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s;", table, def))
		}
	}
	return ddl
}

// addDroppedConstraints emits ADD CONSTRAINT for constraints
// present only in before, and for constraints present in
// both but redefined, in both cases with the before statement.
func addDroppedConstraints(beforeCons, afterCons map[string]string) []string {
	var ddl []string
	for name, stmt := range beforeCons {
		afterStmt, ok := afterCons[name]
		if ok && normalizeDumpText(stmt) == normalizeDumpText(afterStmt) {
			continue
		}
		ddl = append(ddl, ensureTerm(stmt))
	}
	return ddl
}

// recreateDroppedIndexes emits CREATE INDEX for indexes
// present only in before and for redefined indexes, with
// the before statement. A redefined index was already
// dropped in the removal phase, so re-creating the before
// definition restores it exactly.
func recreateDroppedIndexes(beforeIdx, afterIdx map[string]string) []string {
	var ddl []string
	for name, stmt := range beforeIdx {
		afterStmt, ok := afterIdx[name]
		if ok && normalizeDumpText(stmt) == normalizeDumpText(afterStmt) {
			continue
		}
		ddl = append(ddl, ensureTerm(stmt))
	}
	return ddl
}

// dropAddedTriggers emits DROP TRIGGER for triggers
// present only in after, and for triggers present in
// both but redefined (the after definition is dropped so
// the before definition can be re-created in the
// recreation phase).
func dropAddedTriggers(before, after map[string]string, table string) []string {
	var ddl []string
	for name, stmt := range after {
		if _, ok := before[name]; !ok {
			ddl = append(ddl, fmt.Sprintf("DROP TRIGGER %s ON %s;", name, table))
			continue
		}
		if normalizeDumpText(before[name]) != normalizeDumpText(stmt) {
			ddl = append(ddl, fmt.Sprintf("DROP TRIGGER %s ON %s;", name, table))
		}
	}
	return ddl
}

// recreateDroppedTriggers emits the before CREATE TRIGGER
// statement for triggers present only in before and for
// redefined triggers. Recreating a trigger fires EXECUTE
// FUNCTION at apply time, so its trigger function must
// already exist in the after state with an unchanged
// definition; the generator never emits CREATE/DROP
// FUNCTION, so a function the change added, dropped or
// redefined makes the trigger recreation refused rather
// than guessed.
func recreateDroppedTriggers(before, after, beforeFuncs, afterFuncs map[string]string) ([]string, error) {
	var ddl []string
	for name, stmt := range before {
		afterStmt, ok := after[name]
		if ok && normalizeDumpText(stmt) == normalizeDumpText(afterStmt) {
			continue
		}
		funcName := triggerFuncName(stmt)
		if err := requireTriggerFunction(name, funcName, beforeFuncs, afterFuncs); err != nil {
			return nil, err
		}
		ddl = append(ddl, ensureTerm(stmt))
	}
	return ddl, nil
}

// requireTriggerFunction verifies the trigger function
// the named trigger executes is present in the after
// snapshot with the same definition it had in before, so
// the recreated trigger fires the function the snapshot
// recorded. It refuses when the function is missing from
// after (its DROP is not inverted), when it is missing from
// before (the trigger references a function the snapshot
// never recorded), or when its definition changed (the
// recreation would fire a different function).
func requireTriggerFunction(trigger, funcName string, beforeFuncs, afterFuncs map[string]string) error {
	if funcName == "" {
		return fmt.Errorf("pg.schema_undo: trigger %q: cannot determine the trigger function it executes; trigger recreation is not in the safe subset — author the undo manually", trigger)
	}
	beforeFn, beforeOK := beforeFuncs[funcName]
	afterFn, afterOK := afterFuncs[funcName]
	if !beforeOK {
		return fmt.Errorf("pg.schema_undo: trigger %q executes function %q, which the before snapshot never records; trigger recreation is not in the safe subset — author the undo manually", trigger, funcName)
	}
	if !afterOK {
		return fmt.Errorf("pg.schema_undo: trigger %q executes function %q, which the change dropped; recreating the trigger requires CREATE FUNCTION, which is outside the safe subset — author the undo manually", trigger, funcName)
	}
	if normalizeDumpText(beforeFn) != normalizeDumpText(afterFn) {
		return fmt.Errorf("pg.schema_undo: trigger %q executes function %q, whose definition the change modified; trigger function redefinition is not in the safe subset — author the undo manually", trigger, funcName)
	}
	return nil
}

// triggerFuncName extracts the function a CREATE TRIGGER
// statement executes: the identifier list after the
// EXECUTE FUNCTION / EXECUTE PROCEDURE keyword, without
// its argument parenthesis.
func triggerFuncName(triggerStmt string) string {
	fields := strings.Fields(triggerStmt)
	for i, f := range fields {
		upper := strings.ToUpper(f)
		if upper != "FUNCTION" && upper != "PROCEDURE" {
			continue
		}
		if i == 0 || strings.ToUpper(fields[i-1]) != "EXECUTE" {
			continue
		}
		if i+1 >= len(fields) {
			return ""
		}
		name := fields[i+1]
		if idx := strings.Index(name, "("); idx >= 0 {
			name = name[:idx]
		}
		name = strings.TrimSuffix(name, ";")
		return strings.Trim(name, `"`)
	}
	return ""
}

// qualifiedFuncName joins a function name's identifier
// parts with dots, e.g. [public, my_func] -> public.my_func.
func qualifiedFuncName(nodes []*pg_query.Node) string {
	var parts []string
	for _, n := range nodes {
		s := n.GetString_()
		if s == nil {
			return ""
		}
		parts = append(parts, s.GetSval())
	}
	return strings.Join(parts, ".")
}

// diffDefaults re-attaches defaults removed by the change
// and drops defaults added by it. pg_dump emits a serial
// column's default as its own SET DEFAULT statement, so a
// default removed by the change is re-attached with the
// before statement (after the column exists); a default
// added by the change is dropped, unless its column is being
// dropped too — the DROP COLUMN already removed it. A
// redefined default is reverted by re-applying the before
// SET DEFAULT statement, which overwrites the after value.
func diffDefaults(table string, beforeDefaults, afterDefaults, afterCols map[string]string) ([]string, error) {
	var ddl []string
	for name, stmt := range beforeDefaults {
		if afterStmt, ok := afterDefaults[name]; ok {
			if normalizeDumpText(stmt) == normalizeDumpText(afterStmt) {
				continue
			}
		}
		ddl = append(ddl, ensureTerm(stmt))
	}
	for name := range afterDefaults {
		if _, ok := beforeDefaults[name]; ok {
			continue
		}
		if _, afterOnly := afterCols[name]; afterOnly {
			continue
		}
		ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s DROP DEFAULT;", table, name))
	}
	return ddl, nil
}

// diffOwnership re-attaches ownership detached by the change,
// detaches ownership attached by it, and re-points a re-pointed
// ownership back to the before target by re-applying the before
// OWNED BY statement.
func diffOwnership(beforeOwned, afterOwned, beforeSeqs map[string]string) ([]string, error) {
	var ddl []string
	for name, stmt := range beforeOwned {
		afterStmt, ok := afterOwned[name]
		if ok && normalizeDumpText(stmt) == normalizeDumpText(afterStmt) {
			continue
		}
		ddl = append(ddl, ensureTerm(stmt))
	}
	for name := range afterOwned {
		if _, ok := beforeOwned[name]; ok {
			continue
		}
		if _, ok := beforeSeqs[name]; !ok {
			continue
		}
		ddl = append(ddl, fmt.Sprintf("ALTER SEQUENCE %s OWNED BY NONE;", name))
	}
	return ddl, nil
}

// dumpStatements parses a pg_dump batch into its statement texts,
// classified by AST node type. It refuses anything the parser
// cannot fully read.
func dumpStatements(dump string) ([]dumpStmt, error) {
	normalized, err := normalizePgDumpMeta(dump)
	if err != nil {
		return nil, err
	}
	tree, err := pg_query.Parse(normalized)
	if err != nil {
		return nil, fmt.Errorf("snapshot DDL is not fully readable PostgreSQL: %w", err)
	}
	var out []dumpStmt
	for _, raw := range tree.GetStmts() {
		text, err := rawStatementText(normalized, raw)
		if err != nil {
			return nil, err
		}
		out = append(out, dumpStmt{text: text, node: raw.GetStmt().GetNode()})
	}
	return out, nil
}

type dumpStmt struct {
	text string
	node interface{}
}

// classifiedDump is one snapshot's classification: the
// captured table's name and, keyed by object name, its
// column definitions, indexes, named constraints, owned
// sequences, sequence ownership attachments, column-level
// SET DEFAULT statements, trigger definitions and trigger
// function definitions.
type classifiedDump struct {
	table     string
	cols      map[string]string
	idx       map[string]string
	cons      map[string]string
	seqs      map[string]string
	owned     map[string]string
	defaults  map[string]string
	triggers  map[string]string
	functions map[string]string
}

// classifyDump splits a snapshot's statements into the table
// name, its column definitions, its indexes, its named
// constraints, its owned sequences, the sequence ownership
// attachments, the column-level SET DEFAULT statements
// (pg_dump emits a serial column's default separately), its
// trigger definitions and its trigger function definitions.
// Anything outside CREATE TABLE / CREATE INDEX / UNIQUE
// INDEX / CREATE SEQUENCE / ALTER TABLE ADD CONSTRAINT /
// ALTER TABLE ALTER COLUMN SET DEFAULT / ALTER SEQUENCE
// OWNED BY / CREATE TRIGGER / CREATE FUNCTION / the pg_dump
// SET guards is refused.
func classifyDump(stmts []dumpStmt) (classifiedDump, error) {
	out := classifiedDump{
		cols:      map[string]string{},
		idx:       map[string]string{},
		cons:      map[string]string{},
		seqs:      map[string]string{},
		owned:     map[string]string{},
		defaults:  map[string]string{},
		triggers:  map[string]string{},
		functions: map[string]string{},
	}
	for _, s := range stmts {
		switch node := s.node.(type) {
		case *pg_query.Node_VariableSetStmt:
			// pg_dump's search_path guard; ignore.
			continue
		case *pg_query.Node_SelectStmt:
			// pg_dump's set_config guard; ignore.
			continue
		case *pg_query.Node_CreateStmt:
			if err := classifyCreateTable(node, s.text, &out.table, out.cols, out.cons); err != nil {
				return out, err
			}
		case *pg_query.Node_IndexStmt:
			name := node.IndexStmt.Idxname
			if name == "" {
				return out, fmt.Errorf("snapshot contains an unnamed index")
			}
			out.idx[name] = s.text
		case *pg_query.Node_CreateSeqStmt:
			name := qualifiedName(node.CreateSeqStmt.GetSequence())
			if name == "" {
				return out, fmt.Errorf("snapshot contains an unnamed sequence")
			}
			out.seqs[name] = s.text
		case *pg_query.Node_AlterTableStmt:
			if err := classifyAlterTable(node, s.text, out.table, out.cons, out.defaults); err != nil {
				return out, err
			}
		case *pg_query.Node_AlterSeqStmt:
			name := qualifiedName(node.AlterSeqStmt.GetSequence())
			if name == "" {
				return out, fmt.Errorf("snapshot contains an unnamed sequence")
			}
			opts := node.AlterSeqStmt.GetOptions()
			if len(opts) != 1 {
				return out, fmt.Errorf("snapshot contains an ALTER SEQUENCE on %q outside the safe undo subset", name)
			}
			de := opts[0].GetDefElem()
			if de == nil || de.GetDefname() != "owned_by" {
				return out, fmt.Errorf("snapshot contains an ALTER SEQUENCE option on %q outside the safe undo subset", name)
			}
			out.owned[name] = s.text
		case *pg_query.Node_CreateTrigStmt:
			if node.CreateTrigStmt.GetIsconstraint() {
				return out, fmt.Errorf("snapshot contains a constraint trigger; constraint triggers are outside the safe undo subset")
			}
			name := node.CreateTrigStmt.GetTrigname()
			if name == "" {
				return out, fmt.Errorf("snapshot contains an unnamed trigger")
			}
			out.triggers[name] = s.text
		case *pg_query.Node_CreateFunctionStmt:
			name := qualifiedFuncName(node.CreateFunctionStmt.GetFuncname())
			if name == "" {
				return out, fmt.Errorf("snapshot contains an unnamed function")
			}
			out.functions[name] = s.text
		default:
			return out, fmt.Errorf("snapshot contains a statement outside the safe undo subset (%T); author the undo manually", s.node)
		}
	}
	if out.table == "" {
		return out, fmt.Errorf("snapshot contains no CREATE TABLE")
	}
	return out, nil
}

// classifyCreateTable records the table's columns and its
// inline table constraints from a CREATE TABLE statement.
// pg_dump inlines CHECK (and other table) constraints into
// the CREATE TABLE body, so they are recorded by name so
// the diff can invert their add/drop like the ALTER TABLE
// form.
func classifyCreateTable(node *pg_query.Node_CreateStmt, text string, table *string, cols, cons map[string]string) error {
	if *table != "" {
		return fmt.Errorf("snapshot contains more than one CREATE TABLE")
	}
	if node.CreateStmt.GetPartspec() != nil || node.CreateStmt.GetPartbound() != nil {
		return fmt.Errorf("snapshot contains a partitioned table; partitions are outside the safe undo subset — author the undo manually")
	}
	*table = qualifiedName(node.CreateStmt.Relation)
	for _, elt := range node.CreateStmt.TableElts {
		cd := elt.GetColumnDef()
		if cd != nil {
			cols[cd.Colname] = columnDefText(text, cd.Colname)
			continue
		}
		item := elt.GetConstraint()
		if item == nil {
			return fmt.Errorf("snapshot contains an unreadable table element on %q", *table)
		}
		name := item.GetConname()
		if name == "" {
			return fmt.Errorf("snapshot contains an unnamed table constraint on %q", *table)
		}
		body := constraintBodyText(text, name)
		if body == "" {
			return fmt.Errorf("snapshot contains an unreadable table constraint %q on %q", name, *table)
		}
		cons[name] = "ALTER TABLE ONLY " + *table + " ADD " + body + ";"
	}
	return nil
}

// classifyAlterTable records an ALTER TABLE statement on
// the captured table: only ADD CONSTRAINT and ALTER COLUMN
// SET DEFAULT are in the safe undo subset.
func classifyAlterTable(node *pg_query.Node_AlterTableStmt, text, table string, cons, defaults map[string]string) error {
	rel := qualifiedName(node.AlterTableStmt.GetRelation())
	if rel != table {
		return fmt.Errorf("snapshot alters relation %q outside the captured table %q", rel, table)
	}
	cmds := node.AlterTableStmt.GetCmds()
	if len(cmds) != 1 {
		return fmt.Errorf("snapshot contains a compound ALTER TABLE on %q", table)
	}
	cmd := cmds[0].GetAlterTableCmd()
	if cmd == nil {
		return fmt.Errorf("snapshot contains an unreadable ALTER TABLE command on %q", table)
	}
	switch cmd.GetSubtype().String() {
	case "AT_AddConstraint":
		name := cmd.GetDef().GetConstraint().GetConname()
		if name == "" {
			return fmt.Errorf("snapshot contains an unnamed constraint on %q", table)
		}
		cons[name] = text
	case "AT_ColumnDefault":
		name := cmd.GetName()
		if name == "" {
			return fmt.Errorf("snapshot contains an unnamed column default on %q", table)
		}
		defaults[name] = text
	default:
		return fmt.Errorf("snapshot contains an ALTER TABLE command outside the safe undo subset (%s)", cmd.GetSubtype().String())
	}
	return nil
}

// columnDefText extracts one column's definition text from the
// CREATE TABLE body. The body sits between the first '(' and the
// matching ')', and columns are separated at the top level.
func columnDefText(createText, column string) string {
	start := strings.Index(createText, "(")
	end := lastMatchingParen(createText)
	if start < 0 || end <= start {
		return ""
	}
	body := createText[start+1 : end]
	for _, part := range splitTopLevel(body) {
		trimmed := strings.TrimSpace(part)
		// The column definition keeps its own name: an ADD
		// COLUMN needs the full "name type constraints" text.
		if strings.HasPrefix(trimmed, column+" ") || trimmed == column {
			return strings.TrimSuffix(trimmed, ",")
		}
	}
	return ""
}

// constraintBodyText extracts one inline table
// constraint's text from a CREATE TABLE body: the
// "CONSTRAINT name ..." part, without the trailing
// comma.
func constraintBodyText(createText, name string) string {
	start := strings.Index(createText, "(")
	end := lastMatchingParen(createText)
	if start < 0 || end <= start {
		return ""
	}
	for _, part := range splitTopLevel(createText[start+1 : end]) {
		trimmed := strings.TrimSpace(part)
		trimmed = strings.TrimSuffix(trimmed, ",")
		fields := strings.Fields(trimmed)
		if len(fields) < 2 {
			continue
		}
		if strings.ToUpper(fields[0]) == "CONSTRAINT" && strings.Trim(fields[1], `"`) == name {
			return trimmed
		}
	}
	return ""
}

// columnSpec is the structured form of one column
// definition: its type, nullability, default expression,
// and every remaining constraint. Only nullability and
// default are in the reversible subset; type and the
// "other" constraint text are compared and refused on
// change.
type columnSpec struct {
	name        string
	typeText    string
	notNull     bool
	defaultText string
	otherText   string
}

// constraintKeywords are the top-level words that end a
// column's type and begin a constraint clause (or the
// DEFAULT expression's end).
var constraintKeywords = map[string]bool{
	"NOT": true, "NULL": true, "DEFAULT": true,
	"PRIMARY": true, "UNIQUE": true, "CHECK": true,
	"REFERENCES": true, "CONSTRAINT": true, "COLLATE": true,
	"GENERATED": true, "IDENTITY": true,
}

// parseColumnDef splits a single column-definition text
// (as it appears inside a pg_dump CREATE TABLE body,
// without the trailing comma) into its structured parts.
// It is a token scan, not a full grammar: the type is the
// run of tokens before the first constraint keyword, and
// anything after nullability/default that this parser does
// not name lands in otherText so a change there is refused
// rather than mis-inverted.
func parseColumnDef(def string) (columnSpec, error) {
	tokens := splitDefTokens(def)
	if len(tokens) == 0 {
		return columnSpec{}, fmt.Errorf("empty column definition")
	}
	spec := columnSpec{name: tokens[0]}
	i := 1
	for i < len(tokens) && !constraintKeywords[strings.ToUpper(tokens[i])] {
		spec.typeText += tokens[i] + " "
		i++
	}
	spec.typeText = normalizeDumpText(spec.typeText)
	var other []string
	for i < len(tokens) {
		switch strings.ToUpper(tokens[i]) {
		case "NOT":
			if i+1 < len(tokens) && strings.ToUpper(tokens[i+1]) == "NULL" {
				spec.notNull = true
				i += 2
				continue
			}
			other = append(other, tokens[i:]...)
			i = len(tokens)
		case "NULL":
			spec.notNull = false
			i++
		case "DEFAULT":
			i++
			var expr []string
			if i < len(tokens) {
				expr = append(expr, tokens[i])
				i++
			}
			for i < len(tokens) && !constraintKeywords[strings.ToUpper(tokens[i])] {
				expr = append(expr, tokens[i])
				i++
			}
			spec.defaultText = normalizeDumpText(strings.Join(expr, " "))
		case "COLLATE":
			other = append(other, tokens[i])
			i++
			if i < len(tokens) {
				other = append(other, tokens[i])
				i++
			}
		default:
			other = append(other, tokens[i:]...)
			i = len(tokens)
		}
	}
	spec.otherText = normalizeDumpText(strings.Join(other, " "))
	return spec, nil
}

// splitDefTokens splits a column-definition body into
// top-level whitespace-separated tokens, keeping quoted
// strings/identifiers and parenthesized groups intact so
// a DEFAULT expression such as (now() + interval '1 day')
// stays one unit.
func splitDefTokens(s string) []string {
	var out []string
	var cur strings.Builder
	depth := 0
	inStr := false
	inIdent := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inStr:
			cur.WriteByte(c)
			if c == '\'' {
				inStr = false
			}
		case inIdent:
			cur.WriteByte(c)
			if c == '"' {
				inIdent = false
			}
		case c == '\'':
			inStr = true
			cur.WriteByte(c)
		case c == '"':
			inIdent = true
			cur.WriteByte(c)
		case c == '(':
			depth++
			cur.WriteByte(c)
		case c == ')':
			depth--
			cur.WriteByte(c)
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if depth == 0 {
				if cur.Len() > 0 {
					out = append(out, cur.String())
					cur.Reset()
				}
			} else {
				cur.WriteByte(c)
			}
		default:
			cur.WriteByte(c)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

// columnReverseDDL returns the ALTER statements that revert
// a shared column from its after definition back to its
// before definition. Only nullability and default changes
// are inverted; a type change or any other constraint
// change is refused so a lossy or table-rewriting reversal
// is never guessed.
func columnReverseDDL(table string, before, after columnSpec) ([]string, error) {
	if before.typeText != after.typeText {
		return nil, fmt.Errorf("column %q type changed (%q -> %q); type inversion is not in the safe subset — author the undo manually", before.name, before.typeText, after.typeText)
	}
	if before.otherText != after.otherText {
		return nil, fmt.Errorf("column %q constraint changed (%q -> %q); constraint inversion is not in the safe subset — author the undo manually", before.name, before.otherText, after.otherText)
	}
	var ddl []string
	// Default first, then nullability; fixed order keeps
	// output deterministic.
	if before.defaultText != after.defaultText {
		if before.defaultText == "" {
			ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s DROP DEFAULT;", table, before.name))
		} else {
			ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET DEFAULT %s;", table, before.name, before.defaultText))
		}
	}
	if before.notNull != after.notNull {
		if before.notNull {
			ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET NOT NULL;", table, before.name))
		} else {
			ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s DROP NOT NULL;", table, before.name))
		}
	}
	return ddl, nil
}

// refuseProbableRename reports an error when a before-only
// column's definition matches an after-only column's, which
// is the signature of a column rename. Inverting a rename as
// DROP (new name) + ADD (old name) would destroy the renamed
// column's data, so the generator refuses instead of guessing.
func refuseProbableRename(beforeCols, afterCols map[string]string) error {
	var beforeOnly, afterOnly []string
	for name := range beforeCols {
		if _, ok := afterCols[name]; !ok {
			beforeOnly = append(beforeOnly, name)
		}
	}
	for name := range afterCols {
		if _, ok := beforeCols[name]; !ok {
			afterOnly = append(afterOnly, name)
		}
	}
	for _, b := range beforeOnly {
		bSpec, err := parseColumnDef(beforeCols[b])
		if err != nil {
			return fmt.Errorf("pg.schema_undo: column %q: %w", b, err)
		}
		for _, a := range afterOnly {
			aSpec, err := parseColumnDef(afterCols[a])
			if err != nil {
				return fmt.Errorf("pg.schema_undo: column %q: %w", a, err)
			}
			if columnSignature(bSpec) == columnSignature(aSpec) {
				return fmt.Errorf("pg.schema_undo: probable column rename %q -> %q (identical definition, different name); rename inversion is not in the safe subset — author the undo manually", b, a)
			}
		}
	}
	return nil
}

// columnSignature is the name-independent part of a column
// definition: a rename preserves type, nullability, default
// and every other constraint, so two columns that differ only
// in name share a signature.
func columnSignature(spec columnSpec) string {
	return spec.typeText + "\x00" + spec.otherText + "\x00" +
		strconv.FormatBool(spec.notNull) + "\x00" + spec.defaultText
}

// refuseFunctionChange refuses the undo when any captured
// trigger function was added, dropped or redefined by the
// change. The generator never emits CREATE/DROP FUNCTION,
// so a function change is not invertible: an undo that
// returned silently would leave the function in its after
// state — a fake success. Refuse rather than guess.
func refuseFunctionChange(beforeFuncs, afterFuncs map[string]string) error {
	for name, stmt := range beforeFuncs {
		afterStmt, ok := afterFuncs[name]
		if !ok {
			return fmt.Errorf("pg.schema_undo: trigger function %q was dropped by the change; restoring it requires CREATE FUNCTION, which is outside the safe subset — author the undo manually", name)
		}
		if normalizeDumpText(stmt) != normalizeDumpText(afterStmt) {
			return fmt.Errorf("pg.schema_undo: trigger function %q changed; trigger function redefinition is not in the safe subset — author the undo manually", name)
		}
	}
	for name := range afterFuncs {
		if _, ok := beforeFuncs[name]; !ok {
			return fmt.Errorf("pg.schema_undo: trigger function %q was added by the change; dropping it is outside the safe subset — author the undo manually", name)
		}
	}
	return nil
}

// lastMatchingParen returns the index of the ')' matching the
// first '(' in s, respecting quotes.
func lastMatchingParen(s string) int {
	depth := 0
	inStr := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if c == '\'' {
				inStr = false
			}
			continue
		}
		switch c {
		case '\'':
			inStr = true
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// splitTopLevel splits on commas that are not nested in
// parentheses or quotes.
func splitTopLevel(s string) []string {
	var out []string
	depth := 0
	inStr := false
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if c == '\'' {
				inStr = false
			}
			continue
		}
		switch c {
		case '\'':
			inStr = true
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, s[start:])
	return out
}

// ownedByColumn extracts the column an ALTER SEQUENCE
// ... OWNED BY schema.table.column statement attaches
// to; empty for OWNED BY NONE.
func ownedByColumn(ownedStmt string) string {
	i := strings.LastIndex(strings.ToUpper(ownedStmt), "OWNED BY")
	if i < 0 {
		return ""
	}
	target := strings.TrimSpace(ownedStmt[i+len("OWNED BY"):])
	target = strings.TrimSuffix(strings.TrimSpace(target), ";")
	fields := strings.Split(target, ".")
	last := strings.TrimSpace(fields[len(fields)-1])
	last = strings.Trim(last, `"`)
	if strings.EqualFold(last, "none") {
		return ""
	}
	return last
}

// indexName extracts the index name from a CREATE INDEX
// statement's text (the token after INDEX / UNIQUE INDEX).
func indexName(createIndexText string) string {
	fields := strings.Fields(createIndexText)
	for i, f := range fields {
		upper := strings.ToUpper(f)
		if upper == "INDEX" && i+1 < len(fields) {
			return strings.Trim(fields[i+1], ";")
		}
	}
	return ""
}

func qualifiedName(rv *pg_query.RangeVar) string {
	if rv == nil {
		return ""
	}
	schema := rv.Schemaname
	name := rv.Relname
	if schema == "" {
		return name
	}
	return schema + "." + name
}

// ensureTerm terminates a raw statement with ';' when it
// lacks one (pg_dump statements are ';'-separated but the
// parser's statement span may exclude the terminator).
func ensureTerm(stmt string) string {
	stmt = strings.TrimSpace(stmt)
	if strings.HasSuffix(stmt, ";") {
		return stmt
	}
	return stmt + ";"
}

// normalizeDumpText collapses whitespace for comparison.
func normalizeDumpText(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// unwrapManifest extracts the DDL from a versioned
// schema_snapshot_ddl manifest (JSON). A non-JSON input
// is returned unchanged, so a raw pg_dump text also works.
func unwrapManifest(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return raw
	}
	var m schemaSnapshot
	if err := json.Unmarshal([]byte(trimmed), &m); err != nil {
		return raw
	}
	if m.DDL == "" {
		return raw
	}
	return m.DDL
}
