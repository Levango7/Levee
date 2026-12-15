package mysql

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/channel"
	"github.com/nexus/levee/internal/executor"
	"github.com/nexus/levee/internal/executor/preflight"
	"github.com/nexus/levee/internal/executor/sqlguard"
)

// --- mock channel & target -------------------------------------------------

type mockChannel struct {
	mu sync.Mutex

	execs         []string
	execResponses []execResponse
	execResult    *channel.ExecResult
	execErr       error

	connected bool
}

type execResponse struct {
	result *channel.ExecResult
	err    error
}

func (m *mockChannel) Connect(context.Context) error                   { m.connected = true; return nil }
func (m *mockChannel) IsConnected() bool                               { return m.connected }
func (m *mockChannel) Close() error                                    { m.connected = false; return nil }
func (m *mockChannel) Upload(context.Context, string, io.Reader) error { return nil }
func (m *mockChannel) Download(context.Context, string) (io.Reader, error) {
	return nil, io.EOF
}

func (m *mockChannel) Exec(_ context.Context, cmd string) (*channel.ExecResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.execs = append(m.execs, cmd)

	if len(m.execResponses) > 0 {
		r := m.execResponses[0]
		m.execResponses = m.execResponses[1:]
		return r.result, r.err
	}
	if m.execErr != nil {
		return nil, m.execErr
	}
	if m.execResult != nil {
		res := *m.execResult
		return &res, nil
	}
	return &channel.ExecResult{ExitCode: 0, Stdout: "", Stderr: ""}, nil
}

func (m *mockChannel) execAt(i int) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if i < 0 || i >= len(m.execs) {
		return ""
	}
	return m.execs[i]
}

func (m *mockChannel) execCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.execs)
}

type mockTarget struct {
	host string
	port int
	typ  string
}

func (t mockTarget) Host() string                       { return t.host }
func (t mockTarget) Port() int                          { return t.port }
func (t mockTarget) Type() string                       { return t.typ }
func (t mockTarget) Credentials() channel.CredentialRef { return channel.CredentialRef{} }

// newInput builds a ModuleInput over the mocks with the given args.
func newInput(ch *mockChannel, args map[string]any) executor.ModuleInput {
	return executor.ModuleInput{
		Action:  "",
		Args:    args,
		Target:  mockTarget{host: "db01.prod", port: 3306, typ: "ssh"},
		Channel: ch,
	}
}

// okResult is a shorthand successful exec result.
func okResult(stdout string) *channel.ExecResult {
	return &channel.ExecResult{ExitCode: 0, Stdout: stdout}
}

// failResult is a shorthand failed exec result.
func failResult(stderr string) *channel.ExecResult {
	return &channel.ExecResult{ExitCode: 1, Stderr: stderr}
}

// --- module metadata ---------------------------------------------------------

func TestModuleName(t *testing.T) {
	assert.Equal(t, "mysql", New().Name())
}

func TestModuleActions(t *testing.T) {
	assert.Equal(t, []string{"query", "pt_osc", "replica_switch", "schema_snapshot", "schema_restore", "schema_undo", "preflight"}, New().Actions())
}

func TestModuleNotIdempotent(t *testing.T) {
	// Mixed module: worst action (replica_switch) is non-idempotent, so the
	// module-level hint must be false.
	assert.False(t, New().Idempotent())
}

func TestExecuteRejectsUnsafePortBeforeChannel(t *testing.T) {
	actions := map[string]map[string]any{
		"query":           {"sql": "SELECT 1"},
		"pt_osc":          {"database": "orders", "table": "t", "alter": "ADD COLUMN c INT"},
		"replica_switch":  {"new_primary": "db02.prod", "confirm": "yes"},
		"schema_snapshot": {"tables": []any{"t"}},
		"schema_restore":  {"table": "t", "snapshot": "CREATE TABLE t (id INT)"},
		"preflight":       {"tables": []any{"t"}},
	}
	for action, args := range actions {
		for _, port := range []string{"3306; touch /tmp/pwned #", "0", "65536", "-1", "3306x", " 3306"} {
			t.Run(action+"/"+port, func(t *testing.T) {
				ch := &mockChannel{execResult: okResult("0")}
				input := newInput(ch, args)
				input.Args["port"] = port
				_, err := New().Execute(context.Background(), action, input)
				require.Error(t, err)
				assert.Contains(t, err.Error(), "invalid port")
				assert.Equal(t, 0, ch.execCount(), "an invalid port must not reach the remote shell")
			})
		}
	}
}

func TestExecuteAcceptsValidPortRange(t *testing.T) {
	for _, port := range []string{"", "1", "3306", "65535"} {
		t.Run(port, func(t *testing.T) {
			ch := &mockChannel{execResult: okResult("")}
			_, err := New().Execute(context.Background(), "query", newInput(ch, map[string]any{
				"sql": "SELECT 1", "port": port,
			}))
			require.NoError(t, err)
			want := port
			if want == "" {
				want = "3306"
			}
			assert.Contains(t, ch.execAt(0), "-P "+want+" ")
		})
	}
}

// --- query -------------------------------------------------------------------

func TestQueryRunsBase64Pipe(t *testing.T) {
	ch := &mockChannel{}
	ch.execResult = okResult("")

	m := New()
	out, err := m.Execute(context.Background(), "query", newInput(ch, map[string]any{
		"sql":      "CREATE TABLE IF NOT EXISTS t1 (id INT)",
		"database": "orders",
	}))
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, 0, out.ExitCode)
	assert.True(t, out.Changed)

	cmd := ch.execAt(0)
	// The SQL must be base64-encoded on the pipe, never in clear text.
	assert.NotContains(t, cmd, "CREATE TABLE")
	assert.Contains(t, cmd, base64.StdEncoding.EncodeToString([]byte("CREATE TABLE IF NOT EXISTS t1 (id INT)")))
	// Connection flags come from identifier-validated defaults.
	assert.Contains(t, cmd, "-h db01.prod -P 3306 -u root orders")
	// The heredoc marker guards the pipe.
	assert.Contains(t, cmd, "<<'LEVEE_EOF'")
}

func TestQueryRejectsMissingSQL(t *testing.T) {
	ch := &mockChannel{}
	_, err := New().Execute(context.Background(), "query", newInput(ch, map[string]any{}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing argument \"sql\"")
}

func TestQueryRejectsEmptySQL(t *testing.T) {
	ch := &mockChannel{}
	_, err := New().Execute(context.Background(), "query", newInput(ch, map[string]any{"sql": "  "}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty sql")
}

func TestQueryRejectsDropTable(t *testing.T) {
	ch := &mockChannel{}
	_, err := New().Execute(context.Background(), "query", newInput(ch, map[string]any{
		"sql": "DROP TABLE orders",
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "destructive statement rejected")
	assert.Equal(t, 0, ch.execCount())
}

func TestQueryRejectsTruncate(t *testing.T) {
	ch := &mockChannel{}
	_, err := New().Execute(context.Background(), "query", newInput(ch, map[string]any{
		"sql": "TRUNCATE TABLE orders",
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "destructive statement rejected")
	assert.Equal(t, 0, ch.execCount())
}

func TestQueryRejectsDropDatabase(t *testing.T) {
	ch := &mockChannel{}
	_, err := New().Execute(context.Background(), "query", newInput(ch, map[string]any{
		"sql": "drop database prod",
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "destructive statement rejected")
}

func TestQueryRejectsUnboundedDelete(t *testing.T) {
	ch := &mockChannel{}
	_, err := New().Execute(context.Background(), "query", newInput(ch, map[string]any{
		"sql": "DELETE FROM orders",
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "destructive statement rejected")
}

func TestQueryAllowsScopedDelete(t *testing.T) {
	ch := &mockChannel{}
	ch.execResult = okResult("")
	_, err := New().Execute(context.Background(), "query", newInput(ch, map[string]any{
		"sql": "DELETE FROM orders WHERE id = 42",
	}))
	require.NoError(t, err)
	assert.Equal(t, 1, ch.execCount())
}

func TestQueryPropagatesExitCode(t *testing.T) {
	ch := &mockChannel{}
	ch.execResult = failResult("ERROR 1146 (42S02): Table 'orders.t1' doesn't exist")

	out, err := New().Execute(context.Background(), "query", newInput(ch, map[string]any{
		"sql": "SELECT 1 FROM t1",
	}))
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, 1, out.ExitCode)
	assert.False(t, out.Changed)
	assert.Contains(t, out.Stderr, "42S02")
}

func TestQuerySQLWithQuotesStaysEncoded(t *testing.T) {
	ch := &mockChannel{}
	ch.execResult = okResult("")
	// A payload full of shell-hostile characters must land base64-encoded,
	// never raw on the command line. The payload avoids destructive verbs
	// (those are covered by the reject tests) so this test isolates the
	// transport encoding.
	sql := "INSERT INTO audit VALUES ('$(cat /etc/passwd)', 'foobar', 'x; y | z\" && echo pwned')"
	_, err := New().Execute(context.Background(), "query", newInput(ch, map[string]any{"sql": sql}))
	require.NoError(t, err)

	cmd := ch.execAt(0)
	assert.NotContains(t, cmd, "rm -rf")
	assert.NotContains(t, cmd, "DROP TABLE x")
	// The encoded form decodes back to the original SQL.
	encoded := base64.StdEncoding.EncodeToString([]byte(sql))
	assert.Contains(t, cmd, encoded)
}

// --- pt_osc -------------------------------------------------------------------

func TestPtOscBuildsCommand(t *testing.T) {
	ch := &mockChannel{}
	ch.execResult = okResult("")

	out, err := New().Execute(context.Background(), "pt_osc", newInput(ch, map[string]any{
		"database": "orders",
		"table":    "order_items",
		"alter":    `ADD COLUMN status VARCHAR(32) DEFAULT "active"`,
	}))
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, 0, out.ExitCode)
	assert.True(t, out.Changed)

	cmd := ch.execAt(0)
	assert.Contains(t, cmd, "pt-online-schema-change")
	assert.Contains(t, cmd, "--execute")
	assert.Contains(t, cmd, "D=orders,t=order_items")
	assert.Contains(t, cmd, "h=db01.prod,P=3306,u=root")
	// The alter clause is single-quoted as one shell word.
	assert.Contains(t, cmd, `--alter 'ADD COLUMN status VARCHAR(32) DEFAULT "active"'`)
}

func TestPtOscMissingDatabase(t *testing.T) {
	ch := &mockChannel{}
	_, err := New().Execute(context.Background(), "pt_osc", newInput(ch, map[string]any{
		"table": "t",
		"alter": "ADD COLUMN c INT",
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "database")
}

func TestPtOscRejectsBadIdent(t *testing.T) {
	ch := &mockChannel{}
	_, err := New().Execute(context.Background(), "pt_osc", newInput(ch, map[string]any{
		"database": "orders; rm -rf /",
		"table":    "t",
		"alter":    "ADD COLUMN c INT",
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid database")
}

func TestPtOscAlterWhitelist(t *testing.T) {
	valid := []string{
		`ADD COLUMN status VARCHAR(32) DEFAULT "active"`,
		"ADD status VARCHAR(32)",
		"DROP COLUMN legacy_flag",
		"DROP legacy_flag",
		"MODIFY COLUMN status VARCHAR(64)",
		"MODIFY status VARCHAR(64)",
		"CHANGE COLUMN old_name new_name INT",
		"RENAME COLUMN old_name TO new_name",
		"ADD INDEX idx_status (status)",
		"ADD KEY k_status (status)",
		"DROP INDEX idx_status",
		"DROP KEY k_status",
		"DROP FOREIGN KEY fk_order",
		"DROP CONSTRAINT chk_status",
		`ALTER COLUMN status SET DEFAULT "active"`,
		"ALTER COLUMN status DROP DEFAULT",
		"CONVERT TO CHARACTER SET utf8mb4",
		"CONVERT TO CHARSET utf8mb4",
		"ENGINE=InnoDB",
		// comma-separated clauses
		"ADD COLUMN a INT, ADD COLUMN b INT",
	}
	for _, alter := range valid {
		require.NoError(t, validateAlter("app", "t", alter), "expected valid: %s", alter)
	}

	invalid := []string{
		"",
		"   ",
		"PARTITION BY HASH(id)",
		"LOAD DATA INFILE '/etc/passwd' INTO TABLE t",
		"ADD COLUMN a INT; rm -rf /",
		"ADD COLUMN a INT || cat /etc/passwd",
		"DROP COLUMN a, LOAD DATA INFILE 'x'",
		"ADD COLUMN $(whoami) INT",
		// single quotes are rejected outright: the clause is spliced into
		// a single-quoted shell word, and refusing the character removes
		// the escaping question entirely.
		"ADD COLUMN status VARCHAR(32) DEFAULT 'active'",
	}
	for _, alter := range invalid {
		require.Error(t, validateAlter("app", "t", alter), "expected invalid: %s", alter)
	}
}

func TestPtOscRejectsOutsideWhitelist(t *testing.T) {
	ch := &mockChannel{}
	_, err := New().Execute(context.Background(), "pt_osc", newInput(ch, map[string]any{
		"database": "orders",
		"table":    "t",
		"alter":    "PARTITION BY HASH(id)",
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "whitelist")
	assert.Equal(t, 0, ch.execCount())
}

func TestPtOscMissingArgs(t *testing.T) {
	ch := &mockChannel{}
	_, err := New().Execute(context.Background(), "pt_osc", newInput(ch, map[string]any{}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "table")

	_, err = New().Execute(context.Background(), "pt_osc", newInput(ch, map[string]any{
		"table": "t",
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "alter")
}

// --- replica_switch -------------------------------------------------------------

func replicaArgs(newPrimary, confirm string) map[string]any {
	return map[string]any{
		"new_primary": newPrimary,
		"confirm":     confirm,
	}
}

func TestReplicaSwitchRequiresConfirm(t *testing.T) {
	ch := &mockChannel{}
	// Without confirm=yes the module must refuse before any exec.
	_, err := New().Execute(context.Background(), "replica_switch", newInput(ch, replicaArgs("db02.prod", "")))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "confirm=yes")
	assert.Equal(t, 0, ch.execCount())

	_, err = New().Execute(context.Background(), "replica_switch", newInput(ch, replicaArgs("db02.prod", "no")))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "confirm=yes")
	assert.Equal(t, 0, ch.execCount())
}

func TestReplicaSwitchRequiresNewPrimary(t *testing.T) {
	ch := &mockChannel{}
	_, err := New().Execute(context.Background(), "replica_switch", newInput(ch, map[string]any{
		"confirm": "yes",
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "new_primary")
}

func TestReplicaSwitchRejectsBadHost(t *testing.T) {
	ch := &mockChannel{}
	_, err := New().Execute(context.Background(), "replica_switch", newInput(ch, map[string]any{
		"new_primary": "db02; rm -rf /",
		"confirm":     "yes",
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid new_primary host")
	assert.Equal(t, 0, ch.execCount())
}

const replicaGTIDOld = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa:1-10"
const replicaGTIDNew = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa:1-12"

func replicaStatusForTest(host string) string {
	return "*************************** 1. row ***************************\n" +
		"Master_Host: " + host + "\n" +
		"Master_User: repl_custom\n" +
		"Master_Port: 3306\n" +
		"Channel_Name: \n" +
		"Auto_Position: 1\n" +
		"Slave_IO_Running: Yes\n" +
		"Slave_SQL_Running: Yes\n" +
		"Last_IO_Errno: 0\n" +
		"Last_SQL_Errno: 0\n" +
		"Retrieved_Gtid_Set: " + replicaGTIDOld + "\n" +
		"Executed_Gtid_Set: " + replicaGTIDOld + "\n"
}

func replicaServerVarsForTest(uuid, executed, readOnly, superReadOnly string) string {
	return uuid + "\tON\t" + executed + "\t" + readOnly + "\t" + superReadOnly + "\n"
}

func successfulReplicaResponses() []execResponse {
	return []execResponse{
		{result: okResult(replicaStatusForTest("db01.prod"))},
		{result: okResult(replicaServerVarsForTest("cccccccc-cccc-cccc-cccc-cccccccccccc", replicaGTIDOld, "0", "1"))},
		{result: okResult(replicaServerVarsForTest("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", replicaGTIDNew, "0", "0"))},
		{result: okResult("1\n")},
		{result: okResult("")},
		{result: okResult("1\n")},
		{result: okResult(replicaStatusForTest("db01.prod"))},
		{result: okResult("")},
		{result: okResult(replicaServerVarsForTest("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", replicaGTIDNew, "0", "0"))},
		{result: okResult("1\n")},
		{result: okResult("")},
		{result: okResult("")},
		{result: okResult(replicaStatusForTest("db02.prod"))},
	}
}

func failingReplicaResponses(index int, message string) []execResponse {
	responses := successfulReplicaResponses()
	responses[index] = execResponse{result: failResult(message)}
	return responses
}

func TestReplicaSwitchRejectsCredentialInputBeforeDialing(t *testing.T) {
	args := replicaArgs("db02.prod", "yes")
	args["password"] = 12345
	ch := &mockChannel{}
	_, err := New().Execute(context.Background(), "replica_switch", newInput(ch, args))
	require.ErrorContains(t, err, "args.password is not supported")
	assert.Zero(t, ch.execCount())
}

func TestReplicaSwitchOrchestration(t *testing.T) {
	ch := &mockChannel{execResponses: successfulReplicaResponses()}
	out, err := New().Execute(context.Background(), "replica_switch", newInput(ch, replicaArgs("db02.prod", "yes")))
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, 0, out.ExitCode)
	assert.True(t, out.Changed)
	assert.Contains(t, out.Stdout, "db02.prod")

	require.Equal(t, 13, ch.execCount())
	assert.Contains(t, ch.execAt(0), "mysql -B --column-names")
	assert.NotContains(t, ch.execAt(0), "mysql -N -B")
	assert.Contains(t, ch.execAt(0), base64.StdEncoding.EncodeToString([]byte("SHOW REPLICA STATUS\\G")))
	assert.Contains(t, ch.execAt(4), base64.StdEncoding.EncodeToString([]byte("STOP REPLICA IO_THREAD")))
	assert.Contains(t, ch.execAt(7), base64.StdEncoding.EncodeToString([]byte("STOP REPLICA SQL_THREAD")))
	switchSQL := decodedPayload(t, ch.execAt(10))
	assert.Equal(t, "CHANGE REPLICATION SOURCE TO SOURCE_HOST='db02.prod', SOURCE_AUTO_POSITION=1", switchSQL)
	assert.Contains(t, ch.execAt(11), base64.StdEncoding.EncodeToString([]byte("START REPLICA")))
	for _, forbidden := range []string{"SOURCE_USER", "SOURCE_PASSWORD", "MASTER_PASSWORD", "rpl_user"} {
		assert.NotContains(t, switchSQL, forbidden)
	}
}

// A replica's gtid_executed includes its own local transactions; the candidate
// can never contain those. Coverage must be judged on the transactions the
// target retrieved from its source, not its full executed set.
func TestReplicaSwitchIgnoresTargetLocalGTIDs(t *testing.T) {
	const (
		targetLocal    = ",cccccccc-cccc-cccc-cccc-cccccccccccc:1-5"
		candidateLocal = ",bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb:1-5"
	)
	targetStatus := strings.Replace(replicaStatusForTest("db01.prod"),
		"Executed_Gtid_Set: "+replicaGTIDOld,
		"Executed_Gtid_Set: "+replicaGTIDOld+targetLocal, 1)
	candidateGTID := replicaGTIDNew + candidateLocal
	responses := successfulReplicaResponses()
	responses[0] = execResponse{result: okResult(targetStatus)}
	responses[2] = execResponse{result: okResult(replicaServerVarsForTest("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", candidateGTID, "0", "0"))}
	responses[6] = execResponse{result: okResult(targetStatus)}
	responses[8] = execResponse{result: okResult(replicaServerVarsForTest("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", candidateGTID, "0", "0"))}
	ch := &mockChannel{execResponses: responses}
	out, err := New().Execute(context.Background(), "replica_switch", newInput(ch, replicaArgs("db02.prod", "yes")))
	require.NoError(t, err)
	assert.True(t, out.Changed)

	firstCoverage := decodedPayload(t, ch.execAt(3))
	assert.Contains(t, firstCoverage, replicaGTIDOld)
	assert.NotContains(t, firstCoverage, "cccccccc", "target-local GTIDs must not be demanded of the candidate")
	secondCoverage := decodedPayload(t, ch.execAt(9))
	assert.Contains(t, secondCoverage, replicaGTIDOld)
	assert.NotContains(t, secondCoverage, "cccccccc")
}

func TestReplicaStatusAcceptsCurrentAliases(t *testing.T) {
	raw := strings.NewReplacer(
		"Master_Host", "Source_Host",
		"Master_User", "Source_User",
		"Master_Port", "Source_Port",
		"Slave_IO_Running", "Replica_IO_Running",
		"Slave_SQL_Running", "Replica_SQL_Running",
	).Replace(replicaStatusForTest("db02.prod"))
	status, err := parseReplicaStatus(raw)
	require.NoError(t, err)
	assert.True(t, replicaHealthyAt(status, "db02.prod"))
	assert.Equal(t, "repl_custom", status.value("Master_User"))
}

func TestReplicaStatusFallsBackToLegacySyntax(t *testing.T) {
	// MySQL 8.4 removed SHOW SLAVE STATUS; older servers do not understand
	// SHOW REPLICA STATUS. A syntax error is the only case that retries.
	responses := append([]execResponse{
		{result: failResult("ERROR 1064 (42000) at line 1: You have an error in your SQL syntax near 'REPLICA STATUS'")},
	}, successfulReplicaResponses()...)
	ch := &mockChannel{execResponses: responses}
	out, err := New().Execute(context.Background(), "replica_switch", newInput(ch, replicaArgs("db02.prod", "yes")))
	require.NoError(t, err)
	assert.True(t, out.Changed)
	require.Equal(t, 14, ch.execCount())
	assert.Contains(t, ch.execAt(1), base64.StdEncoding.EncodeToString([]byte("SHOW SLAVE STATUS\\G")))
}

func TestReplicaMutationFallsBackToLegacySyntax(t *testing.T) {
	ch := &mockChannel{execResponses: []execResponse{
		{result: failResult("ERROR 1064 (42000): syntax error near 'REPLICA'")},
		{result: okResult("")},
	}}
	conn := mysqlConn{Host: "db01.prod", Port: "3306", User: "root"}
	require.NoError(t, runReplicaMutation(context.Background(), ch, conn, "STOP REPLICA IO_THREAD", "STOP SLAVE IO_THREAD"))
	require.Equal(t, 2, ch.execCount())
	assert.Contains(t, ch.execAt(1), base64.StdEncoding.EncodeToString([]byte("STOP SLAVE IO_THREAD")))
}

func TestReplicaMutationDoesNotRetryNonSyntaxErrors(t *testing.T) {
	ch := &mockChannel{execResponses: []execResponse{
		{result: failResult("ERROR 1045 (28000): Access denied for user 'root'@'localhost'")},
	}}
	conn := mysqlConn{Host: "db01.prod", Port: "3306", User: "root"}
	err := runReplicaMutation(context.Background(), ch, conn, "STOP REPLICA IO_THREAD", "STOP SLAVE IO_THREAD")
	require.ErrorContains(t, err, "Access denied")
	assert.Equal(t, 1, ch.execCount())
}

func TestReplicaSwitchAlreadyHealthyIsReadOnly(t *testing.T) {
	responses := successfulReplicaResponses()[:4]
	responses[0] = execResponse{result: okResult(replicaStatusForTest("db02.prod"))}
	ch := &mockChannel{execResponses: responses}
	out, err := New().Execute(context.Background(), "replica_switch", newInput(ch, replicaArgs("db02.prod", "yes")))
	require.NoError(t, err)
	assert.False(t, out.Changed)
	assert.Equal(t, 4, ch.execCount())
	for i := 0; i < ch.execCount(); i++ {
		sql := decodedPayload(t, ch.execAt(i))
		assert.NotContains(t, sql, "STOP REPLICA")
		assert.NotContains(t, sql, "START REPLICA")
		assert.NotContains(t, sql, "CHANGE REPLICATION SOURCE")
	}
}

func TestReplicaSwitchRefusesUnwritableCandidateBeforeMutation(t *testing.T) {
	responses := successfulReplicaResponses()[:3]
	responses[2] = execResponse{result: okResult(replicaServerVarsForTest("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", replicaGTIDNew, "1", "1"))}
	ch := &mockChannel{execResponses: responses}
	_, err := New().Execute(context.Background(), "replica_switch", newInput(ch, replicaArgs("db02.prod", "yes")))
	require.ErrorContains(t, err, "not writable")
	assert.Equal(t, 3, ch.execCount())
}

func TestReplicaSwitchRefusesGTIDDivergenceBeforeMutation(t *testing.T) {
	responses := successfulReplicaResponses()[:4]
	responses[3] = execResponse{result: okResult("0\n")}
	ch := &mockChannel{execResponses: responses}
	_, err := New().Execute(context.Background(), "replica_switch", newInput(ch, replicaArgs("db02.prod", "yes")))
	require.ErrorContains(t, err, "does not contain")
	assert.Equal(t, 4, ch.execCount())
}

func TestReplicaSwitchStartsStoppedSQLThreadToDrain(t *testing.T) {
	responses := successfulReplicaResponses()
	responses[0] = execResponse{result: okResult(strings.Replace(replicaStatusForTest("db01.prod"), "Slave_SQL_Running: Yes", "Slave_SQL_Running: No", 1))}
	responses = append(responses[:5], append([]execResponse{{result: okResult("")}}, responses[5:]...)...)
	ch := &mockChannel{execResponses: responses}
	out, err := New().Execute(context.Background(), "replica_switch", newInput(ch, replicaArgs("db02.prod", "yes")))
	require.NoError(t, err)
	assert.True(t, out.Changed)
	require.Equal(t, 14, ch.execCount())
	assert.Equal(t, "START REPLICA SQL_THREAD", decodedPayload(t, ch.execAt(5)))
	assert.Equal(t, "STOP REPLICA SQL_THREAD", decodedPayload(t, ch.execAt(8)))
}

func TestReplicaSwitchAbortsWhenStatusFails(t *testing.T) {
	ch := &mockChannel{}
	ch.execResponses = []execResponse{
		{result: failResult("ERROR 1227 (42000): Access denied")}, // SHOW SLAVE STATUS fails
	}

	_, err := New().Execute(context.Background(), "replica_switch", newInput(ch, replicaArgs("db02.prod", "yes")))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SHOW SLAVE STATUS failed")
	// No mutation must have been attempted after the failed read.
	assert.Equal(t, 1, ch.execCount())
}

func TestReplicaSwitchAbortsWhenStopFails(t *testing.T) {
	ch := &mockChannel{execResponses: failingReplicaResponses(4, "stop refused")}
	_, err := New().Execute(context.Background(), "replica_switch", newInput(ch, replicaArgs("db02.prod", "yes")))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stop IO thread")
	assert.Equal(t, 5, ch.execCount())
}

func TestReplicaSwitchAbortsWhenChangeMasterFails(t *testing.T) {
	ch := &mockChannel{execResponses: failingReplicaResponses(10, "change refused")}
	_, err := New().Execute(context.Background(), "replica_switch", newInput(ch, replicaArgs("db02.prod", "yes")))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "change replication source")
	assert.Contains(t, err.Error(), "inspect SHOW REPLICA STATUS")
	assert.Equal(t, 11, ch.execCount(), "START REPLICA must not follow a failed CHANGE REPLICATION SOURCE")
}

func TestReplicaSwitchAbortsWhenStartFails(t *testing.T) {
	ch := &mockChannel{execResponses: failingReplicaResponses(11, "start refused")}
	_, err := New().Execute(context.Background(), "replica_switch", newInput(ch, replicaArgs("db02.prod", "yes")))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "start replica after repoint")
	assert.Contains(t, err.Error(), "inspect SHOW REPLICA STATUS")
	assert.Equal(t, 12, ch.execCount())
}

// --- helpers ---------------------------------------------------------------------

func TestShellQuote(t *testing.T) {
	assert.Equal(t, "'safe'", shellQuote("safe"))
	assert.Equal(t, "'it'\\''s'", shellQuote("it's"))
}

func TestRejectDestructiveSQL(t *testing.T) {
	bad := []string{
		"DROP TABLE orders",
		"drop table orders",
		"DROP DATABASE prod",
		"DROP SCHEMA prod",
		"DROP INDEX idx ON t",
		"DROP USER 'x'@'%'",
		"TRUNCATE orders",
		"TRUNCATE TABLE orders",
		"DELETE FROM orders",
		"UPDATE orders SET active = 1",
		"DELETE FROM orders WHERE 1=1",
		"UPDATE orders SET active = 1 WHERE 1=1",
	}
	for _, sql := range bad {
		require.Error(t, sqlguard.RejectDestructive(sql, "mysql.query"), "expected rejected: %s", sql)
	}

	good := []string{
		"SELECT 1",
		"CREATE TABLE IF NOT EXISTS t (id INT)",
		"INSERT INTO t (id) VALUES (1) ON DUPLICATE KEY UPDATE id=id",
		"UPDATE t SET a=1 WHERE id=2",
		"DELETE FROM t WHERE id=2",
		"ALTER TABLE t ADD COLUMN c INT",
		"SHOW TABLES",
	}
	for _, sql := range good {
		require.NoError(t, sqlguard.RejectDestructive(sql, "mysql.query"), "expected allowed: %s", sql)
	}
}

// TestRejectDestructiveSQL_ASTPrimaryCatchesTrailingCommentDelete pins what
// the AST layer bought: the end-anchored regex required the table name at
// end-of-text, so an unbounded DELETE carrying a trailing comment rode
// through. The parser strips the comment and reads the statement's real
// shape.
func TestRejectDestructiveSQL_ASTPrimaryCatchesTrailingCommentDelete(t *testing.T) {
	bad := []string{
		"DELETE FROM orders -- cleanup run",
		"DELETE FROM orders\n-- cleanup run",
		"DELETE FROM orders /* keep */",
		"SELECT 1; DELETE FROM orders -- tail",
	}
	for _, sql := range bad {
		require.Error(t, sqlguard.RejectDestructive(sql, "mysql.query"), "expected rejected: %s", sql)
	}
	err := sqlguard.RejectDestructive("DELETE FROM orders", "mysql.query")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "DELETE FROM orders",
		"the refusal must echo the statement it refused")
}

// TestRejectDestructiveSQL_RegexBackstopForGrammarBlindText pins the
// fallback half: verbs the 5.7-era grammar cannot read (DROP USER) and
// alter-shaped destruction it flattens (DROP INDEX lands as an ALTER) stay
// on the regex's word.
func TestRejectDestructiveSQL_RegexBackstopForGrammarBlindText(t *testing.T) {
	bad := []string{
		"DROP USER 'x'@'%'",
		"DROP INDEX idx ON t",
	}
	for _, sql := range bad {
		require.Error(t, sqlguard.RejectDestructive(sql, "mysql.query"), "expected rejected: %s", sql)
	}
}

// TestAlterShapeIsSingle pins the AST confirmation half of pt_osc: a wrap
// the grammar can read must read as one alter of the target table, and a
// statement separator inside the clause is a refusal. Grammar-blind bodies
// (RENAME COLUMN is unknown to the 5.7-era grammar) stay on the whitelist's
// word rather than being refused for a parser gap.
func TestAlterShapeIsSingle(t *testing.T) {
	assert.True(t, alterShapeIsSingle("app", "t", "ADD COLUMN a INT"))
	assert.True(t, alterShapeIsSingle("app", "t", "ADD COLUMN a INT, ADD COLUMN b INT"))
	assert.True(t, alterShapeIsSingle("app", "t", "RENAME COLUMN a TO b"),
		"grammar-blind bodies defer to the whitelist, not the parser")
	assert.False(t, alterShapeIsSingle("app", "t", "ADD COLUMN a INT; DROP TABLE t"))
}

func TestValidateIdent(t *testing.T) {
	assert.NoError(t, validateIdent("host", "db01"))
	assert.NoError(t, validateIdent("host", "db_01$prod"))
	assert.Error(t, validateIdent("host", ""))
	assert.Error(t, validateIdent("host", "db01; rm -rf /"))
	assert.Error(t, validateIdent("host", "db01 && cat /etc/passwd"))
	assert.Error(t, validateIdent("host", `db01'; DROP`))
}

func TestUnsupportedAction(t *testing.T) {
	ch := &mockChannel{}
	_, err := New().Execute(context.Background(), "vacuum", newInput(ch, map[string]any{}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported action")
	assert.True(t, strings.Contains(err.Error(), "vacuum"))
}

// --- preflight (D-7) ----------------------------------------------------------

// mysqlPreflightOutput is a real-shaped probe result: one sentinel row plus
// one EXPLAIN FORMAT=JSON document per table (mysql -N -B -r).
const mysqlPreflightOutput = "LEVEE_PREFLIGHT_TABLE\tusers\trow_estimate\t100\n" +
	"{\n  \"query_block\": {\n    \"select_id\": 1,\n    \"table\": {\n" +
	"      \"table_name\": \"users\",\n      \"access_type\": \"ALL\",\n" +
	"      \"rows_examined_per_scan\": 100,\n      \"filtered\": \"100.00\"\n" +
	"    }\n  }\n}\n" +
	"LEVEE_PREFLIGHT_TABLE\tshop.orders\trow_estimate\tNULL\n" +
	"{\n  \"query_block\": {\n    \"select_id\": 1,\n    \"table\": {\n" +
	"      \"table_name\": \"orders\",\n      \"access_type\": \"const\",\n" +
	"      \"key\": \"PRIMARY\",\n      \"rows_examined_per_scan\": 1,\n" +
	"      \"filtered\": \"100.00\"\n" +
	"    }\n  }\n}\n"

func TestPreflightIsReadOnlyAndFailClosed(t *testing.T) {
	ch := &mockChannel{}
	ch.execResult = okResult(mysqlPreflightOutput)

	out, err := New().Execute(context.Background(), "preflight", newInput(ch, map[string]any{
		"tables":   []any{"users", "shop.orders"},
		"database": "shop",
	}))
	require.NoError(t, err)
	assert.False(t, out.Changed, "preflight reads only; Changed must stay false")
	assert.Equal(t, 0, out.ExitCode)

	// The client is invoked with --raw so multi-line JSON survives.
	cmd := ch.execAt(0)
	assert.Contains(t, cmd, "mysql -N -B -r", "preflight must keep newlines unescaped for JSON parsing")

	sql := decodedPayload(t, cmd)
	assert.Contains(t, sql, "levee.preflight", "probe must self-describe as estimates")
	assert.Contains(t, sql, "NOT measured lock time")
	assert.Contains(t, sql, "information_schema.TABLES", "row-count estimate")
	assert.Contains(t, sql, preflight.SentinelPrefix, "per-table sentinel row")
	assert.Contains(t, sql, "EXPLAIN FORMAT=JSON SELECT * FROM `shop`.`orders`", "qualified table")
	assert.NotContains(t, sql, "WHERE 1=0",
		"WHERE 1=0 is folded into Impossible WHERE and yields no table plan")

	// Structured output: honesty header first, raw output preserved, then the
	// normalized JSON report.
	assert.True(t, strings.HasPrefix(out.Stdout, preflight.Header), "stdout must start with the honesty header")
	assert.Contains(t, out.Stdout, preflight.StructuredMarker)
	idx := strings.Index(out.Stdout, preflight.StructuredMarker)
	require.Greater(t, idx, 0)
	var rep preflight.Report
	require.NoError(t, json.Unmarshal([]byte(out.Stdout[idx+len(preflight.StructuredMarker):]), &rep))
	assert.Equal(t, "mysql", rep.Engine)
	require.Len(t, rep.Tables, 2)
	assert.Equal(t, "users", rep.Tables[0].Table)
	require.Len(t, rep.Tables[0].Plan, 1)
	assert.Equal(t, "ALL", rep.Tables[0].Plan[0].Operation)
	assert.Nil(t, rep.Tables[1].RowEstimate, "NULL TABLE_ROWS stays null")
}

func TestPreflightFailsOnUnparseableOutput(t *testing.T) {
	ch := &mockChannel{}
	// Sentinel present but the EXPLAIN body is not JSON: fail closed instead of
	// emitting a report with an empty plan.
	ch.execResult = okResult("LEVEE_PREFLIGHT_TABLE\tusers\trow_estimate\t100\nnot-json\n")
	_, err := New().Execute(context.Background(), "preflight", newInput(ch, map[string]any{
		"tables": []any{"users"},
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot structure EXPLAIN output")
}

func TestPreflightRejectsMissingTablesBeforeExec(t *testing.T) {
	ch := &mockChannel{}
	_, err := New().Execute(context.Background(), "preflight", newInput(ch, map[string]any{}))
	require.Error(t, err)
	assert.Empty(t, ch.execs, "bad args must fail before touching the target")
}

func TestPreflightFailsOnEmptyProbe(t *testing.T) {
	ch := &mockChannel{}
	ch.execResult = okResult("   ") // empty output → must not fabricate numbers
	_, err := New().Execute(context.Background(), "preflight", newInput(ch, map[string]any{
		"tables": []any{"users"},
	}))
	require.Error(t, err, "empty probe must fail closed, never report invented impact")
}

// --- schema_snapshot ---------------------------------------------------------

// decodedPayload pulls the base64 payload the command pipes into the client.
func decodedPayload(t *testing.T, cmd string) string {
	t.Helper()
	lines := strings.Split(cmd, "\n")
	require.Len(t, lines, 3, "command shape: pipe line, payload, heredoc terminator")
	raw, err := base64.StdEncoding.DecodeString(lines[1])
	require.NoError(t, err)
	return string(raw)
}

func TestSchemaSnapshotCapturesShowCreateTable(t *testing.T) {
	ch := &mockChannel{}
	ch.execResult = okResult("users\tCREATE TABLE `users` (\n  `id` int NOT NULL\n)")

	out, err := New().Execute(context.Background(), "schema_snapshot", newInput(ch, map[string]any{
		"tables":   []any{"users", "orders"},
		"database": "shop",
	}))
	require.NoError(t, err)
	require.NotNil(t, out)

	// Read-only: a snapshot must not tell the evidence the change happened.
	assert.False(t, out.Changed, "schema_snapshot changes nothing; Changed must stay false")
	assert.Equal(t, 0, out.ExitCode)

	cmd := ch.execAt(0)
	assert.Contains(t, cmd, "-h db01.prod -P 3306 -u root shop")
	// The abort-on-error DEFAULT is the mechanism: without --force, mysql
	// stops at the first failing statement, so a table that cannot be read
	// fails the step instead of leaving an empty snapshot behind.
	assert.NotContains(t, cmd, "--force")
	assert.NotContains(t, cmd, "-f ", "the short form of --force must not appear either")

	sql := decodedPayload(t, cmd)
	assert.Contains(t, sql, "SHOW CREATE TABLE `users`;")
	assert.Contains(t, sql, "SHOW CREATE TABLE `orders`;")
	assert.True(t, strings.Index(sql, "`users`") < strings.Index(sql, "`orders`"),
		"tables are captured in the author's order")
}

func TestSchemaSnapshotQualifiesAndQuotes(t *testing.T) {
	ch := &mockChannel{}
	ch.execResult = okResult("")
	_, err := New().Execute(context.Background(), "schema_snapshot", newInput(ch, map[string]any{
		"tables": []any{"shop.orders"},
	}))
	require.NoError(t, err)
	assert.Contains(t, decodedPayload(t, ch.execAt(0)), "SHOW CREATE TABLE `shop`.`orders`;")
}

func TestSchemaSnapshotRejectsBadTableArguments(t *testing.T) {
	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"missing", map[string]any{}, `missing argument "tables"`},
		{"empty list", map[string]any{"tables": []any{}}, "must not report success"},
		{"not a list", map[string]any{"tables": "users"}, "must be a list"},
		{"not a string", map[string]any{"tables": []any{42}}, "must be a string"},
		{"duplicate", map[string]any{"tables": []any{"users", "users"}}, "listed twice"},
		{"injection", map[string]any{"tables": []any{"t; DROP TABLE x"}}, "invalid table name"},
		{"two dots", map[string]any{"tables": []any{"a.b.c"}}, "invalid table name"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ch := &mockChannel{}
			_, err := New().Execute(context.Background(), "schema_snapshot", newInput(ch, c.args))
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.want)
			assert.Contains(t, err.Error(), "mysql.schema_snapshot")
			assert.Empty(t, ch.execs, "a refused argument must not reach the target")
		})
	}
}
