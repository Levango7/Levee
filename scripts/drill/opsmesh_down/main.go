// opsmesh_down_resolution.go is a lab-only driver for the OpsMesh-down
// resolution row of JOINT-P0-EXIT. It is not a serve option.
//
// apply: create a real high-approval Change, plan it, approve with two distinct
// subjects, apply it against a local no-op command, and let the terminal
// resolution be enqueued while OpsMesh is unreachable.
//
// sweep: reopen the same SQLite store after OpsMesh returns, install a reporter
// with the new service key, and replay due pending resolutions.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nexus/levee/internal/approval"
	"github.com/nexus/levee/internal/channel/local"
	"github.com/nexus/levee/internal/grpc"
	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/opsmesh"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/state"
	"github.com/nexus/levee/internal/wiring"
)

type labConfig struct {
	Mode        string
	WorkDir     string
	Target      string
	AlertID     string
	ProposalID  string
	OpsURL      string
	OpsAPIKey   string
	SweepWindow time.Duration
}

func env(name string) string { return strings.TrimSpace(os.Getenv(name)) }

func tailText(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return s[len(s)-limit:]
}

func main() {
	cfg := labConfig{
		Mode:        env("LEVEE_LAB_MODE"),
		WorkDir:     env("LEVEE_LAB_WORKDIR"),
		Target:      env("LEVEE_LAB_TARGET"),
		AlertID:     env("LEVEE_LAB_ALERT_ID"),
		ProposalID:  env("LEVEE_LAB_PROPOSAL_ID"),
		OpsURL:      env("OPSMESH_URL"),
		OpsAPIKey:   env("OPSMESH_API_KEY"),
		SweepWindow: 90 * time.Second,
	}
	if raw := env("LEVEE_LAB_SWEEP_TIMEOUT"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			cfg.SweepWindow = d
		}
	}
	if err := run(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "opsmesh-down resolution drill failed: %v\n", err)
		os.Exit(1)
	}
}

func run(cfg labConfig) error {
	if cfg.WorkDir == "" || cfg.Target == "" || cfg.AlertID == "" || cfg.ProposalID == "" || cfg.OpsURL == "" || cfg.OpsAPIKey == "" {
		return fmt.Errorf("LEVEE_LAB_WORKDIR/TARGET/ALERT_ID/PROPOSAL_ID and OPSMESH_URL/API_KEY are required")
	}
	if err := os.MkdirAll(cfg.WorkDir, 0o700); err != nil {
		return err
	}
	// Child workflow commands must not inherit the OpsMesh credential. The
	// reporter keeps it in memory; the environment copy is removed first.
	_ = os.Unsetenv("OPSMESH_API_KEY")
	store, err := state.NewSQLiteStore(context.Background(), filepath.Join(cfg.WorkDir, "levee-lab.db"))
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	reporter := opsmesh.NewOpsMeshClient(opsmesh.OpsMeshClientConfig{
		BaseURL: cfg.OpsURL,
		APIKey:  cfg.OpsAPIKey,
	})
	switch cfg.Mode {
	case "apply":
		return runApply(cfg, store, reporter)
	case "sweep":
		return runSweep(cfg, store, reporter)
	default:
		return fmt.Errorf("LEVEE_LAB_MODE must be apply or sweep, got %q", cfg.Mode)
	}
}

func runApply(cfg labConfig, store *state.SQLiteStore, reporter *opsmesh.OpsMeshClient) error {
	ctx := context.Background()
	// This process is the only local-execution opt-in; serve never installs it.
	local.SetPolicy(local.Policy{
		RootDir: cfg.WorkDir,
		Programs: map[string]local.ArgPolicy{
			"bash": local.ArgShell,
		},
		WrapShell: true,
	})
	if err := store.UpsertTarget(ctx, &state.Target{
		ID: cfg.Target, Hostname: cfg.Target, ChannelType: "local", Status: "active",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		return fmt.Errorf("register target: %w", err)
	}
	engine := wiring.NewEngine(store)
	svc := grpc.NewChangeService(store, engine.Adapter(), approval.NewService(newLabApprovalStore(store)), nil)
	svc.SetOpsMeshReporter(reporter)

	workflow := fmt.Sprintf(`name: opsmesh-down-resolution-drill
version: "1.0"
description: OpsMesh-down resolution outbox drill (local no-op change).
target:
  name: lab
  type: static
  hosts:
    - %s
approval:
  level: high
  approvers: [alice, bob]
steps:
  - name: noop
    action: shell.exec
    args:
      cmd: "bash -c true"
    idempotent: true
    verify:
      cmd:
        run: "bash -c true"
        expect_exit: 0
        timeout: 30s
`, cfg.Target)
	created, err := svc.CreateChange(ctx, &pb.CreateChangeRequest{
		Label:        "opsmesh-down-resolution-drill",
		WorkflowFile: workflow,
		Environment:  "lab",
		Params: map[string]string{
			"alert_id":    cfg.AlertID,
			"proposal_id": cfg.ProposalID,
			"target":      cfg.Target,
		},
	})
	if err != nil {
		return fmt.Errorf("create change: %w", err)
	}
	if _, err := svc.PlanChange(ctx, &pb.PlanChangeRequest{ChangeId: created.GetId(), TargetHosts: []string{cfg.Target}}); err != nil {
		return fmt.Errorf("plan change: %w", err)
	}
	aliceCtx := grpc.ContextWithSubject(ctx, "alice")
	if _, err := svc.ApproveChange(aliceCtx, &pb.ApproveRequest{ChangeId: created.GetId(), Approver: "alice", Comment: "drill review one"}); err != nil {
		return fmt.Errorf("first approval: %w", err)
	}
	bobCtx := grpc.ContextWithSubject(ctx, "bob")
	if _, err := svc.ApproveChange(bobCtx, &pb.ApproveRequest{ChangeId: created.GetId(), Approver: "bob", Comment: "drill review two"}); err != nil {
		return fmt.Errorf("second approval: %w", err)
	}
	if _, err := svc.ApplyChange(ctx, &pb.ApplyChangeRequest{ChangeId: created.GetId(), MaxConcurrency: 1}); err != nil {
		return fmt.Errorf("apply change: %w", err)
	}
	run, err := store.GetRun(ctx, created.GetId())
	if err != nil {
		return err
	}
	if run.Status != runstatus.StatusCompleted {
		steps, listErr := store.ListSteps(ctx, state.StepFilter{RunID: run.ID, Limit: 100})
		if listErr != nil {
			fmt.Fprintf(os.Stderr, "list steps for failed run: %v\n", listErr)
		}
		for _, step := range steps {
			if step == nil {
				continue
			}
			fmt.Fprintf(os.Stderr, "step %s action=%s host=%s status=%s exit=%v duration_ms=%d\nstdout: %s\nstderr: %s\n",
				step.StepName, step.Action, step.Host, step.Status, step.ExitCode, step.DurationMs,
				tailText(step.Stdout, 2000), tailText(step.Stderr, 2000))
		}
		return fmt.Errorf("run settled as %s, want completed", run.Status)
	}
	writeJSON(filepath.Join(cfg.WorkDir, "apply-result.json"), map[string]any{
		"run_id":      run.ID,
		"status":      run.Status,
		"alert_id":    cfg.AlertID,
		"proposal_id": cfg.ProposalID,
		"applied_at":  time.Now().UTC().Format(time.RFC3339Nano),
	})
	return nil
}

func runSweep(cfg labConfig, store *state.SQLiteStore, reporter *opsmesh.OpsMeshClient) error {
	ctx := context.Background()
	svc := grpc.NewChangeService(store, nil, nil, nil)
	svc.SetOpsMeshReporter(reporter)
	started := time.Now().UTC()
	deadline := started.Add(cfg.SweepWindow)
	delivered := 0
	for {
		delivered = svc.SweepResolutionOutbox(ctx)
		if delivered > 0 || time.Now().UTC().After(deadline) {
			break
		}
		time.Sleep(time.Second)
	}
	if delivered == 0 {
		return fmt.Errorf("sweep delivered no resolution within %s", cfg.SweepWindow)
	}
	writeJSON(filepath.Join(cfg.WorkDir, "sweep-result.json"), map[string]any{
		"delivered": delivered,
		"swept_at":  time.Now().UTC().Format(time.RFC3339Nano),
	})
	return nil
}

func writeJSON(path string, value any) {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "marshal %s: %v\n", path, err)
		return
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "write %s: %v\n", path, err)
	}
}
