package audit

import (
	"context"
	"fmt"
	"time"

	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/metrics"
	"github.com/nexus/levee/internal/state"
)

// Record persists an audit entry and then seals the hash chain over it with
// SealTail: only the unsealed suffix is walked, not the whole chain (see
// ADR-012). Seal and Verify still walk every visible row and remain the
// full-chain integrity judgement.
//
// It exists because a hash chain that is never sealed is not evidence of
// anything: every row would carry an empty CurrHash and verification would
// either fail forever or — worse — be written to ignore empty hashes, which is
// exactly the blind spot a DBA needs. The trace chain has this shape of gap
// (its builder is wired to nothing but tests); the audit chain must not
// inherit it.
//
// Seal failures are logged, not returned. The row itself is already durably
// written at that point, and LEVEE treats an audit write as non-fatal for the
// operation that triggered it. A row left unsealed is not silently accepted
// though — Verify reports it as FailureEmptyHash, so the gap is visible at the
// next verification and the next successful Seal closes it.
func Record(ctx context.Context, store state.Store, a *state.Audit) error {
	if store == nil {
		return ErrNilStore
	}
	if a == nil {
		return fmt.Errorf("audit: record: nil audit entry")
	}
	// The boundary where a writer that folds prose into audit.result becomes
	// loud. Warn, do not refuse: the row is still evidence, a lost row is not,
	// and the value is what a reader would need to spot in a query. See
	// state.AuditResultKnown for the two families it accepts.
	if !state.AuditResultKnown(a.Result) {
		log.Warn("audit: result is outside the audit.result vocabulary; row written as-is",
			"audit_id", a.ID,
			"action", a.Action,
			"result", a.Result)
	}
	if err := store.CreateAudit(ctx, a); err != nil {
		return err
	}
	b, err := NewAuditChainBuilder(store)
	if err != nil {
		return err
	}
	sealStart := time.Now()
	_, sealErr := b.SealTail(ctx)
	metrics.Default.ObserveAuditSeal(time.Since(sealStart))
	if sealErr != nil {
		metrics.Default.IncAuditSealFailure()
		log.Warn("audit: hash chain seal failed",
			"audit_id", a.ID,
			"run_id", a.RunID,
			"action", a.Action,
			"error", sealErr)
	}
	return nil
}
