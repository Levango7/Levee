package mysql

// undo.go generates the reverse DDL that reverts a MySQL table from
// its post-change definition back to its pre-change definition. It is
// the missing half of D-5 (the schema_snapshot/schema_restore pair
// captured and restored whole tables; this diffs two SHOW CREATE TABLE
// snapshots and emits the ALTER statements that undo the change).
//
// The generator is pure computation: it touches no database. It is
// fail-closed by design — any construct it cannot invert faithfully is
// an error, never a guess:
//
//   - foreign-key changes (the frozen grammar cannot read FK bodies, so
//     they are stripped before parsing and cannot be diffed);
//   - table-option changes (engine / charset / collation);
//   - column reordering (MySQL has no portable ALTER to restore order);
//   - anything the strict DDL parser cannot fully read.
//
// Without these refusals the generator would emit an ALTER that looks
// like an undo but silently leaves the table in a different state than
// the snapshot — the exact "fake success" this product exists to
// prevent.

import (
	"fmt"
	"strings"

	"github.com/xwb1989/sqlparser"

	"github.com/nexus/levee/internal/executor"
)

// schemaUndo is the mysql.schema_undo action: it diffs the before and
// after CREATE TABLE snapshots given in args and returns the ALTER
// statements that revert after back to before. It is pure computation
// — no channel, no database — and reports Changed=false because it
// mutates nothing. The before/after texts are the SHOW CREATE TABLE
// output captured by mysql.schema_snapshot (one snapshot before the
// change, one after); an author declares a schema_undo rollback step
// that references both.
func (m *Module) schemaUndo(input executor.ModuleInput) (*executor.ModuleOutput, error) {
	before, err := stringArg(input.Args, "before")
	if err != nil {
		return nil, fmt.Errorf("mysql.schema_undo: %w", err)
	}
	after, err := stringArg(input.Args, "after")
	if err != nil {
		return nil, fmt.Errorf("mysql.schema_undo: %w", err)
	}
	alters, err := GenerateUndo(before, after)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	for _, a := range alters {
		b.WriteString(a)
		b.WriteString(";\n")
	}
	return &executor.ModuleOutput{ExitCode: 0, Stdout: b.String(), Changed: false}, nil
}

// GenerateUndo diffs two SHOW CREATE TABLE snapshots and returns the
// ALTER TABLE statements that revert after back to before. The slices
// are empty when the two definitions are identical. before and after
// must each be exactly one CREATE TABLE statement for the same table.
func GenerateUndo(before, after string) ([]string, error) {
	// The inputs are SHOW CREATE TABLE output (possibly carrying
	// the table-name prefix and mysql tab-separated escapes);
	// normalize them the same way schema_restore does.
	before = normalizeSnapshotDDL(before)
	after = normalizeSnapshotDDL(after)
	beforeSpec, beforeTable, beforeHadFK, err := parseSnapshot(before)
	if err != nil {
		return nil, fmt.Errorf("mysql.schema_undo: before snapshot: %w", err)
	}
	afterSpec, afterTable, afterHadFK, err := parseSnapshot(after)
	if err != nil {
		return nil, fmt.Errorf("mysql.schema_undo: after snapshot: %w", err)
	}

	if beforeHadFK || afterHadFK {
		return nil, fmt.Errorf("mysql.schema_undo: foreign-key changes are not invertible by this generator; author the undo manually")
	}
	if normalizeSQLIdent(beforeTable) != normalizeSQLIdent(afterTable) {
		return nil, fmt.Errorf("mysql.schema_undo: snapshots are for different tables (%q vs %q)", beforeTable, afterTable)
	}
	table := quoteMySQLIdent(stripBackticks(beforeTable))

	// Table options (engine, charset, collation, ...) are not inverted
	// by column/index ALTERs; a difference is a refusal, not a guess.
	if beforeSpec.Options != afterSpec.Options {
		return nil, fmt.Errorf("mysql.schema_undo: table options changed (%q -> %q); engine/charset/collation changes are not inverted here", beforeSpec.Options, afterSpec.Options)
	}

	var alters []string

	// Columns. Order is preserved across the diff: a reordering of the
	// shared columns is refused because MySQL has no portable ALTER that
	// restores a column's position.
	beforeCols := columnMap(beforeSpec)
	afterCols := columnMap(afterSpec)
	if err := assertSharedOrder(beforeCols, afterCols); err != nil {
		return nil, fmt.Errorf("mysql.schema_undo: %w", err)
	}
	// Drops first (a column being re-added by a later step must not be
	// confused with one being dropped), then adds, then modifies.
	for _, name := range afterCols.names {
		if _, ok := beforeCols.defs[name]; !ok {
			alters = append(alters, fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s", table, quoteMySQLIdent(name)))
		}
	}
	for _, name := range beforeCols.names {
		if _, ok := afterCols.defs[name]; !ok {
			alters = append(alters, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s", table, renderColumn(beforeCols.defs[name])))
		}
	}
	for _, name := range beforeCols.names {
		bc, ac := beforeCols.defs[name], afterCols.defs[name]
		if ac == nil {
			continue
		}
		if normalizeDefinition(bc) != normalizeDefinition(ac) {
			alters = append(alters, fmt.Sprintf("ALTER TABLE %s MODIFY COLUMN %s", table, renderColumn(bc)))
		}
	}

	// Indexes (including PRIMARY KEY).
	beforeIdx := indexMap(beforeSpec)
	afterIdx := indexMap(afterSpec)
	for _, name := range afterIdx.names {
		if _, ok := beforeIdx.defs[name]; !ok {
			alters = append(alters, dropIndexSQL(table, afterIdx.defs[name]))
		}
	}
	for _, name := range beforeIdx.names {
		if _, ok := afterIdx.defs[name]; !ok {
			alters = append(alters, fmt.Sprintf("ALTER TABLE %s ADD %s", table, renderIndex(beforeIdx.defs[name])))
		}
	}
	for _, name := range beforeIdx.names {
		bi, ai := beforeIdx.defs[name], afterIdx.defs[name]
		if ai == nil {
			continue
		}
		if normalizeDefinition(bi) != normalizeDefinition(ai) {
			alters = append(alters, dropIndexSQL(table, ai))
			alters = append(alters, fmt.Sprintf("ALTER TABLE %s ADD %s", table, renderIndex(bi)))
		}
	}

	return alters, nil
}

// stripBackticks removes identifier quoting from a name returned
// by tableNameFromCreateSQL, so it can be re-quoted safely.
func stripBackticks(name string) string {
	return strings.ReplaceAll(name, "`", "")
}

// dropIndexSQL renders the DROP clause for an index. PRIMARY KEY
// has its own syntax (there is no index name to drop).
func dropIndexSQL(table string, idx *sqlparser.IndexDefinition) string {
	if idx.Info.Primary {
		return fmt.Sprintf("ALTER TABLE %s DROP PRIMARY KEY", table)
	}
	return fmt.Sprintf("ALTER TABLE %s DROP INDEX %s", table, quoteMySQLIdent(idx.Info.Name.String()))
}

// parseSnapshot parses exactly one CREATE TABLE and returns its spec,
// table name, and whether any foreign-key element was stripped (which
// the caller must treat as a refusal).
func parseSnapshot(snapshot string) (*sqlparser.TableSpec, string, bool, error) {
	text, err := stripAndValidateForeignKeys(snapshot)
	if err != nil {
		return nil, "", false, err
	}
	hadFK := text != snapshot
	pieces, err := sqlparser.SplitStatementToPieces(text)
	if err != nil {
		return nil, "", hadFK, fmt.Errorf("split snapshot: %w", err)
	}
	if len(pieces) != 1 || strings.TrimSpace(pieces[0]) == "" {
		return nil, "", hadFK, fmt.Errorf("snapshot must contain exactly one CREATE TABLE statement, got %d", len(pieces))
	}
	stmt, err := sqlparser.ParseStrictDDL(pieces[0])
	if err != nil {
		return nil, "", hadFK, fmt.Errorf("snapshot is not a fully readable CREATE TABLE statement: %w", err)
	}
	ddl, ok := stmt.(*sqlparser.DDL)
	if !ok || ddl.Action != sqlparser.CreateStr || ddl.TableSpec == nil {
		return nil, "", hadFK, fmt.Errorf("snapshot must contain CREATE TABLE, not another statement type")
	}
	return ddl.TableSpec, tableNameFromCreateSQL(pieces[0]), hadFK, nil
}

// columnMap preserves insertion order via a parallel slice; MySQL column
// order is semantic, so the diff must see it.
type orderedColumns struct {
	names []string
	defs  map[string]*sqlparser.ColumnDefinition
}

func columnMap(spec *sqlparser.TableSpec) orderedColumns {
	m := orderedColumns{defs: map[string]*sqlparser.ColumnDefinition{}}
	for _, c := range spec.Columns {
		name := c.Name.String()
		if _, ok := m.defs[name]; !ok {
			m.names = append(m.names, name)
		}
		m.defs[name] = c
	}
	return m
}

func indexMap(spec *sqlparser.TableSpec) orderedIndexes {
	m := orderedIndexes{defs: map[string]*sqlparser.IndexDefinition{}}
	for _, idx := range spec.Indexes {
		name := idx.Info.Name.String()
		if name == "" {
			name = "PRIMARY"
		}
		if _, ok := m.defs[name]; !ok {
			m.names = append(m.names, name)
		}
		m.defs[name] = idx
	}
	return m
}

type orderedIndexes struct {
	names []string
	defs  map[string]*sqlparser.IndexDefinition
}

// assertSharedOrder refuses a reordering of the columns shared by both
// snapshots: MySQL has no portable ALTER that restores a column's
// position, so an undo that ignores order would silently diverge.
func assertSharedOrder(before, after orderedColumns) error {
	var sharedBefore, sharedAfter []string
	for _, n := range before.names {
		if _, ok := after.defs[n]; ok {
			sharedBefore = append(sharedBefore, n)
		}
	}
	for _, n := range after.names {
		if _, ok := before.defs[n]; ok {
			sharedAfter = append(sharedAfter, n)
		}
	}
	if strings.Join(sharedBefore, ",") != strings.Join(sharedAfter, ",") {
		return fmt.Errorf("column order changed (%s -> %s); reordering is not invertible by this generator",
			strings.Join(sharedBefore, ","), strings.Join(sharedAfter, ","))
	}
	return nil
}

// renderColumn renders a column definition in ALTER ADD/MODIFY form.
func renderColumn(cd *sqlparser.ColumnDefinition) string {
	return sqlparser.String(cd)
}

// renderIndex renders an index definition in ALTER ADD form.
func renderIndex(idx *sqlparser.IndexDefinition) string {
	return sqlparser.String(idx)
}

// normalizeDefinition collapses whitespace so two semantically
// identical definitions compare equal regardless of the server's
// line-wrapping in SHOW CREATE TABLE.
func normalizeDefinition(node sqlparser.SQLNode) string {
	return strings.Join(strings.Fields(sqlparser.String(node)), " ")
}
