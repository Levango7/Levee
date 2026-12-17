package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nexus/levee/internal/backup"
	"github.com/nexus/levee/internal/state"
)

// Backup / restore command option variables. They are populated by cobra and
// reset by tests through resetBackupFlags.
var (
	backupOptOutput     string
	backupOptVerifyOnly bool
	backupOptPGDSN      string

	restoreOptInput            string
	restoreOptYes              bool
	restoreOptPGDSN            string
	restoreOptAllowDestructive bool
)

// preRestoreSuffix marks the safety snapshot taken automatically before a
// restore overwrites the live database.
const preRestoreSuffix = ".pre-restore"

func init() {
	RegisterCommand(newBackupCmd())
	RegisterCommand(newRestoreCmd())
}

// newBackupCmd builds the `levee backup` sub-command.
func newBackupCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "backup",
		Short: "Backup the LEVEE datastore",
		Long: "Create a consistent backup of the LEVEE datastore together with a " +
			"SHA-256 checksum sidecar. SQLite databases are snapshotted via " +
			"VACUUM INTO (safe while the daemon runs); PostgreSQL databases are " +
			"dumped to a SQL script by a pure-Go implementation (no pg_dump " +
			"required). Use --verify-only to re-check an existing backup " +
			"without creating a new one.",
		Args: cobra.NoArgs,
		RunE: runBackup,
	}
	cmd.Flags().StringVar(&backupOptOutput, "output", "",
		"备份输出文件路径（默认 <db 目录>/levee-backup-<时间戳>.db 或 .sql）")
	cmd.Flags().BoolVar(&backupOptVerifyOnly, "verify-only", false,
		"仅校验已有备份文件的校验和与完整性，不创建新备份")
	cmd.Flags().StringVar(&backupOptPGDSN, "pg-dsn", "",
		"PostgreSQL DSN；提供时备份 PostgreSQL（默认 SQLite，可用 LEVEE_PG_DSN 环境变量代替）")
	return cmd
}

// newRestoreCmd builds the `levee restore` sub-command.
func newRestoreCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "restore",
		Short: "Restore the LEVEE datastore from a backup",
		Long: "Restore the LEVEE datastore from a backup created by `levee backup`. " +
			"The backup's SHA-256 checksum (and, for SQLite, PRAGMA " +
			"integrity_check) is verified before anything is replaced. For " +
			"SQLite a safety snapshot is written next to the database as " +
			"<db>.pre-restore first, so an accidental restore can itself be " +
			"rolled back.",
		Args: cobra.NoArgs,
		RunE: runRestore,
	}
	cmd.Flags().StringVar(&restoreOptInput, "input", "",
		"待恢复的备份文件路径（必需）")
	cmd.Flags().BoolVar(&restoreOptYes, "yes", false,
		"跳过交互确认（脚本 / 非交互模式必须提供）")
	cmd.Flags().StringVar(&restoreOptPGDSN, "pg-dsn", "",
		"PostgreSQL DSN；提供时恢复到 PostgreSQL（默认 SQLite，可用 LEVEE_PG_DSN 环境变量代替）")
	cmd.Flags().BoolVar(&restoreOptAllowDestructive, "allow-destructive-restore", false,
		"允许恢复到非空 PostgreSQL 数据库（回放期间临时挂起 WORM 触发器并在提交前校验恢复；仅用于灾难恢复）")
	_ = cmd.MarkFlagRequired("input")
	return cmd
}

// resolvePGDSN picks the PostgreSQL DSN from the explicit flag or the
// LEVEE_PG_DSN environment variable; an empty result selects SQLite mode.
func resolvePGDSN(flagValue string) string {
	if flagValue != "" {
		return flagValue
	}
	return os.Getenv("LEVEE_PG_DSN")
}

// resolveBackupManager builds the backup.Manager matching the requested
// backend: an explicit --pg-dsn / LEVEE_PG_DSN wins, then the database this
// profile actually points at.
//
// The second step is the one that matters for a PostgreSQL deployment: without
// it, `levee backup` with no flag copied `database.path` — a file that does not
// hold this deployment's data — and reported success. A backup that succeeds
// against the wrong database is worse than a failed one, so the configured
// backend is honoured here rather than assumed to be SQLite.
func resolveBackupManager(pgDSN string) (*backup.Manager, error) {
	if dsn := resolvePGDSN(pgDSN); dsn != "" {
		return backup.NewManagerPostgres(dsn), nil
	}
	cfg, err := loadConfig()
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	applySecurityConfig(cfg)
	if cfg.Database.Driver == state.DriverPostgres {
		return backup.NewManagerPostgres(cfg.Database.DSN), nil
	}
	return backup.NewManagerSQLite(cfg.Database.Path), nil
}

// defaultBackupPath derives the default output location next to the database
// source (SQLite) or in the working directory (PostgreSQL, where no local
// file exists).
func defaultBackupPath(m *backup.Manager) string {
	stamp := time.Now().Format("20060102-150405")
	if m.Driver() == backup.DriverPostgres {
		return fmt.Sprintf("levee-backup-%s.sql", stamp)
	}
	return filepath.Join(filepath.Dir(m.Source()), fmt.Sprintf("levee-backup-%s.db", stamp))
}

// runBackup executes the `levee backup` command.
func runBackup(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	mgr, err := resolveBackupManager(backupOptPGDSN)
	if err != nil {
		return err
	}

	output := backupOptOutput
	if output == "" {
		output = defaultBackupPath(mgr)
	}

	if backupOptVerifyOnly {
		if err := mgr.Verify(output); err != nil {
			return fmt.Errorf("verify backup: %w", err)
		}
		payload := backupPayload("verify", mgr, output)
		payload["verified"] = true
		return emitResult(payload, payload["backup_path"])
	}

	if err := mgr.Backup(ctx, output); err != nil {
		return fmt.Errorf("backup failed: %w", err)
	}
	payload := backupPayload("backup", mgr, output)
	return emitResult(payload, payload["backup_path"])
}

// runRestore executes the `levee restore` command.
func runRestore(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	mgr, err := resolveBackupManager(restoreOptPGDSN)
	if err != nil {
		return err
	}

	if !restoreOptYes {
		if optJSON {
			return fmt.Errorf("restore overwrites the live datastore: pass --yes in non-interactive mode")
		}
		if !confirmProceed(os.Stdin, os.Stderr, "此操作将用备份覆盖当前数据。输入 yes 确认继续: ") {
			return fmt.Errorf("restore aborted: confirmation not given")
		}
	}

	// Opt-in disaster recovery into a database that still holds data.
	// Meaningful only for PostgreSQL (SQLite restore replaces the file).
	// Validated before any snapshot is staged: a flag the command is going to
	// reject must not touch the operator's recovery points first.
	if restoreOptAllowDestructive && mgr.Driver() != backup.DriverPostgres {
		return fmt.Errorf("--allow-destructive-restore only applies to PostgreSQL restores")
	}

	// Safety net: snapshot the current database before it is overwritten so
	// an accidental restore can itself be rolled back. Only SQLite has a
	// local file to snapshot. The snapshot stays pending until the restore
	// succeeds, so a rejected backup cannot destroy the previous snapshot.
	pendingSnapshot := ""
	if mgr.Driver() == backup.DriverSQLite {
		if pendingSnapshot, err = snapshotPreRestore(ctx, mgr); err != nil {
			return fmt.Errorf("pre-restore snapshot: %w", err)
		}
	}

	var restoreErr error
	if restoreOptAllowDestructive {
		restoreErr = mgr.RestorePostgreSQLOpt(ctx, restoreOptInput, backup.RestoreOptions{AllowDestructive: true})
	} else {
		restoreErr = mgr.Restore(ctx, restoreOptInput)
	}
	if restoreErr != nil {
		discardPreRestoreSnapshot(pendingSnapshot)
		return fmt.Errorf("restore failed: %w", restoreErr)
	}

	preRestore, err := publishPreRestoreSnapshot(mgr, pendingSnapshot)
	if err != nil {
		return fmt.Errorf("restore succeeded, but publishing the pre-restore snapshot failed: %w", err)
	}

	payload := backupPayload("restore", mgr, restoreOptInput)
	// "target" is the name the restore output has always used for the same
	// thing "source" names. Copying it from the payload rather than calling the
	// manager again keeps one redaction decision: two call sites for one value is
	// how one of them ends up printing the DSN.
	payload["target"] = payload["source"]
	if preRestore != "" {
		payload["pre_restore_backup"] = preRestore
	}
	return emitResult(payload, payload["target"])
}

// snapshotPreRestore stages a snapshot of the SQLite database in a pending
// temporary file next to it, and returns that pending path. The published
// <db>.pre-restore snapshot is deliberately left alone: it is the previous
// recovery point, and overwriting it before the backup has even been verified
// would destroy it exactly when the operator needs it. Returns "" when the
// database file does not exist yet.
func snapshotPreRestore(ctx context.Context, mgr *backup.Manager) (string, error) {
	dbPath := mgr.Source()
	if _, err := os.Stat(dbPath); err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", fmt.Errorf("stat database: %w", err)
	}

	// VACUUM INTO refuses to overwrite an existing file, so reserve a unique
	// name and drop the placeholder before the snapshot is written.
	placeholder, err := os.CreateTemp(filepath.Dir(dbPath), ".levee-pre-restore-*.db")
	if err != nil {
		return "", fmt.Errorf("reserve pre-restore snapshot path: %w", err)
	}
	pending := placeholder.Name()
	if err := placeholder.Close(); err != nil {
		_ = os.Remove(pending)
		return "", fmt.Errorf("reserve pre-restore snapshot path: %w", err)
	}
	if err := os.Remove(pending); err != nil {
		return "", fmt.Errorf("reserve pre-restore snapshot path: %w", err)
	}

	if err := mgr.BackupSQLite(ctx, pending); err != nil {
		discardPreRestoreSnapshot(pending)
		return "", err
	}
	return pending, nil
}

// discardPreRestoreSnapshot removes a pending snapshot that will not be
// published. Empty paths and missing files are not errors.
func discardPreRestoreSnapshot(pending string) {
	if pending == "" {
		return
	}
	_ = os.Remove(pending)
	_ = os.Remove(pending + backup.ChecksumSuffix)
}

// publishPreRestoreSnapshot moves a pending snapshot to <db>.pre-restore once
// the restore has succeeded, replacing the snapshot of the previous restore.
// Returns "" when no snapshot was staged.
func publishPreRestoreSnapshot(mgr *backup.Manager, pending string) (string, error) {
	if pending == "" {
		return "", nil
	}
	final := mgr.Source() + preRestoreSuffix
	if err := replaceSnapshotFile(pending, final); err != nil {
		return "", err
	}
	if err := replaceSnapshotFile(pending+backup.ChecksumSuffix, final+backup.ChecksumSuffix); err != nil {
		return "", err
	}
	return final, nil
}

// replaceSnapshotFile renames from onto to. os.Rename cannot replace an
// existing file on Windows, so the superseded file is removed first; this is
// only called after the restore succeeded, when the previous snapshot is
// already obsolete.
func replaceSnapshotFile(from, to string) error {
	if _, err := os.Stat(from); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat pre-restore snapshot: %w", err)
	}
	if err := os.Remove(to); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove previous pre-restore snapshot: %w", err)
	}
	if err := os.Rename(from, to); err != nil {
		return fmt.Errorf("publish pre-restore snapshot: %w", err)
	}
	return nil
}

// confirmProceed asks for an explicit interactive confirmation. It returns
// true only on "yes" / "y" (case-insensitive); any other input, including
// EOF, aborts the operation. The warning text is a parameter because every
// destructive command has to say what it is about to destroy — a shared
// reader with a hardcoded restore message would put the wrong sentence in
// front of an operator approving a `tenant purge`.
func confirmProceed(r io.Reader, w io.Writer, prompt string) bool {
	fmt.Fprint(w, prompt)
	scanner := bufio.NewScanner(r)
	if !scanner.Scan() {
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(scanner.Text()))
	return answer == "yes" || answer == "y"
}

// backupPayload assembles the shared result document: backup location, size
// and SHA-256 digest, so both human and JSON output report identical facts.
func backupPayload(action string, mgr *backup.Manager, backupPath string) map[string]any {
	payload := map[string]any{
		"action": action,
		"driver": mgr.Driver(),
		// The artifact is the database, not the whole deployment. Saying so in
		// every result document keeps "backup ok" from reading as "everything
		// is recoverable": templates, audit-archive and other data_dir files
		// are file-based and must be preserved separately.
		"scope":      "database-only",
		"scope_note": "templates/ (next to the data dir), audit-archive/ and other data_dir files are not included",
		// SafeSource, not Source: for a PostgreSQL backup Source() is the DSN,
		// and this document is printed on stdout and handed to `--json`
		// consumers, so the connection password used to travel with it.
		"source":      mgr.SafeSource(),
		"backup_path": backupPath,
	}
	if st, err := os.Stat(backupPath); err == nil {
		payload["size_bytes"] = st.Size()
	}
	if sum, err := backup.FileSHA256(backupPath); err == nil {
		payload["sha256"] = sum
	}
	return payload
}

// emitResult renders the result document as JSON (--json), bare path
// (--quiet) or the human-readable block (default).
func emitResult(payload map[string]any, quietValue any) error {
	if optJSON {
		return PrintJSON(os.Stdout, map[string]any{
			"data":  payload,
			"meta":  nil,
			"error": nil,
		})
	}
	if optQuiet {
		fmt.Fprintln(os.Stdout, quietValue)
		return nil
	}
	printBackupHuman(os.Stdout, payload)
	return nil
}

// printBackupHuman renders the backup/restore/verify result block.
func printBackupHuman(w io.Writer, payload map[string]any) {
	fmt.Fprintf(w, "%s ok\n", payload["action"])
	fmt.Fprintf(w, "  driver:      %v\n", payload["driver"])
	fmt.Fprintf(w, "  source:      %v\n", payload["source"])
	fmt.Fprintf(w, "  backup_path: %v\n", payload["backup_path"])
	if v, ok := payload["scope"]; ok {
		fmt.Fprintf(w, "  scope:       %v\n", v)
	}
	if v, ok := payload["scope_note"]; ok {
		fmt.Fprintf(w, "  note:        %v\n", v)
	}
	if v, ok := payload["verified"]; ok {
		fmt.Fprintf(w, "  verified:    %v\n", v)
	}
	if v, ok := payload["target"]; ok {
		fmt.Fprintf(w, "  target:      %v\n", v)
	}
	if v, ok := payload["pre_restore_backup"]; ok {
		fmt.Fprintf(w, "  pre_restore: %v\n", v)
	}
	if v, ok := payload["size_bytes"]; ok {
		fmt.Fprintf(w, "  size_bytes:  %v\n", v)
	}
	if v, ok := payload["sha256"]; ok {
		fmt.Fprintf(w, "  sha256:      %v\n", v)
	}
}
