package pg

// undo_apply.go is the application half of D-5 for PostgreSQL.
// pg.schema_undo diffs two snapshots and RETURNS the reverse DDL;
// this action takes the same before/after pair, generates it, and
// applies it to the target through raw psql in one transaction.
//
// It exists because the generated undo contains DROP INDEX, which
// pg.query's destructive guard rejects (correctly — a bare DROP
// INDEX is exactly the operation the guard exists to stop). This
// action never accepts raw SQL from the author: it only ever runs
// statements produced by GeneratePGUndo, so the destructive-guard
// boundary is preserved — the guard still guards everything a
// workflow can spell, and this is the single escape hatch whose
// input is generator output, not user text.

import (
	"context"
	"fmt"
	"strings"

	"github.com/nexus/levee/internal/executor"
)

// schemaUndoApply is the pg.schema_undo_apply action: generate the
// reverse DDL for an in-place schema change (pg.schema_undo) and
// apply it through psql in a single transaction. It is the rollback
// path for a table that still exists; a table that no longer exists
// is rebuilt whole by pg.schema_restore instead.
func (m *Module) schemaUndoApply(ctx context.Context, input executor.ModuleInput) (*executor.ModuleOutput, error) {
	before, err := stringArg(input.Args, "before")
	if err != nil {
		return nil, fmt.Errorf("pg.schema_undo_apply: %w", err)
	}
	after, err := stringArg(input.Args, "after")
	if err != nil {
		return nil, fmt.Errorf("pg.schema_undo_apply: %w", err)
	}
	if err := refuseSnapshotPassword(input.Args, "pg.schema_undo_apply"); err != nil {
		return nil, err
	}

	ddl, err := GeneratePGUndo(before, after)
	if err != nil {
		return nil, fmt.Errorf("pg.schema_undo_apply: generate undo: %w", err)
	}
	if len(ddl) == 0 {
		// The before/after pair is identical: nothing to revert.
		return &executor.ModuleOutput{ExitCode: 0, Stdout: "no schema change to undo\n", Changed: false}, nil
	}

	// One transaction so a multi-statement undo (drop a column,
	// re-add another, drop an index) is all-or-nothing; ON_ERROR_STOP
	// makes psql abort and exit non-zero on the first failing
	// statement, which rolls the transaction back.
	var script strings.Builder
	script.WriteString("BEGIN;\n")
	for _, stmt := range ddl {
		script.WriteString(stmt)
		script.WriteString("\n")
	}
	script.WriteString("COMMIT;\n")

	conn := connFromArgs(input)
	out, err := runPsql(ctx, input.Channel, conn, script.String())
	if err != nil {
		return nil, fmt.Errorf("pg.schema_undo_apply: apply undo: %w", err)
	}
	if out.ExitCode != 0 {
		return out, fmt.Errorf("pg.schema_undo_apply: apply undo failed: %s", strings.TrimSpace(out.Stderr))
	}
	out.Changed = true
	out.Stdout = strings.TrimSpace(out.Stdout)
	return out, nil
}
