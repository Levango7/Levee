// Command soak is a small, dependency-free load/soak driver for LEVEE's audit
// write path.
//
// It is deliberately NOT a full-system throughput benchmark: it drives
// audit.Record (INSERT + SealTail), periodic full audit.Verify calls, and
// reports latency percentiles, throughput, errors, chain validity and SQLite
// file size. Use it to answer "does the audit path stay flat as the chain
// grows and writers contend?" — a question the unit benchmarks cannot answer
// because they are single-goroutine and short.
//
// Long runs (72h) use the durable flags: -budget is a total wall-clock budget
// recorded in -state so a restarted process resumes the remaining time instead
// of starting over; -resume skips preloading when the database already exists;
// -rate caps the global writes/sec so disk growth is bounded; the state file is
// rewritten every -progress-interval so an observer can watch a multi-day run.
//
// Usage:
//
//	go run ./tests/soak -duration 60s -writers 4 -preload 10000
//	go run ./tests/soak -duration 0 -writers 8 -preload 100000 -out soak.json
//	go run ./tests/soak -db /root/levee-soak/soak.db -resume -budget 72h -rate 10 \
//	    -writers 2 -preload 10000 -verify-interval 15m -state /root/levee-soak/state.json \
//	    -out /root/levee-soak/summary.json -progress-interval 30s
//
// What it does NOT measure: engine planning/apply latency, target channels,
// approval paths, PG round-trips, or memory ceiling. See tests/soak/README.md.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/nexus/levee/internal/audit"
	"github.com/nexus/levee/internal/metrics"
	"github.com/nexus/levee/internal/state"
)

// stateSchema versions the progress/state JSON written to -state.
const stateSchema = "levee-soak-state/v1"

type config struct {
	duration      time.Duration
	writers       int
	preload       int
	verifyEvery   time.Duration
	dbPath        string
	keepDB        bool
	outPath       string
	pgDSN         string
	rate          float64
	budget        time.Duration
	resume        bool
	statePath     string
	progressEvery time.Duration
}

func main() {
	var cfg config
	flag.DurationVar(&cfg.duration, "duration", 60*time.Second, "write-load duration; 0 means run until Ctrl+C")
	flag.IntVar(&cfg.writers, "writers", 4, "concurrent audit.Record writers")
	flag.IntVar(&cfg.preload, "preload", 5000, "rows seeded and sealed before the write load starts")
	flag.DurationVar(&cfg.verifyEvery, "verify-interval", 10*time.Second, "full audit.Verify cadence; 0 disables interim checks")
	flag.StringVar(&cfg.dbPath, "db", "", "SQLite path (default: a temp dir removed on exit unless -keep-db)")
	flag.BoolVar(&cfg.keepDB, "keep-db", false, "keep the temporary SQLite database")
	flag.StringVar(&cfg.outPath, "out", "", "optional path for the JSON summary")
	flag.StringVar(&cfg.pgDSN, "pg-dsn", os.Getenv("LEVEE_PG_TEST_DSN"), "PostgreSQL DSN to use instead of SQLite (default $LEVEE_PG_TEST_DSN; empty = SQLite); writes stay in that database")
	flag.Float64Var(&cfg.rate, "rate", 0, "global writes/sec cap shared by all writers (0 = unlimited)")
	flag.DurationVar(&cfg.budget, "budget", 0, "total wall-clock budget across resumes, tracked via -state (0 = disabled; use -duration)")
	flag.BoolVar(&cfg.resume, "resume", false, "continue an existing SQLite database instead of seeding it (no preload when the db file exists)")
	flag.StringVar(&cfg.statePath, "state", "", "progress/state JSON path; required for -budget resume semantics")
	flag.DurationVar(&cfg.progressEvery, "progress-interval", 30*time.Second, "how often the -state file is refreshed; 0 disables periodic writes")
	flag.Parse()

	if cfg.writers < 1 {
		fmt.Fprintln(os.Stderr, "soak: -writers must be >= 1")
		os.Exit(2)
	}
	if cfg.preload < 0 {
		fmt.Fprintln(os.Stderr, "soak: -preload must be >= 0")
		os.Exit(2)
	}
	if cfg.rate < 0 {
		fmt.Fprintln(os.Stderr, "soak: -rate must be >= 0")
		os.Exit(2)
	}
	if cfg.budget > 0 && cfg.statePath == "" {
		fmt.Fprintln(os.Stderr, "soak: -budget requires -state (the budget's start time must survive restarts)")
		os.Exit(2)
	}
	if cfg.progressEvery < 0 {
		fmt.Fprintln(os.Stderr, "soak: -progress-interval must be >= 0")
		os.Exit(2)
	}
	if err := run(cfg); err != nil {
		fmt.Fprintln(os.Stderr, "soak:", err)
		os.Exit(1)
	}
}

type writeStats struct {
	Count     int64   `json:"count"`
	Errors    int64   `json:"errors"`
	OpsPerSec float64 `json:"ops_per_sec"`
	MeanMs    float64 `json:"mean_ms"`
	P50Ms     float64 `json:"p50_ms"`
	P95Ms     float64 `json:"p95_ms"`
	P99Ms     float64 `json:"p99_ms"`
	MaxMs     float64 `json:"max_ms"`
}

type verifyStats struct {
	Checks        int     `json:"checks"`
	Invalid       int     `json:"invalid"`
	Errors        int     `json:"errors"`
	P50Ms         float64 `json:"p50_ms"`
	P95Ms         float64 `json:"p95_ms"`
	P99Ms         float64 `json:"p99_ms"`
	MaxMs         float64 `json:"max_ms"`
	FinalCount    int     `json:"final_count"`
	FinalUnsealed int     `json:"final_unsealed"`
	FinalValid    bool    `json:"final_valid"`
	FinalErrors   int     `json:"final_errors"`
}

type summary struct {
	StartedAt    string      `json:"started_at"`
	DurationSec  float64     `json:"duration_seconds"`
	Writers      int         `json:"writers"`
	Preload      int         `json:"preload"`
	Engine       string      `json:"engine"`
	Write        writeStats  `json:"write"`
	Verify       verifyStats `json:"verify"`
	SealFailures int64       `json:"seal_failures"`
	DBSizeBytes  int64       `json:"db_size_bytes"`
	ErrorSamples []string    `json:"error_samples,omitempty"`
}

// soakState is the progress/state JSON (written atomically to -state). It is
// read back on -resume to keep the original started_at (the budget anchor) and
// the cumulative verify counters.
type soakState struct {
	Schema          string    `json:"schema"`
	StartedAt       time.Time `json:"started_at"`
	UpdatedAt       time.Time `json:"updated_at"`
	BudgetSeconds   float64   `json:"budget_seconds"`
	ElapsedSeconds  float64   `json:"elapsed_seconds"`
	Done            bool      `json:"done"`
	PID             int       `json:"pid"`
	WritesThisRun   int64     `json:"writes_this_run"`
	ErrorsThisRun   int64     `json:"errors_this_run"`
	VerifyChecks    int       `json:"verify_checks"`
	VerifyInvalid   int       `json:"verify_invalid"`
	VerifyErrors    int       `json:"verify_errors"`
	LastVerifyValid bool      `json:"last_verify_valid"`
	LastVerifyMs    float64   `json:"last_verify_ms"`
	VerifiedCount   int       `json:"verified_count"`
	DBSizeBytes     int64     `json:"db_size_bytes"`
}

// remainingWindow turns a total budget and the original start time into the
// time left for this process. ok is false when no budget is configured.
func remainingWindow(budget time.Duration, started, now time.Time) (time.Duration, bool) {
	if budget <= 0 {
		return 0, false
	}
	rem := budget - now.Sub(started)
	if rem < 0 {
		rem = 0
	}
	return rem, true
}

// loadStartedAt reads the original start time + previous counters from -state.
// A missing file is not an error (fresh run); a corrupt file IS an error —
// guessing a new start time would silently reset a budget that is supposed to
// span restarts.
func loadStartedAt(statePath string) (time.Time, soakState, error) {
	if statePath == "" {
		return time.Time{}, soakState{}, nil
	}
	raw, err := os.ReadFile(statePath)
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, soakState{}, nil
	}
	if err != nil {
		return time.Time{}, soakState{}, fmt.Errorf("read state %s: %w", statePath, err)
	}
	var st soakState
	if err := json.Unmarshal(raw, &st); err != nil {
		return time.Time{}, soakState{}, fmt.Errorf("parse state %s: %w", statePath, err)
	}
	if st.StartedAt.IsZero() {
		return time.Time{}, soakState{}, fmt.Errorf("state %s has no started_at", statePath)
	}
	return st.StartedAt, st, nil
}

// writeJSONAtomic writes v as indented JSON via a same-directory rename, so a
// crash mid-write leaves the previous state file intact.
func writeJSONAtomic(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// soakID names one audit row. The process-start tag makes IDs unique across
// resumed runs (seq restarts at 0 each process).
func soakID(runTag int64, writer, seq int) string {
	return fmt.Sprintf("soak-%d-%02d-%08d", runTag, writer, seq)
}

// rateInterval is the shared-ticker period for a global writes/sec cap.
func rateInterval(rate float64) time.Duration {
	if rate <= 0 {
		return 0
	}
	d := time.Duration(float64(time.Second) / rate)
	if d < time.Nanosecond {
		d = time.Nanosecond
	}
	return d
}

// preloadRows decides whether this process seeds rows: a resumed run over an
// existing database must not seed again (duplicate seed IDs).
func preloadRows(resume, dbExists bool, preload int) int {
	if resume && dbExists {
		return 0
	}
	return preload
}

// resumeAlreadyDone reports whether -resume points at a state file from a
// finished budget. Starting the writers again would append nothing useful and
// the final verification would overwrite the archived summary with an empty
// segment (the WSL reboot bug: done=true was ignored at startup).
func resumeAlreadyDone(resume bool, prev soakState) bool {
	return resume && prev.Done
}

func run(cfg config) error { //nolint:gocyclo // orchestration flow: setup, load, verify, summary and exit policy in one place for a single-run CLI
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	now := time.Now().UTC()
	prevStarted, prevState, err := loadStartedAt(cfg.statePath)
	if err != nil {
		return err
	}
	if resumeAlreadyDone(cfg.resume, prevState) {
		fmt.Printf("soak: %s is done=true; refusing to rerun and overwrite the finished summary (use a fresh -state and -db for a new run)\n", cfg.statePath)
		return nil
	}
	started := now
	if cfg.resume && !prevStarted.IsZero() {
		started = prevStarted
	} else if !cfg.resume {
		// A fresh (non-resumed) run must not inherit a previous run's
		// cumulative counters from a leftover state file.
		prevState = soakState{}
	}

	var store state.Store
	engine := "sqlite"
	dbExists := false
	if cfg.pgDSN != "" {
		engine = "postgres"
		pg, err := state.NewPGStore(context.Background(), cfg.pgDSN, state.PGPoolConfig{MaxOpenConns: cfg.writers + 4, MaxIdleConns: 4})
		if err != nil {
			return fmt.Errorf("open postgres store: %w", err)
		}
		store = pg
	} else {
		if cfg.dbPath == "" {
			dir, err := os.MkdirTemp("", "levee-soak-*")
			if err != nil {
				return fmt.Errorf("create temp dir: %w", err)
			}
			cfg.dbPath = filepath.Join(dir, "soak.db")
			if !cfg.keepDB {
				// The SQLiteStore will close before this runs.
				defer func() { _ = os.RemoveAll(dir) }()
			}
		} else if st, statErr := os.Stat(cfg.dbPath); statErr == nil && st.Size() > 0 {
			dbExists = true
		}
		sqlite, err := state.NewSQLiteStore(context.Background(), cfg.dbPath)
		if err != nil {
			return fmt.Errorf("open sqlite store: %w", err)
		}
		store = sqlite
	}
	defer func() { _ = store.Close() }()

	builder, err := audit.NewAuditChainBuilder(store)
	if err != nil {
		return err
	}

	// Seed with an OLD base timestamp so every live write sorts at the tail.
	// Direct CreateAudit + one full Seal is the cheap way to build the
	// starting chain; the measured load uses the production Record path.
	// A resumed run over an existing db skips seeding.
	preload := preloadRows(cfg.resume, dbExists || (cfg.pgDSN != "" && cfg.resume), cfg.preload)
	if preload > 0 {
		seedStart := time.Now()
		base := started.Add(-24 * time.Hour)
		for i := 0; i < preload; i++ {
			if err := store.CreateAudit(context.Background(), &state.Audit{
				ID:        fmt.Sprintf("soak-seed-%08d", i),
				Action:    "soak.seed",
				Actor:     "soak",
				Result:    state.AuditResultSuccess,
				Timestamp: base.Add(time.Duration(i) * time.Millisecond),
			}); err != nil {
				return fmt.Errorf("preload row %d: %w", i, err)
			}
		}
		n, err := builder.Seal(context.Background())
		if err != nil {
			return fmt.Errorf("preload seal: %w", err)
		}
		fmt.Printf("preload: %d rows, sealed %d in %s\n", preload, n, time.Since(seedStart).Round(time.Millisecond))
	}
	if res, err := builder.Verify(context.Background()); err != nil || !res.Valid {
		return fmt.Errorf("initial verify failed: err=%v valid=%v failures=%d", err, res != nil && res.Valid, len(res.Failures))
	}

	// -duration is the write-load window, not the whole setup: on PostgreSQL
	// the 2000-row preload alone took ~13s, which previously left only ~6s of
	// the advertised 20s for the measured load. With -budget the window is
	// whatever is left of the total budget since the original started_at.
	window, hasBudget := remainingWindow(cfg.budget, started, time.Now().UTC())
	budgetExhaustedAtStart := false
	if hasBudget {
		fmt.Printf("soak: budget=%s elapsed=%s remaining=%s\n", cfg.budget, time.Since(started).Round(time.Second), window.Round(time.Second))
		if window <= 0 {
			budgetExhaustedAtStart = true
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			cancel()
			defer cancel()
		} else {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, window)
			defer cancel()
		}
	} else if cfg.duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.duration)
		defer cancel()
	}

	latencies := make([][]time.Duration, cfg.writers)
	var totalOps, errorCount atomic.Int64
	// Writers take the read side per Record; periodic Verify takes the write
	// side. Verify walks the chain over many statements, so without quiescing
	// writers it can observe a half-applied seal (rows before and after the
	// update cursor) and report "invalid" for a healthy chain. Quiescing makes
	// the interim check measure chain verification, not the sealer's
	// intermediate state.
	var writeGate sync.RWMutex
	var errMu sync.Mutex
	var errSamples []string
	recordErr := func(err error) {
		errMu.Lock()
		defer errMu.Unlock()
		if len(errSamples) < 20 {
			errSamples = append(errSamples, err.Error())
		}
	}

	// --- write load ---------------------------------------------------------
	sealFailuresBefore := metrics.Default.AuditSealFailures()
	loadStart := time.Now()
	runTag := time.Now().UnixNano()
	var rateC <-chan time.Time
	if interval := rateInterval(cfg.rate); interval > 0 {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		rateC = ticker.C
	}
	var wg sync.WaitGroup
	for w := 0; w < cfg.writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			seq := 0
			for ctx.Err() == nil {
				if rateC != nil {
					select {
					case <-ctx.Done():
						return
					case <-rateC:
					}
				}
				seq++
				id := soakID(runTag, w, seq)
				t0 := time.Now()
				writeGate.RLock()
				err := audit.Record(context.Background(), store, &state.Audit{
					ID:        id,
					RunID:     "soak-run",
					Action:    "soak.write",
					Actor:     "soak",
					Target:    "soak",
					Result:    state.AuditResultSuccess,
					Timestamp: time.Now().UTC(),
				})
				writeGate.RUnlock()
				d := time.Since(t0)
				latencies[w] = append(latencies[w], d)
				totalOps.Add(1)
				if err != nil {
					errorCount.Add(1)
					recordErr(err)
				}
			}
		}(w)
	}

	// --- periodic full-chain verify -----------------------------------------
	var vmu sync.Mutex
	var verifyDurations []time.Duration
	var verifyInvalid, verifyErrors int
	var lastVerifyValid bool
	var lastVerifyMs float64
	lastVerifiedCount := prevState.VerifiedCount
	verifyDone := make(chan struct{})
	go func() {
		defer close(verifyDone)
		if cfg.verifyEvery <= 0 {
			<-ctx.Done()
			return
		}
		ticker := time.NewTicker(cfg.verifyEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				t0 := time.Now()
				writeGate.Lock()
				res, err := builder.Verify(context.Background())
				writeGate.Unlock()
				d := time.Since(t0)
				vmu.Lock()
				verifyDurations = append(verifyDurations, d)
				lastVerifyMs = ms(d)
				lastVerifyValid = err == nil && res != nil && res.Valid
				if res != nil {
					lastVerifiedCount = res.Count
				}
				if err != nil {
					verifyErrors++
				} else if !res.Valid {
					verifyInvalid++
				}
				vmu.Unlock()
			}
		}
	}()

	// --- progress/state file -------------------------------------------------
	// A 72h run is observed through this file: the state is rewritten every
	// progress interval while the run is live, and once more at the end.
	stateStop := make(chan struct{})
	var stateWg sync.WaitGroup
	writeState := func(done bool) {
		if cfg.statePath == "" {
			return
		}
		vmu.Lock()
		checks := prevState.VerifyChecks + len(verifyDurations)
		invalid := prevState.VerifyInvalid + verifyInvalid
		vErrors := prevState.VerifyErrors + verifyErrors
		lv := lastVerifyValid
		lm := lastVerifyMs
		verifiedCount := lastVerifiedCount
		vmu.Unlock()
		if verifiedCount < prevState.VerifiedCount {
			verifiedCount = prevState.VerifiedCount
		}
		st := soakState{
			Schema:          stateSchema,
			StartedAt:       started,
			UpdatedAt:       time.Now().UTC(),
			BudgetSeconds:   cfg.budget.Seconds(),
			ElapsedSeconds:  time.Since(started).Seconds(),
			Done:            done,
			PID:             os.Getpid(),
			WritesThisRun:   totalOps.Load(),
			ErrorsThisRun:   errorCount.Load(),
			VerifyChecks:    checks,
			VerifyInvalid:   invalid,
			VerifyErrors:    vErrors,
			LastVerifyValid: lv,
			LastVerifyMs:    lm,
			VerifiedCount:   verifiedCount,
			DBSizeBytes:     databaseBytes(store, engine, cfg.dbPath),
		}
		if err := writeJSONAtomic(cfg.statePath, st); err != nil {
			fmt.Fprintf(os.Stderr, "soak: write state %s: %v\n", cfg.statePath, err)
		}
	}
	if cfg.statePath != "" && cfg.progressEvery > 0 {
		stateWg.Add(1)
		go func() {
			defer stateWg.Done()
			ticker := time.NewTicker(cfg.progressEvery)
			defer ticker.Stop()
			for {
				select {
				case <-stateStop:
					return
				case <-ticker.C:
					writeState(false)
				}
			}
		}()
	}

	wg.Wait()
	<-verifyDone
	loadElapsed := time.Since(loadStart)
	close(stateStop)
	stateWg.Wait()

	// --- final verification and summary --------------------------------------
	t0 := time.Now()
	writeGate.Lock()
	final, finalErr := builder.Verify(context.Background())
	writeGate.Unlock()
	finalDur := time.Since(t0)
	vmu.Lock()
	if finalErr != nil {
		verifyErrors++
	} else if final == nil || !final.Valid {
		verifyInvalid++
	}
	verifyDurations = append(verifyDurations, finalDur)
	lastVerifyMs = ms(finalDur)
	lastVerifyValid = finalErr == nil && final != nil && final.Valid
	if final != nil {
		lastVerifiedCount = final.Count
	}
	vmu.Unlock()

	all := make([]time.Duration, 0, totalOps.Load())
	for _, l := range latencies {
		all = append(all, l...)
	}
	ws := statsOf(all)
	ws.Count = totalOps.Load()
	ws.Errors = errorCount.Load()
	if loadElapsed > 0 {
		ws.OpsPerSec = float64(ws.Count) / loadElapsed.Seconds()
	}

	vs := verifyStats{Checks: len(verifyDurations), Invalid: verifyInvalid, Errors: verifyErrors}
	if len(verifyDurations) > 0 {
		sorted := append([]time.Duration(nil), verifyDurations...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
		vs.P50Ms = ms(percentile(sorted, 50))
		vs.P95Ms = ms(percentile(sorted, 95))
		vs.P99Ms = ms(percentile(sorted, 99))
		vs.MaxMs = ms(sorted[len(sorted)-1])
	}
	if final != nil {
		vs.FinalCount = final.Count
		vs.FinalUnsealed = final.Unsealed
		vs.FinalValid = final.Valid
	}
	if finalErr != nil {
		vs.FinalErrors = 1
	}

	s := summary{
		StartedAt:    started.Format(time.RFC3339),
		DurationSec:  loadElapsed.Seconds(),
		Writers:      cfg.writers,
		Preload:      preload,
		Engine:       engine,
		Write:        ws,
		Verify:       vs,
		SealFailures: metrics.Default.AuditSealFailures() - sealFailuresBefore,
		DBSizeBytes:  databaseBytes(store, engine, cfg.dbPath),
		ErrorSamples: errSamples,
	}
	js, _ := json.MarshalIndent(s, "", "  ")
	fmt.Println(string(js))
	if cfg.outPath != "" {
		if err := os.WriteFile(cfg.outPath, append(js, '\n'), 0o600); err != nil {
			return fmt.Errorf("write summary: %w", err)
		}
	}
	// The budget is spent when this process's window hit its deadline — or
	// when it started already exhausted. A signal-cancelled run leaves
	// done=false so the next -resume continues the remaining budget.
	budgetDone := budgetExhaustedAtStart || (hasBudget && ctx.Err() == context.DeadlineExceeded)
	writeState(budgetDone)
	if finalErr != nil {
		return fmt.Errorf("final verify: %w", finalErr)
	}
	if final == nil || !final.Valid {
		return fmt.Errorf("final verify invalid: unsealed=%d failures=%d", vs.FinalUnsealed, len(final.Failures))
	}
	if errorCount.Load() > 0 {
		return fmt.Errorf("%d write errors (first: %s)", errorCount.Load(), firstOrNone(errSamples))
	}
	if s.SealFailures > 0 {
		return fmt.Errorf("%d audit seal failures (Record returns nil for these; see levee_audit_seal_failures_total and logs)", s.SealFailures)
	}
	return nil
}

// statsOf turns raw latencies into the summary's millisecond percentiles.
// The slice is sorted in place (the caller no longer needs its order).
func statsOf(all []time.Duration) writeStats {
	var ws writeStats
	if len(all) == 0 {
		return ws
	}
	sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
	var sum time.Duration
	for _, d := range all {
		sum += d
	}
	ws.MeanMs = ms(sum / time.Duration(len(all)))
	ws.P50Ms = ms(percentile(all, 50))
	ws.P95Ms = ms(percentile(all, 95))
	ws.P99Ms = ms(percentile(all, 99))
	ws.MaxMs = ms(all[len(all)-1])
	return ws
}

// percentile returns the nearest-rank p-th percentile of an ASCENDING slice.
func percentile(sorted []time.Duration, p int) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	if p <= 0 {
		return sorted[0]
	}
	if p >= 100 {
		return sorted[len(sorted)-1]
	}
	idx := (p*len(sorted) + 99) / 100 // ceil(p/100 * n)
	if idx < 1 {
		idx = 1
	}
	if idx > len(sorted) {
		idx = len(sorted)
	}
	return sorted[idx-1]
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// sqliteBytes sums the main db file and its WAL/SHM siblings (if present).
func sqliteBytes(path string) int64 {
	var total int64
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if st, err := os.Stat(p); err == nil {
			total += st.Size()
		}
	}
	return total
}

// databaseBytes returns the SQLite file family size or, for a PostgreSQL
// store, pg_database_size(current_database()). A failed query only loses the
// informational size field (returns 0); it must not fail the soak result.
func databaseBytes(store state.Store, engine, sqlitePath string) int64 {
	if engine == "sqlite" {
		return sqliteBytes(sqlitePath)
	}
	pg, ok := store.(*state.PGStore)
	if !ok {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var size int64
	if err := pg.DB().QueryRowContext(ctx, "SELECT pg_database_size(current_database())").Scan(&size); err != nil {
		return 0
	}
	return size
}

func firstOrNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return s[0]
}
