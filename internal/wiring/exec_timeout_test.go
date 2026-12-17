package wiring

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRunChange_ExecTimeoutBoundsModuleExecution proves the
// executor.exec_timeout knob reaches module execution: a step
// that never finishes is cut off by the engine's deadline
// instead of hanging the run forever.
func TestRunChange_ExecTimeoutBoundsModuleExecution(t *testing.T) {
	rec := &loopRecorder{release: make(chan struct{})}
	e, store := newLoopEngine(t, rec, WithExecutorTimeouts(0, 50*time.Millisecond))
	seedLocalTargets(t, store, "web-1")
	seedRun(t, store, "run-exec-to", execWorkflowYAML)
	planAndPersist(t, e, store, "run-exec-to", []string{"web-1"})
	setRunStatus(t, store, "run-exec-to", "running")

	_, success, phase, err := e.runChange(context.Background(), "run-exec-to", false, 1)
	require.NoError(t, err)
	assert.False(t, success)
	// The blocked module also blocks its own rollback step, so the
	// run lands in rollback_incomplete rather than cleanly failed.
	assert.Equal(t, "rollback_incomplete", phase)

	s := stepByNameHost(stepsOf(t, store, "run-exec-to"), "noop", "web-1")
	require.NotNil(t, s)
	assert.Equal(t, "failed", s.Status)
	assert.Contains(t, s.Stderr, "context deadline exceeded",
		"the module execution must be cut off by exec_timeout")
}

// TestRunChange_ConnectTimeoutBoundsDial proves the
// executor.connect_timeout knob reaches the channel dial: a
// connect that never completes is cut off by the engine's
// deadline.
func TestRunChange_ConnectTimeoutBoundsDial(t *testing.T) {
	rec := &loopRecorder{dialBlock: make(chan struct{})}
	e, store := newLoopEngine(t, rec, WithExecutorTimeouts(50*time.Millisecond, 0))
	seedLocalTargets(t, store, "web-1")
	seedRun(t, store, "run-connect-to", execWorkflowYAML)
	planAndPersist(t, e, store, "run-connect-to", []string{"web-1"})
	setRunStatus(t, store, "run-connect-to", "running")

	_, success, phase, err := e.runChange(context.Background(), "run-connect-to", false, 1)
	require.NoError(t, err)
	assert.False(t, success)
	// A dial that never connected cannot have touched the target: the run
	// fails without pretending an empty compensation is required.
	assert.Equal(t, "failed", phase)

	s := stepByNameHost(stepsOf(t, store, "run-connect-to"), "noop", "web-1")
	require.NotNil(t, s)
	assert.Equal(t, "failed", s.Status)
	assert.True(t, s.NotExecuted, "a failed dial is explicit pre-dispatch evidence")
	assert.Contains(t, s.Stderr, "context deadline exceeded",
		"the dial must be cut off by connect_timeout")
}

// TestWithExecutorTimeoutsStoresValues pins the option's storage
// contract the same way WithExecutorTuning is pinned.
func TestWithExecutorTimeoutsStoresValues(t *testing.T) {
	_, store := newTestEngine(t)
	e := NewEngine(store, WithExecutorTimeouts(3*time.Second, 7*time.Second))
	assert.Equal(t, 3*time.Second, e.execConnectTimeout)
	assert.Equal(t, 7*time.Second, e.execExecTimeout)
}

// TestEngineWithoutExecutorTimeoutsKeepsUnbounded pins the
// opt-out: zero durations leave both contexts unbounded,
// matching the pre-wiring behaviour.
func TestEngineWithoutExecutorTimeoutsKeepsUnbounded(t *testing.T) {
	_, store := newTestEngine(t)
	e := NewEngine(store)
	assert.Zero(t, e.execConnectTimeout)
	assert.Zero(t, e.execExecTimeout)
}
