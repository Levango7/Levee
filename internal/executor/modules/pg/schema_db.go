package pg

// schema_db.go captures and restores a whole database as one
// versioned manifest. A single pg_dump run is itself a
// single-transaction consistent point, so a change that touches
// many tables gets one baseline instead of N sequential
// per-table dumps that a concurrent writer could split.
//
// The restore path only ever creates a database that does not
// exist: an existing database is never overwritten, so the
// action cannot destroy current state. DROP DATABASE is not
// invertible here and stays fail-closed (SR-06).

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	pg_query "github.com/sqlc-dev/oliphant"

	"github.com/nexus/levee/internal/channel"
	"github.com/nexus/levee/internal/executor"
)

const (
	dbSnapshotFormat = "levee.pg.db/v1"
	maxDbSnapshotLen = 16 << 20
)

type dbSnapshot struct {
	Format   string `json:"format"`
	Database string `json:"database"`
	DDL      string `json:"ddl"`
	SHA256   string `json:"sha256"`
}

// schemaSnapshotDB captures the connected database's whole
// schema in one pg_dump run and wraps it in the independently
// validated versioned format.
func (m *Module) schemaSnapshotDB(ctx context.Context, input executor.ModuleInput) (*executor.ModuleOutput, error) {
	if err := refuseSnapshotPassword(input.Args, "pg.schema_snapshot_db"); err != nil {
		return nil, err
	}
	conn := connFromArgs(input)
	resolve, err := runPsqlRead(ctx, input.Channel, conn, "SELECT current_database()")
	if err != nil {
		return nil, fmt.Errorf("pg.schema_snapshot_db: resolve database: %w", err)
	}
	if resolve.ExitCode != 0 {
		return nil, fmt.Errorf("pg.schema_snapshot_db: resolve database failed: %s", strings.TrimSpace(resolve.Stderr))
	}
	database := strings.TrimSpace(resolve.Stdout)
	if database == "" || strings.ContainsAny(database, "\r\n") {
		return nil, fmt.Errorf("pg.schema_snapshot_db: server returned an invalid database name %q", database)
	}
	if err := validateIdent("database", database); err != nil {
		return nil, fmt.Errorf("pg.schema_snapshot_db: %w", err)
	}

	ddl, err := captureDbSchemaDDL(ctx, input.Channel, conn)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_snapshot_db: %w", err)
	}
	manifest, err := encodeDbSnapshot(database, ddl)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_snapshot_db: %w", err)
	}
	return &executor.ModuleOutput{
		ExitCode: 0,
		Stdout:   manifest,
		Stderr:   strings.TrimSpace(resolve.Stderr),
		Changed:  false,
	}, nil
}

// schemaRestoreDB recreates a database from a validated manifest,
// only when the target database does not exist, and verifies the
// result with a fresh dump.
func (m *Module) schemaRestoreDB(ctx context.Context, input executor.ModuleInput) (*executor.ModuleOutput, error) {
	database, err := stringArg(input.Args, "database")
	if err != nil {
		return nil, fmt.Errorf("pg.schema_restore_db: %w", err)
	}
	if err := validateIdent("database", database); err != nil {
		return nil, fmt.Errorf("pg.schema_restore_db: %w", err)
	}
	raw, err := stringArg(input.Args, "snapshot")
	if err != nil {
		return nil, fmt.Errorf("pg.schema_restore_db: %w", err)
	}
	manifest, err := decodeDbSnapshot(raw, database)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_restore_db: %w", err)
	}
	if err := refuseSnapshotPassword(input.Args, "pg.schema_restore_db"); err != nil {
		return nil, err
	}
	conn := connFromArgs(input)
	// The existence probe and CREATE DATABASE must connect to a
	// database that already exists; the requested one is missing.
	admin := conn
	admin.Database = "postgres"
	probe, err := runPsqlRead(ctx, input.Channel, admin, "SELECT 1 FROM pg_database WHERE datname = "+quoteLiteral(database))
	if err != nil {
		return nil, fmt.Errorf("pg.schema_restore_db: existence check: %w", err)
	}
	if probe.ExitCode != 0 {
		return nil, fmt.Errorf("pg.schema_restore_db: existence check failed: %s", strings.TrimSpace(probe.Stderr))
	}
	if strings.TrimSpace(probe.Stdout) != "" {
		return nil, fmt.Errorf("pg.schema_restore_db: database %q already exists; refusing to overwrite it — database recovery is allowed only when the database is missing", database)
	}

	// CREATE DATABASE cannot run inside a transaction block, so
	// it runs on its own before the manifest is applied.
	created, err := runPsql(ctx, input.Channel, admin, "CREATE DATABASE "+database)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_restore_db: create database: %w", err)
	}
	if created.ExitCode != 0 {
		return created, fmt.Errorf("pg.schema_restore_db: create database failed: %s", strings.TrimSpace(created.Stderr))
	}

	target := conn
	target.Database = database
	script := "BEGIN;\n" + manifest.DDL + "COMMIT;\n"
	applied, err := runPsql(ctx, input.Channel, target, script)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_restore_db: apply snapshot: %w", err)
	}
	if applied.ExitCode != 0 {
		return applied, fmt.Errorf("pg.schema_restore_db: apply snapshot failed: %s", strings.TrimSpace(applied.Stderr))
	}

	restoredDDL, err := captureDbSchemaDDL(ctx, input.Channel, target)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_restore_db: verification failed: %w", err)
	}
	if restoredDDL != manifest.DDL {
		return nil, fmt.Errorf("pg.schema_restore_db: verification mismatch: restored definition differs from the snapshot")
	}
	applied.Stdout = restoredDDL
	applied.Changed = true
	return applied, nil
}

// captureDbSchemaDDL runs pg_dump against the connected database.
// The output is base64 on the wire and validated before it can be
// stored.
func captureDbSchemaDDL(ctx context.Context, ch channel.Channel, conn pgConn) (string, error) {
	if err := validateConnection(conn); err != nil {
		return "", err
	}
	cmd := fmt.Sprintf("set -o pipefail; pg_dump --schema-only --no-owner --no-privileges --no-tablespaces --no-comments --no-security-labels --quote-all-identifiers --restrict-key=leveepgschema1 -h %s -p %s -U %s",
		conn.Host, conn.Port, conn.User)
	if conn.Database != "" {
		cmd += " -d " + conn.Database
	}
	cmd += " | base64"
	res, err := ch.Exec(ctx, cmd)
	if err != nil {
		return "", fmt.Errorf("pg_dump: channel exec: %w", err)
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("pg_dump failed: %s", strings.TrimSpace(res.Stderr))
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(res.Stdout))
	if err != nil {
		return "", fmt.Errorf("pg_dump output is not base64: %w", err)
	}
	if strings.TrimSpace(string(raw)) == "" {
		return "", fmt.Errorf("pg_dump returned no schema output: %s", strings.TrimSpace(res.Stderr))
	}
	ddl := strings.TrimSpace(string(raw)) + "\n"
	if err := validateDbRestoreScriptCapture(ddl); err != nil {
		return "", fmt.Errorf("pg_dump output is not a supported restore script: %w (stderr: %s)", err, strings.TrimSpace(res.Stderr))
	}
	return ddl, nil
}

func encodeDbSnapshot(database, ddl string) (string, error) {
	ddl = strings.TrimSpace(ddl) + "\n"
	sum := sha256.Sum256([]byte(ddl))
	manifest := dbSnapshot{Format: dbSnapshotFormat, Database: database, DDL: ddl, SHA256: hex.EncodeToString(sum[:])}
	if err := validateDbRestoreScriptCapture(ddl); err != nil {
		return "", err
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		return "", fmt.Errorf("encode snapshot: %w", err)
	}
	return string(data), nil
}

func decodeDbSnapshot(raw, requestedDatabase string) (*dbSnapshot, error) {
	if len(raw) == 0 || len(raw) > maxDbSnapshotLen {
		return nil, fmt.Errorf("snapshot must be non-empty and no larger than %d bytes", maxDbSnapshotLen)
	}
	var manifest dbSnapshot
	dec := json.NewDecoder(bytes.NewBufferString(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&manifest); err != nil {
		return nil, fmt.Errorf("decode snapshot: %w", err)
	}
	if err := ensureJSONEOF(dec); err != nil {
		return nil, err
	}
	if manifest.Format != dbSnapshotFormat {
		return nil, fmt.Errorf("unsupported snapshot format %q (want %q)", manifest.Format, dbSnapshotFormat)
	}
	if manifest.Database != requestedDatabase {
		return nil, fmt.Errorf("snapshot database %q does not match requested database %q", manifest.Database, requestedDatabase)
	}
	if len(manifest.DDL) == 0 || len(manifest.DDL) > maxDbSnapshotLen {
		return nil, fmt.Errorf("snapshot DDL is empty or exceeds the size limit")
	}
	got, err := hex.DecodeString(manifest.SHA256)
	if err != nil || len(got) != sha256.Size {
		return nil, fmt.Errorf("snapshot SHA-256 is malformed")
	}
	want := sha256.Sum256([]byte(manifest.DDL))
	if subtle.ConstantTimeCompare(got, want[:]) != 1 {
		return nil, fmt.Errorf("snapshot SHA-256 mismatch: payload changed after capture")
	}
	if err := validateDbRestoreScript(manifest.DDL); err != nil {
		return nil, err
	}
	return &manifest, nil
}

// validateDbRestoreScriptCapture is the security boundary for a
// freshly dumped whole-database script. Only the plain shapes a
// database of tables, sequences, indexes and schemas produces are
// accepted; anything a reader could not reproduce exactly is
// refused.
func validateDbRestoreScriptCapture(batch string) error {
	return validateDbRestoreScript(batch)
}

func validateDbRestoreScript(batch string) error {
	if strings.TrimSpace(batch) == "" {
		return fmt.Errorf("snapshot DDL is empty")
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
	for _, raw := range statements {
		if err := validateDbStatement(raw, normalized); err != nil {
			return err
		}
	}
	return nil
}

// validateDbStatement accepts one statement of a whole-database
// dump. The accepted set is deliberately the one a plain database
// of tables, owned sequences, indexes and schemas produces:
// functions, triggers, extensions, types, views, policies, roles
// and database-level DDL are refused, not guessed.
func validateDbStatement(raw *pg_query.RawStmt, normalized string) error {
	node := raw.GetStmt().GetNode()
	switch stmt := node.(type) {
	case *pg_query.Node_VariableSetStmt:
		if !allowedDumpSet(stmt.VariableSetStmt.GetName()) {
			return fmt.Errorf("snapshot contains unsupported SET %q", stmt.VariableSetStmt.GetName())
		}
	case *pg_query.Node_SelectStmt:
		if normalizedStatement(normalized, raw) != "select pg_catalog.set_config('search_path', '', false)" {
			return fmt.Errorf("snapshot contains a SELECT other than pg_dump's search_path guard")
		}
	case *pg_query.Node_CreateStmt:
		if err := validateDbCreateTable(stmt.CreateStmt); err != nil {
			return err
		}
	case *pg_query.Node_AlterTableStmt:
		if err := validateDbAlterTable(stmt.AlterTableStmt); err != nil {
			return err
		}
	case *pg_query.Node_IndexStmt:
		if stmt.IndexStmt.GetConcurrent() || stmt.IndexStmt.GetIfNotExists() {
			return fmt.Errorf("snapshot contains a non-plain index")
		}
		if relationName(stmt.IndexStmt.GetRelation()) == "" {
			return fmt.Errorf("snapshot contains an index without a schema-qualified relation")
		}
	case *pg_query.Node_CreateSeqStmt:
		if stmt.CreateSeqStmt.GetIfNotExists() {
			return fmt.Errorf("snapshot contains CREATE SEQUENCE IF NOT EXISTS")
		}
	case *pg_query.Node_AlterSeqStmt:
		if err := validateDbOwnedBy(stmt.AlterSeqStmt); err != nil {
			return err
		}
	case *pg_query.Node_CreateSchemaStmt:
		if stmt.CreateSchemaStmt.GetIfNotExists() {
			return fmt.Errorf("snapshot contains CREATE SCHEMA IF NOT EXISTS")
		}
		if stmt.CreateSchemaStmt.GetSchemaname() == "" {
			return fmt.Errorf("snapshot contains an unnamed schema")
		}
	default:
		return fmt.Errorf("snapshot contains unsupported statement type %T; only table, sequence, index and schema DDL is restorable", node)
	}
	return nil
}

// validateDbCreateTable accepts a plain table. Partitioned,
// inherited and typed tables, and IDENTITY columns, are refused:
// the partition-tree manifest and the per-table formats own those
// shapes.
func validateDbCreateTable(stmt *pg_query.CreateStmt) error {
	if stmt.GetIfNotExists() {
		return fmt.Errorf("snapshot contains CREATE TABLE IF NOT EXISTS")
	}
	if relationName(stmt.GetRelation()) == "" {
		return fmt.Errorf("snapshot contains a table without a schema-qualified name")
	}
	if len(stmt.GetInhRelations()) != 0 || stmt.GetPartbound() != nil || stmt.GetPartspec() != nil || stmt.GetOfTypename() != nil {
		return fmt.Errorf("partitioned, inherited and typed tables are outside this recovery format")
	}
	for _, node := range append(stmt.GetTableElts(), stmt.GetConstraints()...) {
		switch item := node.GetNode().(type) {
		case *pg_query.Node_ColumnDef:
			if item.ColumnDef.GetIdentity() != "" || item.ColumnDef.GetIdentitySequence() != nil {
				return fmt.Errorf("IDENTITY columns are outside this recovery format; SERIAL is supported")
			}
			for _, rawConstraint := range item.ColumnDef.GetConstraints() {
				constraint := rawConstraint.GetConstraint()
				if constraint.GetContype().String() == "CONSTR_IDENTITY" {
					return fmt.Errorf("IDENTITY columns are outside this recovery format; SERIAL is supported")
				}
				if err := requireNamedConstraint(constraint); err != nil {
					return err
				}
			}
		case *pg_query.Node_Constraint:
			if err := requireNamedConstraint(item.Constraint); err != nil {
				return err
			}
		default:
			return fmt.Errorf("snapshot contains an unreadable table element")
		}
	}
	return nil
}

// requireNamedConstraint enforces the pg_dump convention that a
// constraint the restore can name IS named: NOT NULL and column
// DEFAULTs are the inline nameless shapes a plain dump produces,
// every other kind arrives as its own named ALTER TABLE statement.
func requireNamedConstraint(constraint *pg_query.Constraint) error {
	if constraint == nil {
		return fmt.Errorf("snapshot contains an unreadable table constraint")
	}
	if constraint.GetConname() == "" {
		switch constraint.GetContype().String() {
		case "CONSTR_NOTNULL", "CONSTR_DEFAULT":
			return nil
		default:
			return fmt.Errorf("snapshot contains an unnamed constraint")
		}
	}
	return nil
}

// validateDbAlterTable accepts ADD CONSTRAINT and column-default
// statements; every other ALTER TABLE shape is refused.
func validateDbAlterTable(stmt *pg_query.AlterTableStmt) error {
	if stmt.GetMissingOk() {
		return fmt.Errorf("snapshot contains ALTER TABLE ... IF EXISTS")
	}
	if relationName(stmt.GetRelation()) == "" {
		return fmt.Errorf("snapshot contains an ALTER TABLE without a schema-qualified relation")
	}
	cmds := stmt.GetCmds()
	if len(cmds) != 1 {
		return fmt.Errorf("snapshot contains a compound ALTER TABLE")
	}
	cmd := cmds[0].GetAlterTableCmd()
	if cmd == nil {
		return fmt.Errorf("snapshot contains an unreadable ALTER TABLE command")
	}
	switch cmd.GetSubtype().String() {
	case "AT_AddConstraint":
		if cmd.GetDef().GetConstraint().GetConname() == "" {
			return fmt.Errorf("snapshot contains an unnamed constraint")
		}
	case "AT_ColumnDefault", "AT_AlterColumnDefault":
		// pg_dump uses this for SERIAL defaults.
	default:
		return fmt.Errorf("snapshot contains unsupported ALTER TABLE command %s", cmd.GetSubtype().String())
	}
	return nil
}

// validateDbOwnedBy accepts the single pg_dump ownership
// attachment statement.
func validateDbOwnedBy(stmt *pg_query.AlterSeqStmt) error {
	opts := stmt.GetOptions()
	if len(opts) != 1 {
		return fmt.Errorf("snapshot contains an ALTER SEQUENCE outside the owned_by form")
	}
	de := opts[0].GetDefElem()
	if de == nil || de.GetDefname() != "owned_by" {
		return fmt.Errorf("snapshot contains an ALTER SEQUENCE option outside the owned_by form")
	}
	return nil
}
