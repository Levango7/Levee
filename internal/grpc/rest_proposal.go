package grpc

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	aichange "github.com/nexus/levee/contracts/ai-change/v1"
	"github.com/nexus/levee/internal/log"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const maxAIProposalBytes = 1 << 20

// dispatchAIChange serves the AI-to-LEVEE intake surface. It is authenticated
// by the gateway's normal bearer middleware; AcceptAIProposal additionally
// requires the dedicated OpsMesh service subject and a tenant binding, so a
// normal user JWT cannot use this door to create a high-risk Change.
func (gw *Gateway) dispatchAIChange(w http.ResponseWriter, r *http.Request, method, path string) {
	const collection = "/ai-change/proposals"
	switch {
	case path == collection && method == http.MethodPost:
		gw.acceptAIProposal(w, r)
	case path == collection:
		w.Header().Set("Allow", http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, method+" not allowed")
	case strings.HasPrefix(path, collection+"/") && method == http.MethodGet:
		gw.getAIProposalAcceptance(w, r, strings.TrimPrefix(path, collection+"/"))
	default:
		writeJSONError(w, http.StatusNotFound, "not found: "+path)
	}
}

func (gw *Gateway) acceptAIProposal(w http.ResponseWriter, r *http.Request) {
	if gw.change == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "change service not configured")
		return
	}
	body := http.MaxBytesReader(w, r.Body, maxAIProposalBytes)
	raw, err := io.ReadAll(body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "proposal exceeds 1 MiB")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "read proposal: "+err.Error())
		return
	}
	acceptance, err := gw.change.AcceptAIProposal(r.Context(), raw, strings.TrimSpace(r.Header.Get("X-Tenant-ID")))
	if err != nil {
		writeAIProposalError(w, err)
		return
	}
	writeJSONStatus(w, http.StatusOK, acceptance)
}

func (gw *Gateway) getAIProposalAcceptance(w http.ResponseWriter, r *http.Request, proposalID string) {
	if gw.change == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "change service not configured")
		return
	}
	if proposalID == "" || strings.Contains(proposalID, "/") {
		writeJSONError(w, http.StatusNotFound, "proposal_id is required")
		return
	}
	revision := 1
	if raw := r.URL.Query().Get("revision"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			writeJSONError(w, http.StatusBadRequest, "revision must be a positive integer")
			return
		}
		revision = n
	}
	acceptance, err := gw.change.GetAIProposalAcceptance(r.Context(), proposalID, revision,
		strings.TrimSpace(r.Header.Get("X-Tenant-ID")))
	if err != nil {
		writeAIProposalError(w, err)
		return
	}
	writeJSONStatus(w, http.StatusOK, acceptance)
}

func writeAIProposalError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrAIProposalForbidden):
		writeJSONError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, ErrAIProposalConflict):
		writeJSONError(w, http.StatusConflict, err.Error())
	case errors.Is(err, ErrAIProposalUnavailable):
		writeJSONError(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, ErrAIProposalNotFound):
		writeJSONError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, aichange.ErrProposalExpired):
		writeJSONError(w, http.StatusGone, err.Error())
	case errors.Is(err, aichange.ErrEvidenceExpired),
		errors.Is(err, aichange.ErrProposalSemantic), errors.Is(err, aichange.ErrProposalSecret):
		writeJSONError(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, aichange.ErrInvalidProposal):
		writeJSONError(w, http.StatusBadRequest, err.Error())
	default:
		switch status.Code(err) {
		case codes.Unauthenticated:
			writeJSONError(w, http.StatusUnauthorized, err.Error())
		case codes.PermissionDenied:
			writeJSONError(w, http.StatusForbidden, err.Error())
		case codes.InvalidArgument:
			writeJSONError(w, http.StatusBadRequest, err.Error())
		case codes.FailedPrecondition:
			writeJSONError(w, http.StatusUnprocessableEntity, err.Error())
		case codes.NotFound:
			writeJSONError(w, http.StatusNotFound, err.Error())
		default:
			log.Error("ai proposal intake failed", "error", err)
			writeJSONError(w, http.StatusInternalServerError, "internal proposal intake error")
		}
	}
}
