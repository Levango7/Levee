package grpc

// OpsMesh-down evidence for the ChangeResolution outbox.
//
// The existing resolution_outbox_test covers HTTP 500. This file covers the
// stronger failure mode the JOINT-P0-EXIT matrix names: OpsMesh is actually
// unreachable (connection refused), the resolution stays pending, and the
// same endpoint starts accepting again before the sweep. No in-process fake
// delivery path is used: the test dials a closed localhost port, then binds a
// real HTTP server on that exact address.

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/opsmesh"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/state"
)

func closedLocalAddress(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

func TestReportOpsMeshResultOutboxConnectionRefusedThenSweepDelivers(t *testing.T) {
	ctx := context.Background()
	svc, rec := newResolutionOutboxFixture(t)
	addr := closedLocalAddress(t)
	svc.SetOpsMeshReporter(opsmesh.NewOpsMeshClient(opsmesh.OpsMeshClientConfig{
		BaseURL: "http://" + addr,
		APIKey:  "k",
	}))
	run := v1ResolutionTestRun()

	svc.reportOpsMeshResult(ctx, run, runstatus.StatusCompleted)

	outbox := svc.store.(state.ChangeResolutionOutboxStore)
	got, err := outbox.GetChangeResolution(ctx, rec.TenantID, rec.IdempotencyKey)
	require.NoError(t, err)
	require.NotNil(t, got, "an unreachable OpsMesh must not drop the resolution")
	assert.Equal(t, state.OutboxStatusPending, got.Status)
	assert.Equal(t, 1, got.Attempts)
	assert.NotEmpty(t, got.LastError, "connection failure must be visible for operators")

	// OpsMesh returns on the same endpoint. Bind a real server there instead of
	// pointing the client at a different URL.
	ln, err := net.Listen("tcp", addr)
	require.NoError(t, err)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.Listener = ln
	srv.Start()
	defer srv.Close()

	// Pull the retry clock into the past without waiting for the real backoff.
	// This still exercises the production CAS: only a pending row may move.
	changed, err := outbox.MarkChangeResolutionFailed(ctx, rec.TenantID, rec.IdempotencyKey,
		"test: force retry clock", time.Now().UTC().Add(-time.Second))
	require.NoError(t, err)
	require.True(t, changed, "the pending row must accept a retry-clock advance")

	assert.Equal(t, 1, svc.SweepResolutionOutbox(ctx), "the sweep must deliver once OpsMesh is reachable")
	got, err = outbox.GetChangeResolution(ctx, rec.TenantID, rec.IdempotencyKey)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, state.OutboxStatusDelivered, got.Status)
	assert.False(t, got.DeliveredAt.IsZero())
	assert.Equal(t, 2, got.Attempts)

	assert.Equal(t, 0, svc.SweepResolutionOutbox(ctx), "a delivered row must not be replayed")
}
