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
	// age was added -> drop it.
	assert.Equal(t, "ALTER TABLE public.users DROP COLUMN age;", ddl[0])
	// name was dropped -> re-add it with the before definition.
	assert.Equal(t, "ALTER TABLE public.users ADD COLUMN name text;", ddl[1])
	// idx_users_age was added -> drop it.
	assert.Equal(t, "DROP INDEX idx_users_age;", ddl[2])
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

func TestGeneratePGUndoColumnChangeRefused(t *testing.T) {
	after := strings.Replace(pgBefore, "name text", "name varchar(64)", 1)
	_, err := GeneratePGUndo(pgBefore, after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in the safe subset")
}

func TestGeneratePGUndoDifferentTablesRefused(t *testing.T) {
	after := strings.Replace(pgAfter, "public.users", "public.accounts", -1)
	_, err := GeneratePGUndo(pgBefore, after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "different tables")
}

func TestGeneratePGUndoUnparseableRefused(t *testing.T) {
	_, err := GeneratePGUndo("CREATE TABLE public.users (id integer", pgAfter)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "before snapshot")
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
