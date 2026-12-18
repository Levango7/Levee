// Package pg implements the LEVEE PostgreSQL module: the database-change
// wedge's second execution surface (design doc section 2.1 database-layer
// coverage). Before it, `mysql.query` was the only way to change a database
// from a governed workflow — a database-change product that could not touch
// the database most of its customers run.
//
// Like the mysql module it drives the server through the channel's shell
// access: it assumes the `psql` client is installed on the target host or
// reachable through the execution user's PATH. All SQL travels base64-encoded
// through a pipe so SQL text never appears on a shell command line — this
// closes the injection surface that quoting-based approaches leave open (a
// payload containing quotes, backticks or $(...) cannot escape the pipe).
//
// Actions:
//
//   - query: run args["sql"] against the database given by the optional
//     args["database"] (psql falls back to the user name, as it does
//     natively). Idempotent DDL/DML by AUTHORSHIP: the module declares itself
//     non-idempotent because it cannot verify that the SQL is safe to re-run
//     (CREATE TABLE IF NOT EXISTS and INSERT ... ON CONFLICT are, a bare
//     INSERT is not). Changed mirrors the exit code.
//
//   - schema_snapshot: capture the pre-change definition of the tables named
//     by args["tables"] into the step's stdout — which the run persists as
//     evidence. Put it BEFORE the step that alters those tables. PostgreSQL
//     has no SHOW CREATE TABLE, so this is an INTROSPECTION dump (columns,
//     constraints, indexes, read from information_schema / pg_catalog), not
//     pg_dump output: the capture says so itself, because a reader who takes
//     it for a restorable dump would be wrong. An unknown table is an ERROR
//     (an existence guard runs first), never an empty capture. Read-only:
//     Changed is always false. It does NOT generate an undo; see
//     docs/blocked-items.md D-5.
//
//   - schema_snapshot_ddl / schema_restore: the separate recovery path. The
//     first captures a versioned pg_dump payload for one resolved table; the
//     second accepts only that validated format and only when the relation is
//     absent, then verifies a fresh dump. It never restores rows or overwrites
//     an existing relation. A partitioned table is captured as one partition
//     tree (parent + every descendant partition) and restored as a whole in a
//     single transaction, so a partition is never left parentless.
//
//   - schema_undo / schema_undo_apply: the in-place recovery path for a
//     relation that still exists. schema_undo diffs two snapshots and returns
//     the reverse DDL (pure computation); schema_undo_apply takes the same
//     pair and runs the generated DDL through raw psql in one transaction.
//     It exists because the generated undo contains DROP INDEX, which
//     pg.query's destructive guard rejects — and it only ever executes
//     generator output, never author-supplied SQL, so the guard's boundary
//     is preserved.
//
//   - schema_snapshot_db / schema_restore_db: the database-level
//     recovery path. schema_snapshot_db captures the whole connected
//     database in one pg_dump run — a single-transaction consistent
//     point over every table, sequence, index and schema at once;
//     schema_restore_db recreates that database only when it does not
//     exist, applies the manifest in one transaction and re-dumps for
//     byte comparison. It never overwrites an existing database, and
//     DROP DATABASE is not invertible here (SR-06 stays fail-closed).
//
//   - schema_snapshot_full_db: the whole-database full-DML baseline,
//     for the one case the per-table full snapshot cannot cover — a
//     table with a user trigger, whose function can write to an
//     arbitrary relation. It captures every ordinary table's
//     before-image in one wrapped set; the matching restore (through
//     schema_restore, which detects the wrapped format) returns every
//     table to baseline in one transaction with user triggers
//     suppressed, after verifying the set still covers every live
//     ordinary table. It is the faithful escalation: nothing a
//     trigger wrote is left stale.
//
// Credentials: the module NEVER accepts a password argument. The design's
// security note is that credentials do not travel on a command line, and the
// only way to honour that over a shell channel is to let the target's own
// client configuration supply them — a `~/.pgpass` file (mode 0600) or peer
// authentication. `args["password"]` is refused loudly rather than silently
// ignored: an accepted-but-unused credential input is how an operator ends up
// debugging an authentication failure they cannot see.
//
// ON_ERROR_STOP=1 is not optional: without it psql exits 0 after a failed
// statement, and the run would report success for a change that never
// happened.
package pg

import (
	"context"
	"encoding/base64"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/nexus/levee/internal/channel"
	"github.com/nexus/levee/internal/executor"
	"github.com/nexus/levee/internal/executor/sqlguard"
)

// Module is the pg module singleton. It is stateless and safe for concurrent
// use.
type Module struct{}

// New returns a new pg module.
func New() *Module { return &Module{} }

// Name returns the module identifier used by workflow steps (`action: pg.query`).
func (Module) Name() string { return "pg" }

// Actions lists the verbs this module supports.
func (Module) Actions() []string {
	return []string{"query", "schema_snapshot", "schema_snapshot_ddl", "schema_snapshot_full", "schema_restore", "schema_undo", "schema_undo_apply", "schema_snapshot_db", "schema_restore_db", "schema_snapshot_full_db", "preflight"}
}

// Idempotent reports whether the module declares itself idempotent. It answers
// false: `query` is idempotent-by-authorship, but the module cannot verify the
// author's claim, and the executor uses this hint for retry/resume decisions —
// claiming idempotence the module cannot check would let a retry re-run a bare
// INSERT.
func (Module) Idempotent() bool { return false }

// Execute dispatches to the module's actions.
func (m *Module) Execute(ctx context.Context, action string, input executor.ModuleInput) (*executor.ModuleOutput, error) {
	switch action {
	case "query":
		return m.query(ctx, input)
	case "schema_snapshot":
		return m.schemaSnapshot(ctx, input)
	case "schema_snapshot_ddl":
		return m.schemaSnapshotDDL(ctx, input)
	case "schema_snapshot_full":
		return m.schemaSnapshotFull(ctx, input)
	case "schema_restore":
		return m.schemaRestore(ctx, input)
	case "schema_undo":
		return m.schemaUndo(input)
	case "schema_undo_apply":
		return m.schemaUndoApply(ctx, input)
	case "schema_snapshot_db":
		return m.schemaSnapshotDB(ctx, input)
	case "schema_restore_db":
		return m.schemaRestoreDB(ctx, input)
	case "schema_snapshot_full_db":
		return m.schemaSnapshotFullDB(ctx, input)
	case "preflight":
		return m.preflight(ctx, input)
	default:
		return nil, fmt.Errorf("pg: unsupported action %q", action)
	}
}

// --- connection --------------------------------------------------------------

// pgConn captures the connection parameters shared by every action.
type pgConn struct {
	Host     string
	Port     string
	User     string
	Database string
}

// defaultPort is psql's own default, stated here so the refusal messages and
// the built command agree about what "no port given" means.
const defaultPort = "5432"

// connFromArgs builds a pgConn from the action arguments. user defaults to
// "postgres"; port defaults to 5432; host defaults to the target host the
// channel is connected to (args["host"] overrides for a database that does not
// live on the target itself).
func connFromArgs(input executor.ModuleInput) pgConn {
	c := pgConn{
		User: "postgres",
		Port: defaultPort,
		Host: input.Target.Host(),
	}
	if v, ok := stringOk(input.Args, "host"); ok && v != "" {
		c.Host = v
	}
	if v, ok := stringOk(input.Args, "port"); ok && v != "" {
		c.Port = v
	}
	if v, ok := stringOk(input.Args, "user"); ok && v != "" {
		c.User = v
	}
	if v, ok := stringOk(input.Args, "database"); ok {
		c.Database = v
	}
	return c
}

// --- query -------------------------------------------------------------------

// query runs args["sql"] through psql with ON_ERROR_STOP, so a failed statement
// fails the step instead of being reported as a successful no-op.
func (m *Module) query(ctx context.Context, input executor.ModuleInput) (*executor.ModuleOutput, error) {
	// Every branch before runPsql refuses the step before any psql command is
	// sent, so it must not be recorded as a dispatched failure.
	sqlText, err := stringArg(input.Args, "sql")
	if err != nil {
		return nil, executor.NotExecuted(fmt.Errorf("pg.query: %w", err))
	}
	if strings.TrimSpace(sqlText) == "" {
		return nil, executor.NotExecuted(fmt.Errorf("pg.query: empty sql"))
	}
	// Refuse a password argument instead of ignoring it. See the package doc:
	// an accepted-but-unused credential input is a silent auth failure.
	if v, ok := stringOk(input.Args, "password"); ok && v != "" {
		return nil, executor.NotExecuted(fmt.Errorf("pg.query: args.password is not supported — LEVEE never puts credentials on a command line; " +
			"configure ~/.pgpass (mode 0600) or peer authentication on the target and drop the argument"))
	}
	// Same R2 boundary as mysql.query, from the same classifier: the rule is
	// about the SQL, not about the client binary.
	if err := sqlguard.RejectDestructive(sqlText, "pg.query"); err != nil {
		return nil, executor.NotExecuted(fmt.Errorf("pg.query: %w", err))
	}

	conn := connFromArgs(input)
	out, err := runPsql(ctx, input.Channel, conn, sqlText)
	if err != nil {
		return nil, fmt.Errorf("pg.query: %w", err)
	}
	return out, nil
}

// --- plumbing ----------------------------------------------------------------

// hostRe matches the characters a host may contain: letters, digits, dot,
// colon, hyphen and brackets (IPv6 literals). Mirrors the mysql module's guard
// so the two surfaces accept the same targets.
var hostRe = regexp.MustCompile(`^[A-Za-z0-9._:\-\[\]]+$`)

// identRe matches identifiers (database, user) that may be spliced into the
// command: PostgreSQL allows more than this, but the connection flags here are
// built by string interpolation, so the accepted set is deliberately the one
// that cannot change the meaning of the command line.
var identRe = regexp.MustCompile(`^[A-Za-z0-9_$]+$`)

func validateHost(s string) error {
	if s == "" || !hostRe.MatchString(s) {
		return fmt.Errorf("invalid host %q: only letters, digits, dot, colon, hyphen and brackets are allowed", s)
	}
	return nil
}

func validateIdent(kind, s string) error {
	if s == "" || !identRe.MatchString(s) {
		return fmt.Errorf("invalid %s %q: only letters, digits, underscore and dollar are allowed", kind, s)
	}
	return nil
}

// runPsql builds the psql invocation for conn. SQL is passed on stdin via a
// base64 pipe; the connection flags are identifier-validated and therefore
// safe to interpolate.
//
// -X ignores ~/.psqlrc (a target-side config file must not change what this
// command prints); -q/-t/-A make the output machine-parseable.
//
// Changed mirrors the exit code because query is the caller that matters
// here; a read-only caller uses runPsqlRead, which reports Changed=false
// instead of telling the evidence the change already happened.
func runPsql(ctx context.Context, ch channel.Channel, conn pgConn, sql string) (*executor.ModuleOutput, error) {
	return runPsqlChanged(ctx, ch, conn, sql, true)
}

func runPsqlRead(ctx context.Context, ch channel.Channel, conn pgConn, sql string) (*executor.ModuleOutput, error) {
	return runPsqlChanged(ctx, ch, conn, sql, false)
}

func validateConnection(conn pgConn) error {
	if err := validateHost(conn.Host); err != nil {
		return err
	}
	if err := validateIdent("user", conn.User); err != nil {
		return err
	}
	if conn.Database != "" {
		if err := validateIdent("database", conn.Database); err != nil {
			return err
		}
	}
	if p := strings.TrimSpace(conn.Port); p != "" {
		port, err := strconv.Atoi(p)
		if err != nil || port < 1 || port > 65535 {
			return fmt.Errorf("invalid port %q: must be a decimal number from 1 to 65535", conn.Port)
		}
	}
	return nil
}

func runPsqlChanged(ctx context.Context, ch channel.Channel, conn pgConn, sql string, changed bool) (*executor.ModuleOutput, error) {
	if err := validateConnection(conn); err != nil {
		return nil, executor.NotExecuted(err)
	}

	// base64(UTF-8 SQL) contains only [A-Za-z0-9+/=] — it cannot break out of
	// the command line.
	encoded := base64.StdEncoding.EncodeToString([]byte(sql))
	cmd := fmt.Sprintf("base64 -d <<'LEVEE_EOF' | psql -X -q -t -A -v ON_ERROR_STOP=1 -h %s -p %s -U %s",
		conn.Host, conn.Port, conn.User)
	if conn.Database != "" {
		cmd += " -d " + conn.Database
	}
	cmd += fmt.Sprintf("\n%s\nLEVEE_EOF", encoded)

	res, err := ch.Exec(ctx, cmd)
	if err != nil {
		return nil, fmt.Errorf("pg: channel exec: %w", err)
	}
	return &executor.ModuleOutput{
		ExitCode: res.ExitCode,
		Stdout:   res.Stdout,
		Stderr:   res.Stderr,
		Duration: res.Duration,
		Changed:  changed && res.ExitCode == 0,
	}, nil
}

// stringArg reads a required string argument, naming the action in the error.
func stringArg(args map[string]any, key string) (string, error) {
	v, ok := args[key]
	if !ok {
		return "", fmt.Errorf("missing required argument %q", key)
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("argument %q must be a string, got %T", key, v)
	}
	return s, nil
}

// stringOk reads an optional string argument.
func stringOk(args map[string]any, key string) (string, bool) {
	v, ok := args[key]
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

func init() {
	executor.RegisterModule(New())
}
