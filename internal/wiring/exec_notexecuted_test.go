package wiring

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/dsl"
	"github.com/nexus/levee/internal/executor"
)

type preDispatchRefusalModule struct{ name string }

func (m preDispatchRefusalModule) Name() string      { return m.name }
func (m preDispatchRefusalModule) Actions() []string { return []string{"run"} }
func (m preDispatchRefusalModule) Idempotent() bool  { return false }
func (m preDispatchRefusalModule) Execute(context.Context, string, executor.ModuleInput) (*executor.ModuleOutput, error) {
	return nil, executor.NotExecuted(errors.New("refused before target dispatch"))
}

func TestRunExecPreDispatchRefusalHasNoExitCodeEvidence(t *testing.T) {
	const moduleName = "test-pre-dispatch-refusal"
	executor.DefaultExecutor().RegisterModule(preDispatchRefusalModule{name: moduleName})
	t.Cleanup(func() { executor.DefaultExecutor().UnregisterModule(moduleName) })

	e, store := newLoopEngine(t, &loopRecorder{})
	seedLocalTargets(t, store, "web-1")
	rx, err := newRunExec(context.Background(), e, nil)
	require.NoError(t, err)
	t.Cleanup(rx.close)

	step := dsl.Step{Name: "refuse", Module: moduleName, Action: "run"}
	err = rx.exec(context.Background(), "web-1", step)
	require.Error(t, err)
	assert.True(t, executor.WasNotExecuted(err))

	rx.mu.Lock()
	_, captured := rx.outputs[outputKey("web-1", step.Name)]
	rx.mu.Unlock()
	assert.False(t, captured,
		"a pre-dispatch refusal must not persist a synthetic exit code; nil marks it never-dispatched")

	err = rx.exec(context.Background(), "unregistered-host", step)
	require.Error(t, err)
	assert.True(t, executor.WasNotExecuted(err),
		"inventory resolution fails before any target command")
}
