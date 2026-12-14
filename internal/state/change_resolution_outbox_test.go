package state

// ChangeResolution 投递 outbox（LEV-RES-P0-01）的存储层测试。
//
// 计划文档 §3.3 要求 LEVEE 侧终态生成 ChangeResolution 后"进入 outbox"，
// §JOINT-RES-P0-01 要求"LEVEE 停机后恢复可补投；本地结论不被投递失败改写"。
// 现状是 reportOpsMeshResult 在终态转换处直接 fire HTTP，进程崩溃即丢。
// 本测试固定存储层五条契约：
//
//  1. enqueue → pending 往返逐字段相等（payload/digest 原样保存）。
//  2. 同 (tenant, idempotency_key) 同 digest 重放入队是幂等的（一行）。
//  3. 同键异 digest 拒收（ErrChangeResolutionConflict）——覆盖会让
//     content_digest 变成假陈述，与 manifest 的 digest 纪律同理。
//  4. pending 列表是投递 sweep 的内部通道（跨租户全量，带 TenantID 供路由）；
//     但 Mark* 按 (tenant, key) 作用域命中，租户外壳不串写。
//  5. 失败保留 pending 并按 next_attempt_at 退避重试（未投递不删除）；
//     delivered / unsupported 终态移出 pending，重复标记是 CAS no-op。
import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func outboxTestStore(t *testing.T) *SQLiteStore {
	t.Helper()
	return newTestStore(t)
}

func newOutboxFixture(tenant, key, digest string) *ChangeResolutionOutboxRecord {
	return &ChangeResolutionOutboxRecord{
		TenantID:       tenant,
		IdempotencyKey: key,
		RunID:          "run-1",
		AlertID:        "alert-1",
		ResolutionID:   "res-1",
		PayloadJSON:    `{"schema_version":"1.0","resolution_id":"res-1"}`,
		ContentDigest:  digest,
		NextAttemptAt:  time.Now().UTC().Add(-time.Minute), // 立即可被 sweep 取走
	}
}

func TestChangeResolutionOutbox_EnqueuePendingRoundtrip(t *testing.T) {
	store := outboxTestStore(t)
	ctx := context.Background()
	rec := newOutboxFixture("tenant-a", "idem-1", "digest-1")

	require.NoError(t, store.EnqueueChangeResolution(ctx, rec))

	got, err := store.PendingChangeResolutions(ctx, 10)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "tenant-a", got[0].TenantID)
	assert.Equal(t, "idem-1", got[0].IdempotencyKey)
	assert.Equal(t, `{"schema_version":"1.0","resolution_id":"res-1"}`, got[0].PayloadJSON)
	assert.Equal(t, "digest-1", got[0].ContentDigest)
	assert.Equal(t, OutboxStatusPending, got[0].Status)
	assert.Equal(t, 0, got[0].Attempts)
	assert.True(t, got[0].DeliveredAt.IsZero())
	assert.Equal(t, "run-1", got[0].RunID)
}

func TestChangeResolutionOutbox_EnqueueIdempotentReplay(t *testing.T) {
	store := outboxTestStore(t)
	ctx := context.Background()
	rec := newOutboxFixture("tenant-a", "idem-1", "digest-1")

	require.NoError(t, store.EnqueueChangeResolution(ctx, rec))
	require.NoError(t, store.EnqueueChangeResolution(ctx, rec)) // 重放同内容

	got, err := store.PendingChangeResolutions(ctx, 10)
	require.NoError(t, err)
	require.Len(t, got, 1, "同键同 digest 重放不得产生第二行")
}

func TestChangeResolutionOutbox_EnqueueDigestConflict(t *testing.T) {
	store := outboxTestStore(t)
	ctx := context.Background()
	rec := newOutboxFixture("tenant-a", "idem-1", "digest-1")
	require.NoError(t, store.EnqueueChangeResolution(ctx, rec))

	forged := newOutboxFixture("tenant-a", "idem-1", "digest-2")
	err := store.EnqueueChangeResolution(ctx, forged)
	require.ErrorIs(t, err, ErrChangeResolutionConflict, "同键异 digest 必须拒收")

	got, err2 := store.PendingChangeResolutions(ctx, 10)
	require.NoError(t, err2)
	require.Len(t, got, 1)
	assert.Equal(t, "digest-1", got[0].ContentDigest, "原记录不被覆盖")
}

func TestChangeResolutionOutbox_PendingIsInternalSweepChannel(t *testing.T) {
	store := outboxTestStore(t)
	ctx := context.Background()
	// 两个租户各入一条：sweep 是进程内投递者，需要看到全部租户的待投记录，
	// 记录自带 TenantID 供投递路由；这是内部通道不是租户 API 读路径。
	require.NoError(t, store.EnqueueChangeResolution(ctx, newOutboxFixture("tenant-a", "k-a", "d-a")))
	require.NoError(t, store.EnqueueChangeResolution(ctx, newOutboxFixture("tenant-b", "k-b", "d-b")))

	got, err := store.PendingChangeResolutions(ctx, 10)
	require.NoError(t, err)
	require.Len(t, got, 2)
	tenants := map[string]bool{}
	for _, r := range got {
		tenants[r.TenantID] = true
	}
	assert.True(t, tenants["tenant-a"] && tenants["tenant-b"])

	// limit 生效：只取最老的 N 条（next_attempt_at 升序）
	got2, err := store.PendingChangeResolutions(ctx, 1)
	require.NoError(t, err)
	require.Len(t, got2, 1)
}

func TestChangeResolutionOutbox_FailedKeepsPendingWithBackoff(t *testing.T) {
	store := outboxTestStore(t)
	ctx := context.Background()
	rec := newOutboxFixture("tenant-a", "idem-1", "digest-1")
	require.NoError(t, store.EnqueueChangeResolution(ctx, rec))

	// 退避到未来 → due 列表取不到，但记录仍在且可按键读回（未投递不删除）
	next := time.Now().UTC().Add(5 * time.Minute)
	changed, err := store.MarkChangeResolutionFailed(ctx, "tenant-a", "idem-1", "dial tcp: refused", next)
	require.NoError(t, err)
	assert.True(t, changed)

	due, err := store.PendingChangeResolutions(ctx, 10)
	require.NoError(t, err)
	assert.Empty(t, due, "退避期内不进 due 列表")

	got, err := store.GetChangeResolution(ctx, "tenant-a", "idem-1")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, OutboxStatusPending, got.Status, "失败后仍是 pending")
	assert.Equal(t, 1, got.Attempts)
	assert.Equal(t, "dial tcp: refused", got.LastError)

	// 退避到期（deliverer 传入过去的 next_attempt 即重试）→ 回到 due 列表，次数保留
	changed2, err := store.MarkChangeResolutionFailed(ctx, "tenant-a", "idem-1", "dial tcp: refused", time.Now().UTC().Add(-time.Second))
	require.NoError(t, err)
	assert.True(t, changed2)
	due2, err := store.PendingChangeResolutions(ctx, 10)
	require.NoError(t, err)
	require.Len(t, due2, 1)
	assert.Equal(t, 2, due2[0].Attempts)
}

func TestChangeResolutionOutbox_DeliveredTerminal(t *testing.T) {
	store := outboxTestStore(t)
	ctx := context.Background()
	rec := newOutboxFixture("tenant-a", "idem-1", "digest-1")
	require.NoError(t, store.EnqueueChangeResolution(ctx, rec))

	at := time.Now().UTC()
	changed, err := store.MarkChangeResolutionDelivered(ctx, "tenant-a", "idem-1", at)
	require.NoError(t, err)
	assert.True(t, changed)

	got, err := store.PendingChangeResolutions(ctx, 10)
	require.NoError(t, err)
	assert.Empty(t, got, "已投递移出 pending")

	// CAS：重复标记 delivered 是 no-op（false），不报错
	changed2, err := store.MarkChangeResolutionDelivered(ctx, "tenant-a", "idem-1", at)
	require.NoError(t, err)
	assert.False(t, changed2)

	// delivered 之后不能被 failed 拉回 pending（终态不可降级）
	changed3, err := store.MarkChangeResolutionFailed(ctx, "tenant-a", "idem-1", "late failure", time.Now().UTC())
	require.NoError(t, err)
	assert.False(t, changed3)
	got2, err := store.PendingChangeResolutions(ctx, 10)
	require.NoError(t, err)
	assert.Empty(t, got2)
}

func TestChangeResolutionOutbox_UnsupportedTerminal(t *testing.T) {
	store := outboxTestStore(t)
	ctx := context.Background()
	rec := newOutboxFixture("tenant-a", "idem-1", "digest-1")
	require.NoError(t, store.EnqueueChangeResolution(ctx, rec))

	changed, err := store.MarkChangeResolutionUnsupported(ctx, "tenant-a", "idem-1", time.Now().UTC())
	require.NoError(t, err)
	assert.True(t, changed)

	got, err := store.PendingChangeResolutions(ctx, 10)
	require.NoError(t, err)
	assert.Empty(t, got, "平台无端点(404)的记录终态化，不再重试")
}

func TestChangeResolutionOutbox_TenantScopedMarks(t *testing.T) {
	store := outboxTestStore(t)
	ctx := context.Background()
	require.NoError(t, store.EnqueueChangeResolution(ctx, newOutboxFixture("tenant-a", "k-1", "d-1")))
	require.NoError(t, store.EnqueueChangeResolution(ctx, newOutboxFixture("tenant-b", "k-1", "d-1")))

	// 标记 tenant-a 的 k-1 不得波及 tenant-b 的同名 key
	changed, err := store.MarkChangeResolutionDelivered(ctx, "tenant-a", "k-1", time.Now().UTC())
	require.NoError(t, err)
	assert.True(t, changed)

	got, err := store.PendingChangeResolutions(ctx, 10)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "tenant-b", got[0].TenantID)
}

func TestChangeResolutionOutbox_MarkMissingIsNoop(t *testing.T) {
	store := outboxTestStore(t)
	ctx := context.Background()

	changed, err := store.MarkChangeResolutionDelivered(ctx, "tenant-x", "missing", time.Now().UTC())
	require.NoError(t, err)
	assert.False(t, changed, "不存在的记录标记是 no-op 不是错误")

	got, err := store.GetChangeResolution(ctx, "tenant-x", "missing")
	require.NoError(t, err)
	assert.Nil(t, got, "不存在的记录读回 nil 不报错")
}
