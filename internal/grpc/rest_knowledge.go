// rest_knowledge.go exposes learned knowledge candidates for human curation.
//
// A successful run no longer writes live recommendation knowledge directly.
// The learner records a pending candidate; these routes let an operator list
// it, inspect the proposed pattern and applicability, and publish, reject or
// roll it back. Curation is a separate permission
// (permission.ActionCurate), and service identities are refused: final
// publication is a human decision (ADR-009).
package grpc

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/nexus/levee/internal/permission"
	"github.com/nexus/levee/internal/recommend/feedback"
)

const knowledgeDecisionBodyLimit = 16 << 10

type knowledgeDecisionRequest struct {
	Reason string `json:"reason"`
	// ExpectedVersion is the candidate version the reviewer saw. Nil is
	// rejected: an unconditional decision could override a newer human one.
	ExpectedVersion *int `json:"expected_version"`
}

func (gw *Gateway) dispatchKnowledge(w http.ResponseWriter, r *http.Request, method, path string) {
	switch {
	case path == "/knowledge/candidates":
		if method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed: use GET")
			return
		}
		gw.handleKnowledgeCandidates(w, r)
	case path == "/knowledge/negative-samples":
		if method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed: use GET")
			return
		}
		gw.handleKnowledgeNegativeSamples(w, r)
	case strings.HasPrefix(path, "/knowledge/candidates/"):
		rest := strings.TrimPrefix(path, "/knowledge/candidates/")
		parts := strings.Split(rest, "/")
		if len(parts) == 1 && parts[0] != "" {
			if method != http.MethodGet {
				writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed: use GET")
				return
			}
			gw.handleKnowledgeCandidateGet(w, r, parts[0])
			return
		}
		if len(parts) == 2 && parts[0] != "" {
			if method != http.MethodPost {
				writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed: use POST")
				return
			}
			gw.handleKnowledgeDecision(w, r, parts[0], parts[1])
			return
		}
		writeJSONError(w, http.StatusNotFound, "not found: "+path)
	default:
		writeJSONError(w, http.StatusNotFound, "not found: "+path)
	}
}

// handleKnowledgeCandidates serves GET /knowledge/candidates?status=&limit=.
func (gw *Gateway) handleKnowledgeCandidates(w http.ResponseWriter, r *http.Request) {
	if gw.feedbackLearner == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "effect learning is not configured")
		return
	}
	if err := gw.authorizeKnowledgeRead(r, "ListKnowledgeCandidates"); err != nil {
		writeKnowledgeAuthError(w, err)
		return
	}
	status := feedback.CandidateStatus(strings.TrimSpace(r.URL.Query().Get("status")))
	switch status {
	case "", feedback.CandidatePending, feedback.CandidatePublished,
		feedback.CandidateRejected, feedback.CandidateRolledBack:
	default:
		writeJSONError(w, http.StatusBadRequest, "status must be pending, published, rejected or rolled_back")
		return
	}
	limit := 100
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			writeJSONError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		limit = n
	}
	if limit > 500 {
		limit = 500
	}
	candidates := gw.feedbackLearner.ListCandidates(status)
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	writeJSON(w, map[string]any{"candidates": candidates, "count": len(candidates)})
}

// handleKnowledgeCandidateGet serves GET /knowledge/candidates/{id}.
func (gw *Gateway) handleKnowledgeCandidateGet(w http.ResponseWriter, r *http.Request, id string) {
	if gw.feedbackLearner == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "effect learning is not configured")
		return
	}
	if err := gw.authorizeKnowledgeRead(r, "GetKnowledgeCandidate"); err != nil {
		writeKnowledgeAuthError(w, err)
		return
	}
	candidate, err := gw.feedbackLearner.GetCandidate(id)
	if err != nil {
		writeKnowledgeDecisionError(w, err)
		return
	}
	writeJSON(w, candidate)
}

// handleKnowledgeDecision serves POST /knowledge/candidates/{id}/{action}.
func (gw *Gateway) handleKnowledgeDecision(w http.ResponseWriter, r *http.Request, id, action string) {
	if gw.feedbackLearner == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "effect learning is not configured")
		return
	}
	if err := gw.authorizeKnowledgeCurate(r, "CurateKnowledgeCandidate"); err != nil {
		writeKnowledgeAuthError(w, err)
		return
	}
	actor, err := gw.knowledgeCurationActor(r)
	if err != nil {
		writeKnowledgeAuthError(w, err)
		return
	}
	req, ok := decodeKnowledgeDecision(w, r)
	if !ok {
		return
	}
	var candidate any
	switch action {
	case "publish":
		candidate, err = gw.feedbackLearner.PublishCandidate(id, actor, req.Reason, *req.ExpectedVersion)
	case "reject":
		candidate, err = gw.feedbackLearner.RejectCandidate(id, actor, req.Reason, *req.ExpectedVersion)
	case "rollback":
		candidate, err = gw.feedbackLearner.RollbackCandidate(id, actor, req.Reason, *req.ExpectedVersion)
	default:
		writeJSONError(w, http.StatusNotFound, "unknown knowledge action: "+action)
		return
	}
	if err != nil {
		writeKnowledgeDecisionError(w, err)
		return
	}
	writeJSON(w, candidate)
}

// handleKnowledgeNegativeSamples serves GET /knowledge/negative-samples.
func (gw *Gateway) handleKnowledgeNegativeSamples(w http.ResponseWriter, r *http.Request) {
	if gw.feedbackLearner == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "effect learning is not configured")
		return
	}
	if err := gw.authorizeKnowledgeRead(r, "ListKnowledgeNegativeSamples"); err != nil {
		writeKnowledgeAuthError(w, err)
		return
	}
	limit := 100
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			writeJSONError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		limit = n
	}
	samples := gw.feedbackLearner.ListNegativeSamples(limit)
	writeJSON(w, map[string]any{"samples": samples, "count": len(samples)})
}

func decodeKnowledgeDecision(w http.ResponseWriter, r *http.Request) (knowledgeDecisionRequest, bool) {
	var req knowledgeDecisionRequest
	body := http.MaxBytesReader(w, r.Body, knowledgeDecisionBodyLimit)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return req, false
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if req.Reason == "" {
		writeJSONError(w, http.StatusBadRequest, "reason is required for a knowledge curation decision")
		return req, false
	}
	if req.ExpectedVersion == nil || *req.ExpectedVersion < 0 {
		writeJSONError(w, http.StatusBadRequest, "expected_version is required and must be non-negative")
		return req, false
	}
	if len(req.Reason) > 2000 {
		writeJSONError(w, http.StatusBadRequest, "reason must be at most 2000 bytes")
		return req, false
	}
	return req, true
}

// knowledgeEnv judges deployment-wide knowledge in permission.default_env,
// the same rule other non-target resources use.
func (gw *Gateway) knowledgeEnv() string {
	if gw.authz == nil {
		return ""
	}
	return gw.authz.ResolveEnv("")
}

func (gw *Gateway) authorizeKnowledgeRead(r *http.Request, rpc string) error {
	return authorizeResourceRead(r.Context(), gw.authz, gw.knowledgeEnv(), rpc)
}

func (gw *Gateway) authorizeKnowledgeCurate(r *http.Request, rpc string) error {
	if gw.authz == nil {
		return nil
	}
	return authorizeResource(r.Context(), gw.authz, gw.knowledgeEnv(), permission.ActionCurate, rpc)
}

// knowledgeCurationActor resolves the human subject for a decision. The
// authenticated subject wins. With no authentication configured, an asserted
// X-Acting-As name or a local-operator label may stand in; with authentication
// configured, an unauthenticated request is refused rather than attributed to
// a spoofable header.
func (gw *Gateway) knowledgeCurationActor(r *http.Request) (string, error) {
	subject := strings.TrimSpace(SubjectFromContext(r.Context()))
	if subject == "" {
		if gw.authenticationEnabled() {
			return "", errKnowledgeUnauthenticated
		}
		subject = strings.TrimSpace(actorFromCtx(r.Context()))
		if subject == "" {
			subject = "local-operator"
		}
	}
	if strings.HasPrefix(strings.ToLower(subject), "service:") {
		return "", errKnowledgeServiceActor
	}
	return subject, nil
}

func (gw *Gateway) authenticationEnabled() bool {
	return AuthTokens{
		Legacy:   gw.cfg.AuthToken,
		Named:    gw.cfg.AuthTokens,
		OIDC:     gw.cfg.OIDC,
		Sessions: gw.cfg.Sessions,
	}.Enabled()
}

var (
	errKnowledgeUnauthenticated = errors.New("knowledge curation requires an authenticated human identity")
	errKnowledgeServiceActor    = errors.New("knowledge curation refuses service identities")
)

func writeKnowledgeAuthError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errKnowledgeUnauthenticated):
		writeJSONError(w, http.StatusUnauthorized, err.Error())
	case errors.Is(err, errKnowledgeServiceActor):
		writeJSONError(w, http.StatusForbidden, err.Error())
	default:
		writeJSONError(w, http.StatusForbidden, err.Error())
	}
}

func writeKnowledgeDecisionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, feedback.ErrCandidateNotFound):
		writeJSONError(w, http.StatusNotFound, "knowledge candidate not found")
	case errors.Is(err, feedback.ErrCandidateInvalidState),
		errors.Is(err, feedback.ErrCandidateVersionConflict):
		writeJSONError(w, http.StatusConflict, err.Error())
	case errors.Is(err, feedback.ErrCandidateInvalidActor):
		writeJSONError(w, http.StatusForbidden, err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "knowledge curation failed")
	}
}
