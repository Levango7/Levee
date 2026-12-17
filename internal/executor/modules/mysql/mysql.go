// Package mysql implements the LEVEE MySQL module (design doc section 2.1
// database-layer coverage, scenario "数据库 schema 变更" / "数据库主从切换").
//
// The module drives a MySQL server through the channel's shell access: it
// assumes the mysql client (and, for pt_osc, the pt-online-schema-change
// binary) is installed on the target host or reachable through the PATH of
// the execution user. All SQL travels base64-encoded through a pipe so that
// SQL text never appears on a shell command line — this closes the
// injection surface that quoting-based approaches leave open (a SQL payload
// containing quotes, backticks or $(...) cannot escape the pipe).
//
// Actions:
//
//   - query: run args["sql"] against the database given by the optional
//     args["database"]. Idempotent DDL/DML: the module declares itself
//     idempotent because the caller (workflow author) is expected to author
//     idempotent SQL (e.g. CREATE TABLE IF NOT EXISTS, INSERT ... ON
//     DUPLICATE KEY). Changed mirrors the exit code.
//
//   - pt_osc: run an online schema change via pt-online-schema-change on
//     args["table"] with args["alter"]. The alter clause is validated
//     against a strict whitelist (add/drop/modify column, rename, index,
//     default, charset) because it is spliced into the pt-osc command line.
//     Non-idempotent: re-running pt-osc on an already-migrated table fails
//     harmlessly (pt-osc detects the missing trigger/column), but the
//     module conservatively reports false.
//
//   - replica_switch: repoint the target replica to an already-promoted new
//     primary given by args["new_primary"]. Verify writable/GTID coverage,
//     drain relay logs, preserve replication credentials, and confirm healthy
//     IO/SQL threads. An already-healthy target is a read-only no-op; topology
//     mutation remains high-risk and non-idempotent. The
//     module refuses to run unless the workflow author marked the step
//     irreversible (args["confirm"] == "yes") — replica topology changes
//     are exactly the class of operation R4 exists for.
//
//   - schema_snapshot: capture the pre-change definition of the tables named
//     by args["tables"] (SHOW CREATE TABLE, the server's own canonical DDL)
//     into the step's stdout — which the run persists as evidence. Put it
//     BEFORE the step that alters those tables: it is the only record of what
//     the table looked like, and a DDL that cannot be read back (the frozen
//     grammar does not expose ALTER bodies — plan-time SR-08) cannot be
//     inverted without it. Read-only: Changed is always false.
//
//   - schema_undo: diff the before and after CREATE TABLE snapshots
//     (args["before"] / args["after"]) and return the ALTER statements
//     that revert after back to before (D-5). Pure computation, no
//     database, Changed=false. Fail-closed: foreign-key changes,
//     table-option changes, column reordering and anything the strict
//     parser cannot read are refused, never guessed.
//
// Credential handling: the module reads args["user"] (default "root").
// Authentication itself comes from the TARGET's own client configuration
// (~/.my.cnf, mode 0600) — the design's security note is that credentials never
// travel on a command line, and over a shell channel there is no way to hand a
// password to the client without putting it in argv.
//
// `args["password"]` is REFUSED, not ignored. The module used to read it into a
// struct field that no code path consumed, while this comment claimed it was
// written to a 0600 temp options file — so an operator who supplied a password
// got an authentication failure with no hint that their input had been
// discarded. An accepted-but-unused credential input is worse than an absent
// one; it is now a loud error that names the supported alternative.
package mysql

import (
	"context"
	"encoding/base64"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/nexus/levee/internal/channel"
	"github.com/nexus/levee/internal/executor"
	"github.com/nexus/levee/internal/executor/preflight"
	"github.com/nexus/levee/internal/executor/sqlguard"

	"github.com/xwb1989/sqlparser"
)

// Module is the mysql module singleton. It is stateless and safe for
// concurrent use.
type Module struct{}

// New returns a fresh mysql Module.
func New() *Module { return &Module{} }

// Name returns the module registry key.
func (Module) Name() string { return "mysql" }

// Actions returns the supported action verbs.
func (Module) Actions() []string {
	return []string{"query", "pt_osc", "replica_switch", "schema_snapshot", "schema_restore", "schema_undo", "preflight"}
}

// Idempotent reports whether the module declares itself idempotent. Only
// query is idempotent-by-authorship; pt_osc and replica_switch are not.
// The executor uses the module-level hint for retry/resume decisions, so a
// mixed module must answer conservatively for its worst action.
func (Module) Idempotent() bool { return false }

// Execute dispatches to query / pt_osc / replica_switch based on action.
func (m *Module) Execute(ctx context.Context, action string, input executor.ModuleInput) (*executor.ModuleOutput, error) {
	if port, ok := stringOk(input.Args, "port"); ok && port != "" {
		if err := validatePort(port); err != nil {
			return nil, executor.NotExecuted(err)
		}
	}
	switch action {
	case "query":
		return m.query(ctx, input)
	case "pt_osc":
		return m.ptOsc(ctx, input)
	case "replica_switch":
		return m.replicaSwitch(ctx, input)
	case "schema_snapshot":
		return m.schemaSnapshot(ctx, input)
	case "schema_restore":
		return m.schemaRestore(ctx, input)
	case "schema_undo":
		return m.schemaUndo(input)
	case "preflight":
		return m.preflight(ctx, input)
	default:
		return nil, fmt.Errorf("mysql: unsupported action %q", action)
	}
}

// --- shared plumbing --------------------------------------------------------

func validatePort(port string) error {
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("mysql: invalid port %q: must be a decimal number from 1 to 65535", port)
	}
	return nil
}

// mysqlConn captures the connection parameters shared by every action.
type mysqlConn struct {
	Host     string
	Port     string
	User     string
	Database string
}

// connFromArgs builds a mysqlConn from the action arguments. user defaults
// to "root"; port defaults to "3306"; host defaults to the target host the
// channel is connected to (args["host"] overrides for remote databases).
//
// There is no Password field on purpose: credentials must come from the
// target's own client configuration (~/.my.cnf). `args["password"]` is refused
// by query() rather than carried here — see the package comment.
func connFromArgs(input executor.ModuleInput) mysqlConn {
	c := mysqlConn{
		User:     "root",
		Port:     "3306",
		Host:     input.Target.Host(),
		Database: "",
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

// validateIdent rejects identifiers (database, table, column, user)
// containing anything beyond [A-Za-z0-9_$] so they can be spliced into
// command lines safely. Hostnames are NOT validated by this rule — they
// legally contain dots and hyphens (see validateHost).
var identRe = regexp.MustCompile(`^[A-Za-z0-9_$]+$`)

func validateIdent(kind, s string) error {
	if s == "" {
		return fmt.Errorf("%s must not be empty", kind)
	}
	if !identRe.MatchString(s) {
		return fmt.Errorf("invalid %s %q: only letters, digits, underscore and $ are allowed", kind, s)
	}
	return nil
}

// hostRe matches safe hostnames / IP literals: letters, digits, dots,
// hyphens (DNS) plus IPv6 colons and bracket forms. Anything that could
// terminate a shell word or start a substitution (space, ;, &, |, $, `,
// quotes, parens) is rejected.
var hostRe = regexp.MustCompile(`^[A-Za-z0-9._:\-\[\]]+$`)

func validateHost(kind, s string) error {
	if s == "" {
		return fmt.Errorf("%s must not be empty", kind)
	}
	if !hostRe.MatchString(s) {
		return fmt.Errorf("invalid %s %q: only letters, digits, dot, colon, hyphen and brackets are allowed", kind, s)
	}
	return nil
}

// runMysql builds the mysql client invocation for conn. SQL is passed on
// stdin via a base64 pipe; the connection flags are identifier-validated
// and therefore safe to interpolate.
//
// Changed mirrors the exit code, because every caller of this helper
// (query, replica_switch) issues statements that change the server. A
// read-only caller uses runMysqlRead instead: reporting Changed=true for a
// snapshot would tell the run's evidence that the change had happened.
func runMysql(ctx context.Context, ch channel.Channel, conn mysqlConn, sql string) (*executor.ModuleOutput, error) {
	return runMysqlChanged(ctx, ch, conn, sql, true)
}

// runMysqlRead runs a read-only statement through the same invocation.
func runMysqlRead(ctx context.Context, ch channel.Channel, conn mysqlConn, sql string) (*executor.ModuleOutput, error) {
	return runMysqlChanged(ctx, ch, conn, sql, false)
}

// runMysqlReadNamed retains field names for vertical SHOW output. The usual
// -N mode is right for scalar probes but turns SHOW ...\G into unnamed values.
func runMysqlReadNamed(ctx context.Context, ch channel.Channel, conn mysqlConn, sql string) (*executor.ModuleOutput, error) {
	return runMysqlChangedMode(ctx, ch, conn, sql, false, true, false)
}

// runMysqlReadRaw keeps newlines unescaped (--raw) so the multi-line
// EXPLAIN FORMAT=JSON documents the preflight probe asks for survive for the
// structured parser; batch mode alone would turn them into literal \n outside
// JSON string context and make the document unparseable.
func runMysqlReadRaw(ctx context.Context, ch channel.Channel, conn mysqlConn, sql string) (*executor.ModuleOutput, error) {
	return runMysqlChangedMode(ctx, ch, conn, sql, false, false, true)
}

func runMysqlChanged(ctx context.Context, ch channel.Channel, conn mysqlConn, sql string, changed bool) (*executor.ModuleOutput, error) {
	return runMysqlChangedMode(ctx, ch, conn, sql, changed, false, false)
}

func runMysqlChangedMode(ctx context.Context, ch channel.Channel, conn mysqlConn, sql string, changed, columnNames, raw bool) (*executor.ModuleOutput, error) {
	if err := validateHost("host", conn.Host); err != nil {
		return nil, executor.NotExecuted(err)
	}
	if err := validateIdent("user", conn.User); err != nil {
		return nil, executor.NotExecuted(err)
	}
	if conn.Database != "" {
		if err := validateIdent("database", conn.Database); err != nil {
			return nil, executor.NotExecuted(err)
		}
	}

	// base64(UTF-8 SQL) contains only [A-Za-z0-9+/=] — it cannot break out
	// of the command line. Batch mode keeps output machine-parseable.
	flags := "-N -B"
	if columnNames {
		flags = "-B --column-names"
	}
	if raw {
		flags += " -r"
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(sql))
	cmd := fmt.Sprintf("base64 -d <<'LEVEE_EOF' | mysql %s -h %s -P %s -u %s",
		flags, conn.Host, conn.Port, conn.User)
	if conn.Database != "" {
		cmd += " " + conn.Database
	}
	cmd += fmt.Sprintf("\n%s\nLEVEE_EOF", encoded)
	return runRemote(ctx, ch, cmd, changed)
}

// runRemote executes cmd on the target and wraps the result in a
// ModuleOutput. changed mirrors the exit code as with the other modules.
func runRemote(ctx context.Context, ch channel.Channel, cmd string, changed bool) (*executor.ModuleOutput, error) {
	res, err := ch.Exec(ctx, cmd)
	if err != nil {
		return nil, fmt.Errorf("mysql: channel exec: %w", err)
	}
	return &executor.ModuleOutput{
		ExitCode: res.ExitCode,
		Stdout:   res.Stdout,
		Stderr:   res.Stderr,
		Duration: res.Duration,
		Changed:  changed && res.ExitCode == 0,
	}, nil
}

// --- query ------------------------------------------------------------------

// query runs args["sql"] (idempotent-by-authorship). Database is optional
// and taken from args["database"].
func (m *Module) query(ctx context.Context, input executor.ModuleInput) (*executor.ModuleOutput, error) {
	// Every branch before runMysql refuses the step before any mysql client
	// command is sent, so it must not be recorded as a dispatched failure.
	sqlText, err := stringArg(input.Args, "sql")
	if err != nil {
		return nil, executor.NotExecuted(fmt.Errorf("mysql.query: %w", err))
	}
	if strings.TrimSpace(sqlText) == "" {
		return nil, executor.NotExecuted(fmt.Errorf("mysql.query: empty sql"))
	}
	// Refuse a password argument instead of ignoring it (see the package
	// comment): silently dropping it turns into an auth failure the operator
	// cannot explain.
	if v, ok := stringOk(input.Args, "password"); ok && v != "" {
		return nil, executor.NotExecuted(fmt.Errorf("mysql.query: args.password is not supported — LEVEE never puts credentials on a command line; " +
			"configure ~/.my.cnf (mode 0600) on the target and drop the argument"))
	}
	// Guard: multi-statement payloads with destructive verbs are rejected
	// unless explicitly marked. query is the "safe" action; DROP/DROP
	// DATABASE belongs in a workflow marked irreversible (design R2/R4).
	// The classifier is shared with pg.query — the rule is about the SQL, not
	// about the client binary.
	if err := sqlguard.RejectDestructive(sqlText, "mysql.query"); err != nil {
		return nil, executor.NotExecuted(fmt.Errorf("mysql.query: %w", err))
	}

	conn := connFromArgs(input)
	out, err := runMysql(ctx, input.Channel, conn, sqlText)
	if err != nil {
		return nil, fmt.Errorf("mysql.query: %w", err)
	}
	return out, nil
}

// The R2 boundary (destructive statement classification) lives in
// internal/executor/sqlguard: pg.query enforces the same rule, and the rule is
// about the SQL rather than about the client binary. Keeping a private copy
// here was how the two modules would eventually disagree about whether
// `DROP TABLE` is destructive.

// --- schema_snapshot --------------------------------------------------------

// schemaSnapshot captures the definition of args["tables"] before a change
// touches them. The output (one `table<TAB>CREATE TABLE ...` line per table,
// thanks to -N -B) is the step's stdout, which the run persists as evidence.
//
// Why SHOW CREATE TABLE and not a reconstruction from information_schema: it
// is the SERVER's own canonical DDL — character set, collation, engine, column
// types, keys and options exactly as this server understands them, with no
// reassembly step that could differ from what a restore would need. The
// grammar's inability to read DDL bodies (SR-08) is precisely why the text has
// to come from the server rather than from LEVEE.
//
// A missing table is NOT a soft failure: the mysql client aborts a batch on the
// first error (that is the default; `--force` is what suppresses it and is
// deliberately absent), so the step fails and the batch stops. Recording an
// empty snapshot and continuing would leave evidence that reads like "this
// table has no definition".
func (m *Module) schemaSnapshot(ctx context.Context, input executor.ModuleInput) (*executor.ModuleOutput, error) {
	tables, err := sqlguard.TableList(input.Args, "tables")
	if err != nil {
		return nil, fmt.Errorf("mysql.schema_snapshot: %w", err)
	}
	// Same refusal as query: an accepted-but-unused credential input turns
	// into an authentication failure the operator cannot explain.
	if v, ok := stringOk(input.Args, "password"); ok && v != "" {
		return nil, fmt.Errorf("mysql.schema_snapshot: args.password is not supported — LEVEE never puts credentials on a command line; " +
			"configure ~/.my.cnf (mode 0600) on the target and drop the argument")
	}
	conn := connFromArgs(input)
	out, err := runMysqlRead(ctx, input.Channel, conn, snapshotSQL(tables))
	if err != nil {
		return nil, fmt.Errorf("mysql.schema_snapshot: %w", err)
	}
	return out, nil
}

// snapshotSQL renders one SHOW CREATE TABLE per table, in the author's order.
//
// The names are backtick-quoted with any embedded backtick doubled. That is
// belt-and-braces: sqlguard.TableList has already restricted the names to a
// character set that cannot contain a backtick, and the quoting keeps this
// builder correct even if that validation is ever loosened.
func snapshotSQL(tables []string) string {
	var b strings.Builder
	b.WriteString("-- levee.schema_snapshot\n")
	for _, t := range tables {
		fmt.Fprintf(&b, "SHOW CREATE TABLE %s;\n", quoteMySQLIdent(t))
	}
	return b.String()
}

// preflight captures LIVE impact facts for the tables a change touches, on
// the target machine and before anything mutates it (D-7). It is strictly
// read-only and fail-closed: EXPLAIN estimates and information_schema row
// counts are parsed into a structured report (internal/executor/preflight)
// whose header and JSON "notice" say what the numbers are, and any error (bad
// args, channel failure, non-zero exit, empty output, unparseable EXPLAIN) is
// an error — never a fabricated number. Lock DURATION is deliberately NOT
// reported: EXPLAIN does not yield it, and inventing a second count would make
// an approver stop asking. Changed=false so the run's evidence does not claim
// a mutation.
func (m *Module) preflight(ctx context.Context, input executor.ModuleInput) (*executor.ModuleOutput, error) {
	tables, err := sqlguard.TableList(input.Args, "tables")
	if err != nil {
		return nil, fmt.Errorf("mysql.preflight: %w", err)
	}
	if len(tables) == 0 {
		return nil, fmt.Errorf("mysql.preflight: tables is required")
	}
	if v, ok := stringOk(input.Args, "password"); ok && v != "" {
		return nil, fmt.Errorf("mysql.preflight: args.password is not supported — credentials come from ~/.my.cnf on the target")
	}
	conn := connFromArgs(input)
	out, err := runMysqlReadRaw(ctx, input.Channel, conn, preflightSQL(tables))
	if err != nil {
		return nil, fmt.Errorf("mysql.preflight: %w", err)
	}
	if out.ExitCode != 0 || strings.TrimSpace(out.Stdout) == "" {
		return nil, fmt.Errorf("mysql.preflight: live probe failed (exit=%d, empty output=%t) — refusing to guess impact numbers",
			out.ExitCode, strings.TrimSpace(out.Stdout) == "")
	}
	report, err := preflight.ParseMySQL(out.Stdout)
	if err != nil {
		return nil, fmt.Errorf("mysql.preflight: cannot structure EXPLAIN output: %w", err)
	}
	structured, err := preflight.Attach(out.Stdout, report)
	if err != nil {
		return nil, fmt.Errorf("mysql.preflight: render structured report: %w", err)
	}
	out.Stdout = structured
	return out, nil
}

// preflightSQL renders the live, read-only probe. Each table gets an
// EXPLAIN FORMAT=JSON (optimizer ESTIMATE of rows/plan, one machine-readable
// document per table) and an information_schema row-count ESTIMATE. The
// comment is echoed into stdout by the Go side (preflight.Attach) because SQL
// comments never reach the client's output.
//
// No WHERE predicate: `WHERE 1=0` is folded by the optimizer into
// "Impossible WHERE" and reports no table plan at all (verified against
// MySQL 8.4), so the earlier probe measured nothing it claimed to measure.
// EXPLAIN does not execute the statement, so a plain SELECT * is read-only.
func preflightSQL(tables []string) string {
	var b strings.Builder
	b.WriteString("-- levee.preflight: " + preflight.Notice + "\n")
	for _, t := range tables {
		_, base := sqlguard.SplitQualifier(t)
		fmt.Fprintf(&b, "SELECT '%s', %q, 'row_estimate', (SELECT TABLE_ROWS FROM information_schema.TABLES WHERE TABLE_SCHEMA=COALESCE(DATABASE(),'') AND TABLE_NAME=%q);\n",
			preflight.SentinelPrefix, t, base)
		fmt.Fprintf(&b, "EXPLAIN FORMAT=JSON SELECT * FROM %s;\n", quoteMySQLIdent(t))
	}
	return b.String()
}

func quoteMySQLIdent(name string) string {
	schema, table := sqlguard.SplitQualifier(name)
	if schema == "" {
		return "`" + strings.ReplaceAll(table, "`", "``") + "`"
	}
	return "`" + strings.ReplaceAll(schema, "`", "``") + "`.`" +
		strings.ReplaceAll(table, "`", "``") + "`"
}

// --- pt_osc -----------------------------------------------------------------

// alterWhitelistRe matches a complete pt-osc alter clause (both ends
// anchored). The leading alternation selects the allowed verb + first
// identifier; the trailing character class constrains the remainder to a
// safe SQL body (types, column lists, string defaults). Characters that
// could chain statements (;), pipe (|), substitute ($, backtick) or
// redirect (< >) are excluded — since the clause is also single-quoted on
// the command line, this is defence in depth rather than the only barrier.
//
// Allowed verbs: ADD/DROP/MODIFY/CHANGE COLUMN, ADD/DROP INDEX/KEY,
// DROP FOREIGN KEY/CONSTRAINT, RENAME COLUMN ... TO ..., ALTER COLUMN
// ... SET/DROP DEFAULT, CONVERT TO CHARACTER SET/CHARSET, ENGINE=.
var alterWhitelistRe = regexp.MustCompile(`(?i)^(ADD\s+(COLUMN\s+)?[A-Za-z0-9_]+|ADD\s+(INDEX|KEY)\s+\(?[A-Za-z0-9_]+|DROP\s+(COLUMN\s+)?[A-Za-z0-9_]+|DROP\s+(INDEX|KEY)\s+[A-Za-z0-9_]+|DROP\s+(FOREIGN\s+KEY|CONSTRAINT)\s+[A-Za-z0-9_]+|MODIFY\s+(COLUMN\s+)?[A-Za-z0-9_]+|CHANGE\s+(COLUMN\s+)?[A-Za-z0-9_]+|RENAME\s+(COLUMN\s+)?[A-Za-z0-9_]+|ALTER\s+COLUMN\s+[A-Za-z0-9_]+|CONVERT\s+TO\s+(CHARACTER\s+SET|CHARSET)\s+[A-Za-z0-9_]+|ENGINE\s*=\s*[A-Za-z0-9_]+)[A-Za-z0-9_ ,()"=.-]*$`)

// validateAlter checks the pt-osc alter clause against the whitelist.
func validateAlter(db, table, alter string) error {
	a := strings.TrimSpace(alter)
	if a == "" {
		return fmt.Errorf("alter clause must not be empty")
	}
	// pt-osc accepts comma-separated clauses; validate each.
	for _, clause := range strings.Split(a, ",") {
		clause = strings.TrimSpace(clause)
		if clause == "" {
			return fmt.Errorf("empty alter clause in %q", alter)
		}
		if !alterWhitelistRe.MatchString(clause) {
			return fmt.Errorf("alter clause %q outside the pt-osc whitelist (allowed: ADD/DROP/MODIFY/CHANGE/RENAME COLUMN, ADD/DROP INDEX/KEY/CONSTRAINT, ALTER COLUMN SET/DROP DEFAULT, CONVERT TO CHARSET, ENGINE=)", clause)
		}
	}
	// AST confirmation: wrap the whitelisted clause into a full ALTER and
	// ask the grammar whether it reads as exactly one alter of the target
	// table. The whitelist above is the substantive guard — the grammar
	// cannot read alter bodies, the same honesty plan-time SR-08 records —
	// so this refuses only what the grammar positively misreads (a wrap it
	// can split into more than one statement, or reads as a different
	// object). A body the grammar cannot read at all (it does not know
	// RENAME COLUMN) stays on the whitelist's word.
	if !alterShapeIsSingle(db, table, a) {
		return fmt.Errorf("alter clause %q does not read as a single ALTER of %s.%s", a, db, table)
	}
	return nil
}

// alterShapeIsSingle wraps clause into ALTER TABLE <db>.<table> <clause> and
// reports whether the embedded grammar reads that as exactly one alter of
// that table. Grammar-blind text returns true: the whitelist owns it. A db
// that is not an identifier is likewise deferred — identifier hygiene is
// validateIdent's dimension, and wrapping a dirty db only makes the parser's
// answer meaningless.
func alterShapeIsSingle(db, table, clause string) bool {
	if db != "" && !identRe.MatchString(db) {
		return true
	}
	wrapped := fmt.Sprintf("ALTER TABLE %s.%s %s", db, table, clause)
	pieces, err := sqlparser.SplitStatementToPieces(wrapped)
	if err != nil {
		return true
	}
	if len(pieces) > 1 {
		return false
	}
	stmt, perr := sqlparser.Parse(strings.TrimSpace(pieces[0]))
	if perr != nil {
		return true
	}
	ddl, ok := stmt.(*sqlparser.DDL)
	if !ok || ddl.Action != sqlparser.AlterStr {
		return false
	}
	return sqlparser.String(ddl.Table) == fmt.Sprintf("%s.%s", db, table)
}

// ptOsc runs pt-online-schema-change on the target's local mysql.
func (m *Module) ptOsc(ctx context.Context, input executor.ModuleInput) (*executor.ModuleOutput, error) {
	table, err := stringArg(input.Args, "table")
	if err != nil {
		return nil, fmt.Errorf("mysql.pt_osc: %w", err)
	}
	if err := validateIdent("table", table); err != nil {
		return nil, fmt.Errorf("mysql.pt_osc: %w", err)
	}
	alter, err := stringArg(input.Args, "alter")
	if err != nil {
		return nil, fmt.Errorf("mysql.pt_osc: %w", err)
	}
	db, _ := stringOk(input.Args, "database")
	if err := validateAlter(db, table, alter); err != nil {
		return nil, fmt.Errorf("mysql.pt_osc: %w", err)
	}

	conn := connFromArgs(input)
	if err := validateHost("host", conn.Host); err != nil {
		return nil, fmt.Errorf("mysql.pt_osc: %w", err)
	}
	if err := validateIdent("user", conn.User); err != nil {
		return nil, fmt.Errorf("mysql.pt_osc: %w", err)
	}
	if conn.Database == "" {
		return nil, fmt.Errorf("mysql.pt_osc: missing argument %q", "database")
	}
	if err := validateIdent("database", conn.Database); err != nil {
		return nil, fmt.Errorf("mysql.pt_osc: %w", err)
	}

	// --execute (not --dry-run): this is the real change. The alter clause
	// passed whitelist validation so it is safe to interpolate. The clause
	// is additionally single-quoted; whitelist output cannot contain a
	// quote (ident charset excludes it).
	cmd := fmt.Sprintf(
		"pt-online-schema-change --charset=utf8mb4 --execute --alter %s h=%s,P=%s,u=%s,D=%s,t=%s",
		shellQuote(alter), conn.Host, conn.Port, conn.User, conn.Database, table)
	return runRemote(ctx, input.Channel, cmd, true)
}

// --- helpers ----------------------------------------------------------------

// stringArg extracts a required string from args[key].
func stringArg(args map[string]any, key string) (string, error) {
	v, ok := args[key]
	if !ok {
		return "", fmt.Errorf("missing argument %q", key)
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("argument %q must be a string, got %T", key, v)
	}
	return s, nil
}

// stringOk returns the string value of args[key] and true when present and a
// string; otherwise ("", false).
func stringOk(args map[string]any, key string) (string, bool) {
	v, ok := args[key]
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	if !ok {
		return "", false
	}
	return s, true
}

// shellQuote wraps s in single quotes and escapes any embedded single quotes
// so that the result is a single POSIX-sh word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// init registers the module with the default executor.
func init() {
	executor.RegisterModule(New())
}
