package mysql

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/executor"
)

func TestDestructiveQueryRefusalIsMarkedNotExecuted(t *testing.T) {
	ch := &mockChannel{}
	_, err := New().Execute(context.Background(), "query", newInput(ch, map[string]any{
		"sql": "DROP TABLE orders_legacy",
	}))
	require.Error(t, err)
	assert.True(t, executor.WasNotExecuted(err),
		"the destructive guard runs before any mysql command is sent")
	assert.ErrorContains(t, err, "destructive statement rejected")
	assert.Zero(t, ch.execCount(), "a refused query must not reach the channel")
}

func TestInvalidConnectionArgsAreMarkedNotExecuted(t *testing.T) {
	for name, args := range map[string]map[string]any{
		"invalid port": {"sql": "SELECT 1", "port": "not-a-port"},
		"invalid host": {"sql": "SELECT 1", "host": "bad host"},
	} {
		t.Run(name, func(t *testing.T) {
			ch := &mockChannel{}
			_, err := New().Execute(context.Background(), "query", newInput(ch, args))
			require.Error(t, err)
			assert.True(t, executor.WasNotExecuted(err))
			assert.Zero(t, ch.execCount(), "connection validation happens before dispatch")
		})
	}
}
