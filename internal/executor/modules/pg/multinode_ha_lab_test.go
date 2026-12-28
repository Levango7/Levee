//go:build pgreplay

package pg

// Multi-node lab proof: real PostgreSQL primary and standby run in
// separate containers, each with its own data volume. The Python
// launcher sets up streaming replication; this test captures schema,
// drops the database, refuses a restore on the read-only standby,
// disconnects the primary's container network while it keeps running,
// promotes the standby, and restores on the promoted node.

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sshchannel "github.com/nexus/levee/internal/channel/ssh"
	"github.com/nexus/levee/internal/executor"
)

func TestRealPostgresMultiNodeHARestore(t *testing.T) {
	if os.Getenv("LEVEE_PG_HA_MULTINODE") != "1" {
		t.Skip("run scripts/ha_lab_multinode.py for the multi-node lab proof")
	}
	primaryPort, err := strconv.Atoi(os.Getenv("LEVEE_PG_HA_PRIMARY_PORT"))
	require.NoError(t, err)
	standbyPort, err := strconv.Atoi(os.Getenv("LEVEE_PG_HA_STANDBY_PORT"))
	require.NoError(t, err)
	key := os.Getenv("LEVEE_PG_HA_KEY")
	knownHosts := os.Getenv("LEVEE_PG_HA_KNOWN_HOSTS")
	network := os.Getenv("LEVEE_PG_HA_NETWORK")
	primaryContainer := os.Getenv("LEVEE_PG_HA_PRIMARY_CONTAINER")
	require.NotEmpty(t, key)
	require.NotEmpty(t, knownHosts)
	require.NotEmpty(t, network)
	require.NotEmpty(t, primaryContainer)

	ctx := context.Background()
	primaryTarget := replayTarget{port: primaryPort, key: key}
	standbyTarget := replayTarget{port: standbyPort, key: key}
	sshConfig := &sshchannel.Config{
		StrictHostCheck: true,
		KnownHostsPath:  knownHosts,
		ConnectTimeout:  10 * time.Second,
	}
	primaryTransport, err := sshchannel.NewChannel(primaryTarget, sshConfig)
	require.NoError(t, err)
	require.NoError(t, primaryTransport.Connect(ctx))
	t.Cleanup(func() { _ = primaryTransport.Close() })
	standbyTransport, err := sshchannel.NewChannel(standbyTarget, sshConfig)
	require.NoError(t, err)
	require.NoError(t, standbyTransport.Connect(ctx))
	t.Cleanup(func() { _ = standbyTransport.Close() })

	primaryChannel := &countingReplayChannel{Channel: primaryTransport}
	standbyChannel := &countingReplayChannel{Channel: standbyTransport}
	primary := pgConn{Host: "127.0.0.1", Port: "5432", User: "postgres", Database: "postgres"}
	standby := pgConn{Host: "127.0.0.1", Port: "5432", User: "postgres", Database: "postgres"}
	moduleInput := func(target replayTarget, ch *countingReplayChannel, args map[string]any) executor.ModuleInput {
		return executor.ModuleInput{Args: args, Target: target, Channel: ch}
	}

	assertPostgresState := func(t *testing.T, ch *countingReplayChannel, conn pgConn, want string) {
		t.Helper()
		state, err := runPsqlRead(ctx, ch, conn, "SELECT pg_is_in_recovery()")
		require.NoError(t, err)
		require.Zero(t, state.ExitCode, state.Stderr)
		assert.Equal(t, want, strings.TrimSpace(state.Stdout))
	}
	assertPostgresState(t, primaryChannel, primary, "f")
	assertPostgresState(t, standbyChannel, standby, "t")
	replicas, err := runPsqlRead(ctx, primaryChannel, primary,
		"SELECT count(*) FROM pg_stat_replication WHERE state = 'streaming'")
	require.NoError(t, err)
	require.Zero(t, replicas.ExitCode, replicas.Stderr)
	assert.Equal(t, "1", strings.TrimSpace(replicas.Stdout), "standby must be streaming before failover")

	const database = "levee_ha_multinode"
	created, err := runPsql(ctx, primaryChannel, primary, "CREATE DATABASE "+database)
	require.NoError(t, err)
	require.Zero(t, created.ExitCode, created.Stderr)
	seedConn := primary
	seedConn.Database = database
	seed, err := runPsql(ctx, primaryChannel, seedConn, `CREATE SCHEMA app;
	CREATE SEQUENCE app.order_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1;
	CREATE TABLE app.orders (id integer DEFAULT nextval('app.order_seq'::regclass) NOT NULL, note text NOT NULL);
	ALTER SEQUENCE app.order_seq OWNED BY app.orders.id;
	ALTER TABLE ONLY app.orders ALTER COLUMN id SET DEFAULT nextval('app.order_seq'::regclass);
	ALTER TABLE ONLY app.orders ADD CONSTRAINT orders_pkey PRIMARY KEY (id);
	CREATE INDEX orders_note_idx ON app.orders USING btree (note);
	CREATE TABLE public.standalone (id integer PRIMARY KEY, payload jsonb);`)
	require.NoError(t, err)
	require.Zero(t, seed.ExitCode, seed.Stderr)

	capture, err := New().Execute(ctx, "schema_snapshot_db", moduleInput(primaryTarget, primaryChannel, map[string]any{
		"database": database,
	}))
	require.NoError(t, err)
	assert.False(t, capture.Changed, "capture is read-only")
	manifest := capture.Stdout
	assert.Contains(t, manifest, dbSnapshotFormat)
	t.Logf("captured whole-database schema evidence: %d bytes", len(manifest))

	dropped, err := runPsql(ctx, primaryChannel, primary, "DROP DATABASE "+database)
	require.NoError(t, err)
	require.Zero(t, dropped.ExitCode, dropped.Stderr)
	require.Eventually(t, func() bool {
		probe, err := runPsqlRead(ctx, standbyChannel, standby,
			"SELECT count(*) FROM pg_database WHERE datname = '"+database+"'")
		return err == nil && probe.ExitCode == 0 && strings.TrimSpace(probe.Stdout) == "0"
	}, 30*time.Second, 500*time.Millisecond, "DROP DATABASE must stream to the standby before failover")

	_, err = New().Execute(ctx, "schema_restore_db", moduleInput(standbyTarget, standbyChannel, map[string]any{
		"database": database, "snapshot": manifest,
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read-only")

	// Network partition, not a graceful shutdown: the old primary stays
	// running with its own storage, but loses its container network.
	disconnect := exec.Command("docker", "network", "disconnect", network, primaryContainer)
	disconnectOutput, err := disconnect.CombinedOutput()
	require.NoError(t, err, "docker network disconnect: %s", string(disconnectOutput))
	running, err := exec.Command("docker", "inspect", "--format", "{{.State.Running}}", primaryContainer).Output()
	require.NoError(t, err)
	assert.Equal(t, "true", strings.TrimSpace(string(running)), "old primary must stay running while isolated")

	promoted, err := standbyChannel.Exec(ctx, "pg_ctl -D /var/lib/postgresql/data -w promote")
	require.NoError(t, err)
	require.Zero(t, promoted.ExitCode, promoted.Stderr)
	require.Eventually(t, func() bool {
		state, err := runPsqlRead(ctx, standbyChannel, standby, "SELECT pg_is_in_recovery()")
		return err == nil && state.ExitCode == 0 && strings.TrimSpace(state.Stdout) == "f"
	}, 30*time.Second, 500*time.Millisecond, "promoted standby must leave recovery")

	restored, err := New().Execute(ctx, "schema_restore_db", moduleInput(standbyTarget, standbyChannel, map[string]any{
		"database": database, "snapshot": manifest,
	}))
	require.NoError(t, err)
	assert.True(t, restored.Changed)

	restoredConn := standby
	restoredConn.Database = database
	check, err := runPsqlRead(ctx, standbyChannel, restoredConn, `SELECT
		(SELECT count(*) FROM pg_class WHERE relnamespace = 'app'::regnamespace AND relkind IN ('r','S','i')),
		(SELECT count(*) FROM pg_constraint WHERE conrelid = 'app.orders'::regclass AND contype = 'p'),
		(SELECT count(*) FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relname = 'standalone')`)
	require.NoError(t, err)
	require.Zero(t, check.ExitCode, check.Stderr)
	assert.Equal(t, "4|1|1", strings.TrimSpace(check.Stdout),
		"sequence, table, PK index, secondary index; PK constraint; standalone table")

	_, err = New().Execute(ctx, "schema_restore_db", moduleInput(standbyTarget, standbyChannel, map[string]any{
		"database": database, "snapshot": manifest,
	}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists")
	t.Log("REAL_PG_HA_MULTINODE_REPLAY PASS: independent-volume streaming replication, read-only standby refusal, network-isolated still-running old primary, standby promotion, schema restore and fresh-dump verification, existing-database refusal")
}
