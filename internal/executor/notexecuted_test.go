package executor_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/executor"
)

func TestNotExecutedMarkerSurvivesWrapping(t *testing.T) {
	refusal := errors.New("destructive statement rejected")
	wrapped := fmt.Errorf("batch: %w", executor.NotExecuted(refusal))

	assert.True(t, executor.WasNotExecuted(wrapped))
	assert.ErrorIs(t, wrapped, executor.ErrNotExecuted)
	assert.ErrorIs(t, wrapped, refusal, "classification must retain the original refusal")

	assert.False(t, executor.WasNotExecuted(refusal),
		"an unclassified module error may have left side effects")
	assert.False(t, executor.WasNotExecuted(nil))
	assert.NoError(t, executor.NotExecuted(nil))
}

func TestNotExecutedMarkerIsVisibleInTheMessage(t *testing.T) {
	err := executor.NotExecuted(errors.New("refused before dispatch"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "operation was not executed")
	assert.Contains(t, err.Error(), "refused before dispatch")
}
