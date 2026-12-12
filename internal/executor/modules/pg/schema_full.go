package pg

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	pg_query "github.com/sqlc-dev/oliphant"

	"github.com/nexus/levee/internal/channel"
	"github.com/nexus/levee/internal/executor"
	"github.com/nexus/levee/internal/executor/sqlguard"
)

const fullSnapshotFormat = "levee.pg.full/v1"

type fullSnapshot struct {
	Format string `json:"format"`
	Table  string `json:"table"`
	DDL    string `json:"ddl"`
	Rows   string `json:"rows"`
	SHA256 string `json:"sha256"`
}

func (m *Module) schemaSnapshotFull(ctx context.Context, input executor.ModuleInput) (*executor.ModuleOutput, error) {
	captured, err := m.schemaSnapshotDDL(ctx, input)
	if err != nil {
		return nil, err
	}
	var header schemaSnapshot
	if err := json.Unmarshal([]byte(captured.Stdout), &header); err != nil {
		return nil, fmt.Errorf("pg.schema_snapshot_full: decode schema manifest: %w", err)
	}
	if header.Partitioned {
		return nil, fmt.Errorf("pg.schema_snapshot_full: partitioned table %q is outside this recovery format; the schema tree is captured by pg.schema_snapshot_ddl, and row recovery for a partition tree is not in the safe subset — author the recovery manually", header.Table)
	}
	if err := checkFullSnapshotSideEffects(ctx, input.Channel, connFromArgs(input), header.Table); err != nil {
		return nil, fmt.Errorf("pg.schema_snapshot_full: %w", err)
	}
	rows, err := captureFullRows(ctx, input.Channel, connFromArgs(input), header.Table, header.DDL)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_snapshot_full: %w", err)
	}
	manifest, err := encodeFullSnapshot(header.Table, header.DDL, rows)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_snapshot_full: %w", err)
	}
	captured.Stdout = manifest
	captured.Changed = false
	return captured, nil
}

func captureFullRows(ctx context.Context, ch channel.Channel, conn pgConn, table, ddl string) (string, error) {
	if err := validateConnection(conn); err != nil {
		return "", err
	}
	schemaName, tableName := sqlguard.SplitQualifier(table)
	pattern := literal(schemaName) + "." + literal(tableName)
	cmd := fmt.Sprintf("pg_dump --data-only --inserts --column-inserts --no-owner --no-privileges --no-tablespaces --no-comments --no-security-labels --quote-all-identifiers --restrict-key=leveepgschema1 -h %s -p %s -U %s",
		conn.Host, conn.Port, conn.User)
	if conn.Database != "" {
		cmd += " -d " + conn.Database
	}
	cmd = "set -o pipefail; " + cmd + " -t " + shellQuoteSingle(pattern) + " | base64"
	res, err := ch.Exec(ctx, cmd)
	if err != nil {
		return "", fmt.Errorf("pg_dump data: channel exec: %w", err)
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("pg_dump data failed for %q: %s", table, strings.TrimSpace(res.Stderr))
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(res.Stdout))
	if err != nil {
		return "", fmt.Errorf("pg_dump data output is not base64: %w", err)
	}
	rows := strings.TrimSpace(string(raw)) + "\n"
	if err := validateFullRows(rows, table, ddl); err != nil {
		return "", fmt.Errorf("pg_dump data for %q is not a supported restore script: %w", table, err)
	}
	return rows, nil
}

// checkFullSnapshotSideEffects refuses row changes that can silently modify
// relations outside the snapshot. A parent-only manifest cannot restore child
// rows removed by CASCADE/SET NULL/SET DEFAULT, and a user trigger can write to
// an arbitrary relation. Inbound NO ACTION/RESTRICT constraints remain valid:
// they may make the restore fail and roll back, but cannot cause partial data
// recovery elsewhere.
func checkFullSnapshotSideEffects(ctx context.Context, ch channel.Channel, conn pgConn, table string) error {
	relation := quoteLiteral(regclassLiteral(table, ""))
	query := `SELECT 'trigger:' || t.tgname
FROM pg_trigger t
WHERE t.tgrelid = to_regclass(` + relation + `) AND NOT t.tgisinternal
UNION ALL
SELECT 'cascading foreign key:' || c.conname
FROM pg_constraint c
WHERE c.confrelid = to_regclass(` + relation + `)
  AND c.contype = 'f'
  AND (c.confdeltype IN ('c', 'n', 'd') OR c.confupdtype IN ('c', 'n', 'd'))
ORDER BY 1`
	out, err := runPsqlRead(ctx, ch, conn, query)
	if err != nil {
		return fmt.Errorf("side-effect check: %w", err)
	}
	if out.ExitCode != 0 {
		return fmt.Errorf("side-effect check failed: %s", strings.TrimSpace(out.Stderr))
	}
	if effects := strings.TrimSpace(out.Stdout); effects != "" {
		return fmt.Errorf("table %q has out-of-snapshot row side effects; refusing full DML recovery: %s", table, effects)
	}
	return nil
}

func encodeFullSnapshot(table, ddl, rows string) (string, error) {
	ddl = strings.TrimSpace(ddl) + "\n"
	rows = strings.TrimSpace(rows) + "\n"
	if err := validateSchemaRestoreScriptCapture(ddl, table); err != nil {
		return "", err
	}
	if err := validateFullRows(rows, table, ddl); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(ddl + "\n" + rows))
	manifest := fullSnapshot{Format: fullSnapshotFormat, Table: table, DDL: ddl, Rows: rows, SHA256: hex.EncodeToString(sum[:])}
	data, err := json.Marshal(manifest)
	if err != nil {
		return "", fmt.Errorf("encode full snapshot: %w", err)
	}
	return string(data), nil
}

func decodeFullSnapshot(raw, requestedTable string) (*fullSnapshot, error) {
	if len(raw) == 0 || len(raw) > maxSchemaSnapshotLen {
		return nil, fmt.Errorf("full snapshot must be non-empty and no larger than %d bytes", maxSchemaSnapshotLen)
	}
	var manifest fullSnapshot
	dec := json.NewDecoder(bytes.NewBufferString(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&manifest); err != nil {
		return nil, fmt.Errorf("decode full snapshot: %w", err)
	}
	if err := ensureJSONEOF(dec); err != nil {
		return nil, err
	}
	if manifest.Format != fullSnapshotFormat {
		return nil, fmt.Errorf("unsupported full snapshot format %q", manifest.Format)
	}
	if manifest.Table != requestedTable {
		return nil, fmt.Errorf("full snapshot table %q does not match requested table %q", manifest.Table, requestedTable)
	}
	if manifest.DDL == "" || len(manifest.DDL) > maxSchemaSnapshotLen || len(manifest.Rows) > maxSchemaSnapshotLen {
		return nil, fmt.Errorf("full snapshot DDL or rows exceeds the size limit")
	}
	got, err := hex.DecodeString(manifest.SHA256)
	if err != nil || len(got) != sha256.Size {
		return nil, fmt.Errorf("full snapshot SHA-256 is malformed")
	}
	want := sha256.Sum256([]byte(manifest.DDL + "\n" + manifest.Rows))
	if subtle.ConstantTimeCompare(got, want[:]) != 1 {
		return nil, fmt.Errorf("full snapshot SHA-256 mismatch: payload changed after capture")
	}
	if err := validateSchemaRestoreScriptCapture(manifest.DDL, manifest.Table); err != nil {
		return nil, err
	}
	if err := validateFullRows(manifest.Rows, manifest.Table, manifest.DDL); err != nil {
		return nil, err
	}
	return &manifest, nil
}

func isFullSnapshotManifest(raw string) bool {
	var header struct {
		Format string `json:"format"`
	}
	return json.Unmarshal([]byte(raw), &header) == nil && header.Format == fullSnapshotFormat
}

func validateFullRows(rows, table, ddl string) error {
	ownedSequences := ownedSequencesFromDDL(ddl)
	normalized, err := normalizePgDumpMeta(rows)
	if err != nil {
		return err
	}
	tree, err := pg_query.Parse(normalized)
	if err != nil {
		return fmt.Errorf("snapshot rows are not fully readable PostgreSQL: %w", err)
	}
	for _, raw := range tree.GetStmts() {
		switch stmt := raw.GetStmt().GetNode().(type) {
		case *pg_query.Node_VariableSetStmt:
			if !allowedDumpSet(stmt.VariableSetStmt.GetName()) {
				return fmt.Errorf("snapshot rows contain unsupported SET %q", stmt.VariableSetStmt.GetName())
			}
		case *pg_query.Node_SelectStmt:
			if normalizedStatement(normalized, raw) == "select pg_catalog.set_config('search_path', '', false)" {
				continue
			}
			if err := validateSetvalStatement(stmt.SelectStmt, ownedSequences); err != nil {
				return err
			}
		case *pg_query.Node_InsertStmt:
			if err := validateInsertStatement(stmt.InsertStmt, table); err != nil {
				return err
			}
		default:
			return fmt.Errorf("snapshot rows contain unsupported statement type %T; only constant INSERT and owned setval are allowed", raw.GetStmt().GetNode())
		}
	}
	return nil
}

func ownedSequencesFromDDL(ddl string) map[string]bool {
	owned := map[string]bool{}
	normalized, err := normalizePgDumpMeta(ddl)
	if err != nil {
		return owned
	}
	tree, err := pg_query.Parse(normalized)
	if err != nil {
		return owned
	}
	for _, raw := range tree.GetStmts() {
		stmt := raw.GetStmt().GetAlterSeqStmt()
		if stmt == nil {
			continue
		}
		name := relationName(stmt.GetSequence())
		// sequenceOwnedBy expects the owning table, which is checked by the DDL
		// validator before this helper is used.
		for _, option := range stmt.GetOptions() {
			def := option.GetDefElem()
			if def == nil || def.GetDefname() != "owned_by" || def.GetArg().GetList() == nil {
				continue
			}
			items := def.GetArg().GetList().GetItems()
			if len(items) == 3 && items[0].GetString_().GetSval() != "" && items[1].GetString_().GetSval() != "" {
				owned[name] = true
			}
		}
	}
	return owned
}

func validateSetvalStatement(stmt *pg_query.SelectStmt, owned map[string]bool) error {
	if stmt == nil || len(stmt.GetTargetList()) != 1 {
		return fmt.Errorf("snapshot rows contain a non-setval SELECT")
	}
	call := stmt.GetTargetList()[0].GetResTarget().GetVal().GetFuncCall()
	if call == nil || len(call.GetFuncname()) != 2 || call.GetFuncname()[0].GetString_().GetSval() != "pg_catalog" || call.GetFuncname()[1].GetString_().GetSval() != "setval" {
		return fmt.Errorf("snapshot rows contain a non-setval SELECT")
	}
	if len(call.GetArgs()) != 3 {
		return fmt.Errorf("setval must have exactly three arguments")
	}
	sequenceNode, valueNode, calledNode := call.GetArgs()[0].GetAConst(), call.GetArgs()[1].GetAConst(), call.GetArgs()[2].GetAConst()
	if sequenceNode == nil || sequenceNode.GetSval() == nil || sequenceNode.GetSval().GetSval() == "" || valueNode == nil || calledNode == nil {
		return fmt.Errorf("setval arguments must be constants")
	}
	if _, ok := valueNode.GetVal().(*pg_query.A_Const_Ival); !ok {
		return fmt.Errorf("setval sequence value must be an integer")
	}
	if _, ok := calledNode.GetVal().(*pg_query.A_Const_Boolval); !ok {
		return fmt.Errorf("setval third argument must be boolean")
	}
	sequence := strings.ReplaceAll(sequenceNode.GetSval().GetSval(), `"`, "")
	if !owned[sequence] {
		return fmt.Errorf("setval sequence %q is not owned by the snapshotted table", sequence)
	}
	return nil
}

func validateInsertStatement(stmt *pg_query.InsertStmt, table string) error {
	if relationName(stmt.GetRelation()) != table || stmt.GetOnConflictClause() != nil || stmt.GetWithClause() != nil || stmt.GetReturningClause() != nil {
		return fmt.Errorf("INSERT does not target %q with a plain values list", table)
	}
	if len(stmt.GetCols()) == 0 {
		return fmt.Errorf("INSERT must name its columns explicitly")
	}
	for _, column := range stmt.GetCols() {
		if column.GetResTarget().GetName() == "" {
			return fmt.Errorf("INSERT contains an unreadable column name")
		}
	}
	values := stmt.GetSelectStmt().GetSelectStmt()
	if values == nil || len(values.GetValuesLists()) == 0 {
		return fmt.Errorf("INSERT must contain literal VALUES, not a query")
	}
	for _, list := range values.GetValuesLists() {
		for _, value := range list.GetList().GetItems() {
			if value.GetAConst() == nil {
				return fmt.Errorf("INSERT values must be constants; expressions and functions are not restorable")
			}
		}
	}
	return nil
}

type fullSnapshotEntry struct {
	manifest *fullSnapshot
	base     string
	deferred []string
	existing bool
}

func (m *Module) schemaRestoreFullSet(ctx context.Context, input executor.ModuleInput, raws []string) (*executor.ModuleOutput, error) {
	if len(raws) == 0 || len(raws) > maxSchemaSnapshotSetSize {
		return nil, fmt.Errorf("pg.schema_restore: full snapshot set must contain 1..%d tables", maxSchemaSnapshotSetSize)
	}
	if err := refuseSnapshotPassword(input.Args, "pg.schema_restore"); err != nil {
		return nil, err
	}
	entries, targets, err := decodeFullSnapshotEntries(raws)
	if err != nil {
		return nil, err
	}
	allowExisting, _ := input.Args["allow_existing"].(bool)
	conn := connFromArgs(input)
	if err := checkFullSnapshotRelations(ctx, input.Channel, conn, entries, allowExisting); err != nil {
		return nil, err
	}
	script, err := buildFullRestoreScript(entries, targets)
	if err != nil {
		return nil, err
	}
	out, err := runPsql(ctx, input.Channel, conn, script)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_restore: apply full snapshot set: %w", err)
	}
	if out.ExitCode != 0 {
		return out, fmt.Errorf("pg.schema_restore: apply full snapshot set failed: %s", strings.TrimSpace(out.Stderr))
	}
	if err := verifyFullSnapshotEntries(ctx, input.Channel, conn, entries); err != nil {
		return nil, err
	}
	out.Stdout = rawSetForOutput(raws)
	out.Changed = true
	return out, nil
}

func decodeFullSnapshotEntries(raws []string) ([]fullSnapshotEntry, map[string]bool, error) {
	entries := make([]fullSnapshotEntry, 0, len(raws))
	targets := make(map[string]bool, len(raws))
	seen := make(map[string]bool, len(raws))
	for _, raw := range raws {
		var header struct {
			Table string `json:"table"`
		}
		if err := json.Unmarshal([]byte(raw), &header); err != nil {
			return nil, nil, fmt.Errorf("pg.schema_restore: read full snapshot table: %w", err)
		}
		valid, err := sqlguard.TableList(map[string]any{"tables": []any{header.Table}}, "tables")
		if err != nil || len(valid) != 1 || valid[0] != header.Table {
			return nil, nil, fmt.Errorf("pg.schema_restore: invalid full snapshot table %q", header.Table)
		}
		if seen[header.Table] {
			return nil, nil, fmt.Errorf("pg.schema_restore: duplicate table %q in full snapshot set", header.Table)
		}
		seen[header.Table] = true
		manifest, err := decodeFullSnapshot(raw, header.Table)
		if err != nil {
			return nil, nil, fmt.Errorf("pg.schema_restore: %w", err)
		}
		targets[manifest.Table] = true
		entries = append(entries, fullSnapshotEntry{manifest: manifest})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].manifest.Table < entries[j].manifest.Table })
	for i := range entries {
		base, deferred, err := partitionSchemaRestoreScript(entries[i].manifest.DDL, entries[i].manifest.Table, schemaPartitionOptions{
			allowCrossTable: true, deferCrossTable: true, deferSelfForeign: true, crossTableTargets: targets,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("pg.schema_restore: %w", err)
		}
		entries[i].base = base
		entries[i].deferred = deferred
	}
	return entries, targets, nil
}

func checkFullSnapshotRelations(ctx context.Context, ch channel.Channel, conn pgConn, entries []fullSnapshotEntry, allowExisting bool) error {
	for i := range entries {
		probe, err := runPsqlRead(ctx, ch, conn,
			"SELECT COALESCE(to_regclass("+quoteLiteral(regclassLiteral(entries[i].manifest.Table, ""))+")::text, '')")
		if err != nil {
			return fmt.Errorf("pg.schema_restore: existence check for %q: %w", entries[i].manifest.Table, err)
		}
		if probe.ExitCode != 0 {
			return fmt.Errorf("pg.schema_restore: existence check failed for %q: %s", entries[i].manifest.Table, strings.TrimSpace(probe.Stderr))
		}
		entries[i].existing = strings.TrimSpace(probe.Stdout) != ""
		if entries[i].existing && !allowExisting {
			return fmt.Errorf("pg.schema_restore: relation %q already exists; refusing to overwrite it", entries[i].manifest.Table)
		}
		if entries[i].existing {
			_, currentDDL, err := captureSchemaDDL(ctx, ch, conn, entries[i].manifest.Table)
			if err != nil {
				return fmt.Errorf("pg.schema_restore: current schema check failed for %q: %w", entries[i].manifest.Table, err)
			}
			if currentDDL != entries[i].manifest.DDL {
				return fmt.Errorf("pg.schema_restore: current schema of %q differs from the baseline; refusing to replace rows", entries[i].manifest.Table)
			}
			if err := checkFullSnapshotSideEffects(ctx, ch, conn, entries[i].manifest.Table); err != nil {
				return fmt.Errorf("pg.schema_restore: %w", err)
			}
		}
	}
	return nil
}

func buildFullRestoreScript(entries []fullSnapshotEntry, targets map[string]bool) (string, error) {
	var script strings.Builder
	script.WriteString("BEGIN;\n")
	for _, entry := range entries {
		if !entry.existing {
			script.WriteString(entry.base)
			script.WriteByte('\n')
		}
	}
	for _, entry := range entries {
		if !entry.existing {
			continue
		}
		names, err := deferredConstraintNames(entry.manifest.DDL, entry.manifest.Table, targets)
		if err != nil {
			return "", fmt.Errorf("pg.schema_restore: %w", err)
		}
		for _, name := range names {
			script.WriteString("ALTER TABLE ONLY " + qualifiedIdentifier(entry.manifest.Table) + " DROP CONSTRAINT " + literal(name) + ";\n")
		}
		script.WriteString("DELETE FROM " + qualifiedIdentifier(entry.manifest.Table) + ";\n")
	}
	for _, entry := range entries {
		rows, err := normalizePgDumpMeta(entry.manifest.Rows)
		if err != nil {
			return "", fmt.Errorf("pg.schema_restore: %w", err)
		}
		script.WriteString(rows)
		script.WriteByte('\n')
	}
	for _, entry := range entries {
		for _, statement := range entry.deferred {
			script.WriteString(statement)
			script.WriteString(";\n")
		}
	}
	script.WriteString("COMMIT;\n")
	return script.String(), nil
}

func verifyFullSnapshotEntries(ctx context.Context, ch channel.Channel, conn pgConn, entries []fullSnapshotEntry) error {
	for _, entry := range entries {
		_, restoredDDL, err := captureSchemaDDL(ctx, ch, conn, entry.manifest.Table)
		if err != nil {
			return fmt.Errorf("pg.schema_restore: schema verification failed for %q: %w", entry.manifest.Table, err)
		}
		if restoredDDL != entry.manifest.DDL {
			return fmt.Errorf("pg.schema_restore: schema verification mismatch for %q", entry.manifest.Table)
		}
		rows, err := captureFullRows(ctx, ch, conn, entry.manifest.Table, restoredDDL)
		if err != nil {
			return fmt.Errorf("pg.schema_restore: rows verification failed for %q: %w", entry.manifest.Table, err)
		}
		if rows != entry.manifest.Rows {
			return fmt.Errorf("pg.schema_restore: rows verification mismatch for %q", entry.manifest.Table)
		}
	}
	return nil
}

func qualifiedIdentifier(table string) string {
	schemaName, tableName := sqlguard.SplitQualifier(table)
	return literal(schemaName) + "." + literal(tableName)
}

func deferredConstraintNames(ddl, table string, targets map[string]bool) ([]string, error) {
	normalized, err := normalizePgDumpMeta(ddl)
	if err != nil {
		return nil, err
	}
	tree, err := pg_query.Parse(normalized)
	if err != nil {
		return nil, fmt.Errorf("snapshot DDL is not fully readable PostgreSQL: %w", err)
	}
	options := schemaPartitionOptions{allowCrossTable: true, deferCrossTable: true, deferSelfForeign: true, crossTableTargets: targets}
	var names []string
	for _, raw := range tree.GetStmts() {
		alter := raw.GetStmt().GetAlterTableStmt()
		if alter == nil {
			continue
		}
		for _, node := range alter.GetCmds() {
			cmd := node.GetAlterTableCmd()
			if cmd == nil || cmd.GetSubtype().String() != "AT_AddConstraint" {
				continue
			}
			constraint := cmd.GetDef().GetConstraint()
			reference := foreignReference(constraint)
			if !shouldDeferForeign(reference, table, options) {
				continue
			}
			if options.crossTableTargets != nil && !options.crossTableTargets[reference] {
				return nil, fmt.Errorf("foreign key target %q is outside the snapshot set", reference)
			}
			name := constraint.GetConname()
			if name == "" {
				return nil, fmt.Errorf("deferred foreign key on %q has no constraint name", table)
			}
			names = append(names, name)
		}
	}
	return names, nil
}

func rawSetForOutput(raws []string) string {
	data, err := json.Marshal(raws)
	if err != nil {
		return ""
	}
	return string(data)
}
