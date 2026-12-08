package grpc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nexus/levee/internal/permission"
	"github.com/nexus/levee/internal/recommend"
	"github.com/nexus/levee/internal/recommend/feedback"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type knowledgeTestEnv struct {
	gw      *Gateway
	learner *feedback.FeedbackLearner
	kb      *recommend.KnowledgeBase
	// candidateID is a pending candidate created from one success.
	candidateID string
}

func newKnowledgeTestEnv(t *testing.T) *knowledgeTestEnv {
	t.Helper()
	kb := recommend.NewKnowledgeBase()
	learner := feedback.NewFeedbackLearner(feedback.FeedbackLearnerConfig{KnowledgeBase: kb})
	rec, err := learner.RecordAndLearn(feedback.FixOutcome{
		Target: "order-service", Symptoms: "heap pressure", RootCause: "heap exhaustion",
		FixAction: "restart with larger heap", Success: true,
	})
	require.NoError(t, err)
	require.NotEmpty(t, rec.CandidateID)
	gw := NewGateway(ServeGatewayConfig{})
	gw.SetFeedbackLearner(learner)
	return &knowledgeTestEnv{gw: gw, learner: learner, kb: kb, candidateID: rec.CandidateID}
}

func knowledgeRequest(t *testing.T, gw *Gateway, subject, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	if subject != "" {
		req = req.WithContext(ContextWithSubject(req.Context(), subject))
	}
	rec := httptest.NewRecorder()
	routePath := path
	if i := strings.Index(routePath, "?"); i >= 0 {
		routePath = routePath[:i]
	}
	gw.dispatchKnowledge(rec, req, method, routePath)
	return rec
}

func TestKnowledgeREST_PendingCandidateIsNotRecommendable(t *testing.T) {
	env := newKnowledgeTestEnv(t)

	rec := knowledgeRequest(t, env.gw, "alice", http.MethodGet, "/knowledge/candidates?status=pending", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var list struct {
		Candidates []feedback.KnowledgeCandidate `json:"candidates"`
		Count      int                           `json:"count"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.Equal(t, 1, list.Count)
	assert.Equal(t, env.candidateID, list.Candidates[0].ID)
	assert.Equal(t, feedback.CandidatePending, list.Candidates[0].Status)

	matches, err := env.kb.MatchPatterns("heap exhaustion", nil, nil)
	require.NoError(t, err)
	assert.Empty(t, matches, "listing a candidate must not publish it")
}

func TestKnowledgeREST_PublishRequiresReasonAndHuman(t *testing.T) {
	env := newKnowledgeTestEnv(t)
	base := "/knowledge/candidates/" + env.candidateID

	rec := knowledgeRequest(t, env.gw, "alice", http.MethodPost, base+"/publish", `{}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = knowledgeRequest(t, env.gw, "alice", http.MethodPost, base+"/publish", `{"reason":"ok","actor":"alice"}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code, "unknown fields must not be accepted silently")

	rec = knowledgeRequest(t, env.gw, "service:opsmesh", http.MethodPost, base+"/publish", `{"reason":"automated","expected_version":0}`)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Empty(t, env.learner.ExportPatterns(), "a refused decision must not publish")
}

func TestKnowledgeREST_PublishRollbackRepublish(t *testing.T) {
	env := newKnowledgeTestEnv(t)
	base := "/knowledge/candidates/" + env.candidateID

	rec := knowledgeRequest(t, env.gw, "alice", http.MethodPost, base+"/publish", `{"reason":"lab reproduced","expected_version":0}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var published feedback.KnowledgeCandidate
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &published))
	assert.Equal(t, feedback.CandidatePublished, published.Status)
	assert.Equal(t, 1, published.Version)
	assert.Equal(t, "alice", published.Decision.Actor)

	rec = knowledgeRequest(t, env.gw, "alice", http.MethodPost, base+"/publish", `{"reason":"again","expected_version":0}`)
	assert.Equal(t, http.StatusConflict, rec.Code)

	rec = knowledgeRequest(t, env.gw, "alice", http.MethodPost, base+"/rollback", `{"reason":"regression","expected_version":1}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	matches, err := env.kb.MatchPatterns("heap exhaustion", nil, nil)
	require.NoError(t, err)
	assert.Empty(t, matches)

	rec = knowledgeRequest(t, env.gw, "alice", http.MethodPost, base+"/publish", `{"reason":"fixed scope","expected_version":1}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var republished feedback.KnowledgeCandidate
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &republished))
	assert.Equal(t, 2, republished.Version)
	assert.Len(t, republished.History, 3)
}

func TestKnowledgeREST_NegativeSamplesAndNotFound(t *testing.T) {
	env := newKnowledgeTestEnv(t)
	_, err := env.learner.RecordAndLearn(feedback.FixOutcome{
		Target: "db-1", Symptoms: "lag", RootCause: "unknown", FixAction: "none",
		Success: false, RollbackUsed: true,
	})
	require.NoError(t, err)

	rec := knowledgeRequest(t, env.gw, "alice", http.MethodGet, "/knowledge/negative-samples", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var samples struct {
		Samples []feedback.FeedbackRecord `json:"samples"`
		Count   int                       `json:"count"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &samples))
	assert.Equal(t, 1, samples.Count)

	rec = knowledgeRequest(t, env.gw, "alice", http.MethodGet, "/knowledge/candidates/missing", "")
	assert.Equal(t, http.StatusNotFound, rec.Code)

	rec = knowledgeRequest(t, env.gw, "alice", http.MethodGet, "/knowledge/candidates?status=bogus", "")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestKnowledgeREST_CuratePermissionIsSeparateFromView(t *testing.T) {
	env := newKnowledgeTestEnv(t)
	env.gw.WithAuthorizer(authorizerWith(t,
		"users:\n  - name: alice\n    team: sre\n    role: operator\n",
		"teams:\n  - name: sre\n    environments:\n      - name: prod\n        actions: [view]\n",
		"prod"))

	rec := knowledgeRequest(t, env.gw, "alice", http.MethodGet, "/knowledge/candidates", "")
	require.Equal(t, http.StatusOK, rec.Code, "view is enough to inspect candidates")

	rec = knowledgeRequest(t, env.gw, "alice", http.MethodPost,
		"/knowledge/candidates/"+env.candidateID+"/publish", `{"reason":"ship it","expected_version":0}`)
	require.Equal(t, http.StatusForbidden, rec.Code,
		"view must not imply knowledge:curate")

	env.gw.WithAuthorizer(authorizerWith(t,
		"users:\n  - name: alice\n    team: sre\n    role: operator\n",
		"teams:\n  - name: sre\n    environments:\n      - name: prod\n        actions: [view, "+permission.ActionCurate+"]\n",
		"prod"))
	rec = knowledgeRequest(t, env.gw, "alice", http.MethodPost,
		"/knowledge/candidates/"+env.candidateID+"/publish", `{"reason":"ship it","expected_version":0}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestKnowledgeREST_UnconfiguredLearnerIs503(t *testing.T) {
	gw := NewGateway(ServeGatewayConfig{})
	req := httptest.NewRequest(http.MethodGet, "/knowledge/candidates", nil)
	req = req.WithContext(ContextWithSubject(req.Context(), "alice"))
	rec := httptest.NewRecorder()
	gw.dispatchKnowledge(rec, req, http.MethodGet, "/knowledge/candidates")
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestKnowledgeREST_MethodsAndPaths(t *testing.T) {
	env := newKnowledgeTestEnv(t)
	rec := knowledgeRequest(t, env.gw, "alice", http.MethodPost, "/knowledge/candidates", "")
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	rec = knowledgeRequest(t, env.gw, "alice", http.MethodGet, "/knowledge/candidates/x/publish", "")
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	rec = knowledgeRequest(t, env.gw, "alice", http.MethodGet, "/knowledge/unknown", "")
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func serveKnowledgeDecision(gw *Gateway, token, actingAs, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if actingAs != "" {
		req.Header.Set(actingAsHeaderName, actingAs)
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	gw.dataHandler().ServeHTTP(rec, req)
	return rec
}

func TestKnowledgeREST_RealAuthMiddlewareCannotSpoofActor(t *testing.T) {
	env := newKnowledgeTestEnv(t)
	gw := NewGateway(ServeGatewayConfig{AuthTokens: []TokenIdentity{
		{Token: "alice-token", Subject: "alice"},
		{Token: "robot-token", Subject: "service:robot"},
	}})
	gw.SetFeedbackLearner(env.learner)
	path := "/api/v1/knowledge/candidates/" + env.candidateID + "/publish"
	body := `{"reason":"middleware check","expected_version":0}`

	// The named token's proven subject wins over a forged acting-as header.
	rec := serveKnowledgeDecision(gw, "alice-token", "service:robot", path, body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got, err := env.learner.GetCandidate(env.candidateID)
	require.NoError(t, err)
	assert.Equal(t, "alice", got.Decision.Actor)
}

func TestKnowledgeREST_RealAuthMiddlewareRefusesServiceAndSharedToken(t *testing.T) {
	env := newKnowledgeTestEnv(t)
	gw := NewGateway(ServeGatewayConfig{AuthTokens: []TokenIdentity{
		{Token: "robot-token", Subject: "service:robot"},
	}})
	gw.SetFeedbackLearner(env.learner)
	path := "/api/v1/knowledge/candidates/" + env.candidateID + "/publish"
	body := `{"reason":"middleware check","expected_version":0}`

	rec := serveKnowledgeDecision(gw, "robot-token", "alice", path, body)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// A shared token proves no individual identity; an acting-as header must
	// not turn it into a human curator. This is a generated test-only value.
	sharedToken := strings.Repeat("s", 32)
	shared := NewGateway(ServeGatewayConfig{AuthToken: sharedToken})
	shared.SetFeedbackLearner(env.learner)
	rec = serveKnowledgeDecision(shared, sharedToken, "alice", path, body)
	assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
}

func TestKnowledgeREST_RealAuthMiddlewareDevModeIsExplicit(t *testing.T) {
	env := newKnowledgeTestEnv(t)
	gw := NewGateway(ServeGatewayConfig{})
	gw.SetFeedbackLearner(env.learner)
	path := "/api/v1/knowledge/candidates/" + env.candidateID + "/publish"
	rec := serveKnowledgeDecision(gw, "", "local-dba", path, `{"reason":"local review","expected_version":0}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got, err := env.learner.GetCandidate(env.candidateID)
	require.NoError(t, err)
	assert.Equal(t, "local-dba", got.Decision.Actor)
}

// ContextWithSubject is the test-side identity injection used by the other
// REST handler tests; keep this assertion close to the curation helpers so a
// future rename of the context key is noticed here.
func TestKnowledgeREST_UsesAuthenticatedSubjectAsActor(t *testing.T) {
	env := newKnowledgeTestEnv(t)
	ctx := ContextWithSubject(context.Background(), "dba@example.com")
	req := httptest.NewRequest(http.MethodPost,
		"/knowledge/candidates/"+env.candidateID+"/publish", strings.NewReader(`{"reason":"reviewed","expected_version":0}`))
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	env.gw.dispatchKnowledge(rec, req, http.MethodPost, "/knowledge/candidates/"+env.candidateID+"/publish")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	c, err := env.learner.GetCandidate(env.candidateID)
	require.NoError(t, err)
	assert.Equal(t, "dba@example.com", c.Decision.Actor)
}
