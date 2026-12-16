package main

// serve_loops.go holds the serve-command background loops: drift
// scheduling (builder, starter, notifier and alert sink), the resolution
// outbox replay, takeover and fencing, dispatch and worker loops, and the
// reachability patrol. Split from cmd_serve.go.

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/nexus/levee/internal/cluster"
	"github.com/nexus/levee/internal/config"
	"github.com/nexus/levee/internal/dispatch"
	"github.com/nexus/levee/internal/drift"
	"github.com/nexus/levee/internal/grpc"
	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/notify"
	"github.com/nexus/levee/internal/state"
	"github.com/nexus/levee/internal/takeover"
)

// buildServeDriftScheduler builds the resident drift scheduler when
// drift.schedule.enabled is set, or returns (nil, nil) for the historical
// posture (drift checked only when a human runs the CLI). Jobs and
// baselines are read from the same disk layout the CLI commands use
// (<dataDir>/drift/{jobs,baselines}), so the two cannot drift apart; a
// scheduler with zero loaded jobs is returned as-is and the caller decides
// (and says) whether an empty schedule is worth a goroutine — it is not.
// notif, when non-nil, becomes the detector's drift-alert notifier (the
// job-level AlertOnDrift switch decides per job whether alerts fire).
func buildServeDriftScheduler(cfg *config.Config, notif notify.Notifier) (*drift.DriftScheduler, error) {
	if !cfg.Drift.Schedule.Enabled {
		return nil, nil
	}
	bm, err := loadBaselinesFromDisk()
	if err != nil {
		return nil, fmt.Errorf("drift scheduler: load baselines: %w", err)
	}
	detector := drift.NewDetector(newLocalFileProber())
	if notif != nil {
		detector.SetNotifier(notif)
	}
	s := drift.NewScheduler(detector, bm)
	if err := loadJobsFromDisk(s); err != nil {
		return nil, fmt.Errorf("drift scheduler: load jobs: %w", err)
	}
	return s, nil
}

// startServeDriftScheduler starts the resident drift scheduler when the config
// enables it and jobs exist, and returns a stop function for the caller to
// defer. A nil stop function means there is nothing to stop. The empty-job
// warning belongs here: an enabled schedule with zero jobs is a property of the
// scheduler's disk state, not a step of the serve flow.
func startServeDriftScheduler(ctx context.Context, cfg *config.Config, notifier notify.Notifier) (func(), error) {
	driftSched, err := buildServeDriftScheduler(cfg, notifier)
	if err != nil {
		return nil, err
	}
	if driftSched == nil {
		return nil, nil
	}
	jobs := driftSched.ListJobs()
	if len(jobs) == 0 {
		log.Warn("drift.schedule is enabled but no job files exist under <dataDir>/drift/jobs; scheduler stays stopped (create jobs with `levee drift schedule add`)")
		return nil, nil
	}
	if err := driftSched.Start(ctx); err != nil {
		return nil, fmt.Errorf("drift scheduler: start: %w", err)
	}
	// Stop reports whether the loop was still running; a shutdown race here
	// would be logged by the scheduler itself, and there is no recovery a
	// failed boot could attempt — the error is deliberately dropped, not
	// swallowed blindly (errcheck-clean).
	log.Info("drift scheduler enabled", "jobs", len(jobs), "notifier", notifier != nil)
	return func() { _ = driftSched.Stop() }, nil
}

// driftNotifier adapts the serving NotificationManager to the single-channel
// notify.Notifier the drift detector expects: every drift alert fans out to
// whatever channels notify.webhook (or future sections) registered, async so
// a slow receiver cannot stall a scheduled run. Nil in, nil out — a
// deployment without notification channels keeps the reports-on-disk-only
// posture, which the boot log states.
func driftNotifier(mgr *notify.NotificationManager) notify.Notifier {
	if mgr == nil {
		return nil
	}
	return &driftAlertSink{mgr: mgr}
}

// driftAlertSink is the adapter half of driftNotifier.
type driftAlertSink struct {
	mgr *notify.NotificationManager
}

func (s *driftAlertSink) Name() string { return "drift-scheduler" }

func (s *driftAlertSink) Send(ctx context.Context, msg notify.Message) error {
	s.mgr.NotifyAsync(ctx, msg)
	return nil
}

// startResolutionOutboxLoop starts the ChangeResolution outbox replay loop
// (LEV-RES-P0-01) when both the interval and the OpsMesh integration allow
// it. The replay loop is the crash-recovery half of the outbox contract:
// rows enqueued by an earlier process are delivered here with backoff, and
// a run's terminal verdict is never rewritten by a delivery outcome.
func startResolutionOutboxLoop(ctx context.Context, changeSvc *grpc.ChangeService, interval time.Duration, opsMeshEnabled bool) {
	if interval <= 0 || !opsMeshEnabled {
		log.Info("resolution outbox sweep loop disabled (--resolution-outbox-interval<=0 or opsmesh.enabled=false)")
		return
	}
	go changeSvc.RunResolutionOutboxLoop(ctx, interval)
	log.Info("resolution outbox sweep loop enabled", "interval", interval)
}

// startTakeoverAndFencing sets up the execution-fencing guard and the
// failover-takeover loop (design-cluster-failover.md) in cluster mode.
// Both are nil in single-node mode. Returns a started takeover loop (or nil
// when the interval disables it) and the execGuard the engine assembly needs.
func startTakeoverAndFencing(takeoverLoop **takeover.Loop, execGuard **cluster.ExecutionGuard,
	clusterMgr *cluster.ClusterManager, store state.Store, nodeID string,
	engineEnabled bool, interval time.Duration, ctx context.Context) error {

	*execGuard = cluster.NewExecutionGuard(pgStoreDB(store))
	if engineEnabled {
		log.Info("execution fencing enabled", "lease_ttl", serveOptClusterExecLeaseTTL)
	}
	if interval > 0 {
		*takeoverLoop = takeover.NewLoop(clusterMgr, *execGuard, store, nodeID, interval)
		if err := (*takeoverLoop).Start(ctx); err != nil {
			return fmt.Errorf("start takeover loop: %w", err)
		}
		log.Info("failover takeover loop enabled (leader-only)",
			"interval", interval, "lease_ttl", serveOptClusterExecLeaseTTL)
	} else {
		log.Info("failover takeover loop disabled (--cluster-takeover-interval<=0); execution fencing remains active")
	}
	return nil
}

// startDispatchAndWorkerLoops wires up the two cluster-dispatch loops
// (design-cluster-dispatch.md): the leader-only dispatch loop that assigns
// approved runs to idle workers, and the per-node worker loop that executes
// the runs assigned to this node. Both require cluster mode and the
// execution engine; when either is disabled the loops are simply not started
// and the single-node apply path is untouched.
func startDispatchAndWorkerLoops(dispatchLoop **dispatch.Loop, workerLoop **dispatch.WorkerLoop,
	clusterMgr *cluster.ClusterManager, store state.Store, changeSvc interface {
		ApplyChange(ctx context.Context, req *pb.ApplyChangeRequest) (*pb.ApplyResponse, error)
		RetryChange(ctx context.Context, req *pb.RetryRequest) (*pb.Change, error)
	}, nodeID string, engineEnabled bool, interval time.Duration, capacity int, claimTimeout time.Duration, ctx context.Context) error {

	if !engineEnabled {
		return nil
	}
	// The sweep is leader-only and dereferences clusterMgr; in single-node mode
	// it is nil, so starting the loop here nil-panics on the first tick.
	if clusterMgr == nil {
		log.Info("cross-node dispatch loops not started: single-node mode (run with --cluster to enable)")
		return nil
	}
	if interval > 0 {
		*dispatchLoop = dispatch.NewLoop(clusterMgr, store, nodeID, interval, capacity, claimTimeout)
		if err := (*dispatchLoop).Start(ctx); err != nil {
			return fmt.Errorf("start dispatch loop: %w", err)
		}
		log.Info("cross-node dispatch loop enabled (leader-only)",
			"interval", interval, "worker_capacity", capacity, "claim_timeout", claimTimeout)
	} else {
		log.Info("cross-node dispatch loop disabled (--cluster-dispatch-interval<=0)")
	}

	*workerLoop = dispatch.NewWorkerLoop(store, &grpcChangeExecutor{svc: changeSvc, store: store}, nodeID, 2*time.Second)
	if err := (*workerLoop).Start(ctx); err != nil {
		return fmt.Errorf("start dispatch worker loop: %w", err)
	}
	log.Info("dispatch worker loop enabled", "node_id", nodeID, "interval", 2*time.Second)
	return nil
}

// runReachabilityPatrol probes every active inventory target on the given
// interval until ctx is cancelled, stamping reachability back into the
// store. Probing is a plain TCP dial to hostname:port — sufficient to
// detect host/SSH-stack liveness without holding channel credentials.
func runReachabilityPatrol(ctx context.Context, store state.Store, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	probeAll := func() {
		targets, err := store.ListTargets(ctx, state.TargetFilter{Status: state.StatusActive})
		if err != nil {
			log.Warn("patrol: list targets failed", "err", err)
			return
		}
		now := time.Now().UTC()
		for _, t := range targets {
			if ctx.Err() != nil {
				return
			}
			addr := net.JoinHostPort(t.Hostname, strconv.Itoa(t.Port))
			conn, dialErr := net.DialTimeout("tcp", addr, 5*time.Second)
			if dialErr == nil {
				_ = conn.Close()
			}
			if err := store.SetTargetReachability(ctx, t.ID, dialErr == nil, now); err != nil {
				log.Warn("patrol: set reachability failed", "target", t.ID, "err", err)
			}
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			probeAll()
		}
	}
}
