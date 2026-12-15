package grpc

// change_service.go implements pb.ChangeServiceServer, the gRPC service
// covering LEVEE's full change lifecycle: create → plan → approve →
// apply → verify → rollback → archive. This is the largest and most
// important of the five gRPC services.
//
// Implementation strategy:
//
//   - Simple queries (GetChange, ListChanges, GetLogs, GetDiff, GetTrace)
//     call the state Store directly and convert the result to pb types.
//   - Lifecycle transitions (Pause, Resume, Cancel, Approve, Reject,
//     Archive) update the Run row in the store and record an audit
//     entry; the heavy lifting (engine execution, approval state
//     machine) is delegated to the internal packages when the
//     corresponding dependency is non-nil.
//   - Complex operations (ApplyChange, PlanChange, RollbackChange,
//     RetryChange) delegate to the EngineAdapter seam. When the seam
//     is nil they return codes.Unimplemented, keeping the server
//     usable in query-only deployments.
//   - Streaming RPCs (WatchChange, StreamLogs) use a channel +
//     goroutine pattern: a watcher subscribes to a per-change event
//     bus, and a forwarder goroutine pumps events into the gRPC
//     stream until the client disconnects or the change reaches a
//     terminal state.
//
// All errors are mapped to gRPC codes via the status package. Internal
// errors use codes.Internal; not-found uses codes.NotFound; invalid
// state transitions use codes.FailedPrecondition.

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/nexus/levee/internal/dsl"
	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/state"
)

func runToPB(r *state.Run) *pb.Change {
	if r == nil {
		return nil
	}
	params := make(map[string]string)
	if r.Params != "" {
		// Best-effort decode; on error we leave params empty rather
		// than failing the whole RPC, since params are informational.
		_ = json.Unmarshal([]byte(r.Params), &params)
	}
	return &pb.Change{
		Id: r.ID,
		// Label: the author's own name when they gave one (schema v11), and
		// otherwise the DERIVED name — WorkflowName's contract is the workflow
		// SOURCE (for a template-instantiated run that is the rendered document),
		// and mapping it straight onto the label put a YAML blob where the board
		// prints a change's name. The derived half is a stand-in, not an authored
		// value: '' means "not stated", and nothing stores it as if authored.
		Label:  labelOf(r),
		Status: r.Status,
		// Priority comes from its own column since schema v9. A pre-v9 row whose
		// value could not be attributed (the shared spelling "high") reads as no
		// priority at all, which is honest: inventing one would report a state the
		// engine never recorded.
		Priority:     r.Priority,
		WorkflowFile: r.WorkflowName,
		TemplateName: r.TemplateName,
		Params:       params,
		CreatedAt:    r.CreatedAt.Unix(),
		UpdatedAt:    r.UpdatedAt.Unix(),
		CreatedBy:    r.Creator,
		Team:         r.Team,
		Environment:  r.IncidentID, // reuse field as environment marker
	}
}

// labelOf is the one place that decides what a change is CALLED.
//
// Stored label first, derived workflow name second: before schema v11 the
// stored value did not exist and every read derived it, which was the right
// behaviour then. A row written since carries the author's words, and
// returning the derived name for it would discard them.
func labelOf(r *state.Run) string {
	if strings.TrimSpace(r.Label) != "" {
		return r.Label
	}
	return dsl.DisplayName(r.WorkflowName)
}

// pbToRunParams serialises a pb params map to the JSON string expected
// by state.Run.Params.
func pbToRunParams(params map[string]string) string {
	if len(params) == 0 {
		return "{}"
	}
	b, err := json.Marshal(params)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// actorFromCtx extracts the actor identity from the context. The value is
// populated by the logging interceptors from the "x-actor" gRPC metadata
// key (and by the REST gateway's middleware from the X-Acting-As header).
//
// SECURITY: LEVEE authenticates requests with a shared bearer token, so
// an actor name is an ASSERTION by the client, not a proof of identity —
// any token holder may claim any actor string (sanitized). It is suitable
// for audit-trail attribution and UX only, never for authorization
// decisions. Falls back to "grpc-user" when unset.
func actorFromCtx(ctx context.Context) string {
	if v, ok := ctx.Value(actorKey{}).(string); ok && v != "" {
		return v
	}
	return "grpc-user"
}

// envOf returns the environment a change belongs to. The column is
// IncidentID — CreateChange stores the requested environment there, and the
// approval/risk layers already read it as the environment marker.
func envOf(run *state.Run) string {
	if run == nil {
		return ""
	}
	return run.IncidentID
}
