package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/recommend"
	"github.com/nexus/levee/internal/recommend/feedback"
)

func saveKnowledgeGlobals(t *testing.T) {
	t.Helper()
	api, token, asJSON, quiet := optAPIURL, optAPIToken, optJSON, optQuiet
	status, limit, reason := knowledgeOptStatus, knowledgeOptLimit, knowledgeOptReason
	expectedVersion := knowledgeOptExpectedVersion
	t.Cleanup(func() {
		optAPIURL, optAPIToken, optJSON, optQuiet = api, token, asJSON, quiet
		knowledgeOptStatus, knowledgeOptLimit, knowledgeOptReason = status, limit, reason
		knowledgeOptExpectedVersion = expectedVersion
	})
	optAPIURL, optAPIToken, optJSON, optQuiet = "", "", false, false
	knowledgeOptReason = ""
	knowledgeOptExpectedVersion = -1
}

func testCandidate() feedback.KnowledgeCandidate {
	return feedback.KnowledgeCandidate{
		ID: "cand-1", CreatedAt: time.Now().UTC(), SourceRecordID: "rec-1",
		Status: feedback.CandidatePending, Version: 0,
		Pattern: recommend.FixPattern{
			ID: "cand-1", Name: "restart with larger heap",
			Condition: "heap exhaustion", Fix: "restart with larger heap",
		},
		Applicability: feedback.CandidateApplicability{
			Target: "order-service", RootCause: "heap exhaustion",
		},
	}
}

func TestKnowledgeListCmd_RendersCandidates(t *testing.T) {
	saveKnowledgeGlobals(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, "/knowledge/candidates", r.URL.Path)
		require.Equal(t, "pending", r.URL.Query().Get("status"))
		require.Equal(t, "5", r.URL.Query().Get("limit"))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"count":      1,
			"candidates": []feedback.KnowledgeCandidate{testCandidate()},
		})
	}))
	defer srv.Close()

	optAPIURL = srv.URL
	cmd := newKnowledgeListCmd()
	knowledgeOptStatus = "pending"
	knowledgeOptLimit = 5
	var out strings.Builder
	cmd.SetOut(&out)
	require.NoError(t, runKnowledgeList(cmd, nil))
	assert.Contains(t, out.String(), "cand-1")
	assert.Contains(t, out.String(), "pending")
	assert.Contains(t, out.String(), "order-service")
}

func TestKnowledgePublishCmd_SendsTokenAndReason(t *testing.T) {
	saveKnowledgeGlobals(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/knowledge/candidates/cand-1/publish", r.URL.Path)
		require.Equal(t, "Bearer secret", r.Header.Get("Authorization"))
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		require.Equal(t, "reviewed lab run", body["reason"])
		require.Equal(t, float64(0), body["expected_version"])
		c := testCandidate()
		c.Status = feedback.CandidatePublished
		c.Version = 1
		_ = json.NewEncoder(w).Encode(c)
	}))
	defer srv.Close()

	optAPIURL = srv.URL
	optAPIToken = "secret"
	cmd := newKnowledgePublishCmd()
	cmd.SetOut(io.Discard)
	knowledgeOptReason = "reviewed lab run"
	knowledgeOptExpectedVersion = 0
	require.NoError(t, runKnowledgeDecision(cmd, "cand-1", "publish"))
}

func TestKnowledgePublishCmd_RequiresReason(t *testing.T) {
	saveKnowledgeGlobals(t)
	cmd := newKnowledgePublishCmd()
	knowledgeOptReason = ""
	err := runKnowledgeDecision(cmd, "cand-1", "publish")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--reason")
	assert.Contains(t, err.Error(), "[exit=2]")
}

func TestKnowledgeRequest_RequiresAPIAndSurfacesHTTPError(t *testing.T) {
	saveKnowledgeGlobals(t)
	cmd := newKnowledgeListCmd()
	err := runKnowledgeList(cmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--api")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
	}))
	defer srv.Close()
	optAPIURL = srv.URL
	publish := newKnowledgePublishCmd()
	publish.SetOut(io.Discard)
	knowledgeOptReason = "x"
	knowledgeOptExpectedVersion = 0
	err = runKnowledgeDecision(publish, "cand-1", "publish")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "403")
}
