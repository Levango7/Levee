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
// add/drop, and the in-place column nullability/default subsets
// are inverted; anything else (column renames, column type
// changes, constraint changes, sequences, partitions,
// table-level changes, ALTER/DROP statements) is refused, never
// guessed. A reverse ALTER that silently misses a change would
// leave the table in a state that differs from the snapshot —
// the exact fake success this product exists to prevent.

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

	beforeTable, beforeCols, beforeIdx, err := classifyDump(beforeStmts)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_undo: before snapshot: %w", err)
	}
	afterTable, afterCols, afterIdx, err := classifyDump(afterStmts)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_undo: after snapshot: %w", err)
	}

	if beforeTable != afterTable {
		return nil, fmt.Errorf("pg.schema_undo: snapshots are for different tables (%q vs %q)", beforeTable, afterTable)
	}
	table := beforeTable

	var ddl []string
	// A rename must not be inverted as DROP+ADD: the DROP
	// would destroy the renamed column's data, and there is
	// no way to tell a rename from a genuine drop+add of
	// identically-defined columns from the snapshots alone.
	// When a before-only column's definition matches an
	// after-only column's, refuse instead of guessing.
	if err := refuseProbableRename(beforeCols, afterCols); err != nil {
		return nil, err
	}
	// Columns: added in after -> DROP; dropped in after -> ADD
	// with the before definition. A shared column whose
	// definition changed is reverted in place for the safe
	// subset (nullability, default); type and constraint
	// changes are refused.
	for name := range afterCols {
		if _, ok := beforeCols[name]; !ok {
			ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s;", table, name))
		}
	}
	for name, def := range beforeCols {
		afterDef, ok := afterCols[name]
		if !ok {
			ddl = append(ddl, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s;", table, def))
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
	// Indexes: added in after -> DROP; dropped in after -> CREATE
	// with the before statement.
	for name, stmt := range afterIdx {
		if _, ok := beforeIdx[name]; !ok {
			ddl = append(ddl, fmt.Sprintf("DROP INDEX %s;", indexName(stmt)))
		}
	}
	for name, stmt := range beforeIdx {
		if _, ok := afterIdx[name]; !ok {
			ddl = append(ddl, ensureTerm(stmt))
		} else if normalizeDumpText(stmt) != normalizeDumpText(afterIdx[name]) {
			return nil, fmt.Errorf("pg.schema_undo: index %q changed (%q -> %q); index redefinition is not in the safe subset — author the undo manually", name, stmt, afterIdx[name])
		}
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

// classifyDump splits a snapshot's statements into the table
// name, its column definitions, and its indexes. Anything
// outside CREATE TABLE / CREATE INDEX / UNIQUE INDEX / the
// pg_dump SET guards is refused.
func classifyDump(stmts []dumpStmt) (string, map[string]string, map[string]string, error) {
	var table string
	cols := map[string]string{}
	idx := map[string]string{}
	for _, s := range stmts {
		switch node := s.node.(type) {
		case *pg_query.Node_VariableSetStmt:
			// pg_dump's search_path guard; ignore.
			continue
		case *pg_query.Node_SelectStmt:
			// pg_dump's set_config guard; ignore.
			continue
		case *pg_query.Node_CreateStmt:
			if table != "" {
				return "", nil, nil, fmt.Errorf("snapshot contains more than one CREATE TABLE")
			}
			if node.CreateStmt.GetPartspec() != nil || node.CreateStmt.GetPartbound() != nil {
				return "", nil, nil, fmt.Errorf("snapshot contains a partitioned table; partitions are outside the safe undo subset — author the undo manually")
			}
			table = qualifiedName(node.CreateStmt.Relation)
			for _, elt := range node.CreateStmt.TableElts {
				cd := elt.GetColumnDef()
				if cd == nil {
					// A table constraint (PRIMARY KEY, etc.) is
					// not in the safe subset.
					return "", nil, nil, fmt.Errorf("snapshot contains a table constraint on %q; constraint changes are not in the safe subset — author the undo manually", table)
				}
				cols[cd.Colname] = columnDefText(s.text, cd.Colname)
			}
		case *pg_query.Node_IndexStmt:
			name := node.IndexStmt.Idxname
			if name == "" {
				return "", nil, nil, fmt.Errorf("snapshot contains an unnamed index")
			}
			idx[name] = s.text
		default:
			return "", nil, nil, fmt.Errorf("snapshot contains a statement outside the safe undo subset (%T); author the undo manually", s.node)
		}
	}
	if table == "" {
		return "", nil, nil, fmt.Errorf("snapshot contains no CREATE TABLE")
	}
	return table, cols, idx, nil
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
