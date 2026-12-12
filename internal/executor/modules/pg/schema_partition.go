package pg

// schema_partition.go captures and restores a partitioned table as one
// tree: the partitioned parent plus every descendant partition. The
// snapshot is a single manifest whose DDL is pg_dump's canonical
// multi-table output (parent CREATE ... PARTITION BY, each child's
// CREATE TABLE, each ATTACH PARTITION, the constraints and the index
// attaches, in pg_dump's own order), so a restore replays the tree the
// server itself would have written.
//
// Partitioning was the largest hole in the schema recovery path: a
// partitioned parent was refused outright, and a plain child partition
// restored on its own had no parent to attach to. Capturing the whole
// tree closes both, while keeping the same fail-closed boundary — the
// DDL is server-generated, SHA-256 pinned, and re-validated before it
// can run, and anything outside the tree is refused.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	pg_query "github.com/sqlc-dev/oliphant"

	"github.com/nexus/levee/internal/channel"
	"github.com/nexus/levee/internal/executor"
	"github.com/nexus/levee/internal/executor/sqlguard"
)

// partitionMembers lists every descendant partition of a partitioned
// parent (schema-qualified), excluding the parent itself, in
// pg_partition_tree order (shallowest first).
func partitionMembers(ctx context.Context, ch channel.Channel, conn pgConn, parent string) ([]string, error) {
	query := "SELECT n.nspname || '.' || c.relname " +
		"FROM pg_partition_tree(to_regclass(" + quoteLiteral(parent) + ")) t " +
		"JOIN pg_class c ON c.oid = t.relid " +
		"JOIN pg_namespace n ON n.oid = c.relnamespace " +
		"WHERE t.relid <> to_regclass(" + quoteLiteral(parent) + ") " +
		"ORDER BY t.level, n.nspname, c.relname"
	out, err := runPsqlRead(ctx, ch, conn, query)
	if err != nil {
		return nil, fmt.Errorf("partition tree probe: %w", err)
	}
	if out.ExitCode != 0 {
		return nil, fmt.Errorf("partition tree probe failed: %s", strings.TrimSpace(out.Stderr))
	}
	var members []string
	for _, line := range strings.Split(strings.TrimSpace(out.Stdout), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		members = append(members, line)
	}
	return members, nil
}

// capturePartitionSchemaDDL runs pg_dump against the parent and every
// member in one invocation, so the output carries pg_dump's canonical
// tree order and the \restrict guard pair.
func capturePartitionSchemaDDL(ctx context.Context, ch channel.Channel, conn pgConn, parent string, members []string) (*executor.ModuleOutput, string, error) {
	if err := validateConnection(conn); err != nil {
		return nil, "", err
	}
	tables := append([]string{parent}, members...)
	cmd := fmt.Sprintf("pg_dump --schema-only --no-owner --no-privileges --no-tablespaces --no-comments --no-security-labels --quote-all-identifiers --restrict-key=leveepgschema1 -h %s -p %s -U %s",
		conn.Host, conn.Port, conn.User)
	if conn.Database != "" {
		cmd += " -d " + conn.Database
	}
	for _, t := range tables {
		schemaName, tableName := sqlguard.SplitQualifier(t)
		cmd += " -t " + shellQuoteSingle(literal(schemaName)+"."+literal(tableName))
	}
	cmd = "set -o pipefail; " + cmd + " | base64"
	res, err := ch.Exec(ctx, cmd)
	if err != nil {
		return nil, "", fmt.Errorf("pg_dump: channel exec: %w", err)
	}
	out := &executor.ModuleOutput{ExitCode: res.ExitCode, Stdout: res.Stdout, Stderr: res.Stderr, Duration: res.Duration}
	if res.ExitCode != 0 {
		return out, "", fmt.Errorf("pg_dump failed for partition tree rooted at %q: %s", parent, strings.TrimSpace(res.Stderr))
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(res.Stdout))
	if err != nil {
		return out, "", fmt.Errorf("pg_dump output is not base64: %w", err)
	}
	ddl := strings.TrimSpace(string(raw)) + "\n"
	if strings.TrimSpace(ddl) == "" {
		return out, "", fmt.Errorf("pg_dump returned no schema output for the partition tree rooted at %q", parent)
	}
	if err := validatePartitionedSchemaRestoreScript(ddl, parent, members); err != nil {
		return out, "", fmt.Errorf("pg_dump output for the partition tree rooted at %q is not a supported restore script: %w (stderr: %s)", parent, err, strings.TrimSpace(res.Stderr))
	}
	return out, ddl, nil
}

// validatePartitionedSchemaRestoreScript is the security boundary for
// a partition-tree script. Every relation it mentions must be the
// parent, a member, or an index defined inside the same script; the
// parent is created exactly once with a PARTITION BY clause; each
// member is created exactly once as a plain table; ATTACH PARTITION
// only ever attaches a member to the parent; constraints and indexes
// stay inside the tree. Anything else is refused.
func validatePartitionedSchemaRestoreScript(batch, parent string, members []string) error {
	if strings.TrimSpace(batch) == "" {
		return fmt.Errorf("snapshot DDL is empty")
	}
	memberSet, err := partitionMemberSet(parent, members)
	if err != nil {
		return err
	}
	normalized, err := normalizePgDumpMeta(batch)
	if err != nil {
		return err
	}
	tree, err := pg_query.Parse(normalized)
	if err != nil {
		return fmt.Errorf("snapshot DDL is not fully readable PostgreSQL: %w", err)
	}
	statements := tree.GetStmts()
	if len(statements) == 0 {
		return fmt.Errorf("snapshot DDL contains no statements")
	}
	indexNames := collectPartitionIndexNames(statements, normalized)
	allowed := partitionAllowedRelations(parent, memberSet, indexNames)
	createParent, createMembers, err := validatePartitionStatements(statements, normalized, parent, memberSet, indexNames, allowed)
	if err != nil {
		return err
	}
	if createParent != 1 {
		return fmt.Errorf("snapshot must contain exactly one CREATE TABLE for parent %q, got %d", parent, createParent)
	}
	for m := range memberSet {
		if !createMembers[m] {
			return fmt.Errorf("snapshot is missing CREATE TABLE for member %q", m)
		}
	}
	return nil
}

func partitionMemberSet(parent string, members []string) (map[string]bool, error) {
	set := map[string]bool{}
	for _, m := range members {
		if m == parent {
			return nil, fmt.Errorf("partition member %q is the parent", m)
		}
		if set[m] {
			return nil, fmt.Errorf("partition member %q appears twice", m)
		}
		set[m] = true
	}
	if len(set) == 0 {
		return nil, fmt.Errorf("partition tree for %q has no members", parent)
	}
	return set, nil
}

// collectPartitionIndexNames collects the index names the script
// itself defines, so an ALTER INDEX ... ATTACH PARTITION can be
// checked against them.
func collectPartitionIndexNames(statements []*pg_query.RawStmt, normalized string) map[string]bool {
	names := map[string]bool{}
	for _, raw := range statements {
		switch stmt := raw.GetStmt().GetNode().(type) {
		case *pg_query.Node_IndexStmt:
			if stmt.IndexStmt.GetIdxname() != "" {
				names[stmt.IndexStmt.GetIdxname()] = true
			}
		case *pg_query.Node_AlterTableStmt:
			if !isIndexAttachStatement(normalized, raw) {
				continue
			}
			if rel := relationName(stmt.AlterTableStmt.GetRelation()); rel != "" {
				names[rel] = true
			}
			for _, c := range stmt.AlterTableStmt.GetCmds() {
				cmd := c.GetAlterTableCmd()
				if cmd == nil || cmd.GetSubtype().String() != "AT_AttachPartition" {
					continue
				}
				if attached := relationName(cmd.GetDef().GetPartitionCmd().GetName()); attached != "" {
					names[attached] = true
				}
			}
		}
	}
	return names
}

func partitionAllowedRelations(parent string, memberSet, indexNames map[string]bool) map[string]bool {
	allowed := map[string]bool{parent: true}
	for m := range memberSet {
		allowed[m] = true
	}
	for n := range indexNames {
		allowed[n] = true
	}
	return allowed
}

func validatePartitionStatements(statements []*pg_query.RawStmt, normalized, parent string, memberSet, indexNames, allowed map[string]bool) (int, map[string]bool, error) {
	createParent := 0
	createMembers := map[string]bool{}
	for _, raw := range statements {
		switch stmt := raw.GetStmt().GetNode().(type) {
		case *pg_query.Node_VariableSetStmt:
			if !allowedDumpSet(stmt.VariableSetStmt.GetName()) {
				return 0, nil, fmt.Errorf("snapshot contains unsupported SET %q", stmt.VariableSetStmt.GetName())
			}
		case *pg_query.Node_SelectStmt:
			if normalizedStatement(normalized, raw) != "select pg_catalog.set_config('search_path', '', false)" {
				return 0, nil, fmt.Errorf("snapshot contains a SELECT other than pg_dump's search_path guard")
			}
		case *pg_query.Node_CreateStmt:
			isParent, err := validatePartitionCreate(stmt.CreateStmt, parent, memberSet)
			if err != nil {
				return 0, nil, err
			}
			if isParent {
				createParent++
			} else {
				createMembers[relationName(stmt.CreateStmt.GetRelation())] = true
			}
		case *pg_query.Node_AlterTableStmt:
			if err := validatePartitionAlterTable(stmt.AlterTableStmt, normalized, raw, parent, memberSet, indexNames, allowed); err != nil {
				return 0, nil, err
			}
		case *pg_query.Node_IndexStmt:
			if err := validatePartitionIndex(stmt.IndexStmt, allowed); err != nil {
				return 0, nil, err
			}
		default:
			return 0, nil, fmt.Errorf("snapshot contains unsupported statement type %T; only partition-tree DDL is restorable", raw.GetStmt().GetNode())
		}
	}
	return createParent, createMembers, nil
}

func validatePartitionCreate(stmt *pg_query.CreateStmt, parent string, memberSet map[string]bool) (bool, error) {
	rel := relationName(stmt.GetRelation())
	if rel == parent {
		if stmt.GetPartspec() == nil {
			return false, fmt.Errorf("parent %q must be created with a PARTITION BY clause", parent)
		}
	} else if !memberSet[rel] {
		return false, fmt.Errorf("snapshot creates table %q outside the partition tree", rel)
	}
	if len(stmt.GetInhRelations()) != 0 || stmt.GetPartbound() != nil || stmt.GetOfTypename() != nil {
		return false, fmt.Errorf("inherited, partition-bound or typed tables are outside this recovery format")
	}
	if stmt.GetIfNotExists() {
		return false, fmt.Errorf("snapshot contains CREATE TABLE IF NOT EXISTS")
	}
	for _, n := range append(stmt.GetTableElts(), stmt.GetConstraints()...) {
		switch item := n.GetNode().(type) {
		case *pg_query.Node_ColumnDef:
			if item.ColumnDef.GetIdentity() != "" || item.ColumnDef.GetIdentitySequence() != nil {
				return false, fmt.Errorf("IDENTITY columns are outside this recovery format; SERIAL is supported")
			}
			for _, rc := range item.ColumnDef.GetConstraints() {
				if err := validateTableConstraint(rc.GetConstraint(), rel); err != nil {
					return false, err
				}
			}
		case *pg_query.Node_Constraint:
			if err := validateTableConstraint(item.Constraint, rel); err != nil {
				return false, err
			}
		}
	}
	return rel == parent, nil
}

func validatePartitionAlterTable(stmt *pg_query.AlterTableStmt, normalized string, raw *pg_query.RawStmt, parent string, memberSet, indexNames, allowed map[string]bool) error {
	rel := relationName(stmt.GetRelation())
	if !allowed[rel] {
		return fmt.Errorf("snapshot alters relation %q outside the partition tree", rel)
	}
	if stmt.GetMissingOk() {
		return fmt.Errorf("snapshot contains ALTER TABLE ... IF EXISTS")
	}
	for _, c := range stmt.GetCmds() {
		cmd := c.GetAlterTableCmd()
		if cmd == nil {
			return fmt.Errorf("snapshot contains an unreadable ALTER TABLE command")
		}
		switch cmd.GetSubtype().String() {
		case "AT_AttachPartition":
			attached := relationName(cmd.GetDef().GetPartitionCmd().GetName())
			if isIndexAttachStatement(normalized, raw) {
				if !indexNames[rel] || !indexNames[attached] {
					return fmt.Errorf("index attach %q -> %q references an index the script does not define", rel, attached)
				}
			} else {
				if rel != parent {
					return fmt.Errorf("partition attach on %q must target the parent", rel)
				}
				if !memberSet[attached] {
					return fmt.Errorf("partition attach adds %q, which is not a member of the tree", attached)
				}
			}
		case "AT_AddConstraint":
			if err := validateTableConstraint(cmd.GetDef().GetConstraint(), rel); err != nil {
				return err
			}
		default:
			return fmt.Errorf("snapshot contains unsupported ALTER TABLE command %s", cmd.GetSubtype().String())
		}
	}
	return nil
}

func validatePartitionIndex(stmt *pg_query.IndexStmt, allowed map[string]bool) error {
	if !allowed[relationName(stmt.GetRelation())] {
		return fmt.Errorf("snapshot indexes a relation outside the partition tree")
	}
	if stmt.GetConcurrent() || stmt.GetIfNotExists() {
		return fmt.Errorf("snapshot contains a CONCURRENT or IF NOT EXISTS index")
	}
	return nil
}

// isIndexAttachStatement reports whether an ALTER ... ATTACH PARTITION
// statement is an index attach (ALTER INDEX) rather than a table
// attach (ALTER TABLE). oliphant parses both as AlterTableStmt, so the
// statement's own text is the only discriminator.
func isIndexAttachStatement(normalized string, raw *pg_query.RawStmt) bool {
	start := int(raw.GetStmtLocation())
	end := start + int(raw.GetStmtLen())
	if start < 0 || end <= start || end > len(normalized) {
		return false
	}
	return strings.HasPrefix(strings.ToUpper(strings.TrimSpace(normalized[start:end])), "ALTER INDEX")
}

// encodePartitionSchemaSnapshot wraps a partition tree in the validated
// manifest format, distinct from the single-table manifest through the
// partitioned flag and member list.
func encodePartitionSchemaSnapshot(parent string, members []string, ddl string) (string, error) {
	ddl = strings.TrimSpace(ddl) + "\n"
	sum := sha256.Sum256([]byte(ddl))
	manifest := schemaSnapshot{
		Format:      schemaSnapshotFormat,
		Table:       parent,
		DDL:         ddl,
		SHA256:      hex.EncodeToString(sum[:]),
		Partitioned: true,
		Members:     members,
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		return "", fmt.Errorf("encode partition snapshot: %w", err)
	}
	return string(data), nil
}

// restorePartitionedSnapshot applies a partition-tree manifest only when
// the whole tree is absent, in one transaction, then re-dumps and
// compares.
func (m *Module) restorePartitionedSnapshot(ctx context.Context, input executor.ModuleInput, manifest *schemaSnapshot) (*executor.ModuleOutput, error) {
	conn := connFromArgs(input)
	relations := append([]string{manifest.Table}, manifest.Members...)
	var refs []string
	for _, rel := range relations {
		refs = append(refs, "to_regclass("+quoteLiteral(regclassLiteral(rel, ""))+")")
	}
	probeSQL := "SELECT count(*) FROM (VALUES (" + strings.Join(refs, "), (") + ")) v(r) WHERE r IS NOT NULL"
	probe, err := runPsqlRead(ctx, input.Channel, conn, probeSQL)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_restore: partition existence check: %w", err)
	}
	if probe.ExitCode != 0 {
		return nil, fmt.Errorf("pg.schema_restore: partition existence check failed: %s", strings.TrimSpace(probe.Stderr))
	}
	if strings.TrimSpace(probe.Stdout) != "0" {
		return nil, fmt.Errorf("pg.schema_restore: a relation in the partition tree of %q already exists; refusing to overwrite it — schema recovery is allowed only when the whole tree is missing", manifest.Table)
	}

	script := "BEGIN;\n" + manifest.DDL + "COMMIT;\n"
	out, err := runPsql(ctx, input.Channel, conn, script)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_restore: apply partition tree: %w", err)
	}
	if out.ExitCode != 0 {
		return out, fmt.Errorf("pg.schema_restore: apply partition tree failed: %s", strings.TrimSpace(out.Stderr))
	}

	_, restored, err := capturePartitionSchemaDDL(ctx, input.Channel, conn, manifest.Table, manifest.Members)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_restore: partition verification failed: %w", err)
	}
	if restored != manifest.DDL {
		return nil, fmt.Errorf("pg.schema_restore: partition verification mismatch for %q: restored tree differs from the snapshot", manifest.Table)
	}
	out.Stdout = restored
	out.Stderr = strings.TrimSpace(out.Stderr)
	out.Changed = true
	return out, nil
}
