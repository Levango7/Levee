// mysql_replica_governance.go is a lab-only driver for the real LEVEE L2
// path. It is deliberately not a serve-mode option: local command execution is
// enabled only in this process, for the isolated replication lab.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	aichange "github.com/nexus/levee/contracts/ai-change/v1"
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
	WorkDir      string
	Proposal     string
	Target       string
	Primary      string
	AlertID      string
	OpsURL       string
	OpsAPIKey    string
	OpsReadToken string
	OpsTenant    string
}

func env(name string) string { return strings.TrimSpace(os.Getenv(name)) }

func tailText(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return s[len(s)-limit:]
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "replica governance lab failed: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	cfg := labConfig{
		WorkDir:      env("LEVEE_LAB_WORKDIR"),
		Proposal:     env("LEVEE_LAB_PROPOSAL"),
		Target:       env("LEVEE_LAB_TARGET"),
		Primary:      env("LEVEE_LAB_NEW_PRIMARY"),
		AlertID:      env("LEVEE_LAB_ALERT_ID"),
		OpsURL:       env("OPSMESH_URL"),
		OpsAPIKey:    env("OPSMESH_API_KEY"),
		OpsReadToken: env("OPSMESH_READ_TOKEN"),
		OpsTenant:    env("OPSMESH_TENANT"),
	}
	if cfg.WorkDir == "" || cfg.Proposal == "" || cfg.Target == "" || cfg.Primary == "" || cfg.AlertID == "" || cfg.OpsURL == "" || cfg.OpsAPIKey == "" || cfg.OpsReadToken == "" {
		return fmt.Errorf("LEVEE_LAB_WORKDIR/PROPOSAL/TARGET/NEW_PRIMARY/ALERT_ID and OPSMESH_URL/API_KEY/READ_TOKEN are required")
	}
	// Child processes (the workflow steps executed through the local channel)
	// must not inherit the OpsMesh credentials. The client keeps them in memory;
	// the environment copy is removed before any workflow code runs.
	for _, name := range []string{"OPSMESH_API_KEY", "OPSMESH_READ_TOKEN"} {
		_ = os.Unsetenv(name)
	}
	if err := os.MkdirAll(cfg.WorkDir, 0o700); err != nil {
		return err
	}
	// The only local execution opt-in in this process. This is never installed
	// by `levee serve`, so it cannot become a production shell bypass.
	// WrapShell is required for the mysql module, whose commands are pipelines
	// (base64 -d <<EOF | mysql ...); the SSH channel gets that from its login
	// shell while the local channel never shell-wraps by default.
	local.SetPolicy(local.Policy{
		RootDir: cfg.WorkDir,
		Programs: map[string]local.ArgPolicy{
			"base64": local.ArgShell,
			"mysql":  local.ArgShell,
			"bash":   local.ArgShell,
		},
		WrapShell: true,
	})
	ctx := context.Background()
	store, err := state.NewSQLiteStore(ctx, filepath.Join(cfg.WorkDir, "levee-lab.db"))
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	if err := store.UpsertTarget(ctx, &state.Target{
		ID: cfg.Target, Hostname: cfg.Target, ChannelType: "local", Status: "active",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		return fmt.Errorf("register target: %w", err)
	}
	engine := wiring.NewEngine(store)
	svc := grpc.NewChangeService(store, engine.Adapter(), approval.NewService(newLabApprovalStore(store)), nil)
	svc.SetOpsMeshReporter(opsmesh.NewOpsMeshClient(opsmesh.OpsMeshClientConfig{
		BaseURL: cfg.OpsURL, APIKey: cfg.OpsAPIKey,
	}))

	raw, err := os.ReadFile(cfg.Proposal)
	if err != nil {
		return fmt.Errorf("read proposal: %w", err)
	}
	proposal, err := aichange.ParseChangeProposalForLEVEE(raw, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("validate proposal: %w", err)
	}
	if proposal.RoutingContext.RiskFloor != "high" {
		return fmt.Errorf("replica switch must have high risk floor")
	}
	created, err := svc.CreateChange(ctx, &pb.CreateChangeRequest{
		Label:        "mysql-replica-switch-lab",
		WorkflowFile: proposal.ProposedChange.WorkflowDraft,
		Environment:  proposal.TargetScope.Environment,
		Params: map[string]string{
			"alert_id": cfg.AlertID, "target": cfg.Target, "proposal_id": proposal.ProposalID,
		},
	})
	if err != nil {
		return fmt.Errorf("create change: %w", err)
	}
	if _, err := svc.PlanChange(ctx, &pb.PlanChangeRequest{ChangeId: created.GetId(), TargetHosts: []string{cfg.Target}}); err != nil {
		return fmt.Errorf("plan change: %w", err)
	}
	// Approve/reject votes are bound to a verified subject; there is no wire
	// credential in this in-process lab, so each reviewer's identity is set
	// explicitly. The two distinct subjects are what the high-tier quorum checks.
	aliceCtx := grpc.ContextWithSubject(ctx, "alice")
	if _, err := svc.ApproveChange(aliceCtx, &pb.ApproveRequest{ChangeId: created.GetId(), Approver: "alice", Comment: "lab review one"}); err != nil {
		return fmt.Errorf("first approval: %w", err)
	}
	bobCtx := grpc.ContextWithSubject(ctx, "bob")
	if _, err := svc.ApproveChange(bobCtx, &pb.ApproveRequest{ChangeId: created.GetId(), Approver: "bob", Comment: "lab review two"}); err != nil {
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
		return fmt.Errorf("run settled as %s", run.Status)
	}
	if err := checkResolution(ctx, cfg, created.GetId()); err != nil {
		return err
	}
	result := map[string]any{
		"run_id": run.ID, "status": run.Status, "target": cfg.Target, "new_primary": cfg.Primary,
		"alert_id": cfg.AlertID, "resolution": "delivered",
	}
	resultRaw, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(cfg.WorkDir, "governance-result.json"), resultRaw, 0o600)
}

// checkResolution reads the resolution back from OpsMesh by (alert, change).
// The write side is authenticated by the scoped service key; the read side is
// an operator read and uses the admin token. A 200 alone is not enough: the
// returned change_id must be the run that just completed.
func checkResolution(ctx context.Context, cfg labConfig, changeID string) error {
	url := strings.TrimRight(cfg.OpsURL, "/") + "/api/v1/alerts/" + url.PathEscape(cfg.AlertID) +
		"/resolution?change_id=" + url.QueryEscape(changeID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.OpsReadToken)
	if cfg.OpsTenant != "" {
		req.Header.Set("X-Tenant-ID", cfg.OpsTenant)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("read resolution: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("resolution readback failed (HTTP %d)", resp.StatusCode)
	}
	var got struct {
		SchemaVersion string `json:"schema_version"`
		ChangeID      string `json:"change_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		return fmt.Errorf("decode resolution: %w", err)
	}
	if got.SchemaVersion != aichange.SchemaVersion {
		return fmt.Errorf("resolution readback is %q, want %q", got.SchemaVersion, aichange.SchemaVersion)
	}
	if got.ChangeID != changeID {
		return fmt.Errorf("resolution readback returned change %q, want %q", got.ChangeID, changeID)
	}
	return nil
}
