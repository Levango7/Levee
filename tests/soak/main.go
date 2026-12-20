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
// Usage:
//
//	go run ./tests/soak -duration 60s -writers 4 -preload 10000
//	go run ./tests/soak -duration 0 -writers 8 -preload 100000 -out soak.json
//
// What it does NOT measure: engine planning/apply latency, target channels,
// approval paths, PG round-trips, or memory ceiling. See tests/soak/README.md.
package main

import (
	"context"
	"encoding/json"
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

func main() {
	duration := flag.Duration("duration", 60*time.Second, "write-load duration; 0 means run until Ctrl+C")
	writers := flag.Int("writers", 4, "concurrent audit.Record writers")
	preload := flag.Int("preload", 5000, "rows seeded and sealed before the write load starts")
	verifyEvery := flag.Duration("verify-interval", 10*time.Second, "full audit.Verify cadence; 0 disables interim checks")
	dbPathFlag := flag.String("db", "", "SQLite path (default: a temp dir removed on exit unless -keep-db)")
	keepDB := flag.Bool("keep-db", false, "keep the temporary SQLite database")
	outPath := flag.String("out", "", "optional path for the JSON summary")
	pgDSN := flag.String("pg-dsn", os.Getenv("LEVEE_PG_TEST_DSN"), "PostgreSQL DSN to use instead of SQLite (default $LEVEE_PG_TEST_DSN; empty = SQLite); writes stay in that database")
	flag.Parse()

	if *writers < 1 {
		fmt.Fprintln(os.Stderr, "soak: -writers must be >= 1")
		os.Exit(2)
	}
	if *preload < 0 {
		fmt.Fprintln(os.Stderr, "soak: -preload must be >= 0")
		os.Exit(2)
	}
	if err := run(*duration, *writers, *preload, *verifyEvery, *dbPathFlag, *keepDB, *outPath, *pgDSN); err != nil {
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

func run(duration time.Duration, writers, preload int, verifyEvery time.Duration, dbPath string, keepDB bool, outPath, pgDSN string) error { //nolint:gocyclo // orchestration flow: setup, load, verify, summary and exit policy in one place for a single-run CLI
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var store state.Store
	engine := "sqlite"
	if pgDSN != "" {
		engine = "postgres"
		pg, err := state.NewPGStore(context.Background(), pgDSN, state.PGPoolConfig{MaxOpenConns: writers + 4, MaxIdleConns: 4})
		if err != nil {
			return fmt.Errorf("open postgres store: %w", err)
		}
		store = pg
	} else {
		if dbPath == "" {
			dir, err := os.MkdirTemp("", "levee-soak-*")
			if err != nil {
				return fmt.Errorf("create temp dir: %w", err)
			}
			dbPath = filepath.Join(dir, "soak.db")
			if !keepDB {
				// The SQLiteStore will close before this runs.
				defer func() { _ = os.RemoveAll(dir) }()
			}
		}
		sqlite, err := state.NewSQLiteStore(context.Background(), dbPath)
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
	started := time.Now().UTC()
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
		return fmt.Errorf("preload verify failed: err=%v valid=%v failures=%d", err, res != nil && res.Valid, len(res.Failures))
	}

	// -duration is the write-load window, not the whole setup: on PostgreSQL
	// the 2000-row preload alone took ~13s, which previously left only ~6s of
	// the advertised 20s for the measured load.
	if duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, duration)
		defer cancel()
	}

	latencies := make([][]time.Duration, writers)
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
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			seq := 0
			for ctx.Err() == nil {
				seq++
				id := fmt.Sprintf("soak-%02d-%08d", w, seq)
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
	verifyDone := make(chan struct{})
	go func() {
		defer close(verifyDone)
		if verifyEvery <= 0 {
			<-ctx.Done()
			return
		}
		ticker := time.NewTicker(verifyEvery)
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
				if err != nil {
					verifyErrors++
				} else if !res.Valid {
					verifyInvalid++
				}
				vmu.Unlock()
			}
		}
	}()

	wg.Wait()
	<-verifyDone
	loadElapsed := time.Since(loadStart)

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
		Writers:      writers,
		Preload:      preload,
		Engine:       engine,
		Write:        ws,
		Verify:       vs,
		SealFailures: metrics.Default.AuditSealFailures() - sealFailuresBefore,
		DBSizeBytes:  databaseBytes(store, engine, dbPath),
		ErrorSamples: errSamples,
	}
	js, _ := json.MarshalIndent(s, "", "  ")
	fmt.Println(string(js))
	if outPath != "" {
		if err := os.WriteFile(outPath, append(js, '\n'), 0o600); err != nil {
			return fmt.Errorf("write summary: %w", err)
		}
	}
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
