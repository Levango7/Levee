package pg

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/executor"
)

// pgTrigFunc is a trigger function definition, identical in
// both snapshots whenever the trigger recreation guard is
// expected to pass.
const pgTrigFunc = "SET default_table_access_method = heap;\n" +
	"\nCREATE FUNCTION public.audit_user() RETURNS trigger\n" +
	"    LANGUAGE plpgsql\n" +
	"    AS $$BEGIN RAISE NOTICE 'audit'; END$$;\n"

// pgTrigTable is a one-table snapshot carrying a trigger
// that fires the pgTrigFunc function.
const pgTrigTable = "SET default_table_access_method = heap;\n" +
	"\nCREATE TABLE public.users (\n" +
	"    id integer NOT NULL,\n" +
	"    name text\n" +
	");\n" +
	"\nCREATE TRIGGER trg_audit AFTER INSERT ON public.users FOR EACH ROW EXECUTE FUNCTION public.audit_user();\n"

// pgTrigFuncAndTable pairs the function definition with the
// table and trigger that execute it.
const pgTrigFuncAndTable = pgTrigFunc + pgTrigTable

func TestGeneratePGUndoTriggerAddedIsDropped(t *testing.T) {
	// after gained trg_audit together with its function;
	// the undo cannot drop the function (CREATE/DROP
	// FUNCTION is outside the safe subset), so the whole
	// undo is refused rather than silently leaving the
	// added function behind.
	before := "SET default_table_access_method = heap;\n" +
		"\nCREATE TABLE public.users (\n" +
		"    id integer NOT NULL,\n" +
		"    name text\n" +
		");\n"
	after := "SET default_table_access_method = heap;\n" +
		"\nCREATE TABLE public.users (\n" +
		"    id integer NOT NULL,\n" +
		"    name text\n" +
		");\n" +
		"\nCREATE TRIGGER trg_audit AFTER INSERT ON public.users FOR EACH ROW EXECUTE FUNCTION public.audit_user();\n" +
		"\nCREATE FUNCTION public.audit_user() RETURNS trigger\n" +
		"    LANGUAGE plpgsql\n" +
		"    AS $$BEGIN RAISE NOTICE 'audit'; END$$;\n"
	_, err := GeneratePGUndo(before, after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "trigger function")
}

func TestGeneratePGUndoTriggerRemovedIsRecreated(t *testing.T) {
	// after lost trg_audit; the undo recreates it, with the
	// trigger function still present and unchanged in after.
	after := "SET default_table_access_method = heap;\n" +
		"\nCREATE TABLE public.users (\n" +
		"    id integer NOT NULL,\n" +
		"    name text\n" +
		");\n" +
		"\nCREATE FUNCTION public.audit_user() RETURNS trigger\n" +
		"    LANGUAGE plpgsql\n" +
		"    AS $$BEGIN RAISE NOTICE 'audit'; END$$;\n"
	ddl, err := GeneratePGUndo(pgTrigFuncAndTable, after)
	require.NoError(t, err)
	require.Len(t, ddl, 1)
	assert.Equal(t, "CREATE TRIGGER trg_audit AFTER INSERT ON public.users FOR EACH ROW EXECUTE FUNCTION public.audit_user();", ddl[0])
}

func TestGeneratePGUndoTriggerRedefined(t *testing.T) {
	// The same trigger name carries a different definition
	// in after; the undo drops the after definition and
	// re-creates the before one, guarded by the unchanged
	// trigger function.
	before := pgTrigFuncAndTable
	after := "SET default_table_access_method = heap;\n" +
		"\nCREATE FUNCTION public.audit_user() RETURNS trigger\n" +
		"    LANGUAGE plpgsql\n" +
		"    AS $$BEGIN RAISE NOTICE 'audit'; END$$;\n" +
		"\nCREATE TABLE public.users (\n" +
		"    id integer NOT NULL,\n" +
		"    name text\n" +
		");\n" +
		"\nCREATE TRIGGER trg_audit BEFORE INSERT ON public.users FOR EACH ROW EXECUTE FUNCTION public.audit_user();\n"
	ddl, err := GeneratePGUndo(before, after)
	require.NoError(t, err)
	require.Len(t, ddl, 2)
	assert.Equal(t, "DROP TRIGGER trg_audit ON public.users;", ddl[0])
	assert.Equal(t, "CREATE TRIGGER trg_audit AFTER INSERT ON public.users FOR EACH ROW EXECUTE FUNCTION public.audit_user();", ddl[1])
}

func TestGeneratePGUndoTriggerRedefinedRefusedWhenFunctionChanged(t *testing.T) {
	// A redefined trigger whose function body was also
	// redefined is refused: re-creating the before trigger
	// would fire a function whose body the change modified.
	before := pgTrigFuncAndTable
	after := "SET default_table_access_method = heap;\n" +
		"\nCREATE FUNCTION public.audit_user() RETURNS trigger\n" +
		"    LANGUAGE plpgsql\n" +
		"    AS $$BEGIN RAISE NOTICE 'changed'; END$$;\n" +
		"\nCREATE TABLE public.users (\n" +
		"    id integer NOT NULL,\n" +
		"    name text\n" +
		");\n" +
		"\nCREATE TRIGGER trg_audit BEFORE INSERT ON public.users FOR EACH ROW EXECUTE FUNCTION public.audit_user();\n"
	_, err := GeneratePGUndo(before, after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "trigger function redefinition")
}

func TestGeneratePGUndoTriggerRecreateRefusedWhenFunctionDropped(t *testing.T) {
	// after dropped the trigger's function too, so recreating
	// the trigger would need CREATE FUNCTION, which is outside
	// the safe subset.
	after := "SET default_table_access_method = heap;\n" +
		"\nCREATE TABLE public.users (\n" +
		"    id integer NOT NULL,\n" +
		"    name text\n" +
		");\n"
	_, err := GeneratePGUndo(pgTrigFuncAndTable, after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "CREATE FUNCTION")
}

func TestGeneratePGUndoTriggerRecreateRefusedWhenFunctionChanged(t *testing.T) {
	// after kept the function but changed its definition, so
	// recreating the trigger would fire a different function.
	after := "SET default_table_access_method = heap;\n" +
		"\nCREATE FUNCTION public.audit_user() RETURNS trigger\n" +
		"    LANGUAGE plpgsql\n" +
		"    AS $$BEGIN RAISE NOTICE 'changed'; END$$;\n" +
		"\nCREATE TABLE public.users (\n" +
		"    id integer NOT NULL,\n" +
		"    name text\n" +
		");\n"
	_, err := GeneratePGUndo(pgTrigFuncAndTable, after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "trigger function redefinition")
}

func TestGeneratePGUndoTriggerUnchangedFunctionChangedRefused(t *testing.T) {
	// The trigger itself is unchanged but its function was
	// redefined; without this guard the undo would be empty
	// and silently leave the function in its after state.
	after := "SET default_table_access_method = heap;\n" +
		"\nCREATE TABLE public.users (\n" +
		"    id integer NOT NULL,\n" +
		"    name text\n" +
		");\n" +
		"\nCREATE TRIGGER trg_audit AFTER INSERT ON public.users FOR EACH ROW EXECUTE FUNCTION public.audit_user();\n" +
		"\nCREATE FUNCTION public.audit_user() RETURNS trigger\n" +
		"    LANGUAGE plpgsql\n" +
		"    AS $$BEGIN RAISE NOTICE 'changed'; END$$;\n"
	_, err := GeneratePGUndo(pgTrigFuncAndTable, after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "trigger function redefinition")
}

func TestGeneratePGUndoConstraintTriggerRefused(t *testing.T) {
	// Constraint triggers are internal to foreign keys and
	// outside the safe subset.
	constraintTrig := "SET default_table_access_method = heap;\n" +
		"\nCREATE TABLE public.users (\n" +
		"    id integer NOT NULL,\n" +
		"    name text\n" +
		");\n" +
		"\nCREATE CONSTRAINT TRIGGER trg_c AFTER INSERT ON public.users FROM public.refs NOT DEFERRABLE INITIALLY IMMEDIATE FOR EACH ROW EXECUTE FUNCTION public.f();\n"
	_, err := GeneratePGUndo(constraintTrig, constraintTrig)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "constraint trigger")
}

func TestGeneratePGUndoTriggerDroppedBeforeConstraints(t *testing.T) {
	// after gained a trigger together with its function
	// and an extra column; the function cannot be dropped
	// by the generator, so the undo is refused rather than
	// silently leaving the added function behind.
	before := "SET default_table_access_method = heap;\n" +
		"\nCREATE TABLE public.users (\n" +
		"    id integer NOT NULL,\n" +
		"    name text\n" +
		");\n"
	after := "SET default_table_access_method = heap;\n" +
		"\nCREATE TABLE public.users (\n" +
		"    id integer NOT NULL,\n" +
		"    name text,\n" +
		"    extra text\n" +
		");\n" +
		"\nCREATE TRIGGER trg_audit AFTER INSERT ON public.users FOR EACH ROW EXECUTE FUNCTION public.audit_user();\n" +
		"\nCREATE FUNCTION public.audit_user() RETURNS trigger\n" +
		"    LANGUAGE plpgsql\n" +
		"    AS $$BEGIN RAISE NOTICE 'audit'; END$$;\n"
	_, err := GeneratePGUndo(before, after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "trigger function")
}

func TestGeneratePGUndoTriggerRecreatedAfterTableRebuilt(t *testing.T) {
	// A dropped column, its index and the dropped trigger are
	// all restored; the trigger is recreated last, after the
	// table exists in its before shape again.
	before := "SET default_table_access_method = heap;\n" +
		"\nCREATE TABLE public.users (\n" +
		"    id integer NOT NULL,\n" +
		"    name text\n" +
		");\n" +
		"\nCREATE INDEX idx_users_name ON public.users USING btree (name);\n" +
		"\nCREATE TRIGGER trg_audit AFTER INSERT ON public.users FOR EACH ROW EXECUTE FUNCTION public.audit_user();\n" +
		"\nCREATE FUNCTION public.audit_user() RETURNS trigger\n" +
		"    LANGUAGE plpgsql\n" +
		"    AS $$BEGIN RAISE NOTICE 'audit'; END$$;\n"
	after := "SET default_table_access_method = heap;\n" +
		"\nCREATE TABLE public.users (\n" +
		"    id integer NOT NULL\n" +
		");\n" +
		"\nCREATE FUNCTION public.audit_user() RETURNS trigger\n" +
		"    LANGUAGE plpgsql\n" +
		"    AS $$BEGIN RAISE NOTICE 'audit'; END$$;\n"
	ddl, err := GeneratePGUndo(before, after)
	require.NoError(t, err)
	require.Len(t, ddl, 3)
	assert.Equal(t, "ALTER TABLE public.users ADD COLUMN name text;", ddl[0])
	assert.Equal(t, "CREATE INDEX idx_users_name ON public.users USING btree (name);", ddl[1])
	assert.Equal(t, "CREATE TRIGGER trg_audit AFTER INSERT ON public.users FOR EACH ROW EXECUTE FUNCTION public.audit_user();", ddl[2])
}

func TestTriggerFuncName(t *testing.T) {
	assert.Equal(t, "public.audit_user",
		triggerFuncName("CREATE TRIGGER trg AFTER INSERT ON public.users FOR EACH ROW EXECUTE FUNCTION public.audit_user();"))
	assert.Equal(t, "public.audit_user",
		triggerFuncName("CREATE TRIGGER trg AFTER INSERT ON public.users FOR EACH ROW EXECUTE PROCEDURE public.audit_user();"))
	assert.Equal(t, "audit_user",
		triggerFuncName("CREATE TRIGGER trg AFTER INSERT ON users FOR EACH ROW EXECUTE FUNCTION audit_user()"))
	assert.Equal(t, "",
		triggerFuncName("CREATE TRIGGER trg AFTER INSERT ON users FOR EACH ROW EXECUTE FUNCTION"))
}

func TestGeneratePGUndoTriggerUnchangedIsEmpty(t *testing.T) {
	// The trigger and its function are identical in both
	// snapshots, so the trigger diff is empty.
	ddl, err := GeneratePGUndo(pgTrigFuncAndTable, pgTrigFuncAndTable)
	require.NoError(t, err)
	assert.Empty(t, ddl)
}

func TestSchemaUndoActionTriggerPure(t *testing.T) {
	m := New()
	after := "SET default_table_access_method = heap;\n" +
		"\nCREATE TABLE public.users (\n" +
		"    id integer NOT NULL,\n" +
		"    name text\n" +
		");\n" +
		"\nCREATE FUNCTION public.audit_user() RETURNS trigger\n" +
		"    LANGUAGE plpgsql\n" +
		"    AS $$BEGIN RAISE NOTICE 'audit'; END$$;\n"
	out, err := m.schemaUndo(executor.ModuleInput{Args: map[string]any{
		"before": pgTrigFuncAndTable,
		"after":  after,
	}})
	require.NoError(t, err)
	assert.Equal(t, 0, out.ExitCode)
	assert.False(t, out.Changed, "schema_undo mutates nothing")
	assert.True(t, strings.Contains(out.Stdout, "CREATE TRIGGER trg_audit"), "stdout=%q", out.Stdout)
}
