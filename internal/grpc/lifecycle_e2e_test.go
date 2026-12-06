package grpc

// lifecycle_e2e_test.go — drives the full change lifecycle through a
// real serve process over gRPC, closing the gap the unit- and
// service-level tests leave open: TestChangeServiceE2E stops at
// approve→cancel, and the apply path is only exercised with a stub
// engine in-process (change_service_extra_test.go) or never through
// the server. Nothing drove CreateChange → approve → ApplyChange →
// terminal outcome through the actual server with a wired engine.
//
// The two outcomes that matter for lifecycle honesty:
//   - a change whose batches all succeed reaches `completed`;
//   - a change whose execution fails reaches `rolled_back` (the clean
//     rollback verdict), and the response must not claim success.

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/state"
)

// startLifecycleServer builds a serve instance whose ChangeService is
// wired to the supplied engine stub, and returns the running server
// plus its store (so the test can seed the plan artifact ApplyChange
// executes — PlanChange would persist it with a real engine, which the
// stub cannot do).
func startLifecycleServer(t *testing.T, engine *EngineAdapter) (*Server, state.Store) {
	t.Helper()
	store := newTestStore(t)
	changeSvc := NewChangeService(store, engine, nil, nil)
	srv := NewServer(store, WithChangeService(changeSvc))

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Start(testListenAddr) }()
	require.Eventually(t, func() bool { return srv.Addr() != "" },
		5*time.Second, 5*time.Millisecond, "server did not bind within 5s")

	t.Cleanup(func() {
		_ = srv.Stop()
		select {
		case <-errCh:
		case <-time.After(5 * time.Second):
			t.Errorf("server Stop did not return within 5s")
		}
	})
	return srv, store
}

// seedApprovedChange creates a change through the server, persists the
// plan artifact onto its run, and moves it to approved — the state
// ApplyChange's state guard admits.
func seedApprovedChange(t *testing.T, client pb.ChangeServiceClient, store state.Store, label string) string {
	t.Helper()
	ctx := context.Background()
	created, err := client.CreateChange(ctx, &pb.CreateChangeRequest{Label: label})
	require.NoError(t, err)
	id := created.GetId()
	persistPlanOnRun(t, store, id)
	setRunStatus(t, store, id, runstatus.StatusApproved)
	return id
}

func TestChangeLifecycleE2E_ApplyCompletes(t *testing.T) {
	engine := &EngineAdapter{
		Run: func(_ context.Context, _ string, _ bool, _ int32) (string, bool, string, error) {
			return "exec-e2e", true, runstatus.StatusCompleted, nil
		},
	}
	srv, store := startLifecycleServer(t, engine)
	conn := newInsecureClient(t, srv.Addr())
	client := pb.NewChangeServiceClient(conn)
	ctx := context.Background()

	id := seedApprovedChange(t, client, store, "lifecycle-e2e-completes")

	// The leg no e2e drove before: apply through the server.
	applied, err := client.ApplyChange(ctx, &pb.ApplyChangeRequest{ChangeId: id})
	require.NoError(t, err)
	assert.True(t, applied.GetSuccess(),
		"a successful apply must report success; got message %q", applied.GetMessage())
	assert.Equal(t, runstatus.StatusCompleted, applied.GetChange().GetStatus())

	// The terminal outcome is durable across the store boundary.
	fetched, err := client.GetChange(ctx, &pb.GetChangeRequest{Id: id})
	require.NoError(t, err)
	assert.Equal(t, runstatus.StatusCompleted, fetched.GetStatus())
}

func TestChangeLifecycleE2E_FailingChangeRollsBack(t *testing.T) {
	engine := &EngineAdapter{
		Run: func(_ context.Context, _ string, _ bool, _ int32) (string, bool, string, error) {
			return "exec-e2e-fail", false, runstatus.StatusRolledBack, nil
		},
	}
	srv, store := startLifecycleServer(t, engine)
	conn := newInsecureClient(t, srv.Addr())
	client := pb.NewChangeServiceClient(conn)
	ctx := context.Background()

	id := seedApprovedChange(t, client, store, "lifecycle-e2e-rollback")

	applied, err := client.ApplyChange(ctx, &pb.ApplyChangeRequest{ChangeId: id})
	require.NoError(t, err,
		"a clean rollback is an outcome, not a server fault")
	assert.False(t, applied.GetSuccess(),
		"a rolled-back change must not report success")
	assert.Equal(t, runstatus.StatusRolledBack, applied.GetChange().GetStatus())

	fetched, err := client.GetChange(ctx, &pb.GetChangeRequest{Id: id})
	require.NoError(t, err)
	assert.Equal(t, runstatus.StatusRolledBack, fetched.GetStatus())
}
