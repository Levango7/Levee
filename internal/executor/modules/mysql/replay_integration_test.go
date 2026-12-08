//go:build mysqlreplay

package mysql

// Opt-in real-server proof, driven by scripts/replay_mysql_schema.py.

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/channel"
	sshchannel "github.com/nexus/levee/internal/channel/ssh"
	"github.com/nexus/levee/internal/executor"
)

type mysqlReplayTarget struct {
	port int
	key  string
}

func (t mysqlReplayTarget) Host() string { return "127.0.0.1" }
func (t mysqlReplayTarget) Port() int    { return t.port }
func (t mysqlReplayTarget) Type() string { return "ssh" }
func (t mysqlReplayTarget) Credentials() channel.CredentialRef {
	return channel.CredentialRef{Username: "root", KeyPath: t.key}
}

type countingMySQLChannel struct {
	channel.Channel
	execs    int
	commands []string
}

func (c *countingMySQLChannel) Exec(ctx context.Context, command string) (*channel.ExecResult, error) {
	c.execs++
	c.commands = append(c.commands, command)
	return c.Channel.Exec(ctx, command)
}

func TestRealMySQLSchemaReplay(t *testing.T) {
	if os.Getenv("LEVEE_MYSQL_REPLAY") != "1" {
		t.Skip("run scripts/replay_mysql_schema.py for the real MySQL proof")
	}
	port, err := strconv.Atoi(os.Getenv("LEVEE_MYSQL_REPLAY_PORT"))
	require.NoError(t, err)
	target := mysqlReplayTarget{port: port, key: os.Getenv("LEVEE_MYSQL_REPLAY_KEY")}
	transport, err := sshchannel.NewChannel(target, &sshchannel.Config{
		StrictHostCheck: true,
		KnownHostsPath:  os.Getenv("LEVEE_MYSQL_REPLAY_KNOWN_HOSTS"),
		ConnectTimeout:  10 * time.Second,
	})
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, transport.Connect(ctx))
	t.Cleanup(func() { _ = transport.Close() })
	ch := &countingMySQLChannel{Channel: transport}
	conn := mysqlConn{Host: "127.0.0.1", Port: "3306", User: "root"}

	seed, err := runMysql(ctx, ch, conn, `CREATE DATABASE levee_test;
		USE levee_test;
		CREATE TABLE users (
			id INT AUTO_INCREMENT PRIMARY KEY,
			email VARCHAR(255) NOT NULL UNIQUE,
			parent_id INT NULL,
			CONSTRAINT users_parent_fk FOREIGN KEY (parent_id) REFERENCES users(id)
		) ENGINE=InnoDB;`)
	require.NoError(t, err)
	require.Zero(t, seed.ExitCode, seed.Stderr)
	conn.Database = "levee_test"
	input := func(args map[string]any) executor.ModuleInput {
		args["database"] = conn.Database
		return executor.ModuleInput{Args: args, Target: target, Channel: ch}
	}

	capture, err := New().Execute(ctx, "schema_snapshot", input(map[string]any{"tables": []any{"users"}}))
	require.NoError(t, err)
	require.Zero(t, capture.ExitCode, capture.Stderr)
	assert.False(t, capture.Changed)
	rawSnapshot := strings.TrimSpace(capture.Stdout)
	t.Logf("raw snapshot=%q", rawSnapshot)
	snapshot := normalizeSnapshotDDL(rawSnapshot)
	assert.Contains(t, snapshot, "CREATE TABLE `users`")
	t.Logf("captured %d bytes of canonical MySQL DDL", len(snapshot))

	drop, err := runMysql(ctx, ch, conn, "DROP TABLE users")
	require.NoError(t, err)
	require.Zero(t, drop.ExitCode, drop.Stderr)
	restored, err := New().Execute(ctx, "schema_restore", input(map[string]any{
		"table": "users", "snapshot": snapshot,
	}))
	require.NoError(t, err)
	require.Zero(t, restored.ExitCode, restored.Stderr)
	assert.True(t, restored.Changed)

	verify, err := runMysqlRead(ctx, ch, conn, "SHOW CREATE TABLE users")
	require.NoError(t, err)
	require.Zero(t, verify.ExitCode, verify.Stderr)
	assert.Equal(t, snapshot, normalizeSnapshotDDL(verify.Stdout))

	_, err = New().Execute(ctx, "schema_restore", input(map[string]any{
		"table": "users", "snapshot": snapshot,
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists")

	before := ch.execs
	_, err = New().Execute(ctx, "schema_restore", input(map[string]any{
		"table": "users", "snapshot": snapshot + "; DROP TABLE users",
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exactly one CREATE TABLE")
	assert.Equal(t, before, ch.execs, "tampered SQL must not reach the server")
	t.Log("MYSQL_SCHEMA_REPLAY PASS: capture, drop, restore, definition equality, existing-table and tamper refusal")
}

func TestRealMySQLReplicaSwitchReplay(t *testing.T) {
	if os.Getenv("LEVEE_MYSQL_REPLICA_REPLAY") != "1" {
		t.Skip("run scripts/replay_mysql_replica.py for the real three-node replica proof")
	}
	port, err := strconv.Atoi(os.Getenv("LEVEE_MYSQL_REPLAY_PORT"))
	require.NoError(t, err)
	target := mysqlReplayTarget{port: port, key: os.Getenv("LEVEE_MYSQL_REPLAY_KEY")}
	transport, err := sshchannel.NewChannel(target, &sshchannel.Config{
		StrictHostCheck: true,
		KnownHostsPath:  os.Getenv("LEVEE_MYSQL_REPLAY_KNOWN_HOSTS"),
		ConnectTimeout:  10 * time.Second,
	})
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, transport.Connect(ctx))
	t.Cleanup(func() { _ = transport.Close() })
	ch := &countingMySQLChannel{Channel: transport}
	conn := mysqlConn{Host: "127.0.0.1", Port: "3306", User: "levee"}
	input := func(newPrimary string) executor.ModuleInput {
		return executor.ModuleInput{
			Action: "replica_switch",
			Args: map[string]any{
				"new_primary": newPrimary, "confirm": "yes", "host": "127.0.0.1", "port": "3306", "user": "levee",
			},
			Target: target, Channel: ch,
		}
	}

	version, err := runMysqlRead(ctx, ch, conn, "SELECT VERSION()")
	require.NoError(t, err)
	require.Zero(t, version.ExitCode, version.Stderr)

	// The target has a real relay backlog. A read-only candidate must be
	// rejected before STOP/START/CHANGE, leaving the old topology untouched.
	before := ch.execs
	_, err = New().Execute(ctx, "replica_switch", input("db02"))
	require.ErrorContains(t, err, "not writable")
	assert.Equal(t, before+3, ch.execs)
	status, err := readReplicaStatus(ctx, ch, conn)
	require.NoError(t, err)
	assert.Equal(t, "db01", status.value("Master_Host"))
	assert.Equal(t, "No", status.value("Slave_SQL_Running"))

	// Promote the sibling outside LEVEE, then write a transaction that only the
	// new primary has. This action deliberately does not automate promotion.
	candidateConn := conn
	candidateConn.Host = "db02"
	promoted, err := runMysql(ctx, ch, candidateConn, `STOP REPLICA;
		SET GLOBAL read_only=OFF;
		SET GLOBAL super_read_only=OFF;
		INSERT INTO levee_test.events VALUES (3, 'new-primary');`)
	require.NoError(t, err)
	require.Zero(t, promoted.ExitCode, promoted.Stderr)
	targetDebug, err := readReplicaServerVars(ctx, ch, conn)
	require.NoError(t, err)
	candidateDebug, err := readReplicaServerVars(ctx, ch, candidateConn)
	require.NoError(t, err)
	t.Logf("before switch target executed=%q candidate executed=%q", targetDebug.executed, candidateDebug.executed)

	out, err := New().Execute(ctx, "replica_switch", input("db02"))
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.True(t, out.Changed)
	require.Eventually(t, func() bool {
		rows, probeErr := runMysqlRead(ctx, ch, conn, "SELECT GROUP_CONCAT(id ORDER BY id) FROM levee_test.events")
		return probeErr == nil && rows.ExitCode == 0 && strings.TrimSpace(rows.Stdout) == "1,2,3"
	}, 15*time.Second, 100*time.Millisecond, "drained row 2 and new-primary row 3 must both reach the target")
	status, err = readReplicaStatus(ctx, ch, conn)
	require.NoError(t, err)
	assert.True(t, replicaHealthyAt(status, "db02"))
	assert.Equal(t, "repl", status.value("Master_User"), "the original replication user must survive; its password is proven by row 3 arriving")

	// Repeating the same request performs reads only and reports no change.
	before = ch.execs
	out, err = New().Execute(ctx, "replica_switch", input("db02"))
	require.NoError(t, err)
	assert.False(t, out.Changed)
	assert.Equal(t, before+4, ch.execs)
	for _, command := range ch.commands[before:] {
		sql := decodedPayload(t, command)
		assert.NotContains(t, sql, "STOP REPLICA")
		assert.NotContains(t, sql, "START REPLICA")
		assert.NotContains(t, sql, "CHANGE REPLICATION SOURCE")
	}

	// The old primary lacks new-primary row 3. GTID coverage must refuse a
	// divergent repoint before changing the healthy topology.
	before = ch.execs
	_, err = New().Execute(ctx, "replica_switch", input("db01"))
	require.ErrorContains(t, err, "does not contain")
	assert.Equal(t, before+4, ch.execs)
	status, err = readReplicaStatus(ctx, ch, conn)
	require.NoError(t, err)
	assert.True(t, replicaHealthyAt(status, "db02"))
	t.Logf("MYSQL_REPLICA_REPLAY PASS: MySQL %s, read-only candidate refusal, real relay drain, GTID coverage, writable promotion, credential retention, healthy switch, read-only idempotency, divergent old-primary refusal", strings.TrimSpace(version.Stdout))
}
