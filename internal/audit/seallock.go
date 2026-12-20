package audit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/state"
)

// sealLockScope is the reserved row in the existing `locks` table that
// serialises incremental audit-chain sealing.
//
// Why a database lock and not a sync.Mutex: within one process a mutex would
// do, but the same chain can be written by several OS processes at once (a
// `levee serve` and CLI commands on the same SQLite file, or several
// cluster nodes sharing PostgreSQL). Two incremental walkers that overlap can
// each stamp the same row from a different prefix; the row stays
// self-consistent but the chain is wrong at the link, and no later pass can
// notice because no row is left unsealed. The row in `locks` works for both
// backends and for every process.
const sealLockScope = "audit:chain-seal"

// sealLockTTLSeconds bounds how long a crashed sealer can block the chain.
// A pass is one partial-index probe plus a walk of the unsealed suffix; a
// single pass over a million-row chain is far below this in the measurements
// in docs/benchmark-report.md.
const sealLockTTLSeconds = 60

const sealLockMaxSleep = 25 * time.Millisecond

// newSealLockOwner returns a per-acquisition owner token. It must never be
// reused: release is conditional on the owner, so a stale release from an
// earlier acquisition cannot delete a newer holder's lock.
func newSealLockOwner() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failing is not expected; uniqueness is still required,
		// so fall back to the nanosecond clock rather than an empty owner.
		return fmt.Sprintf("audit-seal-%d", time.Now().UnixNano())
	}
	return "audit-seal-" + hex.EncodeToString(b[:])
}

// acquireSealLock blocks (with bounded, growing sleeps) until owner holds the
// seal lock, the lock has expired and we take it over, or ctx is done.
func acquireSealLock(ctx context.Context, store state.Store, owner string) (*state.Lock, error) {
	sleep := time.Millisecond
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		now := time.Now().UTC()
		existing, err := store.GetLockByScope(ctx, sealLockScope)
		if err != nil {
			return nil, fmt.Errorf("get seal lock: %w", err)
		}

		switch {
		case existing == nil:
			l := &state.Lock{
				ID:         owner,
				Scope:      sealLockScope,
				Owner:      owner,
				TTLSeconds: sealLockTTLSeconds,
				AcquiredAt: now,
				ExpiresAt:  now.Add(sealLockTTLSeconds * time.Second),
			}
			err := store.CreateLock(ctx, l)
			if err == nil {
				return l, nil
			}
			if !isLockConflict(err) {
				return nil, fmt.Errorf("create seal lock: %w", err)
			}
			// Another acquirer won the insert. It may already have released by
			// the time we re-read, so do NOT require the row to still exist:
			// loop, re-read, and either wait for the holder or try the insert
			// again.
			if werr := waitOrRetry(ctx, &sleep); werr != nil {
				return nil, werr
			}
			continue
		case existing.Owner == owner:
			return existing, nil
		case !now.Before(existing.ExpiresAt):
			// Expired lock left behind by a crashed sealer. Take it over with
			// the conditional UPDATE (WHERE id=? AND expires_at<=now) so a
			// concurrent taker that lost the race does not believe it holds it.
			n, uerr := store.UpdateLockOwnedBy(ctx, existing.ID, owner, sealLockTTLSeconds, now)
			if uerr != nil {
				return nil, fmt.Errorf("take over expired seal lock: %w", uerr)
			}
			if n > 0 {
				return &state.Lock{
					ID:         existing.ID,
					Scope:      sealLockScope,
					Owner:      owner,
					TTLSeconds: sealLockTTLSeconds,
					AcquiredAt: now,
					ExpiresAt:  now.Add(sealLockTTLSeconds * time.Second),
				}, nil
			}
			// Lost the takeover race; loop and re-read.
		default:
			// Someone else is sealing right now. Wait and retry.
			if err := waitOrRetry(ctx, &sleep); err != nil {
				return nil, err
			}
			continue
		}
	}
}

func waitOrRetry(ctx context.Context, sleep *time.Duration) error {
	timer := time.NewTimer(*sleep)
	select {
	case <-ctx.Done():
		timer.Stop()
		return ctx.Err()
	case <-timer.C:
	}
	*sleep *= 2
	if *sleep > sealLockMaxSleep {
		*sleep = sealLockMaxSleep
	}
	return nil
}

// isLockConflict reports whether err is the unique-constraint violation from
// losing a CreateLock race. SQLite says "UNIQUE constraint failed" / "constraint
// failed: UNIQUE"; PostgreSQL says "duplicate key value violates unique
// constraint". Any other error is a real store failure.
func isLockConflict(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "unique") || strings.Contains(s, "duplicate key")
}

// releaseSealLock deletes the lock only if this owner still holds it. It uses
// a fresh context so a cancelled caller still releases; a delete that fails
// is logged and left to the TTL rather than masking the seal result.
func releaseSealLock(store state.Store, l *state.Lock) {
	if l == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := store.DeleteLockByIDAndOwner(ctx, l.ID, l.Owner); err != nil {
		log.Warn("audit: release seal lock failed; it will expire by TTL",
			"lock_id", l.ID, "error", err)
	}
}
