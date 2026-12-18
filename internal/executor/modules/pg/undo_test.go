package pg

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/executor"
)

const pgBefore = "SET default_table_access_method = heap;\n" +
	"\nCREATE TABLE public.users (\n" +
	"    id integer NOT NULL,\n" +
	"    name text\n" +
	");\n" +
	"\nCREATE INDEX idx_users_name ON public.users USING btree (name);\n"

// pgAfter adds an age column and an index on it, and drops name.
const pgAfter = "SET default_table_access_method = heap;\n" +
	"\nCREATE TABLE public.users (\n" +
	"    id integer NOT NULL,\n" +
	"    age integer\n" +
	");\n" +
	"\nCREATE INDEX idx_users_age ON public.users USING btree (age);\n"

func TestGeneratePGUndoAddDropColumnAndIndex(t *testing.T) {
	ddl, err := GeneratePGUndo(pgBefore, pgAfter)
	require.NoError(t, err)
	require.Len(t, ddl, 4)
	// idx_users_age was added -> drop it first: dropping the
	// column would cascade the index away.
	assert.Equal(t, "DROP INDEX idx_users_age;", ddl[0])
	// age was added -> drop it.
	assert.Equal(t, "ALTER TABLE public.users DROP COLUMN age;", ddl[1])
	// name was dropped -> re-add it with the before definition.
	assert.Equal(t, "ALTER TABLE public.users ADD COLUMN name text;", ddl[2])
	// idx_users_name was dropped -> recreate it.
	assert.Equal(t, "CREATE INDEX idx_users_name ON public.users USING btree (name);", ddl[3])
}

func TestGeneratePGUndoNoChangeIsEmpty(t *testing.T) {
	ddl, err := GeneratePGUndo(pgBefore, pgBefore)
	require.NoError(t, err)
	assert.Empty(t, ddl)
}

func TestGeneratePGUndoIndexRecreated(t *testing.T) {
	// An index present in before but absent in after is recreated.
	after := strings.Replace(pgBefore, "CREATE INDEX idx_users_name", "-- dropped", 1)
	ddl, err := GeneratePGUndo(pgBefore, after)
	require.NoError(t, err)
	require.Len(t, ddl, 1)
	assert.Equal(t, "CREATE INDEX idx_users_name ON public.users USING btree (name);", ddl[0])
}

func TestGeneratePGUndoIndexRedefined(t *testing.T) {
	// A same-named index whose definition changed between the
	// snapshots is reversed by dropping the after definition
	// (removal phase) and re-creating the before definition
	// (recreation phase), so the index returns to its exact
	// pre-change shape.
	t.Run("btree redefinition", func(t *testing.T) {
		after := strings.Replace(pgBefore, "USING btree (name)", "USING btree (lower(name))", 1)
		ddl, err := GeneratePGUndo(pgBefore, after)
		require.NoError(t, err)
		assert.Equal(t, []string{
			"DROP INDEX idx_users_name;",
			"CREATE INDEX idx_users_name ON public.users USING btree (name);",
		}, ddl)
	})
	t.Run("unique redefinition", func(t *testing.T) {
		before := strings.Replace(pgBefore, "CREATE INDEX idx_users_name", "CREATE UNIQUE INDEX idx_users_name", 1)
		after := strings.Replace(before, "USING btree (name)", "USING btree (lower(name))", 1)
		ddl, err := GeneratePGUndo(before, after)
		require.NoError(t, err)
		assert.Equal(t, []string{
			"DROP INDEX idx_users_name;",
			"CREATE UNIQUE INDEX idx_users_name ON public.users USING btree (name);",
		}, ddl)
	})
}

func TestGeneratePGUndoColumnChangeRefused(t *testing.T) {
	after := strings.Replace(pgBefore, "name text", "name varchar(64)", 1)
	_, err := GeneratePGUndo(pgBefore, after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in the safe subset")
}

func TestGeneratePGUndoDifferentTablesRefused(t *testing.T) {
	after := strings.ReplaceAll(pgAfter, "public.users", "public.accounts")
	_, err := GeneratePGUndo(pgBefore, after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "different tables")
}

func TestGeneratePGUndoUnparseableRefused(t *testing.T) {
	_, err := GeneratePGUndo("CREATE TABLE public.users (id integer", pgAfter)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "before snapshot")
}

func TestGeneratePGUndoPartitionedTableRefused(t *testing.T) {
	partitioned := "SET default_table_access_method = heap;\n" +
		"\nCREATE TABLE public.events (\n" +
		"    id integer NOT NULL,\n" +
		"    at timestamp\n" +
		") PARTITION BY RANGE (at);\n"
	_, err := GeneratePGUndo(partitioned, partitioned)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "partitioned table")
}

func TestGeneratePGUndoPartitionOfRefused(t *testing.T) {
	partitionOf := "SET default_table_access_method = heap;\n" +
		"\nCREATE TABLE public.events_2026 PARTITION OF public.events FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');\n"
	_, err := GeneratePGUndo(partitionOf, partitionOf)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "partitioned table")
}

func TestSchemaUndoActionIsPure(t *testing.T) {
	m := New()
	out, err := m.schemaUndo(executor.ModuleInput{Args: map[string]any{
		"before": pgBefore,
		"after":  pgAfter,
	}})
	require.NoError(t, err)
	assert.Equal(t, 0, out.ExitCode)
	assert.False(t, out.Changed, "schema_undo mutates nothing")
	assert.Contains(t, out.Stdout, "ALTER TABLE public.users DROP COLUMN age;")
}

func TestSchemaUndoActionRequiresBeforeAndAfter(t *testing.T) {
	m := New()
	_, err := m.schemaUndo(executor.ModuleInput{Args: map[string]any{"before": pgBefore}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "after")
}

// snapshotWithCols builds a one-table pg_dump-style
// snapshot whose CREATE TABLE body is the given column
// definitions, so a test can isolate one column change.
func snapshotWithCols(cols string) string {
	return "SET default_table_access_method = heap;\n" +
		"\nCREATE TABLE public.users (\n" +
		"    " + cols + "\n" +
		");\n"
}

func TestGeneratePGUndoNotNullAdded(t *testing.T) {
	// after made the column NOT NULL; the undo relaxes it.
	ddl, err := GeneratePGUndo(
		snapshotWithCols("id integer NOT NULL,\n    name text"),
		snapshotWithCols("id integer NOT NULL,\n    name text NOT NULL"))
	require.NoError(t, err)
	require.Len(t, ddl, 1)
	assert.Equal(t, "ALTER TABLE public.users ALTER COLUMN name DROP NOT NULL;", ddl[0])
}

func TestGeneratePGUndoNotNullDropped(t *testing.T) {
	// after dropped NOT NULL; the undo restores it.
	ddl, err := GeneratePGUndo(
		snapshotWithCols("id integer NOT NULL,\n    name text NOT NULL"),
		snapshotWithCols("id integer NOT NULL,\n    name text"))
	require.NoError(t, err)
	require.Len(t, ddl, 1)
	assert.Equal(t, "ALTER TABLE public.users ALTER COLUMN name SET NOT NULL;", ddl[0])
}

func TestGeneratePGUndoDefaultChanged(t *testing.T) {
	ddl, err := GeneratePGUndo(
		snapshotWithCols("id integer NOT NULL,\n    name text DEFAULT 'anon'::text"),
		snapshotWithCols("id integer NOT NULL,\n    name text DEFAULT 'x'::text"))
	require.NoError(t, err)
	require.Len(t, ddl, 1)
	assert.Equal(t, "ALTER TABLE public.users ALTER COLUMN name SET DEFAULT 'anon'::text;", ddl[0])
}

func TestGeneratePGUndoDefaultRedefined(t *testing.T) {
	// pg_dump emits a serial column's default as a separate
	// SET DEFAULT statement. Redefining that default is
	// reverted by re-applying the before statement, which
	// overwrites the after value.
	before := "SET default_table_access_method = heap;\n" +
		"\nCREATE TABLE public.users (\n" +
		"    id integer NOT NULL,\n" +
		"    name text\n" +
		");\n" +
		"\nALTER TABLE public.users ALTER COLUMN name SET DEFAULT nextval('users_name_seq'::regclass);\n"
	after := "SET default_table_access_method = heap;\n" +
		"\nCREATE TABLE public.users (\n" +
		"    id integer NOT NULL,\n" +
		"    name text\n" +
		");\n" +
		"\nALTER TABLE public.users ALTER COLUMN name SET DEFAULT nextval('other_name_seq'::regclass);\n"
	ddl, err := GeneratePGUndo(before, after)
	require.NoError(t, err)
	require.Len(t, ddl, 1)
	assert.Equal(t, "ALTER TABLE public.users ALTER COLUMN name SET DEFAULT nextval('users_name_seq'::regclass);", ddl[0])
}

func TestGeneratePGUndoDefaultAdded(t *testing.T) {
	// after gained a default; the undo removes it.
	ddl, err := GeneratePGUndo(
		snapshotWithCols("id integer NOT NULL,\n    name text"),
		snapshotWithCols("id integer NOT NULL,\n    name text DEFAULT 'x'::text"))
	require.NoError(t, err)
	require.Len(t, ddl, 1)
	assert.Equal(t, "ALTER TABLE public.users ALTER COLUMN name DROP DEFAULT;", ddl[0])
}

func TestGeneratePGUndoDefaultRemoved(t *testing.T) {
	// after lost the default; the undo restores it.
	ddl, err := GeneratePGUndo(
		snapshotWithCols("id integer NOT NULL,\n    name text DEFAULT 'anon'::text"),
		snapshotWithCols("id integer NOT NULL,\n    name text"))
	require.NoError(t, err)
	require.Len(t, ddl, 1)
	assert.Equal(t, "ALTER TABLE public.users ALTER COLUMN name SET DEFAULT 'anon'::text;", ddl[0])
}

func TestGeneratePGUndoNotNullAndDefaultTogether(t *testing.T) {
	ddl, err := GeneratePGUndo(
		snapshotWithCols("id integer NOT NULL,\n    name text DEFAULT 'anon'::text NOT NULL"),
		snapshotWithCols("id integer NOT NULL,\n    name text DEFAULT 'x'::text"))
	require.NoError(t, err)
	require.Len(t, ddl, 2)
	assert.Equal(t, "ALTER TABLE public.users ALTER COLUMN name SET DEFAULT 'anon'::text;", ddl[0])
	assert.Equal(t, "ALTER TABLE public.users ALTER COLUMN name SET NOT NULL;", ddl[1])
}

func TestGeneratePGUndoColumnConstraintChangeRefused(t *testing.T) {
	// A PRIMARY KEY constraint is not in the reversible subset.
	_, err := GeneratePGUndo(
		snapshotWithCols("id integer NOT NULL,\n    name text"),
		snapshotWithCols("id integer NOT NULL,\n    name text PRIMARY KEY"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in the safe subset")
}

func TestGeneratePGUndoColumnCollateChangeRefused(t *testing.T) {
	// A collation change lands in the "other" constraint text
	// and is refused, not guessed.
	_, err := GeneratePGUndo(
		snapshotWithCols("id integer NOT NULL,\n    name text"),
		snapshotWithCols("id integer NOT NULL,\n    name text COLLATE pg_catalog.\"C\""))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in the safe subset")
}

func TestGeneratePGUndoColumnRenameRefused(t *testing.T) {
	// A rename keeps the definition but changes the name.
	// Inverting it as DROP+ADD would destroy the renamed
	// column's data, so the generator refuses.
	_, err := GeneratePGUndo(
		snapshotWithCols("id integer NOT NULL,\n    name text"),
		snapshotWithCols("id integer NOT NULL,\n    full_name text"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "probable column rename")
}

func TestGeneratePGUndoDropAddDifferentDefsStillInverted(t *testing.T) {
	// A genuine drop+add of differently-defined columns is
	// not a rename and stays invertible.
	ddl, err := GeneratePGUndo(
		snapshotWithCols("id integer NOT NULL,\n    name text"),
		snapshotWithCols("id integer NOT NULL,\n    nickname varchar(64)"))
	require.NoError(t, err)
	require.Len(t, ddl, 2)
	assert.Equal(t, "ALTER TABLE public.users DROP COLUMN nickname;", ddl[0])
	assert.Equal(t, "ALTER TABLE public.users ADD COLUMN name text;", ddl[1])
}
