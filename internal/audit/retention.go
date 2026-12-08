// retention.go is the driver behind the audit.retention_days knob.
// The knob was validated, defaulted and env-bound but never consumed
// (see cmd/levee/d11_config_wiring_test.go): an operator could set a
// retention period and nothing would ever act on it. The sweeper
// closes that loop — serve starts one, and every tick exports the
// audit rows that have aged past the retention floor.
//
// Why archive instead of delete: the audit table is WORM
// (worm_prevent_audit_delete aborts any DELETE) and its rows form a
// GLOBAL hash chain (prev_hash/curr_hash over (timestamp, id)), so
// removing a row would break `audit verify` for the rest of the chain.
// The tender's M-02 requirement is a retention FLOOR (>= 6 months),
// which retaining every row satisfies by construction; the sweeper
// gives the operator a durable, exportable copy of aged evidence and
// an auditable records-management action — never a deletion.
//
// The sweep is detection, not a gate: a row that ages out between two
// ticks is exported at most one interval late. The live chain stays
// intact and verifiable either way.
package audit

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/state"
)

// RetentionSweeper periodically exports audit rows whose timestamp is
// older than the retention floor to an append-only JSONL archive.
// Live audit rows are never removed.
type RetentionSweeper struct {
	store         state.Store
	archivePath   string
	retentionDays int
	interval      time.Duration

	mu       sync.Mutex
	archived map[string]bool
}

// NewRetentionSweeper wires the sweep. archivePath is the append-only
// JSONL file aged rows are exported to (its directory is created on
// first write). retentionDays is the floor: rows strictly older than
// now-retentionDays are exported. interval <= 0 disables the sweeper
// (Run returns immediately) — a deployment that wants no automatic
// archiving sets the interval to zero rather than hacking retention
// out of the config.
func NewRetentionSweeper(store state.Store, archivePath string, retentionDays int, interval time.Duration) *RetentionSweeper {
	s := &RetentionSweeper{
		store:         store,
		archivePath:   archivePath,
		retentionDays: retentionDays,
		interval:      interval,
		archived:      map[string]bool{},
	}
	s.loadArchived()
	return s
}

// SweepOnce performs a single pass: export every audit row older than
// the retention floor to the archive, then record one retention_archive
// audit action naming the count and the archive path. It returns the
// number of rows exported. Idempotent across restarts: rows already
// present in the archive are skipped.
func (s *RetentionSweeper) SweepOnce(ctx context.Context) (int, error) {
	if s.retentionDays <= 0 {
		return 0, nil
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -s.retentionDays)
	rows, err := s.store.ListAudits(ctx, state.AuditFilter{Before: cutoff})
	if err != nil {
		return 0, fmt.Errorf("audit retention: list aged rows: %w", err)
	}
	if len(rows) == 0 {
		return 0, nil
	}

	if err := os.MkdirAll(filepath.Dir(s.archivePath), 0o750); err != nil {
		return 0, fmt.Errorf("audit retention: create archive dir: %w", err)
	}
	f, err := os.OpenFile(s.archivePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, fmt.Errorf("audit retention: open archive: %w", err)
	}

	s.mu.Lock()
	var exported []*state.Audit
	for _, a := range rows {
		if s.archived[a.ID] {
			continue
		}
		line, err := json.Marshal(a)
		if err != nil {
			s.mu.Unlock()
			_ = f.Close()
			return len(exported), fmt.Errorf("audit retention: encode %q: %w", a.ID, err)
		}
		if _, err := f.Write(append(line, '\n')); err != nil {
			s.mu.Unlock()
			_ = f.Close()
			return len(exported), fmt.Errorf("audit retention: append %q: %w", a.ID, err)
		}
		s.archived[a.ID] = true
		exported = append(exported, a)
	}
	s.mu.Unlock()

	if err := f.Close(); err != nil {
		return len(exported), fmt.Errorf("audit retention: close archive: %w", err)
	}

	if len(exported) > 0 {
		entry := &state.Audit{
			ID:        newRetentionAuditID(),
			Action:    state.AuditActionRetentionArchive,
			Actor:     "system",
			Target:    "audit",
			Result:    state.AuditResultSuccess,
			Timestamp: time.Now().UTC(),
		}
		entry.RunID = fmt.Sprintf("retention/%d", len(exported))
		if err := Record(ctx, s.store, entry); err != nil {
			// The export is durable either way; a failed audit write
			// must not abort the sweep, but it is surfaced loudly.
			log.Warn("audit retention: record sweep action failed",
				"exported", len(exported), "error", err)
		}
		log.Info("audit retention: aged rows exported",
			"exported", len(exported), "archive", s.archivePath, "cutoff", cutoff.Format(time.RFC3339))
	}
	return len(exported), nil
}

// Run sweeps every interval until ctx is cancelled. Interval <= 0
// disables the sweep entirely: Run logs and returns (serve wires the
// configured interval; a deployment opting out sets it to zero).
func (s *RetentionSweeper) Run(ctx context.Context) {
	if s == nil || s.interval <= 0 {
		log.Info("audit retention sweep disabled (interval <= 0); aged rows are not exported")
		return
	}
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	log.Info("audit retention sweep started",
		"interval", s.interval, "retention_days", s.retentionDays, "archive", s.archivePath)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := s.SweepOnce(ctx); err != nil {
				// One failed pass must not stop the next: a store hiccup
				// during a sweep would otherwise silence retention forever.
				log.Warn("audit retention sweep failed", "error", err)
			}
		}
	}
}

// loadArchived seeds the idempotency set from an existing archive so a
// restart does not re-export rows already archived.
func (s *RetentionSweeper) loadArchived() {
	f, err := os.Open(s.archivePath)
	if err != nil {
		return // no archive yet — nothing to seed
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		var a state.Audit
		if err := json.Unmarshal(sc.Bytes(), &a); err == nil && a.ID != "" {
			s.archived[a.ID] = true
		}
	}
}

// newRetentionAuditID mints the audit row id for a retention sweep.
func newRetentionAuditID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "audit-retention-" + hex.EncodeToString(b)
}
