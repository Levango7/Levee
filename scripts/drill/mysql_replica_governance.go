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
	// Expect selects the P1 evaluation scenario. "completed" (default) is the
	// original happy path. "failure" expects ApplyChange to refuse or fail the
	// run and reports the observed outcome in governance-result.json instead of
	// exiting non-zero. "resolution-outage" runs the happy path with the
	// reporter pointed at LEVEE_LAB_REPORT_URL (a closed port), proves the
	// terminal resolution stays pending in the durable outbox, then re-points
	// the reporter at the real OpsMesh and sweeps it.
	Expect    string
	ReportURL string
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

func writeLabResult(cfg labConfig, result map[string]any) error {
	resultRaw, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(cfg.WorkDir, "governance-result.json"), resultRaw, 0o600)
}

func loadLabConfig() (labConfig, error) {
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
		Expect:       env("LEVEE_LAB_EXPECT"),
		ReportURL:    env("LEVEE_LAB_REPORT_URL"),
	}
	if cfg.WorkDir == "" || cfg.Proposal == "" || cfg.Target == "" || cfg.Primary == "" || cfg.AlertID == "" || cfg.OpsURL == "" || cfg.OpsAPIKey == "" || cfg.OpsReadToken == "" {
		return cfg, fmt.Errorf("LEVEE_LAB_WORKDIR/PROPOSAL/TARGET/NEW_PRIMARY/ALERT_ID and OPSMESH_URL/API_KEY/READ_TOKEN are required")
	}
	if cfg.Expect == "" {
		cfg.Expect = "completed"
	}
	switch cfg.Expect {
	case "completed", "failure", "resolution-outage":
	default:
		return cfg, fmt.Errorf("LEVEE_LAB_EXPECT must be completed, failure or resolution-outage, got %q", cfg.Expect)
	}
	if cfg.Expect == "resolution-outage" && cfg.ReportURL == "" {
		return cfg, fmt.Errorf("LEVEE_LAB_REPORT_URL is required for the resolution-outage scenario")
	}
	return cfg, nil
}

// unsetOpsMeshEnv removes the OpsMesh credentials before any workflow code
// runs: child processes executed through the local channel must not inherit
// them. The client keeps the values in memory.
func unsetOpsMeshEnv() {
	for _, name := range []string{"OPSMESH_API_KEY", "OPSMESH_READ_TOKEN"} {
		_ = os.Unsetenv(name)
	}
}

// configureLocalChannel installs the only local execution opt-in in this
// process. This is never installed by `levee serve`, so it cannot become a
// production shell bypass. WrapShell is required for the mysql module, whose
// commands are pipelines (base64 -d <<EOF | mysql ...); the SSH channel gets
// that from its login shell while the local channel never shell-wraps by
// default.
func configureLocalChannel(workDir string) {
	local.SetPolicy(local.Policy{
		RootDir: workDir,
		Programs: map[string]local.ArgPolicy{
			"base64": local.ArgShell,
			"mysql":  local.ArgShell,
			"bash":   local.ArgShell,
		},
		WrapShell: true,
	})
}

func newLabService(ctx context.Context, store *state.SQLiteStore, cfg labConfig) (*grpc.ChangeService, error) {
	if err := store.UpsertTarget(ctx, &state.Target{
		ID: cfg.Target, Hostname: cfg.Target, ChannelType: "local", Status: "active",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		return nil, fmt.Errorf("register target: %w", err)
	}
	engine := wiring.NewEngine(store)
	svc := grpc.NewChangeService(store, engine.Adapter(), approval.NewService(newLabApprovalStore(store)), nil)
	reporterURL := cfg.OpsURL
	if cfg.Expect == "resolution-outage" {
		reporterURL = cfg.ReportURL
	}
	svc.SetOpsMeshReporter(opsmesh.NewOpsMeshClient(opsmesh.OpsMeshClientConfig{
		BaseURL: reporterURL, APIKey: cfg.OpsAPIKey,
	}))
	return svc, nil
}

func createAndApproveChange(ctx context.Context, svc *grpc.ChangeService, cfg labConfig) (*pb.Change, error) {
	raw, err := os.ReadFile(cfg.Proposal)
	if err != nil {
		return nil, fmt.Errorf("read proposal: %w", err)
	}
	proposal, err := aichange.ParseChangeProposalForLEVEE(raw, time.Now().UTC())
	if err != nil {
		return nil, fmt.Errorf("validate proposal: %w", err)
	}
	if proposal.RoutingContext.RiskFloor != "high" {
		return nil, fmt.Errorf("replica switch must have high risk floor")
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
		return nil, fmt.Errorf("create change: %w", err)
	}
	if _, err := svc.PlanChange(ctx, &pb.PlanChangeRequest{ChangeId: created.GetId(), TargetHosts: []string{cfg.Target}}); err != nil {
		return nil, fmt.Errorf("plan change: %w", err)
	}
	// Approve/reject votes are bound to a verified subject; there is no wire
	// credential in this in-process lab, so each reviewer's identity is set
	// explicitly. The two distinct subjects are what the high-tier quorum checks.
	aliceCtx := grpc.ContextWithSubject(ctx, "alice")
	if _, err := svc.ApproveChange(aliceCtx, &pb.ApproveRequest{ChangeId: created.GetId(), Approver: "alice", Comment: "lab review one"}); err != nil {
		return nil, fmt.Errorf("first approval: %w", err)
	}
	bobCtx := grpc.ContextWithSubject(ctx, "bob")
	if _, err := svc.ApproveChange(bobCtx, &pb.ApproveRequest{ChangeId: created.GetId(), Approver: "bob", Comment: "lab review two"}); err != nil {
		return nil, fmt.Errorf("second approval: %w", err)
	}
	return created, nil
}

func stepViewsOf(steps []*state.Step) []map[string]any {
	views := make([]map[string]any, 0, len(steps))
	for _, step := range steps {
		if step == nil {
			continue
		}
		views = append(views, map[string]any{
			"name": step.StepName, "action": step.Action, "host": step.Host, "status": step.Status,
			"exit_code": step.ExitCode, "duration_ms": step.DurationMs,
			"stdout_tail": tailText(step.Stdout, 1000), "stderr_tail": tailText(step.Stderr, 2000),
		})
	}
	return views
}

func baseLabResult(cfg labConfig, run *state.Run, stepViews []map[string]any, applyErr error) map[string]any {
	result := map[string]any{
		"run_id": run.ID, "status": run.Status, "target": cfg.Target, "new_primary": cfg.Primary,
		"alert_id": cfg.AlertID, "expect": cfg.Expect, "steps": stepViews,
	}
	if applyErr != nil {
		result["apply_error"] = applyErr.Error()
	}
	return result
}

func run() error {
	cfg, err := loadLabConfig()
	if err != nil {
		return err
	}
	unsetOpsMeshEnv()
	if err := os.MkdirAll(cfg.WorkDir, 0o700); err != nil {
		return err
	}
	configureLocalChannel(cfg.WorkDir)
	ctx := context.Background()
	store, err := state.NewSQLiteStore(ctx, filepath.Join(cfg.WorkDir, "levee-lab.db"))
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	svc, err := newLabService(ctx, store, cfg)
	if err != nil {
		return err
	}
	created, err := createAndApproveChange(ctx, svc, cfg)
	if err != nil {
		return err
	}
	_, applyErr := svc.ApplyChange(ctx, &pb.ApplyChangeRequest{ChangeId: created.GetId(), MaxConcurrency: 1})
	run, err := store.GetRun(ctx, created.GetId())
	if err != nil {
		return err
	}
	steps, listErr := store.ListSteps(ctx, state.StepFilter{RunID: run.ID, Limit: 100})
	if listErr != nil {
		fmt.Fprintf(os.Stderr, "list steps for run: %v\n", listErr)
	}
	result := baseLabResult(cfg, run, stepViewsOf(steps), applyErr)
	switch cfg.Expect {
	case "failure":
		return finishFailureScenario(ctx, cfg, result, run, applyErr)
	case "resolution-outage":
		return finishOutageScenario(ctx, cfg, svc, store, run, result, applyErr, steps)
	default:
		return finishCompletedScenario(ctx, cfg, run, result, applyErr, steps)
	}
}

func finishFailureScenario(ctx context.Context, cfg labConfig, result map[string]any, run *state.Run, applyErr error) error {
	if applyErr == nil && run.Status == runstatus.StatusCompleted {
		result["outcome"] = "unexpected_completed"
		if werr := writeLabResult(cfg, result); werr != nil {
			return werr
		}
		return fmt.Errorf("expected a refused or failed run, but it completed")
	}
	result["outcome"] = "failed"
	if resolution, rerr := readResolution(ctx, cfg, run.ID); rerr == nil {
		result["resolution_readback"] = resolution
	} else {
		result["resolution_readback_error"] = rerr.Error()
	}
	return writeLabResult(cfg, result)
}

func finishCompletedScenario(ctx context.Context, cfg labConfig, run *state.Run, result map[string]any, applyErr error, steps []*state.Step) error {
	if applyErr != nil {
		return fmt.Errorf("apply change: %w", applyErr)
	}
	if run.Status != runstatus.StatusCompleted {
		logStepsToStderr(steps)
		return fmt.Errorf("run settled as %s", run.Status)
	}
	resolution, err := readResolution(ctx, cfg, run.ID)
	if err != nil {
		return err
	}
	result["resolution_readback"] = resolution
	result["resolution"] = "delivered"
	result["outcome"] = "completed"
	return writeLabResult(cfg, result)
}

func finishOutageScenario(ctx context.Context, cfg labConfig, svc *grpc.ChangeService, store *state.SQLiteStore,
	run *state.Run, result map[string]any, applyErr error, steps []*state.Step,
) error {
	if applyErr != nil {
		return fmt.Errorf("apply change: %w", applyErr)
	}
	if run.Status != runstatus.StatusCompleted {
		logStepsToStderr(steps)
		return fmt.Errorf("run settled as %s", run.Status)
	}
	rec, err := waitForDueResolution(ctx, store, run.ID, 45*time.Second)
	if err != nil {
		return err
	}
	result["outbox_pending_attempts"] = rec.Attempts
	result["outbox_pending_last_error_present"] = strings.TrimSpace(rec.LastError) != ""
	if strings.TrimSpace(rec.LastError) == "" {
		return fmt.Errorf("pending resolution row has no last_error after a failed delivery")
	}
	// Pull the retry clock into the past without faking the backoff constant;
	// the CAS still only moves a pending row.
	changed, err := store.MarkChangeResolutionFailed(ctx, rec.TenantID, rec.IdempotencyKey, rec.LastError, time.Now().UTC().Add(-time.Second))
	if err != nil {
		return fmt.Errorf("force retry clock: %w", err)
	}
	if !changed {
		return fmt.Errorf("pending resolution row did not accept a retry-clock advance")
	}
	// While delivery is failing, OpsMesh must not already hold a resolution for
	// this Change: "alert not cleared pending retry" is only meaningful if the
	// readback is genuinely absent.
	if before, berr := readResolution(ctx, cfg, run.ID); berr == nil && before != nil {
		return fmt.Errorf("resolution was already present in OpsMesh before the sweep; the outage was not real")
	}
	result["opsmesh_before_sweep"] = "not_delivered"
	svc.SetOpsMeshReporter(opsmesh.NewOpsMeshClient(opsmesh.OpsMeshClientConfig{
		BaseURL: cfg.OpsURL, APIKey: cfg.OpsAPIKey,
	}))
	delivered := svc.SweepResolutionOutbox(ctx)
	result["sweep_delivered"] = delivered
	if delivered != 1 {
		return fmt.Errorf("sweep delivered %d rows, want 1", delivered)
	}
	after, err := store.GetChangeResolution(ctx, rec.TenantID, rec.IdempotencyKey)
	if err != nil {
		return fmt.Errorf("read back outbox row: %w", err)
	}
	if after == nil || after.Status != state.OutboxStatusDelivered {
		return fmt.Errorf("outbox row is not delivered after the sweep")
	}
	again := svc.SweepResolutionOutbox(ctx)
	result["second_sweep"] = again
	if again != 0 {
		return fmt.Errorf("second sweep redelivered %d rows; delivered rows must not replay", again)
	}
	resolution, err := readResolution(ctx, cfg, run.ID)
	if err != nil {
		return err
	}
	result["resolution_readback"] = resolution
	result["outcome"] = "outbox_pending_then_delivered"
	result["resolution"] = "delivered"
	return writeLabResult(cfg, result)
}

func logStepsToStderr(steps []*state.Step) {
	for _, step := range steps {
		if step == nil {
			continue
		}
		fmt.Fprintf(os.Stderr, "step %s action=%s host=%s status=%s exit=%v duration_ms=%d\nstdout: %s\nstderr: %s\n",
			step.StepName, step.Action, step.Host, step.Status, step.ExitCode, step.DurationMs,
			tailText(step.Stdout, 2000), tailText(step.Stderr, 2000))
	}
}

// waitForDueResolution waits for the pending row written for runID to become
// due. The outbox applies a 30s first backoff on a failed delivery, so the
// driver observes the real pending row through the store's own due-time query
// instead of reaching around the backoff.
func waitForDueResolution(ctx context.Context, store *state.SQLiteStore, runID string, timeout time.Duration) (*state.ChangeResolutionOutboxRecord, error) {
	deadline := time.Now().Add(timeout)
	for {
		pending, err := store.PendingChangeResolutions(ctx, 100)
		if err != nil {
			return nil, fmt.Errorf("list pending resolutions: %w", err)
		}
		for _, rec := range pending {
			if rec != nil && rec.RunID == runID {
				return rec, nil
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("resolution for run %s never became due in the outbox within %s", runID, timeout)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

type resolutionReadback struct {
	SchemaVersion    string `json:"schema_version"`
	ChangeID         string `json:"change_id"`
	FinalState       string `json:"final_state"`
	AlertResolution  string `json:"alert_resolution"`
	LearningEligible bool   `json:"learning_eligible"`
	Verification     struct {
		Status string `json:"status"`
	} `json:"verification"`
	Rollback struct {
		Status string `json:"status"`
	} `json:"rollback"`
	Audit struct {
		Verified   bool   `json:"verified"`
		RecordHash string `json:"record_hash"`
	} `json:"audit"`
}

// readResolution reads the resolution back from OpsMesh by (alert, change).
// The write side is authenticated by the scoped service key; the read side is
// an operator read and uses the admin token. A 200 alone is not enough: the
// returned change_id must be the run that just completed.
func readResolution(ctx context.Context, cfg labConfig, changeID string) (*resolutionReadback, error) {
	url := strings.TrimRight(cfg.OpsURL, "/") + "/api/v1/alerts/" + url.PathEscape(cfg.AlertID) +
		"/resolution?change_id=" + url.QueryEscape(changeID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.OpsReadToken)
	if cfg.OpsTenant != "" {
		req.Header.Set("X-Tenant-ID", cfg.OpsTenant)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("read resolution: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("resolution readback failed (HTTP %d)", resp.StatusCode)
	}
	var got resolutionReadback
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		return nil, fmt.Errorf("decode resolution: %w", err)
	}
	if got.SchemaVersion != aichange.SchemaVersion {
		return nil, fmt.Errorf("resolution readback is %q, want %q", got.SchemaVersion, aichange.SchemaVersion)
	}
	if got.ChangeID != changeID {
		return nil, fmt.Errorf("resolution readback returned change %q, want %q", got.ChangeID, changeID)
	}
	return &got, nil
}
