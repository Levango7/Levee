package grpc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	aichange "github.com/nexus/levee/contracts/ai-change/v1"
	"github.com/nexus/levee/internal/opsmesh"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/state"
)

func v1ResolutionTestRun() *state.Run {
	return &state.Run{
		ID: "run-v1-1", WorkflowName: "mysql-replica-repoint", TenantID: "tenant-acme",
		Params:   `{"alert_id":"alert-v1-1","proposal_id":"proposal-v1-1","password":"must-not-leave-levee"}`,
		PlanHash: "plan-hash-1", Status: runstatus.StatusCompleted,
		CreatedAt: time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 11, 30, 8, 2, 0, 0, time.UTC),
	}
}

func TestBuildOpsMeshResolutionUsesRunFactsWithoutPromotingVerification(t *testing.T) {
	engine := &racingEngine{runID: "unused", runSuccess: true}
	svc, _ := newTestChangeServiceWithEngine(t, engine.adapter())
	run := v1ResolutionTestRun()
	steps := []*state.Step{{ID: "step-1", Host: "db-1", Status: runstatus.StatusCompleted, DurationMs: 900}}
	resolution, err := svc.buildOpsMeshResolution(context.Background(), run, runstatus.StatusCompleted, steps)
	require.NoError(t, err)
	require.NotNil(t, resolution)
	assert.Equal(t, aichange.FinalSucceeded, resolution.FinalState)
	assert.Equal(t, aichange.AlertUnknown, resolution.AlertResolution)
	assert.Equal(t, aichange.VerificationUnknown, resolution.Verification.Status)
	assert.False(t, resolution.Audit.Verified)
	assert.False(t, resolution.LearningEligible)
	assert.Equal(t, 1, resolution.Execution.StepsSucceeded)
	assert.Equal(t, 1, resolution.Execution.TargetsSucceeded)
	assert.Equal(t, "proposal-v1-1", resolution.ProposalID)
	assert.NotEmpty(t, resolution.EvidenceRefs[0].Digest.Value)
	wire, err := json.Marshal(resolution)
	require.NoError(t, err)
	assert.NotContains(t, string(wire), "must-not-leave-levee")
	assert.NotContains(t, string(wire), "password")
	assert.NoError(t, resolution.Validate())

	replayed, err := svc.buildOpsMeshResolution(context.Background(), run, runstatus.StatusCompleted, steps)
	require.NoError(t, err)
	assert.Equal(t, resolution.ResolutionID, replayed.ResolutionID)
	assert.Equal(t, resolution.ContentDigest, replayed.ContentDigest)
}

func TestBuildOpsMeshResolutionKeepsLegacyAndRollbackBoundaries(t *testing.T) {
	engine := &racingEngine{runID: "unused", runSuccess: true}
	svc, _ := newTestChangeServiceWithEngine(t, engine.adapter())
	run := v1ResolutionTestRun()
	run.Params = `{"alert_id":"alert-legacy"}`
	resolution, err := svc.buildOpsMeshResolution(context.Background(), run, runstatus.StatusCompleted, nil)
	require.NoError(t, err)
	assert.Nil(t, resolution)

	run = v1ResolutionTestRun()
	resolution, err = svc.buildOpsMeshResolution(context.Background(), run, runstatus.StatusRolledBackPartial,
		[]*state.Step{{ID: "step-r", Host: "db-1", Status: runstatus.StatusFailed}})
	require.NoError(t, err)
	assert.Equal(t, aichange.FinalRolledBack, resolution.FinalState)
	assert.Equal(t, aichange.RollbackPartial, resolution.Rollback.Status)
	assert.Equal(t, 1, resolution.Execution.TargetsFailed)
	assert.False(t, resolution.LearningEligible)
}

func TestReportOpsMeshResultSendsV1ForProposalRun(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	engine := &racingEngine{runID: "unused", runSuccess: true}
	svc, _ := newTestChangeServiceWithEngine(t, engine.adapter())
	svc.SetOpsMeshReporter(opsmesh.NewOpsMeshClient(opsmesh.OpsMeshClientConfig{BaseURL: srv.URL, APIKey: "k"}))
	run := v1ResolutionTestRun()
	svc.reportOpsMeshResult(context.Background(), run, runstatus.StatusCompleted)
	require.NotNil(t, gotBody)
	assert.Equal(t, aichange.SchemaVersion, gotBody["schema_version"])
	assert.Equal(t, "proposal-v1-1", gotBody["proposal_id"])
	assert.Equal(t, aichange.VerificationUnknown, gotBody["verification"].(map[string]any)["status"])
	assert.Equal(t, false, gotBody["learning_eligible"])
	assert.NotContains(t, gotBody, "success")
	assert.NotContains(t, gotBody, "workflow_id")
}
