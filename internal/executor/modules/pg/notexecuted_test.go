package pg

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/executor"
)

func TestDestructiveQueryRefusalIsMarkedNotExecuted(t *testing.T) {
	ch := &mockChannel{}
	_, err := New().Execute(context.Background(), "query", input(ch, map[string]any{
		"sql": "DROP TABLE users",
	}))
	require.Error(t, err)
	assert.True(t, executor.WasNotExecuted(err),
		"the destructive guard runs before any psql command is sent")
	assert.ErrorContains(t, err, "destructive statement rejected")
	assert.Empty(t, ch.execs, "a refused query must not reach the channel")
}

func TestInvalidConnectionArgsAreMarkedNotExecuted(t *testing.T) {
	for name, args := range map[string]map[string]any{
		"invalid host":     {"sql": "SELECT 1", "host": "bad host"},
		"invalid database": {"sql": "SELECT 1", "database": "bad db"},
		"invalid port":     {"sql": "SELECT 1", "port": "70000"},
		"non-numeric port": {"sql": "SELECT 1", "port": "not-a-port"},
	} {
		t.Run(name, func(t *testing.T) {
			ch := &mockChannel{}
			_, err := New().Execute(context.Background(), "query", input(ch, args))
			require.Error(t, err)
			assert.True(t, executor.WasNotExecuted(err))
			assert.Empty(t, ch.execs, "connection validation happens before dispatch")
		})
	}
}
