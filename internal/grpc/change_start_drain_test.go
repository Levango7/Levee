package grpc

// StartChange returns as soon as the run is claimed; the apply executes in a
// background goroutine. GracefulStop must wait for those accepted executions
// (WaitAsyncApply) — otherwise a shutdown right after StartChange orphans the
// run in `running` with no process left to settle it.

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/grpc/pb"
)

func TestStartChangeBackgroundExecutionIsTrackedForShutdown(t *testing.T) {
	engine := newStartTestEngine()
	svc, store := newTestChangeServiceWithEngine(t, engine.adapter())
	changeID := createStartableChange(t, svc, store)

	_, err := svc.StartChange(context.Background(), &pb.StartChangeRequest{
		ChangeId:       changeID,
		AutoApprove:    true,
		IdempotencyKey: "drain-wait",
	})
	require.NoError(t, err)
	engine.waitStarted(t)

	// While the engine is blocked, the drain wait must NOT report settled.
	shortCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	assert.ErrorIs(t, svc.WaitAsyncApply(shortCtx), context.DeadlineExceeded)

	close(engine.release)
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelWait()
	require.NoError(t, svc.WaitAsyncApply(waitCtx), "after the execution settles, the drain wait returns")
}
