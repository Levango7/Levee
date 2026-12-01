package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/nexus/levee/internal/audit"
	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/runstatus"
	"github.com/nexus/levee/internal/state"
	"github.com/nexus/levee/internal/tenant"
)

// Tenant command option variables. Prefixed with "tenant" to avoid
// collisions with other command packages in the same main package.
var (
	tenantCreateOptName       string
	tenantCreateOptDisplay    string
	tenantCreateOptMaxTargets int
	tenantCreateOptMaxChanges int
	tenantCreateOptMaxStorage int
	tenantCreateOptMaxAPIRate int

	tenantQuotaOptMaxTargets int
	tenantQuotaOptMaxChanges int
	tenantQuotaOptMaxStorage int
	tenantQuotaOptMaxAPIRate int

	tenantListOptStatus    string
	tenantSuspendOptReason string
	tenantPurgeOptYes      bool
)

func init() {
	RegisterCommand(newTenantCmd())
}

// newTenantCmd builds the `levee tenant` sub-command with its children.
func newTenantCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "tenant",
		Short: "Manage tenants",
		Long: "Manage tenants in the LEVEE multi-tenant system. " +
			"Tenants provide data isolation, resource quotas and " +
			"namespace scoping for change runs.",
	}

	cmd.AddCommand(newTenantCreateCmd())
	cmd.AddCommand(newTenantListCmd())
	cmd.AddCommand(newTenantShowCmd())
	cmd.AddCommand(newTenantSuspendCmd())
	cmd.AddCommand(newTenantResumeCmd())
	cmd.AddCommand(newTenantDeleteCmd())
	cmd.AddCommand(newTenantPurgeCmd())
	cmd.AddCommand(newTenantQuotaCmd())
	cmd.AddCommand(newTenantUsageCmd())

	return cmd
}

// newTenantCreateCmd builds the `levee tenant create` sub-command.
func newTenantCreateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a new tenant",
		Long: "Create a new tenant with the given name, display name and " +
			"resource quotas. The name must be unique and match the " +
			"DNS-1123 label convention (lowercase alphanumerics and hyphens).",
		Args: cobra.NoArgs,
		RunE: runTenantCreate,
	}
	cmd.Flags().StringVar(&tenantCreateOptName, "name", "", "Tenant name (required, DNS-1123 label)")
	cmd.Flags().StringVar(&tenantCreateOptDisplay, "display", "", "Display name")
	cmd.Flags().IntVar(&tenantCreateOptMaxTargets, "max-targets", 0, "Max target hosts (0 = unlimited)")
	cmd.Flags().IntVar(&tenantCreateOptMaxChanges, "max-changes", 0, "Max concurrent changes (0 = unlimited)")
	cmd.Flags().IntVar(&tenantCreateOptMaxStorage, "max-storage", 0, "Max storage MB (0 = unlimited)")
	cmd.Flags().IntVar(&tenantCreateOptMaxAPIRate, "max-api-rate", 0, "Max API requests per minute (0 = unlimited)")
	_ = cmd.MarkFlagRequired("name")
	return cmd
}

// newTenantListCmd builds the `levee tenant list` sub-command.
func newTenantListCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List all tenants",
		Long: "List all tenants registered in the LEVEE system, including soft-deleted ones. " +
			"Use --status to restrict the output to one lifecycle state.",
		Args: cobra.NoArgs,
		RunE: runTenantList,
	}
	cmd.Flags().StringVar(&tenantListOptStatus, "status", "",
		"Filter by status: "+strings.Join(tenant.TenantStatusValues(), " | ")+" (empty = all)")
	return cmd
}

// newTenantShowCmd builds the `levee tenant show <tenant-id>` sub-command.
func newTenantShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show <tenant-id>",
		Short: "Show tenant details",
		Long:  "Show detailed information about a tenant, including its current quota and usage.",
		Args:  cobra.ExactArgs(1),
		RunE:  runTenantShow,
	}
}

// newTenantSuspendCmd builds the `levee tenant suspend <tenant-id>` sub-command.
func newTenantSuspendCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "suspend <tenant-id>",
		Short: "Suspend a tenant",
		Long:  "Suspend a tenant so that it cannot perform any actions. Use `resume` to reverse.",
		Args:  cobra.ExactArgs(1),
		RunE:  runTenantSuspend,
	}
	cmd.Flags().StringVar(&tenantSuspendOptReason, "reason", "",
		"Why the tenant is being suspended; recorded on the tenant and cleared by resume")
	return cmd
}

// newTenantResumeCmd builds the `levee tenant resume <tenant-id>` sub-command.
func newTenantResumeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "resume <tenant-id>",
		Short: "Resume a suspended tenant",
		Long:  "Resume a previously suspended tenant so that it can perform actions again.",
		Args:  cobra.ExactArgs(1),
		RunE:  runTenantResume,
	}
}

// newTenantDeleteCmd builds the `levee tenant delete <tenant-id>` sub-command.
func newTenantDeleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "delete <tenant-id>",
		Short: "Delete a tenant (soft delete)",
		Long: "Soft-delete a tenant. The tenant record is retained for " +
			"audit purposes but all operations are rejected. The " +
			"tenant name is released and can be reused.",
		Args: cobra.ExactArgs(1),
		RunE: runTenantDelete,
	}
}

// newTenantPurgeCmd builds the `levee tenant purge <tenant-id>` sub-command.
//
// Purge is a separate verb rather than a flag on `delete`, for two reasons. The
// first is that `delete` is soft and reversible-by-design in its own terms: the
// record stays, the name is released, the quota is freed. Bolting an irreversible
// deletion onto it would make the existing command's blast radius depend on a
// flag nobody reads. The second is timing — a tenant deleted months ago can be
// purged today, which a delete-time flag cannot express.
func newTenantPurgeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "purge <tenant-id>",
		Short: "Delete a deleted tenant's removable rows",
		Long: "Permanently delete the data of a tenant that has already been soft-deleted:\n" +
			"  - its TERMINAL change runs that never produced an execution trace, together with\n" +
			"    the batches and steps that cascade with them and their approval records;\n" +
			"  - their dispatch assignment rows.\n\n" +
			"Everything else is KEPT and reported: runs that have trace evidence cannot be\n" +
			"deleted at all (trace and audit are append-only — the WORM triggers abort the\n" +
			"delete and roll the whole statement back), and non-terminal runs are left alone\n" +
			"because an in-flight or paused change under a deleted tenant is an incident to\n" +
			"settle, not data to vacuum.\n\n" +
			"Irreversible. Requires --yes in non-interactive mode.",
		Args: cobra.ExactArgs(1),
		RunE: runTenantPurge,
	}
	cmd.Flags().BoolVar(&tenantPurgeOptYes, "yes", false,
		"跳过交互确认（脚本 / 非交互模式必须提供）")
	return cmd
}

// newTenantQuotaCmd builds the `levee tenant quota <tenant-id>` sub-command.
func newTenantQuotaCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "quota <tenant-id>",
		Short: "Update tenant quotas",
		Long: "Update one or more quota limits for a tenant. Only the " +
			"flags that are set are applied; unspecified flags keep " +
			"their current value.",
		Args: cobra.ExactArgs(1),
		RunE: runTenantQuota,
	}
	cmd.Flags().IntVar(&tenantQuotaOptMaxTargets, "max-targets", 0, "Max target hosts (0 = unlimited)")
	cmd.Flags().IntVar(&tenantQuotaOptMaxChanges, "max-changes", 0, "Max concurrent changes (0 = unlimited)")
	cmd.Flags().IntVar(&tenantQuotaOptMaxStorage, "max-storage", 0, "Max storage MB (0 = unlimited)")
	cmd.Flags().IntVar(&tenantQuotaOptMaxAPIRate, "max-api-rate", 0, "Max API requests per minute (0 = unlimited)")
	return cmd
}

// newTenantUsageCmd builds the `levee tenant usage <tenant-id>` sub-command.
func newTenantUsageCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "usage <tenant-id>",
		Short: "Show tenant resource usage",
		Long:  "Show the current resource usage for a tenant against its configured quotas.",
		Args:  cobra.ExactArgs(1),
		RunE:  runTenantUsage,
	}
}

// --- Tenant registry persistence -------------------------------------------

// tenantRegistry is the on-disk representation of the tenant list. It is
// stored as a YAML file alongside the permission matrix configuration.
type tenantRegistry struct {
	Tenants []tenantRecord `yaml:"tenants" json:"tenants"`
}

// tenantRecord is the persisted form of a tenant plus its quota. It
// captures the fields needed to reconstruct a Tenant and Quota on load.
type tenantRecord struct {
	ID                   string            `yaml:"id" json:"id"`
	Name                 string            `yaml:"name" json:"name"`
	DisplayName          string            `yaml:"display_name" json:"display_name"`
	Namespace            string            `yaml:"namespace" json:"namespace"`
	Status               string            `yaml:"status" json:"status"`
	SuspendReason        string            `yaml:"suspend_reason,omitempty" json:"suspend_reason,omitempty"`
	CreatedAt            time.Time         `yaml:"created_at" json:"created_at"`
	UpdatedAt            time.Time         `yaml:"updated_at" json:"updated_at"`
	Labels               map[string]string `yaml:"labels,omitempty" json:"labels,omitempty"`
	MaxTargets           int               `yaml:"max_targets" json:"max_targets"`
	MaxConcurrentChanges int               `yaml:"max_concurrent_changes" json:"max_concurrent_changes"`
	MaxStorageMB         int               `yaml:"max_storage_mb" json:"max_storage_mb"`
	MaxAPIRatePerMin     int               `yaml:"max_api_rate_per_min" json:"max_api_rate_per_min"`
}

// tenantsFilePath returns the path to the tenant registry YAML file.
// It is derived from the LEVEE data directory: <dataDir>/tenants.yaml.
func tenantsFilePath(dataDir string) string {
	return filepath.Join(dataDir, "tenants.yaml")
}

// loadTenantRegistry reads the tenant registry from the YAML file at
// path. If the file does not exist, an empty registry is returned.
func loadTenantRegistry(path string) (*tenantRegistry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &tenantRegistry{}, nil
		}
		return nil, fmt.Errorf("read tenant registry: %w", err)
	}
	var reg tenantRegistry
	if err := yaml.Unmarshal(data, &reg); err != nil {
		return nil, fmt.Errorf("unmarshal tenant registry: %w", err)
	}
	return &reg, nil
}

// saveTenantRegistry writes the tenant registry to the YAML file at
// path. The parent directory is created if it does not exist.
func saveTenantRegistry(path string, reg *tenantRegistry) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create tenant registry dir: %w", err)
	}
	data, err := yaml.Marshal(reg)
	if err != nil {
		return fmt.Errorf("marshal tenant registry: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".tenants-*.yaml")
	if err != nil {
		return fmt.Errorf("create tenant registry temp file: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod tenant registry temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write tenant registry: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync tenant registry: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close tenant registry: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace tenant registry: %w", err)
	}
	return nil
}

// registryToManager loads a tenant registry from disk and populates a
// TenantManager with all tenants and their quotas. Tenants marked as
// deleted are still loaded so that historical lookups continue to work.
func registryToManager(reg *tenantRegistry) (*tenant.TenantManager, error) {
	tm := tenant.NewTenantManager()
	for _, rec := range reg.Tenants {
		status, err := tenant.ParseTenantStatus(rec.Status)
		if err != nil {
			return nil, fmt.Errorf("tenant %s: %w", rec.ID, err)
		}
		ns := rec.Namespace
		if ns == "" {
			ns = tenant.NamespaceFor(rec.Name)
		}
		t := &tenant.Tenant{
			ID:            rec.ID,
			Name:          rec.Name,
			DisplayName:   rec.DisplayName,
			Namespace:     ns,
			Status:        status,
			SuspendReason: rec.SuspendReason,
			CreatedAt:     rec.CreatedAt,
			UpdatedAt:     rec.UpdatedAt,
			Labels:        rec.Labels,
		}
		// Restore, not Create: Create mints a new ID and registers the quota
		// under it, so the printed ID would resolve to nothing on the next
		// invocation and quotas would read back empty.
		if err := tm.Restore(t, tenant.Quota{
			MaxTargets:           rec.MaxTargets,
			MaxConcurrentChanges: rec.MaxConcurrentChanges,
			MaxStorageMB:         rec.MaxStorageMB,
			MaxAPIRatePerMin:     rec.MaxAPIRatePerMin,
		}); err != nil {
			// A record that cannot be restored means two entries claim the same
			// ID or a live name — only possible in a hand-edited or corrupted
			// registry. Skip it and say so: the previous load path dropped the
			// record silently, and failing the whole load would take every
			// tenant command down over one bad line.
			log.Warn("tenant registry: skipping unrestorable record",
				"tenant_id", rec.ID, "name", rec.Name, "err", err)
			continue
		}
	}
	return tm, nil
}

// managerToRegistry serialises the current state of a TenantManager
// (including quotas) into a tenantRegistry suitable for persistence.
func managerToRegistry(tm *tenant.TenantManager) *tenantRegistry {
	tenants := tm.List()
	recs := make([]tenantRecord, 0, len(tenants))
	for _, tt := range tenants {
		q, err := tm.QuotaManager().GetQuota(tt.ID)
		if err != nil {
			q = &tenant.Quota{}
		}
		recs = append(recs, tenantRecord{
			ID:                   tt.ID,
			Name:                 tt.Name,
			DisplayName:          tt.DisplayName,
			Namespace:            tt.Namespace,
			Status:               tt.Status.String(),
			SuspendReason:        tt.SuspendReason,
			CreatedAt:            tt.CreatedAt,
			UpdatedAt:            tt.UpdatedAt,
			Labels:               tt.Labels,
			MaxTargets:           q.MaxTargets,
			MaxConcurrentChanges: q.MaxConcurrentChanges,
			MaxStorageMB:         q.MaxStorageMB,
			MaxAPIRatePerMin:     q.MaxAPIRatePerMin,
		})
	}
	return &tenantRegistry{Tenants: recs}
}

// loadTenantManager loads the tenant registry from the configured data
// directory and returns a populated TenantManager. When no registry
// file exists an empty manager is returned.
func loadTenantManager() (*tenant.TenantManager, string, error) {
	cfg, err := loadConfigForCmd()
	if err != nil {
		return nil, "", fmt.Errorf("load config: %w", err)
	}
	regPath := tenantsFilePath(cfg.Server.DataDir)
	reg, err := loadTenantRegistry(regPath)
	if err != nil {
		return nil, "", err
	}
	tm, err := registryToManager(reg)
	if err != nil {
		return nil, "", err
	}
	return tm, regPath, nil
}

type serveTenantReloader struct {
	mu      sync.Mutex
	manager *tenant.TenantManager
	path    string
}

func newServeTenantReloader(manager *tenant.TenantManager, path string) *serveTenantReloader {
	return &serveTenantReloader{manager: manager, path: path}
}

func (r *serveTenantReloader) Reload(_ context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	reg, err := loadTenantRegistry(r.path)
	if err != nil {
		return err
	}
	candidate, err := registryToManager(reg)
	if err != nil {
		return err
	}
	return r.manager.Reload(candidate)
}

// saveTenantManager serialises the manager state back to disk.
func saveTenantManager(tm *tenant.TenantManager, regPath string) error {
	reg := managerToRegistry(tm)
	return saveTenantRegistry(regPath, reg)
}

// --- Command runners -------------------------------------------------------

// runTenantCreate executes the `levee tenant create` command.
func runTenantCreate(cmd *cobra.Command, args []string) error {
	ctx := context.Background()

	tm, regPath, err := loadTenantManager()
	if err != nil {
		return err
	}

	quota := tenant.Quota{
		MaxTargets:           tenantCreateOptMaxTargets,
		MaxConcurrentChanges: tenantCreateOptMaxChanges,
		MaxStorageMB:         tenantCreateOptMaxStorage,
		MaxAPIRatePerMin:     tenantCreateOptMaxAPIRate,
	}
	tt, err := tm.Create(ctx, tenantCreateOptName, tenantCreateOptDisplay, quota)
	if err != nil {
		return err
	}

	if err := saveTenantManager(tm, regPath); err != nil {
		return err
	}

	return printTenantResult(tt, "created")
}

// runTenantList executes the `levee tenant list` command.
func runTenantList(cmd *cobra.Command, args []string) error {
	tm, _, err := loadTenantManager()
	if err != nil {
		return err
	}

	tenants, err := filterTenantsByStatus(tm.List(), tenantListOptStatus)
	if err != nil {
		return err
	}

	rows := make([]map[string]any, 0, len(tenants))
	for _, tt := range tenants {
		rows = append(rows, tenantToMap(tt))
	}

	if optJSON {
		return PrintJSON(os.Stdout, map[string]any{
			"data":  rows,
			"meta":  nil,
			"error": nil,
		})
	}

	if optQuiet {
		for _, tt := range tenants {
			fmt.Fprintln(os.Stdout, tt.ID)
		}
		return nil
	}

	printTenantListHuman(os.Stdout, rows)
	return nil
}

// filterTenantsByStatus applies --status once, on the slice every output mode
// reads. The quiet path prints tenant IDs rather than the rendered rows, so a
// filter applied only to the rows would make `--quiet --status` disagree with
// the other two modes. An empty value means "no filter"; an unknown value is an
// error naming the accepted vocabulary rather than a silent empty list.
func filterTenantsByStatus(all []*tenant.Tenant, status string) ([]*tenant.Tenant, error) {
	if status == "" {
		return all, nil
	}
	want, err := tenant.ParseTenantStatus(status)
	if err != nil {
		return nil, err
	}
	out := make([]*tenant.Tenant, 0, len(all))
	for _, tt := range all {
		if tt.Status == want {
			out = append(out, tt)
		}
	}
	return out, nil
}

// runTenantShow executes the `levee tenant show <tenant-id>` command.
func runTenantShow(cmd *cobra.Command, args []string) error {
	tm, _, err := loadTenantManager()
	if err != nil {
		return err
	}

	tt, err := tm.Get(args[0])
	if err != nil {
		return err
	}

	q, err := tm.QuotaManager().GetQuota(tt.ID)
	if err != nil {
		q = &tenant.Quota{}
	}
	u, _ := tm.QuotaManager().GetUsage(tt.ID)

	return printTenantDetail(tt, q, u)
}

// runTenantSuspend executes the `levee tenant suspend <tenant-id>` command.
func runTenantSuspend(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	tm, regPath, err := loadTenantManager()
	if err != nil {
		return err
	}

	if err := tm.Suspend(ctx, args[0], tenantSuspendOptReason); err != nil {
		return err
	}
	if err := saveTenantManager(tm, regPath); err != nil {
		return err
	}

	tt, _ := tm.Get(args[0])
	return printTenantResult(tt, "suspended")
}

// runTenantResume executes the `levee tenant resume <tenant-id>` command.
func runTenantResume(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	tm, regPath, err := loadTenantManager()
	if err != nil {
		return err
	}

	if err := tm.Resume(ctx, args[0]); err != nil {
		return err
	}
	if err := saveTenantManager(tm, regPath); err != nil {
		return err
	}

	tt, _ := tm.Get(args[0])
	return printTenantResult(tt, "resumed")
}

// runTenantDelete executes the `levee tenant delete <tenant-id>` command.
func runTenantDelete(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	tm, regPath, err := loadTenantManager()
	if err != nil {
		return err
	}

	if err := tm.Delete(ctx, args[0]); err != nil {
		return err
	}
	if err := saveTenantManager(tm, regPath); err != nil {
		return err
	}

	return printTenantIDResult(args[0], "deleted")
}

// runTenantPurge executes `levee tenant purge <tenant-id>`.
func runTenantPurge(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	tenantID := args[0]

	tm, _, err := loadTenantManager()
	if err != nil {
		return err
	}
	tt, err := tm.Get(tenantID)
	if err != nil {
		return err
	}
	// The registry is the gate. Purging an active tenant would delete live
	// change history, and `delete` is what records the operator's intent to
	// stop treating this tenant's data as belonging to anybody.
	if tt.Status != tenant.TenantDeleted {
		return fmt.Errorf("tenant %s is %s: purge only accepts a deleted tenant (run `levee tenant delete %s` first)",
			tenantID, tt.Status, tenantID)
	}

	if !tenantPurgeOptYes {
		if optJSON {
			return fmt.Errorf("tenant purge permanently deletes rows: pass --yes in non-interactive mode")
		}
		if !confirmProceed(os.Stdin, os.Stderr, fmt.Sprintf(
			"此操作将永久删除租户 %s 中可删除的变更数据（有执行痕迹的变更会保留）。输入 yes 确认继续: ", tenantID)) {
			return fmt.Errorf("tenant purge aborted: confirmation not given")
		}
	}

	// The store comes from the same decision point every other command uses:
	// purging the local SQLite file of a PostgreSQL deployment would report
	// success against a database that holds nothing.
	cfg, err := loadConfigForCmd()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	store, err := openStoreFromConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	rep, err := state.PurgeTenantData(ctx, store, tenantID)
	if err != nil {
		return err
	}

	// The purge has to leave evidence. A destructive operator action that writes
	// no audit row is indistinguishable, months later, from "that data was never
	// here" — which is the exact hole this repository spent four P0s closing.
	// Writing it cannot be fatal either way: the deletion has already committed
	// and rolling it back is not on offer, so a failure is said out loud.
	auditID, err := newTenantPurgeAuditID()
	if err != nil {
		return err
	}
	entry := &state.Audit{
		ID: auditID, Action: state.AuditActionTenantPurge, Actor: currentActor(),
		Target: tenantID, Result: state.AuditResultSuccess,
		Timestamp: time.Now().UTC(), TenantID: tenantID,
	}
	if err := audit.Record(ctx, store, entry); err != nil {
		fmt.Fprintf(os.Stderr, "warning: purge committed but wrote no audit record: %v\n", err)
	}

	return printTenantPurgeResult(tenantID, rep)
}

// newTenantPurgeAuditID mints the audit row id for a purge.
func newTenantPurgeAuditID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate tenant purge audit id: %w", err)
	}
	return "audit-tenant-purge-" + hex.EncodeToString(b), nil
}

// printTenantPurgeResult reports the removals AND the hold-backs, on both output
// surfaces and from the same numbers. Saying only "purged" would let an operator
// believe the tenant's data is gone when the evidence-backed majority of it is
// deliberately still there.
func printTenantPurgeResult(tenantID string, rep state.TenantPurgeReport) error {
	if optJSON {
		return PrintJSON(os.Stdout, map[string]any{
			"data": map[string]any{
				"action":              "purged",
				"id":                  tenantID,
				"runs_removed":        rep.RunsRemoved,
				"approvals_removed":   rep.ApprovalsRemoved,
				"assignments_removed": rep.AssignmentsRemoved,
				"runs_held_trace":     rep.RunsHeldTrace,
				"runs_held_active":    rep.RunsHeldActive,
			},
			"meta":  nil,
			"error": nil,
		})
	}

	if optQuiet {
		fmt.Fprintln(os.Stdout, tenantID)
		return nil
	}

	printTenantPurgeHuman(os.Stdout, tenantID, rep)
	return nil
}

// printTenantPurgeHuman states the removals and the hold-backs as two separate
// sentences. "Purged" alone reads as completion to an operator who then stops
// looking, when the more useful fact is usually that nothing was removable.
func printTenantPurgeHuman(w io.Writer, tenantID string, rep state.TenantPurgeReport) {
	fmt.Fprintf(w, "Tenant %s purged: %d run(s), %d approval(s), %d assignment(s) removed\n",
		tenantID, rep.RunsRemoved, rep.ApprovalsRemoved, rep.AssignmentsRemoved)
	if rep.RunsHeldTrace > 0 || rep.RunsHeldActive > 0 {
		fmt.Fprintf(w, "Held back: %d run(s) carrying trace evidence (append-only), %d non-terminal run(s)\n",
			rep.RunsHeldTrace, rep.RunsHeldActive)
	}
	if rep.NothingRemoved() {
		fmt.Fprint(w, "Nothing was removable: every run of this tenant is either evidence-backed or still in flight.\n")
	}
}

// runTenantQuota executes the `levee tenant quota <tenant-id>` command.
func runTenantQuota(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	tm, regPath, err := loadTenantManager()
	if err != nil {
		return err
	}

	tenantID := args[0]
	current, err := tm.QuotaManager().GetQuota(tenantID)
	if err != nil {
		// If no quota yet, start from zero.
		current = &tenant.Quota{TenantID: tenantID}
	}

	// Apply only the flags that were explicitly set. We detect "set"
	// by checking cmd.Flags().Changed.
	newQuota := tenant.Quota{
		MaxTargets:           current.MaxTargets,
		MaxConcurrentChanges: current.MaxConcurrentChanges,
		MaxStorageMB:         current.MaxStorageMB,
		MaxAPIRatePerMin:     current.MaxAPIRatePerMin,
	}
	if cmd.Flags().Changed("max-targets") {
		newQuota.MaxTargets = tenantQuotaOptMaxTargets
	}
	if cmd.Flags().Changed("max-changes") {
		newQuota.MaxConcurrentChanges = tenantQuotaOptMaxChanges
	}
	if cmd.Flags().Changed("max-storage") {
		newQuota.MaxStorageMB = tenantQuotaOptMaxStorage
	}
	if cmd.Flags().Changed("max-api-rate") {
		newQuota.MaxAPIRatePerMin = tenantQuotaOptMaxAPIRate
	}

	if err := tm.UpdateQuota(ctx, tenantID, newQuota); err != nil {
		return err
	}
	if err := saveTenantManager(tm, regPath); err != nil {
		return err
	}

	q, _ := tm.QuotaManager().GetQuota(tenantID)
	return printQuotaResult(tenantID, q)
}

// runTenantUsage executes the `levee tenant usage <tenant-id>` command.
func runTenantUsage(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	tm, _, err := loadTenantManager()
	if err != nil {
		return err
	}

	tenantID := args[0]
	if _, err := tm.Get(tenantID); err != nil {
		return err
	}

	q, err := tm.QuotaManager().GetQuota(tenantID)
	if err != nil {
		q = &tenant.Quota{}
	}
	u, _ := tm.QuotaManager().GetUsage(tenantID)
	store, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	running, err := store.ListRuns(ctx, state.RunFilter{
		TenantID: tenantID,
		Status:   runstatus.StatusRunning,
	})
	if err != nil {
		return fmt.Errorf("count running changes for tenant %s: %w", tenantID, err)
	}
	u.ActiveChanges = len(running)

	return printUsageResult(tenantID, q, u)
}

// --- Output helpers --------------------------------------------------------

// tenantToMap converts a Tenant to a map suitable for JSON output.
func tenantToMap(tt *tenant.Tenant) map[string]any {
	return map[string]any{
		"id":             tt.ID,
		"name":           tt.Name,
		"display_name":   tt.DisplayName,
		"namespace":      tt.Namespace,
		"status":         tt.Status.String(),
		"suspend_reason": tt.SuspendReason,
		"created_at":     tt.CreatedAt,
		"updated_at":     tt.UpdatedAt,
	}
}

// printTenantResult prints the result of a single-tenant operation.
func printTenantResult(tt *tenant.Tenant, action string) error {
	if tt == nil {
		return nil
	}
	output := tenantToMap(tt)
	output["action"] = action

	if optJSON {
		return PrintJSON(os.Stdout, map[string]any{
			"data":  output,
			"meta":  nil,
			"error": nil,
		})
	}

	if optQuiet {
		fmt.Fprintln(os.Stdout, tt.ID)
		return nil
	}

	printTenantActionHuman(os.Stdout, output)
	return nil
}

// printTenantIDResult prints the result of an operation that only has
// the tenant id (e.g. delete, where the tenant is gone from the
// manager's name index).
func printTenantIDResult(tenantID, action string) error {
	output := map[string]any{
		"id":     tenantID,
		"action": action,
	}

	if optJSON {
		return PrintJSON(os.Stdout, map[string]any{
			"data":  output,
			"meta":  nil,
			"error": nil,
		})
	}

	if optQuiet {
		fmt.Fprintln(os.Stdout, tenantID)
		return nil
	}

	fmt.Fprintf(os.Stdout, "Tenant %s %s\n", tenantID, action)
	return nil
}

// printTenantDetail prints the full tenant details including quota and
// usage.
func printTenantDetail(tt *tenant.Tenant, q *tenant.Quota, u *tenant.Usage) error {
	detail := map[string]any{
		"tenant": tenantToMap(tt),
		"quota": map[string]any{
			"max_targets":            q.MaxTargets,
			"max_concurrent_changes": q.MaxConcurrentChanges,
			"max_storage_mb":         q.MaxStorageMB,
			"max_api_rate_per_min":   q.MaxAPIRatePerMin,
		},
		"usage": map[string]any{
			"target_count":          u.TargetCount,
			"active_changes":        u.ActiveChanges,
			"storage_used_mb":       u.StorageUsedMB,
			"api_requests_this_min": u.APIRequestsThisMin,
		},
	}

	if optJSON {
		return PrintJSON(os.Stdout, map[string]any{
			"data":  detail,
			"meta":  nil,
			"error": nil,
		})
	}

	printTenantDetailHuman(os.Stdout, detail)
	return nil
}

// printQuotaResult prints the result of a quota update.
func printQuotaResult(tenantID string, q *tenant.Quota) error {
	output := map[string]any{
		"tenant_id":              tenantID,
		"max_targets":            q.MaxTargets,
		"max_concurrent_changes": q.MaxConcurrentChanges,
		"max_storage_mb":         q.MaxStorageMB,
		"max_api_rate_per_min":   q.MaxAPIRatePerMin,
	}

	if optJSON {
		return PrintJSON(os.Stdout, map[string]any{
			"data":  output,
			"meta":  nil,
			"error": nil,
		})
	}

	printQuotaHuman(os.Stdout, output)
	return nil
}

// printUsageResult prints the current usage against the configured
// quota.
func printUsageResult(tenantID string, q *tenant.Quota, u *tenant.Usage) error {
	output := map[string]any{
		"tenant_id": tenantID,
		"usage": map[string]any{
			"target_count":          u.TargetCount,
			"active_changes":        u.ActiveChanges,
			"storage_used_mb":       u.StorageUsedMB,
			"api_requests_this_min": u.APIRequestsThisMin,
		},
		"quota": map[string]any{
			"max_targets":            q.MaxTargets,
			"max_concurrent_changes": q.MaxConcurrentChanges,
			"max_storage_mb":         q.MaxStorageMB,
			"max_api_rate_per_min":   q.MaxAPIRatePerMin,
		},
	}

	if optJSON {
		return PrintJSON(os.Stdout, map[string]any{
			"data":  output,
			"meta":  nil,
			"error": nil,
		})
	}

	printUsageHuman(os.Stdout, output)
	return nil
}

// --- Human-readable printers ------------------------------------------------

// printTenantListHuman renders the tenant list in a human-readable
// format.
func printTenantListHuman(w io.Writer, rows []map[string]any) {
	if len(rows) == 0 {
		fmt.Fprintln(w, "No tenants found.")
		return
	}
	fmt.Fprintf(w, "%-24s %-20s %-12s %-12s\n", "ID", "NAME", "STATUS", "NAMESPACE")
	for _, row := range rows {
		fmt.Fprintf(w, "%-24s %-20s %-12s %-12s\n",
			row["id"], row["name"], row["status"], row["namespace"])
	}
}

// printTenantActionHuman renders the result of a single-tenant action.
func printTenantActionHuman(w io.Writer, output map[string]any) {
	fmt.Fprintf(w, "Tenant %q (%s) %s\n",
		output["name"], output["id"], output["action"])
}

// printTenantDetailHuman renders the full tenant detail.
func printTenantDetailHuman(w io.Writer, detail map[string]any) {
	tt, _ := detail["tenant"].(map[string]any)
	if tt == nil {
		return
	}
	fmt.Fprintf(w, "Tenant: %s\n", tt["name"])
	fmt.Fprintf(w, "  ID:          %s\n", tt["id"])
	fmt.Fprintf(w, "  Display:     %s\n", tt["display_name"])
	fmt.Fprintf(w, "  Namespace:   %s\n", tt["namespace"])
	fmt.Fprintf(w, "  Status:      %s\n", tt["status"])
	if r, _ := tt["suspend_reason"].(string); r != "" {
		fmt.Fprintf(w, "  Reason:      %s\n", r)
	}
	fmt.Fprintf(w, "  Created:     %s\n", tt["created_at"])
	fmt.Fprintf(w, "  Updated:     %s\n", tt["updated_at"])

	if q, ok := detail["quota"].(map[string]any); ok {
		fmt.Fprintln(w, "  Quota:")
		fmt.Fprintf(w, "    Max targets:          %v\n", q["max_targets"])
		fmt.Fprintf(w, "    Max concurrent changes: %v\n", q["max_concurrent_changes"])
		fmt.Fprintf(w, "    Max storage (MB):     %v\n", q["max_storage_mb"])
		fmt.Fprintf(w, "    Max API rate/min:     %v\n", q["max_api_rate_per_min"])
	}
	if u, ok := detail["usage"].(map[string]any); ok {
		fmt.Fprintln(w, "  Usage:")
		fmt.Fprintf(w, "    Targets:              %v\n", u["target_count"])
		fmt.Fprintf(w, "    Active changes:       %v\n", u["active_changes"])
		fmt.Fprintf(w, "    Storage used (MB):    %v\n", u["storage_used_mb"])
		fmt.Fprintf(w, "    API requests/min:     %v\n", u["api_requests_this_min"])
	}
}

// printQuotaHuman renders the quota update result.
func printQuotaHuman(w io.Writer, output map[string]any) {
	fmt.Fprintf(w, "Quota for tenant %s:\n", output["tenant_id"])
	fmt.Fprintf(w, "  Max targets:            %v\n", output["max_targets"])
	fmt.Fprintf(w, "  Max concurrent changes: %v\n", output["max_concurrent_changes"])
	fmt.Fprintf(w, "  Max storage (MB):       %v\n", output["max_storage_mb"])
	fmt.Fprintf(w, "  Max API rate/min:       %v\n", output["max_api_rate_per_min"])
}

// printUsageHuman renders the current usage against the quota.
func printUsageHuman(w io.Writer, output map[string]any) {
	fmt.Fprintf(w, "Usage for tenant %s:\n", output["tenant_id"])
	u, _ := output["usage"].(map[string]any)
	q, _ := output["quota"].(map[string]any)
	if u != nil && q != nil {
		fmt.Fprintf(w, "  Targets:            %v / %v\n", u["target_count"], q["max_targets"])
		fmt.Fprintf(w, "  Active changes:     %v / %v\n", u["active_changes"], q["max_concurrent_changes"])
		fmt.Fprintf(w, "  Storage (MB):       %v / %v\n", u["storage_used_mb"], q["max_storage_mb"])
		fmt.Fprintf(w, "  API requests/min:   %v / %v\n", u["api_requests_this_min"], q["max_api_rate_per_min"])
	}
}

// jsonRoundTrip is a small helper used by tests to round-trip a value
// through encoding/json. It is defined here rather than in a test file
// so that the helper is available to both the tenant command tests and
// any future command that needs the same pattern.
func jsonRoundTrip(v any) (map[string]any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return m, nil
}
