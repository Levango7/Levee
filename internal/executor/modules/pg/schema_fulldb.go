package pg

// schema_fulldb.go captures and restores a whole database's ordinary
// tables as one faithful full-DML baseline. It exists for the one case
// the per-table full snapshot cannot cover: a table with a user
// trigger, whose function can write to an arbitrary relation. A
// per-table capture refuses such a table outright; a whole-database
// capture instead records every ordinary table's before-image, so the
// restore can return every relation — including any the trigger wrote
// to — to its baseline in one transaction.
//
// Faithfulness requires the restore to suppress user triggers while
// it replays the baseline (session_replication_role = replica, the
// same switch pg_dump's restore uses): otherwise an AFTER trigger on
// one table would write into another table that may already have been
// restored, and no ordering can prevent that for an arbitrary trigger
// graph. The suppression is a session setting inside the restore's
// single psql run, never a persistent database change, and it is
// scoped to this whole-database path only — the per-table and cascade
// paths keep refusing user triggers.
//
// The capture refuses a database that contains a partitioned table
// (partition trees are owned by the per-table partition manifest, not
// this format) or whose ordinary-table count or payload exceeds the
// bounds. The restore verifies the set covers every ordinary table
// currently in the database: a table created after capture is not in
// the baseline and must refuse, not silently skip, so a trigger cannot
// write into a relation the snapshot never captured.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/nexus/levee/internal/channel"
	"github.com/nexus/levee/internal/executor"
	"github.com/nexus/levee/internal/executor/sqlguard"
)

const (
	fullDbSnapshotFormat = "levee.pg.fulldb/v1"
	// maxDbFullSetSize bounds how many ordinary tables a whole-database
	// full snapshot may capture. It is deliberately larger than the
	// per-table cascade-closure bound (maxSchemaSnapshotSetSize), which
	// exists to stop an incidentally captured closure from growing
	// without limit; a whole-database capture is an explicit scope
	// escalation, so its bound is a data-size and table-count guard on
	// a deliberate operation, not a closure guard.
	maxDbFullSetSize = 256
	// maxDbFullSnapshotLen bounds the wrapped manifest, which carries
	// every table's DDL and rows, so it is far larger than the
	// per-table manifest limit.
	maxDbFullSnapshotLen = 64 << 20
)

type fullDbSnapshot struct {
	Format   string   `json:"format"`
	Database string   `json:"database"`
	Tables   []string `json:"tables"`
	SHA256   string   `json:"sha256"`
}

// schemaSnapshotFullDB captures every ordinary table in the connected
// database as one wrapped full-snapshot set. User triggers are NOT
// refused here — that is the point — because the restore returns every
// table, including any a trigger wrote to, to its baseline.
func (m *Module) schemaSnapshotFullDB(ctx context.Context, input executor.ModuleInput) (*executor.ModuleOutput, error) {
	if err := refuseSnapshotPassword(input.Args, "pg.schema_snapshot_full_db"); err != nil {
		return nil, err
	}
	conn := connFromArgs(input)
	database, err := currentDatabase(ctx, input.Channel, conn)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_snapshot_full_db: resolve database: %w", err)
	}
	if err := validateIdent("database", database); err != nil {
		return nil, fmt.Errorf("pg.schema_snapshot_full_db: %w", err)
	}
	partitioned, err := hasPartitionedTables(ctx, input.Channel, conn)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_snapshot_full_db: %w", err)
	}
	if partitioned {
		return nil, fmt.Errorf("pg.schema_snapshot_full_db: the database contains a partitioned table; partition trees are outside this recovery format — author the recovery manually")
	}
	tables, err := ordinaryTables(ctx, input.Channel, conn)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_snapshot_full_db: %w", err)
	}
	if len(tables) == 0 {
		return nil, fmt.Errorf("pg.schema_snapshot_full_db: the database has no ordinary tables to snapshot")
	}
	if len(tables) > maxDbFullSetSize {
		return nil, fmt.Errorf("pg.schema_snapshot_full_db: %d ordinary tables exceed the %d-table whole-database snapshot limit — author the recovery manually", len(tables), maxDbFullSetSize)
	}
	manifests := make([]string, 0, len(tables))
	for _, table := range tables {
		ddl, err := captureWholeDbSchemaDDL(ctx, input.Channel, conn, table)
		if err != nil {
			return nil, fmt.Errorf("pg.schema_snapshot_full_db: capture schema for %q: %w", table, err)
		}
		rows, err := captureFullRows(ctx, input.Channel, conn, table, ddl)
		if err != nil {
			return nil, fmt.Errorf("pg.schema_snapshot_full_db: capture rows for %q: %w", table, err)
		}
		manifest, err := encodeFullSnapshot(table, ddl, rows, nil, true)
		if err != nil {
			return nil, fmt.Errorf("pg.schema_snapshot_full_db: encode %q: %w", table, err)
		}
		manifests = append(manifests, manifest)
	}
	wrapped, err := encodeFullDbSnapshot(database, manifests)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_snapshot_full_db: %w", err)
	}
	return &executor.ModuleOutput{ExitCode: 0, Stdout: wrapped, Changed: false}, nil
}

// schemaRestoreFullDB restores a whole-database full snapshot set. It
// verifies the set still covers every ordinary table in the live
// database — so a user trigger cannot have written into a relation the
// snapshot never captured — then replays the baseline with user
// triggers suppressed for the duration of the restore's single
// transaction.
func (m *Module) schemaRestoreFullDB(ctx context.Context, input executor.ModuleInput, raw string) (*executor.ModuleOutput, error) {
	conn := connFromArgs(input)
	database, err := currentDatabase(ctx, input.Channel, conn)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_restore: resolve database: %w", err)
	}
	manifest, err := decodeFullDbSnapshot(raw, database)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_restore: %w", err)
	}
	if err := refuseSnapshotPassword(input.Args, "pg.schema_restore"); err != nil {
		return nil, err
	}
	// The coverage guard enumerates the live ordinary tables once and
	// memoizes the result, so the per-table restore check does not
	// re-query the catalog for every existing table.
	var live []string
	var liveErr error
	liveDone := false
	guard := func(ctx context.Context, ch channel.Channel, conn pgConn, table string, targets map[string]bool) error {
		if !liveDone {
			live, liveErr = ordinaryTables(ctx, ch, conn)
			liveDone = true
		}
		if liveErr != nil {
			return liveErr
		}
		for _, name := range live {
			if !targets[name] {
				return fmt.Errorf("table %q exists in the database but is outside the snapshot set; a user trigger could have written it after capture, so the set is not a complete baseline — recapture or author the recovery manually", name)
			}
		}
		return nil
	}
	out, err := m.schemaRestoreFullSetGuarded(ctx, input, manifest.Tables, fullSetRestoreOptions{
		maxTables:        maxDbFullSetSize,
		guard:            guard,
		suppressTriggers: true,
		wholeDb:          true,
	})
	if err != nil {
		return nil, err
	}
	out.Stdout = raw
	return out, nil
}

// currentDatabase resolves the connection's database name.
func currentDatabase(ctx context.Context, ch channel.Channel, conn pgConn) (string, error) {
	out, err := runPsqlRead(ctx, ch, conn, "SELECT current_database()")
	if err != nil {
		return "", err
	}
	if out.ExitCode != 0 {
		return "", fmt.Errorf("current_database() failed: %s", strings.TrimSpace(out.Stderr))
	}
	database := strings.TrimSpace(out.Stdout)
	if database == "" || strings.ContainsAny(database, "\r\n") {
		return "", fmt.Errorf("server returned an invalid database name %q", database)
	}
	return database, nil
}

// ordinaryTables returns every ordinary (non-partitioned) table in the
// user schemas, schema-qualified and ordered. System catalogs are
// excluded: they are not part of a recoverable application baseline.
func ordinaryTables(ctx context.Context, ch channel.Channel, conn pgConn) ([]string, error) {
	query := `SELECT n.nspname || '.' || c.relname
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind = 'r' AND NOT c.relispartition
AND n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
ORDER BY 1`
	out, err := runPsqlRead(ctx, ch, conn, query)
	if err != nil {
		return nil, fmt.Errorf("enumerate ordinary tables: %w", err)
	}
	if out.ExitCode != 0 {
		return nil, fmt.Errorf("enumerate ordinary tables failed: %s", strings.TrimSpace(out.Stderr))
	}
	var tables []string
	for _, line := range strings.Split(strings.TrimSpace(out.Stdout), "\n") {
		if line == "" {
			continue
		}
		valid, err := sqlguard.TableList(map[string]any{"tables": []any{line}}, "tables")
		if err != nil || len(valid) != 1 || valid[0] != line {
			return nil, fmt.Errorf("server returned an invalid table name %q", line)
		}
		tables = append(tables, line)
	}
	return tables, nil
}

// hasPartitionedTables reports whether any user schema holds a
// partitioned table. Partition trees are captured by the per-table
// partition manifest, not this whole-database format, so their presence
// must refuse the capture rather than silently skip a relation.
func hasPartitionedTables(ctx context.Context, ch channel.Channel, conn pgConn) (bool, error) {
	query := `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind = 'p' AND n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')`
	out, err := runPsqlRead(ctx, ch, conn, query)
	if err != nil {
		return false, fmt.Errorf("partition check: %w", err)
	}
	if out.ExitCode != 0 {
		return false, fmt.Errorf("partition check failed: %s", strings.TrimSpace(out.Stderr))
	}
	return strings.TrimSpace(out.Stdout) != "0", nil
}

func encodeFullDbSnapshot(database string, tables []string) (string, error) {
	payload := strings.Join(tables, "\n")
	sum := sha256.Sum256([]byte(payload))
	manifest := fullDbSnapshot{Format: fullDbSnapshotFormat, Database: database, Tables: tables, SHA256: hex.EncodeToString(sum[:])}
	data, err := json.Marshal(manifest)
	if err != nil {
		return "", fmt.Errorf("encode whole-database snapshot: %w", err)
	}
	if len(data) > maxDbFullSnapshotLen {
		return "", fmt.Errorf("whole-database snapshot exceeds the %d-byte size limit", maxDbFullSnapshotLen)
	}
	return string(data), nil
}

func decodeFullDbSnapshot(raw, requestedDatabase string) (*fullDbSnapshot, error) {
	if len(raw) == 0 || len(raw) > maxDbFullSnapshotLen {
		return nil, fmt.Errorf("whole-database snapshot must be non-empty and no larger than %d bytes", maxDbFullSnapshotLen)
	}
	var manifest fullDbSnapshot
	dec := json.NewDecoder(bytes.NewBufferString(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&manifest); err != nil {
		return nil, fmt.Errorf("decode whole-database snapshot: %w", err)
	}
	if err := ensureJSONEOF(dec); err != nil {
		return nil, err
	}
	if manifest.Format != fullDbSnapshotFormat {
		return nil, fmt.Errorf("unsupported whole-database snapshot format %q", manifest.Format)
	}
	if manifest.Database != requestedDatabase {
		return nil, fmt.Errorf("whole-database snapshot database %q does not match requested database %q", manifest.Database, requestedDatabase)
	}
	if len(manifest.Tables) == 0 || len(manifest.Tables) > maxDbFullSetSize {
		return nil, fmt.Errorf("whole-database snapshot must contain 1..%d tables", maxDbFullSetSize)
	}
	got, err := hex.DecodeString(manifest.SHA256)
	if err != nil || len(got) != sha256.Size {
		return nil, fmt.Errorf("whole-database snapshot SHA-256 is malformed")
	}
	want := sha256.Sum256([]byte(strings.Join(manifest.Tables, "\n")))
	if subtle.ConstantTimeCompare(got, want[:]) != 1 {
		return nil, fmt.Errorf("whole-database snapshot SHA-256 mismatch: payload changed after capture")
	}
	for _, table := range manifest.Tables {
		if !isFullSnapshotManifest(table) {
			return nil, fmt.Errorf("whole-database snapshot contains a non-full-snapshot table manifest")
		}
	}
	return &manifest, nil
}

func isFullDbSnapshotManifest(raw string) bool {
	var header struct {
		Format string `json:"format"`
	}
	return json.Unmarshal([]byte(raw), &header) == nil && header.Format == fullDbSnapshotFormat
}
