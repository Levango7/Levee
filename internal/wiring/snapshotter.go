// snapshotter.go is the channel-aware snapshot coordinator: it implements
// engine.Snapshotter for the wiring layer, pulling declared files from the
// TARGET machine over the run's cached channel (cat | base64) into the
// rollback.SnapshotManager store, and pushing them back on restore.
//
// The pre-existing SnapshotManager only knew local-FS paths (os.Stat +
// copyFile on the master): wiring it naively would have snapshotted the
// LEVEE server's own filesystem instead of the target's. This adapter is
// the transport half the manager was missing — the manager keeps the
// record lifecycle (create meta, delete on failure, paths.json mapping)
// and this adapter fills the contents from the remote side.
//
// Design notes:
//   - Capture writes base64 payloads into files/<flattened-path> under the
//     snapshot directory the store created, plus a paths.json identical in
//     shape to the manager's own (flattened -> ORIGINAL TARGET PATH). The
//     manager therefore never needs to learn about remote paths.
//   - Restore reads the captured files back and Uploads them to the target
//     over the same cached channel (path traversal is not possible: the
//     restore path list is exactly what paths.json recorded at capture).
//   - Files are captured per (runID, target, step): the snapshot metadata
//     records the step name so operators can trace which step declared
//     which backup.

package wiring

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/nexus/levee/internal/channel"
	"github.com/nexus/levee/internal/engine"
	"github.com/nexus/levee/internal/executor"
	"github.com/nexus/levee/internal/executor/modules/mysql"
	"github.com/nexus/levee/internal/executor/modules/pg"
	"github.com/nexus/levee/internal/executor/sqlguard"
	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/plan"
	"github.com/nexus/levee/internal/rollback"
	"github.com/nexus/levee/internal/sqlreview"
)

// remoteSnapshotter implements engine.Snapshotter over a runExec's cached
// channels and a rollback.SnapshotManager.
//
// Keying: snapshots are stored under the CHANGE id (s.key), not the
// closure run id the engine passes in. The closure run id is minted per
// execution (a retry runs under a new one), while snapshots must survive
// across paths that only know the change: the automatic closure rollback
// (which re-receives its run id), the manual RollbackChange RPC (which
// knows only the change id) and post-completion undos. Restore picks the
// LAST capture per (key, target, step), so a re-run supersedes the
// earlier capture — restore always returns the target to the pre-state
// of the most recent execution, which is the semantics operators expect.
type remoteSnapshotter struct {
	rx   *runExec
	mgr  *rollback.SnapshotManager
	key  string
	kind rollback.SnapshotType
}

// Compile-time assertion: the wiring snapshotter satisfies the engine hook.
var _ engine.Snapshotter = (*remoteSnapshotter)(nil)

// newRemoteSnapshotter returns a snapshotter capturing remote files via rx
// into mgr's store, keyed by the change id (see the Keying note above).
func newRemoteSnapshotter(rx *runExec, mgr *rollback.SnapshotManager, changeID string) *remoteSnapshotter {
	return &remoteSnapshotter{rx: rx, mgr: mgr, key: changeID, kind: rollback.SnapshotTypeFile}
}

// CaptureForStep pulls each declared SnapshotPaths entry from the target
// and stores it in the snapshot store under the change key. Steps
// declaring no paths (and not a built-in database capture) produce an
// audit-only snapshot record with empty contents; RestoreForStep refuses
// such a record instead of reporting a successful restore. A capture
// error aborts the run (the closure's abort policy: 快照创建失败则该
// 目标机不进 apply).
func (s *remoteSnapshotter) CaptureForStep(ctx context.Context, runID, target string, step plan.PlanStep) error {
	if step.Rollback == nil {
		return nil // not a snapshot step; the engine filters these already
	}
	// The manager creates the record (and its directory); the contents
	// are then filled from the remote side via the payload API.
	snap, err := s.mgr.CreateSnapshot(ctx, s.key, target, nil, s.kind, map[string]any{
		"step":  step.Name,
		"phase": "before",
	})
	if err != nil {
		return fmt.Errorf("create snapshot record for step %q on %q: %w", step.Name, target, err)
	}
	captureOK := false
	defer func() {
		if !captureOK {
			// A failed schema capture must not remain as an audit-only record that
			// a later restore could mistake for a usable baseline.
			_ = s.mgr.Store().Delete(context.WithoutCancel(ctx), snap.ID)
		}
	}()
	payloads := map[string]string{}
	if rollback.BuiltinSnapshotDomain(step.Module, step.Action) == rollback.SnapshotDomainMySQL {
		ch, target, err := s.rx.channelFor(ctx, target)
		if err != nil {
			return fmt.Errorf("channel for schema snapshot of %q: %w", target, err)
		}
		schemaPayloads, err := s.captureMySQLSchema(ctx, ch, target, step)
		if err != nil {
			return err
		}
		for key, value := range schemaPayloads {
			payloads[key] = value
		}
	}
	if rollback.BuiltinSnapshotDomain(step.Module, step.Action) == rollback.SnapshotDomainPostgres {
		ch, target, err := s.rx.channelFor(ctx, target)
		if err != nil {
			return fmt.Errorf("channel for PostgreSQL schema snapshot of %q: %w", target, err)
		}
		schemaPayloads, err := capturePGSchema(ctx, ch, target, step)
		if err != nil {
			return err
		}
		for key, value := range schemaPayloads {
			payloads[key] = value
		}
	}
	if len(step.Rollback.SnapshotPaths) > 0 {
		ch, _, err := s.rx.channelFor(ctx, target)
		if err != nil {
			return fmt.Errorf("channel for snapshot of %q: %w", target, err)
		}
		filePayloads, err := s.fetchRemoteFiles(ctx, ch, step.Rollback.SnapshotPaths)
		if err != nil {
			return err
		}
		for key, value := range filePayloads {
			payloads[key] = value
		}
	}
	if len(payloads) == 0 {
		captureOK = true
		// Audit-only record: no payload. RestoreForStep refuses it explicitly
		// (a restore that restores nothing must not be counted as completed).
		log.Info("snapshot captured (audit-only, no paths)",
			"run_id", runID,
			"change_id", s.key,
			"target", target,
			"step", step.Name,
			"snapshot_id", snap.ID)
		return nil
	}
	if err := rollback.WriteSnapshotPayloads(snap.Path, payloads); err != nil {
		return fmt.Errorf("store snapshot payload for step %q on %q: %w", step.Name, target, err)
	}
	captureOK = true
	log.Info("snapshot captured",
		"run_id", runID,
		"change_id", s.key,
		"target", target,
		"step", step.Name,
		"files", len(payloads),
		"snapshot_id", snap.ID)
	return nil
}

// CaptureAfterForStep records the post-execution definition of the
// tables a mysql or PostgreSQL DDL snapshot-strategy step touched, so
// a rollback can revert the change in place (mysql.schema_undo /
// pg.schema_undo_apply) instead of only rebuilding a table that no
// longer exists. It is best-effort: a failure is returned to the
// caller, which logs it and continues — the before-state still
// enables whole-table restore.
//
// It is a no-op for steps that are not DDL snapshot steps,
// mirroring CaptureForStep's selectivity.
func (s *remoteSnapshotter) CaptureAfterForStep(ctx context.Context, runID, target string, step plan.PlanStep) error {
	if step.Rollback == nil || step.Rollback.Strategy != "snapshot" {
		return nil
	}
	domain := rollback.BuiltinSnapshotDomain(step.Module, step.Action)
	isMySQL := domain == rollback.SnapshotDomainMySQL
	isPG := domain == rollback.SnapshotDomainPostgres
	if !isMySQL && !isPG {
		return nil
	}
	ch, targetDesc, err := s.rx.channelFor(ctx, target)
	if err != nil {
		return fmt.Errorf("channel for post-apply schema snapshot of %q: %w", target, err)
	}
	var schemaPayloads map[string]string
	if isMySQL {
		schemaPayloads, err = s.captureMySQLSchema(ctx, ch, targetDesc, step)
	} else {
		full, captureErr := capturePGSchema(ctx, ch, targetDesc, step)
		if captureErr != nil {
			return captureErr
		}
		// Only the DDL manifests feed the in-place undo; a
		// DML-only step captured full payloads and rolls back
		// by whole-row restore, so it needs no after-state.
		schemaPayloads = make(map[string]string, len(full))
		for key, value := range full {
			if strings.HasPrefix(key, pgSchemaPayloadPrefix) {
				schemaPayloads[key] = value
			}
		}
	}
	if err != nil {
		return err
	}
	if len(schemaPayloads) == 0 {
		return nil
	}
	snap, err := s.mgr.CreateSnapshot(ctx, s.key, target, nil, s.kind, map[string]any{
		"step":  step.Name,
		"phase": "after",
	})
	if err != nil {
		return fmt.Errorf("create after-snapshot record for step %q on %q: %w", step.Name, target, err)
	}
	if err := rollback.WriteSnapshotPayloads(snap.Path, schemaPayloads); err != nil {
		return fmt.Errorf("store after-snapshot payload for step %q on %q: %w", step.Name, target, err)
	}
	log.Info("post-apply schema snapshot captured",
		"run_id", runID,
		"change_id", s.key,
		"target", target,
		"step", step.Name,
		"tables", len(schemaPayloads),
		"snapshot_id", snap.ID)
	return nil
}

// RestoreForStep pushes the captured files back to the target. Lookup goes
// through the change key (see the Keying note on the struct), NOT the
// passed runID — the manual RollbackChange path passes its own execution
// id, which never captured anything. Fails closed: no snapshot for the
// (change, target, step) → error (operators must see an unrestorable
// step, never a silent skip).
func (s *remoteSnapshotter) RestoreForStep(ctx context.Context, runID, target string, step plan.PlanStep) error {
	snaps, err := s.mgr.Store().List(ctx, s.key, target)
	if err != nil {
		return fmt.Errorf("list snapshots for %q/%q: %w", s.key, target, err)
	}
	// Find the BEFORE snapshot recorded for this step (metadata
	// carries the step name and capture phase; the latest
	// before-phase capture wins — a re-run supersedes). Snapshots
	// written before the phase discriminator existed carry no
	// phase and are treated as before.
	snap := latestSnapshotMatching(snaps, func(candidate *rollback.Snapshot) bool {
		name, _ := candidate.Metadata["step"].(string)
		phase, _ := candidate.Metadata["phase"].(string)
		return name == step.Name && phase != "after"
	})
	if snap == nil {
		return fmt.Errorf("no snapshot recorded for step %q on %q (change %q)", step.Name, target, s.key)
	}

	payloads, err := rollback.ReadSnapshotPayloads(snap.Path)
	if err != nil {
		return fmt.Errorf("read snapshot %q: %w", snap.ID, err)
	}
	if isPGSchemaStep(step) && !hasPGSchemaPayload(payloads) {
		return fmt.Errorf("snapshot %q for pg.query step %q contains no restorable PostgreSQL DDL payload (legacy or audit-only record)", snap.ID, step.Name)
	}
	if len(payloads) == 0 {
		// Audit-only snapshot (no declared paths, no built-in database
		// payload): there is nothing to restore. Return an error rather than
		// nil: the rollback manager counts a nil error as a completed
		// compensation, which would turn "captured nothing" into "restored".
		return fmt.Errorf("snapshot %q for step %q has no payload to restore (audit-only capture: no snapshot_paths and no built-in database payload)", snap.ID, step.Name)
	}

	ch, targetDesc, err := s.rx.channelFor(ctx, target)
	if err != nil {
		return fmt.Errorf("channel for snapshot restore on %q: %w", target, err)
	}
	keys := make([]string, 0, len(payloads))
	for key := range payloads {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	pgExisting, err := s.pgExistingTables(ctx, ch, targetDesc, target, step, keys)
	if err != nil {
		return err
	}
	pgRestoredAsSet := false
	if !anyTrue(pgExisting) {
		pgRestoredAsSet, err = restorePGSchemaSet(ctx, ch, targetDesc, step, keys, payloads)
		if err != nil {
			return err
		}
	}
	// Revert the schema (in-place undo or whole rebuild) BEFORE restoring
	// rows: the full-row restore guard requires the current DDL to equal
	// the baseline, which only holds once the schema change has been
	// undone. A mixed DDL+DML table is still in its after-state until the
	// schema payload reverts it, so the row baseline must come after.
	if err := s.restorePayloads(ctx, ch, targetDesc, target, step, keys, payloads, pgExisting, pgRestoredAsSet); err != nil {
		return err
	}
	if _, err := restorePGFullPayloads(ctx, ch, targetDesc, step, keys, payloads); err != nil {
		return err
	}
	log.Info("snapshot restored",
		"run_id", runID,
		"change_id", s.key,
		"target", target,
		"step", step.Name,
		"files", len(payloads),
		"snapshot_id", snap.ID)
	return nil
}

// pgExistingTables probes which PostgreSQL schema relations still
// exist on the target. A present relation was altered in place, so
// its rollback is the generated undo rather than a whole-table
// rebuild; probing up front also lets the multi-table set restore
// run only when every schema relation is missing.
func (s *remoteSnapshotter) pgExistingTables(ctx context.Context, ch channel.Channel, targetDesc channel.Target, target string, step plan.PlanStep, keys []string) (map[string]bool, error) {
	existing := map[string]bool{}
	if !isPGSchemaStep(step) {
		return existing, nil
	}
	for _, key := range keys {
		table, ok := strings.CutPrefix(key, pgSchemaPayloadPrefix)
		if !ok {
			continue
		}
		present, err := s.pgTableExists(ctx, ch, targetDesc, step.Args, table)
		if err != nil {
			return nil, fmt.Errorf("probe PostgreSQL schema %q existence on %q: %w", table, target, err)
		}
		existing[table] = present
	}
	return existing, nil
}

// restorePayloads writes each captured payload back to the target.
// PostgreSQL schema payloads revert in place when the relation
// still exists and are rebuilt whole when it is missing; MySQL
// schema payloads do the same via mysql.schema_undo; anything else
// is a plain file restore. Full row payloads are skipped here and
// restored by restorePGFullPayloads after the schema has been
// reverted, never uploaded as files.
func (s *remoteSnapshotter) restorePayloads(ctx context.Context, ch channel.Channel, targetDesc channel.Target, target string, step plan.PlanStep, keys []string, payloads map[string]string, pgExisting map[string]bool, pgRestoredAsSet bool) error {
	for _, origPath := range keys {
		content := payloads[origPath]
		if strings.HasPrefix(origPath, pgFullPayloadPrefix) {
			continue
		}
		if table, ok := strings.CutPrefix(origPath, pgSchemaPayloadPrefix); ok {
			if pgRestoredAsSet {
				continue
			}
			if pgExisting[table] {
				// The table is still present — the change
				// altered it in place. Revert it with the
				// generated undo (pg.schema_undo_apply) from
				// the before/after pair, rather than refusing
				// as a whole-table restore would.
				if err := s.undoPGSchema(ctx, ch, targetDesc, target, step, table, content); err != nil {
					return fmt.Errorf("undo PostgreSQL schema %q on %q: %w", table, target, err)
				}
				continue
			}
			args := cloneStepArgs(step.Args)
			args["table"] = table
			args["snapshot"] = content
			out, err := pg.New().Execute(ctx, "schema_restore", executor.ModuleInput{
				Action: "schema_restore", Args: args, Target: targetDesc, Channel: ch,
			})
			if err != nil {
				return fmt.Errorf("restore PostgreSQL schema %q on %q: %w", table, target, err)
			}
			if out.ExitCode != 0 {
				return fmt.Errorf("restore PostgreSQL schema %q on %q failed: %s", table, target, strings.TrimSpace(out.Stderr))
			}
			continue
		}
		if table, ok := strings.CutPrefix(origPath, mysqlSchemaPayloadPrefix); ok {
			exists, err := s.mysqlTableExists(ctx, ch, targetDesc, step.Args, table)
			if err != nil {
				return fmt.Errorf("probe schema %q existence on %q: %w", table, target, err)
			}
			if exists {
				// The table is still present — the change altered it in
				// place. Revert it with the generated undo (mysql.schema_undo)
				// from the before/after pair, rather than refusing as a
				// whole-table restore would.
				if err := s.undoMySQLSchema(ctx, ch, targetDesc, target, step, table, content); err != nil {
					return fmt.Errorf("undo schema %q on %q: %w", table, target, err)
				}
				continue
			}
			args := cloneStepArgs(step.Args)
			args["table"] = table
			args["snapshot"] = content
			out, err := mysql.New().Execute(ctx, "schema_restore", executor.ModuleInput{
				Action: "schema_restore", Args: args, Target: targetDesc, Channel: ch,
			})
			if err != nil {
				return fmt.Errorf("restore schema %q on %q: %w", table, target, err)
			}
			if out.ExitCode != 0 {
				return fmt.Errorf("restore schema %q on %q failed: %s", table, target, strings.TrimSpace(out.Stderr))
			}
			continue
		}
		if err := ch.Upload(ctx, origPath, strings.NewReader(content)); err != nil {
			return fmt.Errorf("restore %q on %q: %w", origPath, target, err)
		}
	}
	return nil
}

// mysqlTableExists probes information_schema for the table. The
// probe is read-only; a non-zero count means the table is still
// present (the change altered it in place), which selects the
// in-place undo path over whole-table restore.
func (s *remoteSnapshotter) mysqlTableExists(ctx context.Context, ch channel.Channel, targetDesc channel.Target, stepArgs map[string]any, table string) (bool, error) {
	args := cloneStepArgs(stepArgs)
	args["sql"] = mysql.ExistenceProbe(table)
	out, err := mysql.New().Execute(ctx, "query", executor.ModuleInput{
		Action: "query", Args: args, Target: targetDesc, Channel: ch,
	})
	if err != nil {
		return false, err
	}
	if out.ExitCode != 0 {
		return false, fmt.Errorf("probe failed: %s", strings.TrimSpace(out.Stderr))
	}
	count, err := strconv.Atoi(strings.TrimSpace(out.Stdout))
	if err != nil {
		return false, fmt.Errorf("probe output not a count: %q", strings.TrimSpace(out.Stdout))
	}
	return count > 0, nil
}

// undoMySQLSchema reverts an in-place mysql DDL change by
// generating the reverse ALTER statements from the before/after
// pair (mysql.schema_undo) and executing them. It is the
// rollback path for a table that still exists; a table that no
// longer exists is rebuilt whole by schema_restore instead.
func (s *remoteSnapshotter) undoMySQLSchema(ctx context.Context, ch channel.Channel, targetDesc channel.Target, target string, step plan.PlanStep, table, beforeContent string) error {
	afterContent, err := s.loadAfterSchema(ctx, target, step, table, mysqlSchemaPayloadPrefix)
	if err != nil {
		return err
	}
	args := cloneStepArgs(step.Args)
	args["before"] = beforeContent
	args["after"] = afterContent
	out, err := mysql.New().Execute(ctx, "schema_undo", executor.ModuleInput{
		Action: "schema_undo", Args: args, Target: targetDesc, Channel: ch,
	})
	if err != nil {
		return fmt.Errorf("generate undo for %q: %w", table, err)
	}
	if out.ExitCode != 0 {
		return fmt.Errorf("generate undo for %q failed: %s", table, strings.TrimSpace(out.Stderr))
	}
	alters := strings.TrimSpace(out.Stdout)
	if alters == "" {
		// Nothing to revert (the before/after pair is identical).
		return nil
	}
	for _, stmt := range splitSQLStatements(alters) {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		qargs := cloneStepArgs(step.Args)
		qargs["sql"] = stmt
		qout, err := mysql.New().Execute(ctx, "query", executor.ModuleInput{
			Action: "query", Args: qargs, Target: targetDesc, Channel: ch,
		})
		if err != nil {
			return fmt.Errorf("apply undo %q for %q: %w", stmt, table, err)
		}
		if qout.ExitCode != 0 {
			return fmt.Errorf("apply undo %q for %q failed: %s", stmt, table, strings.TrimSpace(qout.Stderr))
		}
	}
	log.Info("mysql schema undone",
		"change_id", s.key,
		"target", target,
		"step", step.Name,
		"table", table)
	return nil
}

// loadAfterSchema reads the after-phase snapshot captured by
// CaptureAfterForStep for the same target and step, and returns the stored
// definition of table. Another target's later DDL is never a valid undo basis.
func (s *remoteSnapshotter) loadAfterSchema(ctx context.Context, target string, step plan.PlanStep, table, prefix string) (string, error) {
	snaps, err := s.mgr.Store().List(ctx, s.key, target)
	if err != nil {
		return "", fmt.Errorf("list after-snapshots: %w", err)
	}
	snap := latestSnapshotMatching(snaps, func(candidate *rollback.Snapshot) bool {
		name, _ := candidate.Metadata["step"].(string)
		phase, _ := candidate.Metadata["phase"].(string)
		return name == step.Name && phase == "after"
	})
	if snap == nil {
		return "", fmt.Errorf("no post-apply snapshot for step %q on %q — the after-state was not captured; author the undo manually", step.Name, target)
	}
	payloads, err := rollback.ReadSnapshotPayloads(snap.Path)
	if err != nil {
		return "", fmt.Errorf("read after-snapshot %q: %w", snap.ID, err)
	}
	content, ok := payloads[prefix+table]
	if !ok {
		return "", fmt.Errorf("after-snapshot %q has no definition for table %q", snap.ID, table)
	}
	return content, nil
}

// pgTableExists probes the catalog for the relation. The probe is
// read-only; a "t" answer means the relation is still present (the
// change altered it in place), which selects the in-place undo path
// over whole-relation restore.
func (s *remoteSnapshotter) pgTableExists(ctx context.Context, ch channel.Channel, targetDesc channel.Target, stepArgs map[string]any, table string) (bool, error) {
	args := cloneStepArgs(stepArgs)
	args["sql"] = pg.ExistenceProbe(table)
	out, err := pg.New().Execute(ctx, "query", executor.ModuleInput{
		Action: "query", Args: args, Target: targetDesc, Channel: ch,
	})
	if err != nil {
		return false, err
	}
	if out.ExitCode != 0 {
		return false, fmt.Errorf("probe failed: %s", strings.TrimSpace(out.Stderr))
	}
	return strings.TrimSpace(out.Stdout) == "t", nil
}

// undoPGSchema reverts an in-place PostgreSQL DDL change by
// generating the reverse DDL from the before/after pair
// (pg.schema_undo_apply) and executing it in one transaction. It is
// the rollback path for a relation that still exists; a relation
// that no longer exists is rebuilt whole by schema_restore instead.
func (s *remoteSnapshotter) undoPGSchema(ctx context.Context, ch channel.Channel, targetDesc channel.Target, target string, step plan.PlanStep, table, beforeContent string) error {
	afterContent, err := s.loadAfterSchema(ctx, target, step, table, pgSchemaPayloadPrefix)
	if err != nil {
		return err
	}
	args := cloneStepArgs(step.Args)
	args["before"] = beforeContent
	args["after"] = afterContent
	out, err := pg.New().Execute(ctx, "schema_undo_apply", executor.ModuleInput{
		Action: "schema_undo_apply", Args: args, Target: targetDesc, Channel: ch,
	})
	if err != nil {
		return fmt.Errorf("generate and apply undo for %q: %w", table, err)
	}
	if out.ExitCode != 0 {
		return fmt.Errorf("generate and apply undo for %q failed: %s", table, strings.TrimSpace(out.Stderr))
	}
	log.Info("postgresql schema undone",
		"change_id", s.key,
		"target", targetDesc.Host(),
		"step", step.Name,
		"table", table)
	return nil
}

// anyTrue reports whether any value in the map is true.
func anyTrue(m map[string]bool) bool {
	for _, v := range m {
		if v {
			return true
		}
	}
	return false
}

// splitSQLStatements splits generated undo output on the
// statement terminators the generator emits (one ALTER per line,
// each terminated with ';').
func splitSQLStatements(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		out = append(out, strings.TrimSuffix(line, ";"))
	}
	return out
}

// latestSnapshotMatching chooses the newest capture without relying on store
// iteration order. Snapshot IDs are random, so reverse filepath.Walk order is
// not a chronology. The ID tie-break makes equal timestamps deterministic; it
// does not claim to recover creation order within the same clock tick.
func latestSnapshotMatching(snaps []*rollback.Snapshot, matches func(*rollback.Snapshot) bool) *rollback.Snapshot {
	var latest *rollback.Snapshot
	for _, candidate := range snaps {
		if candidate == nil || !matches(candidate) {
			continue
		}
		if latest == nil || candidate.CreatedAt.After(latest.CreatedAt) ||
			(candidate.CreatedAt.Equal(latest.CreatedAt) && candidate.ID > latest.ID) {
			latest = candidate
		}
	}
	return latest
}

const (
	mysqlSchemaPayloadPrefix = "__mysql_schema__/"
	pgSchemaPayloadPrefix    = "__pg_schema__/"
	pgFullPayloadPrefix      = "__pg_full__/"
)

func isPGSchemaStep(step plan.PlanStep) bool {
	return rollback.BuiltinSnapshotDomain(step.Module, step.Action) == rollback.SnapshotDomainPostgres
}

func hasPGSchemaPayload(payloads map[string]string) bool {
	for key := range payloads {
		if strings.HasPrefix(key, pgSchemaPayloadPrefix) || strings.HasPrefix(key, pgFullPayloadPrefix) {
			return true
		}
	}
	return false
}

func cloneStepArgs(in map[string]any) map[string]any {
	out := make(map[string]any, len(in)+1)
	for k, v := range in {
		out[k] = v
	}
	return out
}

// captureMySQLSchema records one canonical CREATE statement per affected table.
// Only DDL-only steps are eligible: row changes are outside what a schema
// snapshot can restore, and a partial recovery must never call itself a full
// rollback. DML, DBDDL and unread statements therefore fail closed here.
func (s *remoteSnapshotter) captureMySQLSchema(ctx context.Context, ch channel.Channel, target channel.Target, step plan.PlanStep) (map[string]string, error) {
	out := map[string]string{}
	raw, _ := step.Args["sql"].(string)
	if strings.TrimSpace(raw) == "" {
		return out, nil
	}
	res, err := sqlreview.Review(raw)
	if err != nil {
		return nil, fmt.Errorf("schema snapshot review: %w", err)
	}
	if res.Verdict == sqlreview.VerdictFail {
		return nil, fmt.Errorf("schema snapshot review failed for step %q", step.Name)
	}
	if res.Impact.Incomplete {
		return nil, fmt.Errorf("schema snapshot review is incomplete for step %q", step.Name)
	}
	var tables []string
	for _, statement := range res.Statements {
		switch statement.Kind {
		case sqlreview.KindInsert, sqlreview.KindUpdate, sqlreview.KindDelete:
			return nil, fmt.Errorf("schema restore supports DDL only; step %q also changes rows and cannot be recovered by a schema snapshot", step.Name)
		case sqlreview.KindDBDDL:
			return nil, fmt.Errorf("schema restore does not cover database-level DDL in step %q", step.Name)
		case sqlreview.KindDDL:
			tables = append(tables, statement.Impact.Writes...)
		}
	}
	tables = sqlguard.SortedUnique(tables)
	for _, table := range tables {
		args := cloneStepArgs(step.Args)
		args["tables"] = []any{table}
		capture, err := mysql.New().Execute(ctx, "schema_snapshot", executor.ModuleInput{
			Action: "schema_snapshot", Args: args, Target: target, Channel: ch,
		})
		if err != nil {
			return nil, fmt.Errorf("capture schema for table %q: %w", table, err)
		}
		if capture.ExitCode != 0 {
			return nil, fmt.Errorf("capture schema for table %q failed: %s", table, strings.TrimSpace(capture.Stderr))
		}
		out[mysqlSchemaPayloadPrefix+table] = strings.TrimSpace(capture.Stdout)
	}
	return out, nil
}

// capturePGSchema records one payload per affected table: a schema-only
// payload for a table the step alters through DDL, a full DDL+rows payload
// for a table whose rows the step changes through DML, and BOTH for a table
// a mixed DDL+DML step touches — the schema payload drives the in-place
// undo, the full payload restores the row baseline. DBDDL and unread
// statements fail before the apply starts because one snapshot cannot claim
// to cover those atomically.
func capturePGSchema(ctx context.Context, ch channel.Channel, target channel.Target, step plan.PlanStep) (map[string]string, error) {
	out := map[string]string{}
	raw, _ := step.Args["sql"].(string)
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("PostgreSQL schema snapshot requires non-empty SQL in step %q", step.Name)
	}
	res, err := sqlreview.ReviewPostgres(raw)
	if err != nil {
		return nil, fmt.Errorf("PostgreSQL schema snapshot review: %w", err)
	}
	if res.Verdict == sqlreview.VerdictFail {
		return nil, fmt.Errorf("PostgreSQL schema snapshot review failed for step %q", step.Name)
	}
	if res.Impact.Incomplete {
		return nil, fmt.Errorf("PostgreSQL schema snapshot review is incomplete for step %q", step.Name)
	}
	var tables, dmlTables []string
	for _, statement := range res.Statements {
		switch statement.Kind {
		case sqlreview.KindInsert, sqlreview.KindUpdate, sqlreview.KindDelete:
			dmlTables = append(dmlTables, statement.Impact.Writes...)
		case sqlreview.KindDBDDL:
			return nil, fmt.Errorf("PostgreSQL schema restore does not cover database-level DDL in step %q", step.Name)
		case sqlreview.KindDDL:
			tables = append(tables, statement.Impact.Writes...)
		}
	}
	ddlTables := sqlguard.SortedUnique(tables)
	rowTables := sqlguard.SortedUnique(dmlTables)
	ddlSet := make(map[string]bool, len(ddlTables))
	for _, table := range ddlTables {
		ddlSet[table] = true
	}
	rowSet := make(map[string]bool, len(rowTables))
	for _, table := range rowTables {
		rowSet[table] = true
	}
	all := sqlguard.SortedUnique(append(append([]string{}, ddlTables...), rowTables...))
	if len(all) == 0 {
		return nil, fmt.Errorf("PostgreSQL schema snapshot found no affected table in step %q; an audit-only record is not a restorable baseline", step.Name)
	}
	for _, table := range all {
		if ddlSet[table] {
			if err := capturePGSchemaDDL(ctx, ch, target, step, table, out); err != nil {
				return nil, err
			}
		}
		if rowSet[table] {
			if err := capturePGFullRows(ctx, ch, target, step, table, out); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// capturePGSchemaDDL stores the schema-only baseline for one table.
func capturePGSchemaDDL(ctx context.Context, ch channel.Channel, target channel.Target, step plan.PlanStep, table string, out map[string]string) error {
	args := cloneStepArgs(step.Args)
	args["tables"] = []any{table}
	capture, err := pg.New().Execute(ctx, "schema_snapshot_ddl", executor.ModuleInput{
		Action: "schema_snapshot_ddl", Args: args, Target: target, Channel: ch,
	})
	if err != nil {
		return fmt.Errorf("capture PostgreSQL schema for table %q: %w", table, err)
	}
	if capture.ExitCode != 0 {
		return fmt.Errorf("capture PostgreSQL schema for table %q failed: %s", table, strings.TrimSpace(capture.Stderr))
	}
	var header struct {
		Table string `json:"table"`
	}
	if err := json.Unmarshal([]byte(capture.Stdout), &header); err != nil || header.Table == "" {
		return fmt.Errorf("capture PostgreSQL schema for table %q returned an invalid versioned payload", table)
	}
	out[pgSchemaPayloadPrefix+header.Table] = capture.Stdout
	return nil
}

// capturePGFullRows stores the full DDL+rows baseline for one table.
// A table referenced through an inbound CASCADE/SET NULL/SET DEFAULT
// foreign key is captured with its transitive cascade closure: the
// manifest records cascade_children and each child is captured too, so
// the restore set can rebuild a parent without cascading into rows the
// snapshot never captured.
func capturePGFullRows(ctx context.Context, ch channel.Channel, target channel.Target, step plan.PlanStep, table string, out map[string]string) error {
	if _, done := out[pgFullPayloadPrefix+table]; done {
		return nil
	}
	args := cloneStepArgs(step.Args)
	args["tables"] = []any{table}
	capture, err := pg.New().Execute(ctx, "schema_snapshot_full", executor.ModuleInput{
		Action: "schema_snapshot_full", Args: args, Target: target, Channel: ch,
	})
	if err != nil {
		return fmt.Errorf("capture full snapshot for table %q: %w", table, err)
	}
	if capture.ExitCode != 0 {
		return fmt.Errorf("capture full snapshot for table %q failed: %s", table, strings.TrimSpace(capture.Stderr))
	}
	var header struct {
		Table           string   `json:"table"`
		CascadeChildren []string `json:"cascade_children"`
	}
	if err := json.Unmarshal([]byte(capture.Stdout), &header); err != nil || header.Table == "" {
		return fmt.Errorf("capture full snapshot for table %q returned an invalid payload", table)
	}
	out[pgFullPayloadPrefix+header.Table] = capture.Stdout
	for _, child := range header.CascadeChildren {
		if err := capturePGFullRows(ctx, ch, target, step, child, out); err != nil {
			return err
		}
	}
	return nil
}

// fetchRemoteFiles pulls each path's contents from the target as base64
// text (one command per file). Paths come from reviewed workflow
// declarations, but they are still single-quoted for the remote shell;
// embedded single quotes use the standard '\” escape.
func (s *remoteSnapshotter) fetchRemoteFiles(ctx context.Context, ch channel.Channel, paths []string) (map[string]string, error) {
	out := make(map[string]string, len(paths))
	for _, p := range paths {
		if p == "" {
			continue
		}
		res, err := ch.Exec(ctx, "base64 "+shellQuoteSingle(p))
		if err != nil {
			return nil, fmt.Errorf("capture %q: %w", p, err)
		}
		if res.ExitCode != 0 {
			return nil, fmt.Errorf("capture %q: exit %d: %s", p, res.ExitCode, strings.TrimSpace(res.Stderr))
		}
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(res.Stdout))
		if err != nil {
			return nil, fmt.Errorf("capture %q: decode: %w", p, err)
		}
		out[p] = string(decoded)
	}
	return out, nil
}

// shellQuoteSingle wraps s in single quotes for a POSIX remote shell,
// escaping embedded single quotes with the '\” sequence.
func shellQuoteSingle(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}
