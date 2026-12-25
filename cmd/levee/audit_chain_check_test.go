package main

// verifyAllAuditChains 的测试: 空 store、完好链、无 trace run、被篡改链。

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/audit"
	"github.com/nexus/levee/internal/state"
)

func chainTestStore(t *testing.T) *state.SQLiteStore {
	t.Helper()
	store, err := state.NewSQLiteStore(context.Background(),
		filepath.Join(t.TempDir(), "chain-check.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func createChainRun(t *testing.T, store *state.SQLiteStore, id string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	require.NoError(t, store.CreateRun(ctx, &state.Run{
		ID: id, WorkflowName: "w", TemplateName: "t", PlanHash: "h",
		Status: "completed", CreatedAt: now, UpdatedAt: now, Creator: "tester",
	}))
	recorder, err := audit.NewTraceRecorder(store)
	require.NoError(t, err)
	_, err = recorder.Record(ctx, audit.TraceRecord{
		RunID: id, Event: audit.EventGateCheck, Actor: "tester",
	})
	require.NoError(t, err)
	_, err = recorder.Record(ctx, audit.TraceRecord{
		RunID: id, Event: audit.EventStepExecute, Actor: "tester",
	})
	require.NoError(t, err)
}

func TestAuditChainCheck_EmptyStore(t *testing.T) {
	store := chainTestStore(t)
	sum, err := verifyAllAuditChains(context.Background(), store)
	require.NoError(t, err)
	assert.Equal(t, 0, sum.TotalRuns)
	assert.Empty(t, sum.Broken)
}

func TestAuditChainCheck_IntactChainVerified(t *testing.T) {
	store := chainTestStore(t)
	createChainRun(t, store, "run-ok-1")
	createChainRun(t, store, "run-ok-2")

	sum, err := verifyAllAuditChains(context.Background(), store)
	require.NoError(t, err)
	assert.Equal(t, 2, sum.TotalRuns)
	assert.Equal(t, 2, sum.Verified)
	assert.Equal(t, 0, sum.NoTraces)
	assert.Empty(t, sum.Broken, "完好链不得被误报")
}

func TestAuditChainCheck_RunWithoutTracesSkipped(t *testing.T) {
	store := chainTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	require.NoError(t, store.CreateRun(ctx, &state.Run{
		ID: "run-bare", WorkflowName: "w", TemplateName: "t", PlanHash: "h",
		Status: "completed", CreatedAt: now, UpdatedAt: now, Creator: "tester",
	}))

	sum, err := verifyAllAuditChains(context.Background(), store)
	require.NoError(t, err)
	assert.Equal(t, 1, sum.TotalRuns)
	assert.Equal(t, 0, sum.Verified)
	assert.Equal(t, 1, sum.NoTraces, "无 trace 的 run 应跳过而非报错")
}

func TestAuditChainCheck_TamperedDetailDetected(t *testing.T) {
	store := chainTestStore(t)
	createChainRun(t, store, "run-tampered")

	// 直改 curr_hash 模拟懒攻击者。注: store 的 WORM 触发器会拒绝更新
	// detail 等内容字段(schema.sql:149 —— 那条路连 UPDATE 都过不去),
	// 但 curr_hash 是可写列, 只有链校验能发现它不再与内容自洽 —— 这正
	// 是启动校验存在的理由。
	_, err := store.DB().ExecContext(context.Background(),
		`UPDATE trace SET curr_hash = 'sha256:deadbeef' WHERE run_id = 'run-tampered'`)
	require.NoError(t, err)

	sum, err := verifyAllAuditChains(context.Background(), store)
	require.NoError(t, err, "篡改是校验结果, 不是基础设施错误")
	assert.Equal(t, []string{"run-tampered"}, sum.Broken,
		"被篡改的 run 必须被点名")
	assert.Empty(t, sum.VerifyErr)
}
