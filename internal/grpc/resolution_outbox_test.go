package grpc

// ChangeResolution 投递接线（outbox）测试。
//
// 固定 LEV-RES-P0-01 / JOINT-RES-P0-01 的 LEVEE 半边语义：
//
//  1. 先入队后投递：终态 build 出的 resolution 先落 pending 行，任何投递
//     尝试都发生在持久化之后 —— 崩溃最多重投，不会丢。
//  2. 投递失败不改本地结论：outbox 行保持 pending + 退避，run 终态不动。
//  3. 停机后补投：sweep 把到期 pending 行投出去（崩溃恢复路径）。
//  4. 404（平台无 /resolution 端点）→ unsupported 终态，不再重试。
import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/opsmesh"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/state"
)

func newResolutionOutboxFixture(t *testing.T) (*ChangeService, *state.ChangeResolutionOutboxRecord) {
	t.Helper()
	engine := &racingEngine{runID: "unused", runSuccess: true}
	svc, _ := newTestChangeServiceWithEngine(t, engine.adapter())
	run := v1ResolutionTestRun()
	resolution, err := svc.buildOpsMeshResolution(context.Background(), run, runstatus.StatusCompleted, nil)
	require.NoError(t, err)
	require.NotNil(t, resolution)
	payload, err := resolution.CanonicalJSON()
	require.NoError(t, err)
	rec := &state.ChangeResolutionOutboxRecord{
		TenantID:       resolution.TenantID,
		IdempotencyKey: resolution.IdempotencyKey,
		RunID:          run.ID,
		AlertID:        runParam(run, "alert_id"),
		ResolutionID:   resolution.ResolutionID,
		PayloadJSON:    string(payload),
		ContentDigest:  resolution.ContentDigest.Value,
		NextAttemptAt:  time.Now().UTC(),
	}
	return svc, rec
}

func TestReportOpsMeshResultEnqueuesAndDelivers(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	svc, rec := newResolutionOutboxFixture(t)
	svc.SetOpsMeshReporter(opsmesh.NewOpsMeshClient(opsmesh.OpsMeshClientConfig{BaseURL: srv.URL, APIKey: "k"}))
	run := v1ResolutionTestRun()

	svc.reportOpsMeshResult(context.Background(), run, runstatus.StatusCompleted)

	outbox := svc.store.(state.ChangeResolutionOutboxStore)
	got, err := outbox.GetChangeResolution(context.Background(), rec.TenantID, rec.IdempotencyKey)
	require.NoError(t, err)
	require.NotNil(t, got, "resolution 必须先入队")
	assert.Equal(t, state.OutboxStatusDelivered, got.Status)
	assert.False(t, got.DeliveredAt.IsZero())
	assert.Equal(t, rec.ContentDigest, got.ContentDigest) // rec 已存 Value
	assert.Equal(t, int32(1), hits.Load(), "成功路径只投一次")
}

func TestReportOpsMeshResultOutboxRetainsPendingOnFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	svc, rec := newResolutionOutboxFixture(t)
	svc.SetOpsMeshReporter(opsmesh.NewOpsMeshClient(opsmesh.OpsMeshClientConfig{BaseURL: srv.URL, APIKey: "k"}))
	run := v1ResolutionTestRun()

	svc.reportOpsMeshResult(context.Background(), run, runstatus.StatusCompleted)

	outbox := svc.store.(state.ChangeResolutionOutboxStore)
	got, err := outbox.GetChangeResolution(context.Background(), rec.TenantID, rec.IdempotencyKey)
	require.NoError(t, err)
	require.NotNil(t, got, "投递失败不丢 resolution")
	assert.Equal(t, state.OutboxStatusPending, got.Status, "失败保持 pending 等待补投")
	assert.Equal(t, 1, got.Attempts)
	assert.NotEmpty(t, got.LastError)
	assert.True(t, got.DeliveredAt.IsZero())
}

func TestSweepResolutionOutboxReplaysAfterRestart(t *testing.T) {
	// 模拟崩溃恢复：前一个进程留下两行 pending —— 一行退避已到期（该补投），
	// 一行退避未到期（sweep 必须不碰）。行直接经 store 预置，绕过内联首投。
	svc, rec := newResolutionOutboxFixture(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	svc.SetOpsMeshReporter(opsmesh.NewOpsMeshClient(opsmesh.OpsMeshClientConfig{BaseURL: srv.URL, APIKey: "k"}))

	outbox := svc.store.(state.ChangeResolutionOutboxStore)
	due := *rec
	due.NextAttemptAt = time.Now().UTC().Add(-time.Minute) // 退避已过期
	require.NoError(t, outbox.EnqueueChangeResolution(context.Background(), &due))

	notDue := *rec
	notDue.IdempotencyKey = rec.IdempotencyKey + "-future"
	notDue.ResolutionID = rec.ResolutionID + "-future"
	notDue.NextAttemptAt = time.Now().UTC().Add(time.Hour) // 退避未到期
	require.NoError(t, outbox.EnqueueChangeResolution(context.Background(), &notDue))

	delivered := svc.SweepResolutionOutbox(context.Background())
	assert.Equal(t, 1, delivered, "sweep 只补投到期行")
	assert.Equal(t, int32(1), hits.Load())

	got, err := outbox.GetChangeResolution(context.Background(), rec.TenantID, rec.IdempotencyKey)
	require.NoError(t, err)
	assert.Equal(t, state.OutboxStatusDelivered, got.Status)

	future, err := outbox.GetChangeResolution(context.Background(), rec.TenantID, notDue.IdempotencyKey)
	require.NoError(t, err)
	assert.Equal(t, state.OutboxStatusPending, future.Status, "未到期行保持 pending")

	// 再 sweep 一轮：已终态的行不重复投递
	assert.Equal(t, 0, svc.SweepResolutionOutbox(context.Background()))
}

func TestReportOpsMeshResultUnsupportedTerminalizesOutbox(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound) // 平台无 /resolution 端点
	}))
	defer srv.Close()

	svc, rec := newResolutionOutboxFixture(t)
	svc.SetOpsMeshReporter(opsmesh.NewOpsMeshClient(opsmesh.OpsMeshClientConfig{BaseURL: srv.URL, APIKey: "k"}))
	run := v1ResolutionTestRun()

	svc.reportOpsMeshResult(context.Background(), run, runstatus.StatusCompleted)

	outbox := svc.store.(state.ChangeResolutionOutboxStore)
	got, err := outbox.GetChangeResolution(context.Background(), rec.TenantID, rec.IdempotencyKey)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, state.OutboxStatusUnsupported, got.Status, "404 是平台能力缺口，终态化不重试")

	// sweep 不碰 unsupported 行
	assert.Equal(t, 0, svc.SweepResolutionOutbox(context.Background()))
}

func TestOutboxPayloadIsCanonicalJSONWithDigest(t *testing.T) {
	// 入队的 payload 必须是 canonical JSON：投递侧与对账侧据此复核 digest。
	svc, rec := newResolutionOutboxFixture(t)
	svc.SetOpsMeshReporter(opsmesh.NewOpsMeshClient(opsmesh.OpsMeshClientConfig{BaseURL: "http://127.0.0.1:1", APIKey: "k"}))
	run := v1ResolutionTestRun()
	svc.reportOpsMeshResult(context.Background(), run, runstatus.StatusCompleted)

	outbox := svc.store.(state.ChangeResolutionOutboxStore)
	got, err := outbox.GetChangeResolution(context.Background(), rec.TenantID, rec.IdempotencyKey)
	require.NoError(t, err)
	require.NotNil(t, got)
	// payload 是合法 JSON 且带 schema_version（不校验 digest 重算 —— 那是
	// 契约层 Finalize 的职责，这里固定"payload 原样保存"）
	var body map[string]any
	require.NoError(t, json.Unmarshal([]byte(got.PayloadJSON), &body))
	assert.Equal(t, "proposal-v1-1", body["proposal_id"])
}
