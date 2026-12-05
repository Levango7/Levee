package main

import (
	"context"
	"encoding/csv"

	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	"github.com/nexus/levee/internal/audit"
	"github.com/nexus/levee/internal/grpc/pb"
	"github.com/nexus/levee/internal/state"
)

// Audit command option variables.
var (
	auditVerifyOptRunID  string
	auditExportOptRunID  string
	auditExportOptFormat string
	auditListOptRunID    string
	auditShowOptTraceID  string
)

func init() {
	RegisterCommand(newAuditCmd())
}

// newAuditCmd builds the `levee audit` sub-command with its children.
func newAuditCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "audit",
		Short: "Audit verification and export",
		Long: "Verify hash chain integrity, export audit traces, and " +
			"query trace records for change runs.",
	}

	cmd.AddCommand(newAuditVerifyCmd())
	cmd.AddCommand(newAuditExportCmd())
	cmd.AddCommand(newAuditListCmd())
	cmd.AddCommand(newAuditShowCmd())
	cmd.AddCommand(newAuditReportCmd())

	return cmd
}

// newAuditVerifyCmd builds the `levee audit verify <run-id>` sub-command.
func newAuditVerifyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "verify <run-id>",
		Short: "Verify hash chain integrity for a run",
		Long: "Verify the hash chain integrity of all trace records " +
			"for the given run. Exit code 6 indicates verification failure.",
		Args: cobra.ExactArgs(1),
		RunE: runAuditVerify,
	}
	return cmd
}

// newAuditExportCmd builds the `levee audit export <run-id>` sub-command.
func newAuditExportCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "export <run-id>",
		Short: "Export audit traces for a run",
		Long:  "Export all trace records for the given run as JSON or CSV.",
		Args:  cobra.ExactArgs(1),
		RunE:  runAuditExport,
	}
	cmd.Flags().StringVar(&auditExportOptFormat, "format", "json", "Export format: json or csv")
	return cmd
}

// newAuditListCmd builds the `levee audit list <run-id>` sub-command.
func newAuditListCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list <run-id>",
		Short: "List all traces for a run",
		Long:  "List all trace records for the given run.",
		Args:  cobra.ExactArgs(1),
		RunE:  runAuditList,
	}
	return cmd
}

// newAuditShowCmd builds the `levee audit show <trace-id>` sub-command.
func newAuditShowCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "show <trace-id>",
		Short: "Show details of a single trace record",
		Long:  "Display the full details of a single audit trace record.",
		Args:  cobra.ExactArgs(1),
		RunE:  runAuditShow,
	}
	return cmd
}

// runAuditVerify executes the `levee audit verify <run-id>` command.
func runAuditVerify(cmd *cobra.Command, args []string) error {
	auditVerifyOptRunID = args[0]
	ctx := context.Background()

	mode, err := resolveServiceMode()
	if err != nil {
		return err
	}

	var result *audit.VerifyResult
	if mode == modeRemote {
		result, err = verifyAuditRemote(ctx)
	} else {
		result, err = verifyAuditLocal(ctx)
	}
	if err != nil {
		return err
	}
	return renderAuditVerify(result)
}

// verifyAuditLocal verifies the run's trace chain in the local store.
func verifyAuditLocal(ctx context.Context) (*audit.VerifyResult, error) {
	store, err := openStore(ctx)
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = store.Close() }()

	verifier, err := audit.NewChainVerifier(store)
	if err != nil {
		return nil, fmt.Errorf("create chain verifier: %w", err)
	}

	result, err := verifier.Verify(ctx, auditVerifyOptRunID)
	if err != nil {
		return nil, fmt.Errorf("verify chain: %w", err)
	}
	return result, nil
}

// verifyAuditRemote asks the server to verify the run's chain.
//
// The response now carries every tampered record (pb.RunVerification.failures),
// so the result rebuilt here is the same audit.VerifyResult the local path
// produces: same four JSON fields, same human rows, same exit=6 path below.
func verifyAuditRemote(ctx context.Context) (*audit.VerifyResult, error) {
	f, err := newServiceFactory(modeRemote, optServer, optAPIToken)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	svc, err := f.GetAuditService()
	if err != nil {
		return nil, err
	}

	resp, err := svc.VerifyHashChain(ctx, &pb.VerifyHashChainRequest{RunId: auditVerifyOptRunID})
	if err != nil {
		return nil, fmt.Errorf("verify chain: %w", err)
	}
	// The server skips runs that have no traces — that is how "verify
	// everything" walks a deployment. For a NAMED run the local verifier
	// refuses with ErrNoTraces, and "0 records, valid" would announce an
	// intact chain that does not exist.
	if len(resp.GetRuns()) == 0 {
		return nil, fmt.Errorf("verify chain: %w", audit.ErrNoTraces)
	}
	rv := resp.GetRuns()[0]

	var failures []audit.ChainFailure
	for _, f := range rv.GetFailures() {
		failures = append(failures, audit.ChainFailure{
			TraceID:      f.GetTraceId(),
			Index:        int(f.GetIndex()),
			Expected:     f.GetExpected(),
			Actual:       f.GetActual(),
			PrevExpected: f.GetPrevExpected(),
			PrevActual:   f.GetPrevActual(),
			Type:         audit.FailureType(f.GetType()),
		})
	}
	return &audit.VerifyResult{
		RunID:    rv.GetRunId(),
		Valid:    rv.GetValid(),
		Count:    int(rv.GetEntriesVerified()),
		Failures: failures,
	}, nil
}

// renderAuditVerify prints the result and raises the exit=6 error on tamper.
// Both modes go through here so the JSON envelope, the human rows and the
// failure exit code cannot drift apart.
func renderAuditVerify(result *audit.VerifyResult) error {
	failures := result.Failures
	if failures == nil {
		failures = []audit.ChainFailure{}
	}
	output := map[string]any{
		"run_id":   result.RunID,
		"valid":    result.Valid,
		"count":    result.Count,
		"failures": failures,
	}

	if !result.Valid {
		if optJSON {
			_ = PrintJSON(os.Stdout, map[string]any{
				"data":  output,
				"meta":  nil,
				"error": map[string]any{"code": 6, "message": "chain verification failed"},
			})
		} else {
			printAuditVerifyHuman(os.Stdout, output)
			fmt.Fprintln(os.Stderr, "ERROR: hash chain verification failed")
		}
		return fmt.Errorf("chain verification failed for run %q: %d of %d records tampered [exit=6]",
			result.RunID, len(result.Failures), result.Count)
	}

	if optJSON {
		return PrintJSON(os.Stdout, map[string]any{
			"data":  output,
			"meta":  nil,
			"error": nil,
		})
	}

	if optQuiet {
		fmt.Fprintln(os.Stdout, result.RunID)
		return nil
	}

	printAuditVerifyHuman(os.Stdout, output)
	return nil
}

// runAuditExport executes the `levee audit export <run-id>` command.
// pickExportFormat implements the D-11 priority: an explicit CLI flag wins,
// otherwise the config value is used, otherwise the flag default. Pure so it
// can be unit-tested without file IO.
func pickExportFormat(flagChanged bool, flagValue, configValue string) string {
	if flagChanged {
		return flagValue
	}
	if configValue != "" {
		return configValue
	}
	return flagValue
}

// resolveExportFormat implements D-11: audit.export_format config is honored
// when --format is not explicitly passed; the CLI flag (explicit operator
// intent) always wins. Config load failure falls back to the flag default.
func resolveExportFormat(cmd *cobra.Command) string {
	configValue := ""
	if cfg, err := loadConfig(); err == nil {
		configValue = cfg.Audit.ExportFormat
	}
	return pickExportFormat(cmd.Flags().Changed("format"), auditExportOptFormat, configValue)
}

func runAuditExport(cmd *cobra.Command, args []string) error {
	auditExportOptRunID = args[0]
	ctx := context.Background()

	mode, err := resolveServiceMode()
	if err != nil {
		return err
	}
	traces, err := fetchTraces(ctx, mode, auditExportOptRunID)
	if err != nil {
		return err
	}

	format := resolveExportFormat(cmd)
	switch strings.ToLower(format) {
	case "csv":
		return exportTracesCSV(os.Stdout, traces)
	default:
		return exportTracesJSON(os.Stdout, traces)
	}
}

// runAuditList executes the `levee audit list <run-id>` command.
func runAuditList(cmd *cobra.Command, args []string) error {
	auditListOptRunID = args[0]
	ctx := context.Background()

	mode, err := resolveServiceMode()
	if err != nil {
		return err
	}
	traces, err := fetchTraces(ctx, mode, auditListOptRunID)
	if err != nil {
		return err
	}

	rows := make([]map[string]any, 0, len(traces))
	for _, t := range traces {
		rows = append(rows, map[string]any{
			"id":        t.ID,
			"event":     t.Event,
			"actor":     t.Actor,
			"timestamp": t.Timestamp,
		})
	}

	if optJSON {
		return PrintJSON(os.Stdout, map[string]any{
			"data":  rows,
			"meta":  nil,
			"error": nil,
		})
	}

	if optQuiet {
		for _, t := range traces {
			fmt.Fprintln(os.Stdout, t.ID)
		}
		return nil
	}

	printAuditListHuman(os.Stdout, rows)
	return nil
}

// fetchTraces returns a run's trace rows in the mode the operator asked for.
// Both modes hand back []*state.Trace, so the JSON / quiet / human branches
// above are shared and cannot drift apart per mode.
func fetchTraces(ctx context.Context, mode serviceMode, runID string) ([]*state.Trace, error) {
	if mode != modeRemote {
		return listTracesLocal(ctx, runID)
	}
	return listTracesRemote(ctx, runID)
}

// listTracesLocal reads the run's rows straight from the store.
func listTracesLocal(ctx context.Context, runID string) ([]*state.Trace, error) {
	store, err := openStore(ctx)
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = store.Close() }()

	traces, err := store.ListTraces(ctx, state.TraceFilter{RunID: runID})
	if err != nil {
		return nil, fmt.Errorf("list traces: %w", err)
	}
	return traces, nil
}

// auditTracesPageSize is the server's maximum wire page. The CLI keeps pulling
// until the server stops issuing a token, because locally these are whole-run
// commands — a page boundary must not decide how many rows the operator sees.
const auditTracesPageSize = 1000

// listTracesRemote asks the server for the run's rows.
func listTracesRemote(ctx context.Context, runID string) ([]*state.Trace, error) {
	f, err := newServiceFactory(modeRemote, optServer, optAPIToken)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	svc, err := f.GetAuditService()
	if err != nil {
		return nil, err
	}
	return listAllRemoteTraces(ctx, svc, runID, auditTracesPageSize)
}

// listAllRemoteTraces walks every page of the run's traces.
//
// The row order is the store's (timestamp, id) on both sides, so the rebuilt
// slice is the same sequence the local path returns — not merely the same set.
func listAllRemoteTraces(ctx context.Context, svc auditServiceAdapter, runID string, pageSize int32) ([]*state.Trace, error) {
	var traces []*state.Trace
	token := ""
	for {
		resp, err := svc.ListAuditTraces(ctx, &pb.ListAuditTracesRequest{
			RunIds:    []string{runID},
			PageSize:  pageSize,
			PageToken: token,
		})
		if err != nil {
			return nil, fmt.Errorf("list traces: %w", err)
		}
		for _, e := range resp.GetEntries() {
			traces = append(traces, traceFromPB(e))
		}
		token = resp.GetNextPageToken()
		if token == "" {
			break
		}
	}
	return traces, nil
}

// traceFromPB rebuilds a stored trace row from its wire entry.
//
// Detail comes from stored_detail rather than field detail, which is a human
// projection ("error: …" or the recorder's metadata). The CLI prints the stored
// bytes — they are what the hash chain covers — so projecting them here would
// make `audit export` disagree with the ledger it is exporting.
//
// The timestamp is rebuilt from seconds plus their nanosecond remainder, for the
// same reason: the recorder stamps rows with time.Now() and the store keeps the
// fraction, so seconds alone would print a timestamp no row ever had.
func traceFromPB(e *pb.TraceEntry) *state.Trace {
	return &state.Trace{
		ID:        e.GetId(),
		RunID:     e.GetRunId(),
		Event:     e.GetAction(),
		Actor:     e.GetActor(),
		Detail:    e.GetStoredDetail(),
		PrevHash:  e.GetPrevHash(),
		CurrHash:  e.GetCurrHash(),
		Timestamp: time.Unix(e.GetTimestamp(), int64(e.GetTimestampNanos())).UTC(),
		TenantID:  e.GetTenantId(),
	}
}

// fetchTrace returns one trace row in the mode the operator asked for. Both
// modes hand back *state.Trace, so the JSON / quiet / human branches of
// `audit show` are shared and cannot drift apart per mode.
func fetchTrace(ctx context.Context, mode serviceMode, traceID string) (*state.Trace, error) {
	if mode != modeRemote {
		return getTraceLocal(ctx, traceID)
	}
	return getTraceRemote(ctx, traceID)
}

// getTraceLocal reads the row straight from the store.
func getTraceLocal(ctx context.Context, traceID string) (*state.Trace, error) {
	store, err := openStore(ctx)
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = store.Close() }()

	trace, err := store.GetTrace(ctx, traceID)
	if err != nil {
		return nil, fmt.Errorf("get trace: %w", err)
	}
	if trace == nil {
		return nil, fmt.Errorf("trace %q not found", traceID)
	}
	return trace, nil
}

// getTraceRemote asks the server for the row by its own id.
func getTraceRemote(ctx context.Context, traceID string) (*state.Trace, error) {
	f, err := newServiceFactory(modeRemote, optServer, optAPIToken)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	svc, err := f.GetAuditService()
	if err != nil {
		return nil, err
	}

	entry, err := svc.GetAuditTrace(ctx, &pb.GetAuditTraceRequest{TraceId: traceID})
	if err != nil {
		// A missing row must read the same in both modes; the local path says
		// `trace "x" not found`, not an rpc error (see templateShowRemote).
		if grpcstatus.Code(err) == codes.NotFound {
			return nil, fmt.Errorf("trace %q not found", traceID)
		}
		return nil, err
	}
	return traceFromPB(entry), nil
}

// runAuditShow executes the `levee audit show <trace-id>` command.
func runAuditShow(cmd *cobra.Command, args []string) error {
	auditShowOptTraceID = args[0]
	ctx := context.Background()

	mode, err := resolveServiceMode()
	if err != nil {
		return err
	}
	trace, err := fetchTrace(ctx, mode, auditShowOptTraceID)
	if err != nil {
		return err
	}

	if optJSON {
		return PrintJSON(os.Stdout, map[string]any{
			"data":  trace,
			"meta":  nil,
			"error": nil,
		})
	}

	if optQuiet {
		fmt.Fprintln(os.Stdout, trace.ID)
		return nil
	}

	printAuditShowHuman(os.Stdout, trace)
	return nil
}

// exportTracesJSON exports traces as a JSON document.
func exportTracesJSON(w io.Writer, traces []*state.Trace) error {
	if traces == nil {
		traces = []*state.Trace{}
	}
	output := map[string]any{
		"data":  traces,
		"meta":  nil,
		"error": nil,
	}
	return PrintJSON(w, output)
}

// exportTracesCSV exports traces as CSV.
func exportTracesCSV(w io.Writer, traces []*state.Trace) error {
	cw := csv.NewWriter(w)

	header := []string{"id", "run_id", "event", "actor", "detail", "prev_hash", "curr_hash", "timestamp"}
	if err := cw.Write(header); err != nil {
		return fmt.Errorf("write csv header: %w", err)
	}

	for _, t := range traces {
		record := []string{
			t.ID,
			t.RunID,
			t.Event,
			t.Actor,
			t.Detail,
			t.PrevHash,
			t.CurrHash,
			t.Timestamp.Format("2006-01-02T15:04:05Z"),
		}
		if err := cw.Write(record); err != nil {
			return fmt.Errorf("write csv record: %w", err)
		}
	}

	// csv.Writer buffers writes: Flush has no return value, and the first
	// underlying write error is only observable through Error(). Without this
	// check a full disk or a closed pipe would still exit 0 and leave a
	// truncated export behind — the exact "fake success" this CLI avoids.
	cw.Flush()
	if err := cw.Error(); err != nil {
		return fmt.Errorf("flush csv export: %w", err)
	}
	return nil
}

// printAuditVerifyHuman renders the audit verify output.
func printAuditVerifyHuman(w io.Writer, output map[string]any) {
	fmt.Fprintf(w, "Run: %v\n", output["run_id"])
	fmt.Fprintf(w, "  Valid: %v\n", output["valid"])
	fmt.Fprintf(w, "  Records checked: %v\n", output["count"])
	if failures, ok := output["failures"].([]audit.ChainFailure); ok && len(failures) > 0 {
		fmt.Fprintf(w, "  Failures (%d):\n", len(failures))
		for _, f := range failures {
			fmt.Fprintf(w, "    trace=%s  index=%d  type=%s\n", f.TraceID, f.Index, f.Type)
		}
	}
}

// printAuditListHuman renders the audit list output.
func printAuditListHuman(w io.Writer, rows []map[string]any) {
	if len(rows) == 0 {
		fmt.Fprintln(w, "No traces found.")
		return
	}
	fmt.Fprintf(w, "%-36s %-20s %-16s %s\n", "ID", "EVENT", "ACTOR", "TIMESTAMP")
	for _, row := range rows {
		id, _ := row["id"].(string)
		event, _ := row["event"].(string)
		actor, _ := row["actor"].(string)
		timestamp := fmt.Sprintf("%v", row["timestamp"])
		fmt.Fprintf(w, "%-36s %-20s %-16s %s\n", id, event, actor, timestamp)
	}
}

// printAuditShowHuman renders the audit show output.
func printAuditShowHuman(w io.Writer, trace *state.Trace) {
	fmt.Fprintf(w, "Trace: %s\n", trace.ID)
	fmt.Fprintf(w, "  Run ID:   %s\n", trace.RunID)
	fmt.Fprintf(w, "  Event:    %s\n", trace.Event)
	fmt.Fprintf(w, "  Actor:    %s\n", trace.Actor)
	fmt.Fprintf(w, "  Detail:   %s\n", trace.Detail)
	fmt.Fprintf(w, "  PrevHash: %s\n", trace.PrevHash)
	fmt.Fprintf(w, "  CurrHash: %s\n", trace.CurrHash)
	fmt.Fprintf(w, "  Timestamp: %s\n", trace.Timestamp.Format("2006-01-02T15:04:05Z"))
}
