package audit

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/nexus/levee/internal/metrics"
	"github.com/nexus/levee/internal/state"
)

// This file implements the hash chain over the `audit` table — the high-level
// "who did what to which target" log served by GET /audit/log. It is the
// sibling of the per-run `trace` chain in hashchain.go, and the two differ in
// two ways that matter:
//
//   - SCOPE. The trace chain is per-run. The audit chain is GLOBAL, because an
//     audit row with an empty run_id is exactly the security-relevant kind —
//     a login, a config change, a credential read — and a per-run chain
//     structurally cannot reach those rows. When multi-tenancy is enabled the
//     chain is scoped by whatever the Store exposes, so TenantStore yields one
//     chain per tenant rather than one shared chain; that is a scope
//     restriction, not a hole, since a tenant can neither see nor seal rows it
//     does not own.
//
//   - ORDER. The trace chain sorts by timestamp within a single run, whose
//     traces are written by one process in one order. The audit chain spans
//     the whole table, written by many callers, so its order must be a TOTAL
//     order or the chain would not be reproducible. See loadChainOrder.
//
// The chain is sealed by recomputing it over the stored order, not by
// appending to a tail at insert time. That choice is forced by the data: audit
// ids are 8 random bytes rendered as hex (grpc.newID), so two rows written in
// the same millisecond sort by id essentially at random. A tail-append scheme
// would chain the second-inserted row onto the first and then discover at
// verification time that the stored order is the other way round. Recomputing
// has the matching virtue that it is idempotent: two concurrent Seal calls
// compute byte-identical hashes for any row they both cover, so they cannot
// fork the chain, and neither can a retried write.

// AuditChainFailure describes one audit row that does not link up correctly.
type AuditChainFailure struct {
	AuditID      string      // id of the offending audit row
	Index        int         // 0-based position in the chain order
	Type         FailureType // reuse the trace chain's failure taxonomy
	Expected     string      // CurrHash recomputed from the row's content
	Actual       string      // CurrHash as stored
	PrevExpected string      // PrevHash the row should carry
	PrevActual   string      // PrevHash as stored
}

// AuditChainResult is the outcome of verifying the audit chain. Valid is true
// only when every visible row carries the hash its position and content imply.
type AuditChainResult struct {
	Count int // rows checked
	// Unsealed counts rows carrying no hash at all — the signature of a Seal
	// that did not run or did not complete, as opposed to a row whose content
	// was altered. The two need different responses, so they are counted
	// separately.
	Unsealed int
	Valid    bool                // true when the chain is intact
	Failures []AuditChainFailure // one entry per broken row, in chain order
}

// AuditChainBuilder seals and verifies the global audit hash chain.
type AuditChainBuilder struct {
	store state.Store
	// pageSize overrides how many rows one walk reads at a time; 0 means
	// state.DefaultAuditChainPageSize. Only tests set it — small enough to
	// exercise paging with a handful of rows rather than a thousand-row fixture.
	pageSize int
}

// NewAuditChainBuilder creates an AuditChainBuilder over the given store.
func NewAuditChainBuilder(store state.Store) (*AuditChainBuilder, error) {
	if store == nil {
		return nil, ErrNilStore
	}
	return &AuditChainBuilder{store: store}, nil
}

// auditContentFields is the canonical field set of an audit row. It mirrors
// contentFields for traces but is NOT the same set: audit has Target, Result
// and TenantID where trace has Event and Detail, and drops nothing. TenantID
// is in the hashed content deliberately — without it a row could be moved
// between tenants by rewriting one column, and the chain would not notice.
//
// Timestamp is hashed as UnixNano, matching the trace chain, so the value is
// independent of the location it was written in.
func auditContentFields(a *state.Audit) []string {
	if a == nil {
		a = &state.Audit{}
	}
	return []string{
		a.ID,
		a.RunID,
		a.Action,
		a.Actor,
		a.Target,
		a.Result,
		a.TenantID,
		strconv.FormatInt(a.Timestamp.UnixNano(), 10),
	}
}

// ComputeAuditHash returns the canonical (V2) hash of an audit row bound to
// prevHash: a SHA-256 — or HMAC-SHA256 when LEVEE_AUDIT_HMAC_KEY is set — over
// the length-prefixed concatenation of prevHash and the row's content fields
// (see auditContentFields), lower-case hex encoded.
//
// Unlike the trace chain there is no legacy V1 fallback: the audit chain is
// introduced together with the v7 schema, so every chained row was produced by
// this function and a V1-shaped digest is not evidence of an older record, it
// is evidence of a tampered one.
func ComputeAuditHash(a *state.Audit, prevHash string) string {
	fields := append([]string{prevHash}, auditContentFields(a)...)
	return digestForCurrent(canonicalV2(fields...))
}

// walkChain calls fn once per audit row the store exposes, in chain order —
// ascending by (timestamp, id) — holding one page of rows at a time.
//
// The order is the chain's whole foundation, so it is read from the store as
// (timestamp, id) rather than derived here. ListAudits orders by timestamp DESC
// alone, which is not a total order: rows sharing a timestamp come back in
// whatever order the engine picks, and the engine is free to pick differently
// on the next read. With audit ids being 8 random bytes rendered as hex, that
// would make the order unstable between a Seal and a later Verify — which is
// indistinguishable from tampering. ListAuditChainPage pins the tie-breaker in
// SQL, where it is the same every time.
//
// Paging is by cursor rather than offset for a reason that only shows up in
// production: Record seals on every write, so a walk is normally running while
// rows are being appended. An offset walk would re-read rows it already
// processed and skip the oldest ones, and for a hash chain a re-read row is
// sealed against a predecessor that is no longer its own. Comparing against the
// last row read makes the walk move forward no matter what arrives at the head.
//
// This full walk is what Seal and Verify use. The production write path
// (Record) uses SealTail instead: it finds the earliest unsealed row through
// the partial index idx_audit_unsealed and walks forward from there, so the
// steady-state cost no longer scales with the sealed prefix. The per-row
// tamper check below is a SELF-CONTAINED judgement (it hashes against the
// row's own stored PrevHash), and Seal/Verify still perform it for every row.
// SealTail deliberately performs it only from the first unsealed row onward
// (plus the immediate predecessor); rows before it are covered by the WORM
// triggers and by the full Verify, not by every audit write. The trade-off,
// measurements and rejected alternatives are in
// docs/adr/ADR-012-incremental-audit-sealing.md and
// docs/audit-chain-scale-design.md. Reproduce the shapes with:
//
//	go test -run XXX -bench 'BenchmarkAuditRecordSealTail|BenchmarkAuditChainSealSteadyState' -benchtime 20x ./internal/audit/
func (b *AuditChainBuilder) walkChain(ctx context.Context, fn func(a *state.Audit) error) error {
	limit := b.pageSize
	if limit <= 0 {
		limit = state.DefaultAuditChainPageSize
	}
	var cursor *state.AuditCursor
	for {
		page, err := b.store.ListAuditChainPage(ctx, cursor, limit, "")
		if err != nil {
			return fmt.Errorf("audit: list audits for chain: %w", err)
		}
		for _, a := range page {
			if err := fn(a); err != nil {
				return err
			}
		}
		if len(page) < limit {
			return nil
		}
		last := page[len(page)-1]
		cursor = &state.AuditCursor{Timestamp: last.Timestamp, ID: last.ID}
	}
}

// Seal extends the chain over rows that are not yet sealed at their current
// position, and refuses to relink a row whose CONTENT no longer matches its own
// stored hashes. Those two rules are what the walk has to tell apart, and the
// discriminator is self-consistency:
//
//   - stored (prev, curr) already equals the recomputation — the steady state,
//     nothing to write;
//   - CurrHash is empty — the row was never sealed (a new append, or a row this
//     walk could not see on an earlier pass) — write it;
//   - the row is self-CONSISTENT — ComputeAuditHash(a, a.PrevHash) == a.CurrHash
//     — but no longer sits where the walk expects, because rows arrived before
//     it after it was sealed (two concurrent writers whose timestamps order
//     opposite to their inserts; a backdated write). The row's content is intact
//     by its own hash, so it is relinked at its current position;
//   - the row is self-INCONSISTENT — its content no longer matches the pair it
//     was sealed with — write nothing and return ErrChainBroken.
//
// The last case is the point of the whole exercise. Before this rule the walk
// rewrote every row whose stored hash differed, so "edit a row, then let any
// audit write happen" erased the edit: the next Seal relinked the altered row
// and Verify passed. WORM triggers block content edits at the database, which
// makes the seal's rewrite the remaining path by which altered content could
// become verifiable — the same hole SA-002 recorded on the trace side.
//
// What this deliberately does NOT catch: a row DELETED with the triggers
// dropped. Its successor is self-consistent and is relinked by the next seal,
// exactly as before — the triggers are the guard against deletion, and Verify
// reports the break until the next write seals over it. Recorded here because
// the alternative reading ("a seal can never repair anything") is what the first
// draft of this change assumed, and it turned a benign concurrent write into a
// permanently red chain: BuildForce/Rebuild have no production caller and no
// operator-facing command, so "report and let an admin repair" is not reachable
// for anyone. A rule that fires on legal writes and cannot be cleared is worse
// than the hole it closes.
//
// An empty audit log is not an error; it seals to zero rows.
func (b *AuditChainBuilder) Seal(ctx context.Context) (int, error) {
	sealed := 0
	prev := ""
	err := b.walkChain(ctx, func(a *state.Audit) error {
		next, wrote, err := b.sealAuditRow(ctx, a, prev)
		if err != nil {
			return err
		}
		if wrote {
			sealed++
		}
		prev = next
		return nil
	})
	if err != nil {
		return sealed, err
	}
	return sealed, nil
}

// sealAuditRow applies the full-seal and tail-seal decision to one row and
// returns the predecessor hash the next row must chain from plus whether a
// write occurred. Keeping one implementation here is load-bearing: Seal and
// SealTail must agree on historical digest shapes (pre-key-epoch keyed rows
// store bare HMAC hex without the "k<fingerprint>:" tag). verifyAuditHash
// accepts those rows at their stored position; rewriting them to the current
// formula would destroy their evidence and misreport the chain as broken.
func (b *AuditChainBuilder) sealAuditRow(ctx context.Context, a *state.Audit, prev string) (string, bool, error) {
	want := ComputeAuditHash(a, prev)
	switch {
	case a.PrevHash == prev && a.CurrHash == want:
		// Already exactly what this walk would write: the steady state.
		return want, false, nil
	case a.CurrHash == "":
		if err := b.store.UpdateAuditChain(ctx, a.ID, prev, want); err != nil {
			return "", false, fmt.Errorf("audit: seal audit %q: %w", a.ID, err)
		}
		return want, true, nil
	default:
		// A sealed row may still be valid under the digest family/epoch
		// encoded in its own stored hash (pre-key-epoch keyed rows carry bare
		// HMAC hex). Accept it at its stored position without rewriting it;
		// relink only a self-consistent row that has moved. Content that no
		// longer matches its own hashes is tampering: refuse to write.
		match, _, verr := verifyAuditHash(a, a.PrevHash)
		if verr != nil || !match {
			return "", false, fmt.Errorf("audit: seal audit %q: record content no longer matches the hashes it was sealed with: %w",
				a.ID, ErrChainBroken)
		}
		if a.PrevHash == prev {
			return a.CurrHash, false, nil
		}
		if err := b.store.UpdateAuditChain(ctx, a.ID, prev, want); err != nil {
			return "", false, fmt.Errorf("audit: seal audit %q: %w", a.ID, err)
		}
		return want, true, nil
	}
}

// SealTail is the sealing entry point of the production write path (Record).
// It extends the chain over the rows that still need a hash, starting at the
// earliest unsealed row in chain order, instead of re-reading the sealed
// prefix on every audit write.
//
// How it stays correct:
//
//   - The earliest unsealed row is found through the partial index
//     idx_audit_unsealed (WHERE curr_hash = ”), so a steady-state write costs
//     one index probe rather than a full-chain walk.
//   - The row immediately before it supplies the predecessor hash. That row is
//     also self-checked: if its content no longer yields its own stored
//     hashes, SealTail refuses to extend the chain and returns ErrChainBroken.
//     A tampered row later in the suffix is caught by the same three-case
//     discriminator Seal uses (see Seal's comment).
//   - A row that is sealed but got displaced by a later, earlier-sorting row
//     is relinked on the way through, exactly as Seal does. So a backdated
//     write or a same-millisecond tie heals on the next SealTail — not only
//     on an explicit full Seal.
//   - If a concurrent writer lands a row behind the walk's cursor, that row
//     stays unsealed until the next call. SealTail makes a bounded number of
//     passes to pick those up, so one write is not held hostage by a stream
//     of concurrent writers.
//
// What it deliberately does NOT do is re-verify the content of every row in
// the sealed prefix on every write. That was the cost this method exists to
// remove; it is a change of security posture, agreed explicitly (ADR-012).
// The sealed prefix keeps three defences: the database WORM triggers (the
// primary one), the immediate predecessor self-check on every write, and the
// full-chain Verify — which operators, periodic checks and any full Seal still
// run. Verify is the authoritative judgement; SealTail makes the common write
// path not pay for it.
func (b *AuditChainBuilder) SealTail(ctx context.Context) (int, error) {
	// Process-level gate first: only one goroutine per process polls the DB
	// lock, so waiters park on a Go mutex (woken immediately) instead of
	// sleeping through lock retries. The DB lock below still serialises
	// against other processes.
	sealTailMu.Lock()
	defer sealTailMu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	// Serialise incremental walkers across goroutines AND processes. Without
	// this, two overlapping walkers can stamp the same row from different
	// prefixes (both self-consistent, one wrong at the link); once every row
	// is sealed, no later pass has any reason to look at that link again.
	// The lock is a reserved row in the existing `locks` table.
	owner := newSealLockOwner()
	lock, err := acquireSealLock(ctx, b.store, owner)
	if err != nil {
		return 0, fmt.Errorf("audit: acquire audit seal lock: %w", err)
	}
	defer releaseSealLock(b.store, lock)

	// A concurrent writer can land a row behind the cursor while a pass is in
	// flight. Each pass closes everything visible at its start; the bound
	// keeps a sustained stream of concurrent writers from holding this call in
	// a loop forever. Whatever remains is closed by the next write or by Seal.
	const maxPasses = 8
	total := 0
	for pass := 0; pass < maxPasses; pass++ {
		n, more, err := b.sealUnsealedTailPass(ctx)
		total += n
		if err != nil {
			return total, err
		}
		if !more {
			return total, nil
		}
	}
	return total, nil
}

// sealTailMu is the in-process half of the seal serialisation (see SealTail).
var sealTailMu sync.Mutex

// sealUnsealedTailPass performs one SealTail pass. more reports that a new
// unsealed row was visible after the pass finished (another writer got in
// behind the cursor), so the caller may take another pass.
func (b *AuditChainBuilder) sealUnsealedTailPass(ctx context.Context) (sealed int, more bool, err error) {
	first, err := b.store.FirstUnsealedAudit(ctx, "")
	if err != nil {
		return 0, false, fmt.Errorf("audit: find first unsealed audit: %w", err)
	}
	if first == nil {
		return 0, false, nil
	}

	prev := ""
	var cursor *state.AuditCursor
	pred, err := b.store.AuditChainPredecessor(ctx,
		state.AuditCursor{Timestamp: first.Timestamp, ID: first.ID}, "")
	if err != nil {
		return 0, false, fmt.Errorf("audit: audit chain predecessor: %w", err)
	}
	if pred != nil {
		if pred.CurrHash == "" {
			// Another writer inserted a row that sorts before `first` between
			// the two reads. Its chain is not sealed yet, so starting here
			// would stamp `first` with an empty prev_hash. Report "more" and
			// let the next pass start from the new earliest unsealed row.
			return 0, true, nil
		}
		// The immediate predecessor is the one sealed-prefix row this path
		// still re-checks on every write. A predecessor whose content was
		// altered no longer matches its own stored hashes; extending the chain
		// over it would launder that edit (the same reasoning as Seal's
		// self-inconsistency branch). Use the same verifier as Verify/Seal so
		// a historical pre-key-epoch keyed predecessor stays valid.
		if match, _, verr := verifyAuditHash(pred, pred.PrevHash); verr != nil || !match {
			return 0, false, fmt.Errorf("audit: seal audit %q: predecessor %q content no longer matches the hashes it was sealed with: %w",
				first.ID, pred.ID, ErrChainBroken)
		}
		prev = pred.CurrHash
		cursor = &state.AuditCursor{Timestamp: pred.Timestamp, ID: pred.ID}
	}

	limit := b.pageSize
	if limit <= 0 {
		limit = state.DefaultAuditChainPageSize
	}
	for {
		page, err := b.store.ListAuditChainPage(ctx, cursor, limit, "")
		if err != nil {
			return sealed, false, fmt.Errorf("audit: list audits for tail seal: %w", err)
		}
		for _, a := range page {
			next, wrote, err := b.sealAuditRow(ctx, a, prev)
			if err != nil {
				return sealed, false, err
			}
			if wrote {
				sealed++
			}
			prev = next
		}
		if len(page) < limit {
			break
		}
		last := page[len(page)-1]
		cursor = &state.AuditCursor{Timestamp: last.Timestamp, ID: last.ID}
	}

	// Rows visible now that were invisible to the walk (inserted behind its
	// cursor) remain unsealed. Report that so SealTail takes another pass.
	again, err := b.store.FirstUnsealedAudit(ctx, "")
	if err != nil {
		return sealed, false, fmt.Errorf("audit: recheck unsealed audits: %w", err)
	}
	return sealed, again != nil, nil
}

// Rebuild discards the stored hashes and recomputes the whole chain, returning
// how many rows it wrote. It is the deliberate administrative override for a
// chain Seal refuses to repair, and the audit-side counterpart of the trace
// chain's BuildForce.
//
// Callers are responsible for investigating the break and for recording why the
// relink was authorised: after Rebuild the tamper is no longer detectable from
// the table. Against a tampered row this is exactly the operation SA-002 warns
// about, which is why it is a differently-named method that nothing on the write
// path calls, rather than a flag on Seal.
//
// DECISION (2026-11-07, docs/blocked-items.md 原 G-1): there is intentionally NO
// operator command that calls this. Legal-write breaks heal on the next Seal;
// tampering is reported, never silently relinked. Keeping a WORM-adjacent
// rebuild off the CLI is the point — an unreachable "repair" path is worse than
// the hole it closes (see the comment on Seal). If a real operational need for
// manual recovery appears, it is a new product item with its own evidence, not
// a flag added here.
func (b *AuditChainBuilder) Rebuild(ctx context.Context) (int, error) {
	written := 0
	prev := ""
	err := b.walkChain(ctx, func(a *state.Audit) error {
		want := ComputeAuditHash(a, prev)
		if a.PrevHash != prev || a.CurrHash != want {
			if err := b.store.UpdateAuditChain(ctx, a.ID, prev, want); err != nil {
				return fmt.Errorf("audit: rebuild audit %q: %w", a.ID, err)
			}
			written++
		}
		prev = want
		return nil
	})
	if err != nil {
		return written, err
	}
	return written, nil
}

// Verify walks the chain read-only and reports every row that does not link up.
// It never writes, so it cannot repair what it finds — a broken chain is
// evidence and must be investigated, not papered over. Use Seal afterwards
// only to re-establish the chain over rows that were legitimately left
// unsealed.
func (b *AuditChainBuilder) Verify(ctx context.Context) (*AuditChainResult, error) {
	verifyStart := time.Now()
	defer func() { metrics.Default.ObserveAuditVerify(time.Since(verifyStart)) }()
	result := &AuditChainResult{Valid: true}

	prev := ""
	i := 0
	err := b.walkChain(ctx, func(a *state.Audit) error {
		match, want, verr := verifyAuditHash(a, prev)
		if verr != nil {
			ftype := FailureHashMismatch
			if errors.Is(verr, ErrKeyEpochMismatch) {
				ftype = FailureKeyEpochMismatch // key rotated, not tampering
			}
			result.Valid = false
			result.Failures = append(result.Failures, AuditChainFailure{
				AuditID: a.ID, Index: i, Type: ftype,
				Expected: "", Actual: a.CurrHash,
				PrevExpected: prev, PrevActual: a.PrevHash,
			})
			prev = a.CurrHash
			i++
			return nil
		}
		currentMismatch := !match
		switch {
		case a.CurrHash == "":
			result.Valid = false
			result.Unsealed++
			result.Failures = append(result.Failures, AuditChainFailure{
				AuditID: a.ID, Index: i, Type: FailureEmptyHash,
				Expected: want, Actual: a.CurrHash,
				PrevExpected: prev, PrevActual: a.PrevHash,
			})
		case a.PrevHash != prev:
			// Continuity break: this row's predecessor is not the row that
			// actually precedes it, so a row was inserted, removed or
			// relinked.
			result.Valid = false
			result.Failures = append(result.Failures, AuditChainFailure{
				AuditID: a.ID, Index: i, Type: FailurePrevHashMismatch,
				Expected: want, Actual: a.CurrHash,
				PrevExpected: prev, PrevActual: a.PrevHash,
			})
		case currentMismatch:
			result.Valid = false
			result.Failures = append(result.Failures, AuditChainFailure{
				AuditID: a.ID, Index: i, Type: FailureHashMismatch,
				Expected: want, Actual: a.CurrHash,
				PrevExpected: prev, PrevActual: a.PrevHash,
			})
		}
		// Advance on the STORED CurrHash, matching ChainVerifier. A row whose
		// content was altered still carries the hash its predecessor was
		// actually built against, so continuing from the stored value keeps a
		// single tampered row from cascading into a failure report for every
		// row behind it. The real break stays the only one reported.
		prev = a.CurrHash
		i++
		return nil
	})
	if err != nil {
		return nil, err
	}
	result.Count = i
	return result, nil
}
