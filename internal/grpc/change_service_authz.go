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

	"github.com/nexus/levee/internal/audit"
	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/state"
)

// recordAudit persists an audit entry and seals the audit hash chain over it
// (audit.Record), downgrading failures to a logged warning instead of silently
// discarding them. Audit writes are deliberately non-fatal for the RPC that
// triggered them (the primary state change has already been committed to the
// store), but the old `_ = s.store.CreateAudit(...)` pattern made the loss
// invisible.
//
// The parameter is named entry rather than audit so it does not shadow the
// internal/audit package this function now calls into.
func (s *ChangeService) recordAudit(ctx context.Context, entry *state.Audit) {
	// Audit rows are tenant-owned (the migration backfills legacy empty
	// tenant_id to DefaultTenantID). Stamp the owning tenant at write time:
	// tenant-scoped readers such as opsMeshAuditEvidence's ListAudits filter
	// otherwise find no rows and report an intact chain as unverified with an
	// all-zero record hash. A non-empty run tenant wins; TenantStore overrides
	// this with the caller's tenant when multi-tenancy is enabled.
	if entry != nil && entry.TenantID == "" {
		if entry.RunID != "" {
			if run, err := s.store.GetRun(ctx, entry.RunID); err == nil && run != nil && run.TenantID != "" {
				entry.TenantID = run.TenantID
			}
		}
		if entry.TenantID == "" {
			entry.TenantID = state.DefaultTenantID
		}
	}
	if err := audit.Record(ctx, s.store, entry); err != nil {
		log.Warn("audit write failed",
			"run_id", entry.RunID,
			"action", entry.Action,
			"audit_id", entry.ID,
			"error", err)
	}
}

// runToPB converts a state.Run to a pb.Change. The two types have
// overlapping but not identical fields; this helper centralises the
// mapping so every RPC that returns a Change uses the same conversion.

// authorize answers whether the caller may perform a governance action on this
// change. A nil authorizer short-circuits: no policy configured, nothing to
// decide. Every refusal names the scope it judged, because "permission denied"
// without the team/env/action triple is the kind of message operators cannot
// act on — and `levee authz explain` takes exactly those three.
func (s *ChangeService) authorize(ctx context.Context, run *state.Run, action, rpc string) error {
	return authorizeResource(ctx, s.authz, envOf(run), action, rpc)
}

// authorizeRead is the read-gate half of authorize. Writes require a subject the
// policy can judge; reads deliberately admit an unattributable caller (see
// authz.AdmitsRead for why), so this can only refuse a caller the registry DOES
// know and whose team is not granted `view` on this environment.
//
// The refusal names subject/env and points at `authz explain`, because a
// dashboard that shows fewer changes than expected is otherwise indistinguishable
// from a store that has fewer changes.
func (s *ChangeService) authorizeRead(ctx context.Context, run *state.Run, rpc string) error {
	return authorizeResourceRead(ctx, s.authz, envOf(run), rpc)
}

// authorizeReadOf resolves the change first, because the environment a read is
// judged against lives on the run. A missing run is not a policy question: the
// caller learns "not found" from the handler that loads it, so this returns nil
// and lets that handler produce the accurate answer.
func (s *ChangeService) authorizeReadOf(ctx context.Context, changeID, rpc string) error {
	if s.authz == nil || changeID == "" {
		return nil
	}
	run, err := s.store.GetRun(ctx, changeID)
	if err != nil || run == nil {
		return nil
	}
	return s.authorizeRead(ctx, run, rpc)
}

// envVisibilityPredicate returns nil when this caller may see every
// environment, or a predicate over runs naming the ones they may. It is the list
// counterpart of authorizeRead: a list must narrow to what the caller may see
// instead of refusing outright, because refusing would hide the changes they ARE
// allowed to see and turn a permissions question into an empty dashboard.
func (s *ChangeService) envVisibilityPredicate(ctx context.Context) func(*state.Run) bool {
	byEnv := resourceVisibility(ctx, s.authz)
	if byEnv == nil {
		return nil
	}
	return func(run *state.Run) bool { return byEnv(envOf(run)) }
}

// ContextWithActor returns a context carrying the actor name used for
// audit attribution by service-layer calls. It exists for in-process
// callers (the CLI's local mode calls services directly, bypassing the
// gRPC/REST interceptors that normally set the actor). Being in-process,
// the caller IS the trust boundary, so the name also becomes the verified
// subject for governance decisions — see subject.go. Remote callers get
// their subject from the auth layer and cannot reach this function.
