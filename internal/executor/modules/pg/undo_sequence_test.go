package pg

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seqBase is a pg_dump-style snapshot skeleton carrying
// one standalone sequence plus its owning table, so a
// test can vary only the sequence option set.
const seqBase = "SET default_table_access_method = heap;\n" +
	"\nCREATE SEQUENCE public.users_id_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1 NO CYCLE;\n" +
	"CREATE TABLE public.users (\n    id integer NOT NULL\n);\n" +
	"ALTER SEQUENCE public.users_id_seq OWNED BY public.users.id;\n"

func TestGeneratePGUndoSequenceIncrementInverted(t *testing.T) {
	before := seqBase
	after := "SET default_table_access_method = heap;\n" +
		"\nCREATE SEQUENCE public.users_id_seq START WITH 1 INCREMENT BY 2 NO MINVALUE NO MAXVALUE CACHE 1 NO CYCLE;\n" +
		"CREATE TABLE public.users (\n    id integer NOT NULL\n);\n" +
		"ALTER SEQUENCE public.users_id_seq OWNED BY public.users.id;\n"
	ddl, err := GeneratePGUndo(before, after)
	require.NoError(t, err)
	require.Len(t, ddl, 1)
	assert.Equal(t, "ALTER SEQUENCE public.users_id_seq INCREMENT BY 1;", ddl[0])
}

func TestGeneratePGUndoSequenceCacheAndCycleInverted(t *testing.T) {
	before := seqBase
	after := "SET default_table_access_method = heap;\n" +
		"\nCREATE SEQUENCE public.users_id_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 5 CYCLE;\n" +
		"CREATE TABLE public.users (\n    id integer NOT NULL\n);\n" +
		"ALTER SEQUENCE public.users_id_seq OWNED BY public.users.id;\n"
	ddl, err := GeneratePGUndo(before, after)
	require.NoError(t, err)
	require.Len(t, ddl, 1)
	assert.Equal(t, "ALTER SEQUENCE public.users_id_seq CACHE 1 NO CYCLE;", ddl[0])
}

func TestGeneratePGUndoSequenceMinValueInverted(t *testing.T) {
	before := seqBase
	after := "SET default_table_access_method = heap;\n" +
		"\nCREATE SEQUENCE public.users_id_seq START WITH 1 INCREMENT BY 1 MINVALUE 0 NO MAXVALUE CACHE 1 NO CYCLE;\n" +
		"CREATE TABLE public.users (\n    id integer NOT NULL\n);\n" +
		"ALTER SEQUENCE public.users_id_seq OWNED BY public.users.id;\n"
	ddl, err := GeneratePGUndo(before, after)
	require.NoError(t, err)
	require.Len(t, ddl, 1)
	assert.Equal(t, "ALTER SEQUENCE public.users_id_seq NO MINVALUE;", ddl[0])
}

func TestGeneratePGUndoSequenceStartChangeRefused(t *testing.T) {
	// START WITH records the start value, not the current
	// position the change leaves behind; restoring it would
	// not undo the drift, so the change is refused.
	before := seqBase
	after := "SET default_table_access_method = heap;\n" +
		"\nCREATE SEQUENCE public.users_id_seq START WITH 100 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1 NO CYCLE;\n" +
		"CREATE TABLE public.users (\n    id integer NOT NULL\n);\n" +
		"ALTER SEQUENCE public.users_id_seq OWNED BY public.users.id;\n"
	_, err := GeneratePGUndo(before, after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sequence option redefinition is not in the safe subset")
}

func TestGeneratePGUndoSequenceExplicitOnlyInOneRefused(t *testing.T) {
	// An option explicit in only one snapshot means the
	// other's value is an engine default the generator
	// cannot reconstruct; refuse rather than guess.
	before := "SET default_table_access_method = heap;\n" +
		"\nCREATE SEQUENCE public.users_id_seq START WITH 1 INCREMENT BY 1 CACHE 1;\n" +
		"CREATE TABLE public.users (\n    id integer NOT NULL\n);\n"
	after := "SET default_table_access_method = heap;\n" +
		"\nCREATE SEQUENCE public.users_id_seq START WITH 1 INCREMENT BY 1;\n" +
		"CREATE TABLE public.users (\n    id integer NOT NULL\n);\n"
	_, err := GeneratePGUndo(before, after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sequence option redefinition is not in the safe subset")
}

func TestGeneratePGUndoSequenceUnrecognizedOptionRefused(t *testing.T) {
	// AS integer is a real sequence option the generator
	// cannot read; the change is refused, not guessed.
	before := "SET default_table_access_method = heap;\n" +
		"\nCREATE SEQUENCE public.users_id_seq AS integer START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1 NO CYCLE;\n" +
		"CREATE TABLE public.users (\n    id integer NOT NULL\n);\n"
	after := "SET default_table_access_method = heap;\n" +
		"\nCREATE SEQUENCE public.users_id_seq AS bigint START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1 NO CYCLE;\n" +
		"CREATE TABLE public.users (\n    id integer NOT NULL\n);\n"
	_, err := GeneratePGUndo(before, after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unrecognized sequence option")
}

func TestGeneratePGUndoSequenceUnchangedSilent(t *testing.T) {
	ddl, err := GeneratePGUndo(seqBase, seqBase)
	require.NoError(t, err)
	assert.Empty(t, ddl)
}

func TestGeneratePGUndoSequenceOptionWithColumnDropOrder(t *testing.T) {
	// The option restore runs before the column re-add,
	// matching the recreate-then-repair ordering.
	before := "SET default_table_access_method = heap;\n" +
		"\nCREATE SEQUENCE public.users_id_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1 NO CYCLE;\n" +
		"CREATE TABLE public.users (\n    id integer NOT NULL,\n    age integer\n);\n" +
		"ALTER SEQUENCE public.users_id_seq OWNED BY public.users.id;\n"
	after := "SET default_table_access_method = heap;\n" +
		"\nCREATE SEQUENCE public.users_id_seq START WITH 1 INCREMENT BY 2 NO MINVALUE NO MAXVALUE CACHE 1 NO CYCLE;\n" +
		"CREATE TABLE public.users (\n    id integer NOT NULL\n);\n" +
		"ALTER SEQUENCE public.users_id_seq OWNED BY public.users.id;\n"
	ddl, err := GeneratePGUndo(before, after)
	require.NoError(t, err)
	require.Len(t, ddl, 2)
	assert.Equal(t, "ALTER SEQUENCE public.users_id_seq INCREMENT BY 1;", ddl[0])
	assert.Equal(t, "ALTER TABLE public.users ADD COLUMN age integer;", ddl[1])
}
