package pg

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pgDumpLike builds a pg_dump-shaped snapshot: SET guard,
// CREATE TABLE, named constraints as ALTER TABLE ADD
// CONSTRAINT, and an index.
func pgDumpLike(constraints string) string {
	return "SET default_table_access_method = heap;\n" +
		"\nCREATE TABLE public.users (\n" +
		"    id integer NOT NULL,\n" +
		"    email text NOT NULL\n" +
		");\n" +
		constraints +
		"\nCREATE INDEX users_email_idx ON public.users USING btree (email);\n"
}

func TestGeneratePGUndoConstraintAddDrop(t *testing.T) {
	// A CHECK constraint added by the change is dropped by
	// the undo; a PK present before is re-added verbatim.
	before := pgDumpLike("\nALTER TABLE ONLY public.users ADD CONSTRAINT users_pkey PRIMARY KEY (id);\n")
	after := pgDumpLike("\nALTER TABLE ONLY public.users ADD CONSTRAINT users_pkey PRIMARY KEY (id);\n" +
		"\nALTER TABLE ONLY public.users ADD CONSTRAINT users_email_check CHECK (email <> '');\n")
	ddl, err := GeneratePGUndo(before, after)
	require.NoError(t, err)
	require.Len(t, ddl, 1)
	assert.Equal(t, "ALTER TABLE public.users DROP CONSTRAINT users_email_check;", ddl[0])
}

func TestGeneratePGUndoConstraintDroppedRecreated(t *testing.T) {
	before := pgDumpLike("\nALTER TABLE ONLY public.users ADD CONSTRAINT users_pkey PRIMARY KEY (id);\n")
	after := pgDumpLike("")
	ddl, err := GeneratePGUndo(before, after)
	require.NoError(t, err)
	require.Len(t, ddl, 1)
	assert.Equal(t, "ALTER TABLE ONLY public.users ADD CONSTRAINT users_pkey PRIMARY KEY (id);", ddl[0])
}

func TestGeneratePGUndoConstraintChangedRefused(t *testing.T) {
	before := pgDumpLike("\nALTER TABLE ONLY public.users ADD CONSTRAINT users_check CHECK (email <> '');\n")
	after := pgDumpLike("\nALTER TABLE ONLY public.users ADD CONSTRAINT users_check CHECK (email <> 'x');\n")
	_, err := GeneratePGUndo(before, after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "constraint redefinition is not in the safe subset")
}

func TestGeneratePGUndoCompoundAlterRefused(t *testing.T) {
	// A compound ALTER TABLE ADD CONSTRAINT ... ADD CONSTRAINT
	// is outside the safe subset.
	batch := pgDumpLike("") + "\nALTER TABLE ONLY public.users ADD CONSTRAINT a CHECK (id > 0), ADD CONSTRAINT b CHECK (id < 100);\n"
	_, err := GeneratePGUndo(batch, batch)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "compound ALTER TABLE")
}

func TestGeneratePGUndoSerialColumnAdded(t *testing.T) {
	// The change added a serial column: its sequence, the
	// column and the ownership attachment all appear only
	// in after. The undo drops the column; DROP COLUMN
	// cascades the owned sequence away, so neither a
	// separate DROP SEQUENCE nor an OWNED BY NONE detach
	// is emitted.
	before := "SET default_table_access_method = heap;\n\nCREATE TABLE public.users (\n    id integer NOT NULL\n);\n"
	after := "SET default_table_access_method = heap;\n\n" +
		"CREATE SEQUENCE public.users_age_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1;\n" +
		"CREATE TABLE public.users (\n    id integer NOT NULL,\n    age integer DEFAULT nextval('public.users_age_seq'::regclass) NOT NULL\n);\n" +
		"ALTER SEQUENCE public.users_age_seq OWNED BY public.users.age;\n"
	ddl, err := GeneratePGUndo(before, after)
	require.NoError(t, err)
	require.Len(t, ddl, 1)
	assert.Equal(t, "ALTER TABLE public.users DROP COLUMN age;", ddl[0])
}

func TestGeneratePGUndoSerialColumnDropped(t *testing.T) {
	// The change dropped a serial column: the undo recreates
	// the sequence, re-adds the column and re-attaches
	// ownership, in dependency order.
	before := "SET default_table_access_method = heap;\n\n" +
		"CREATE SEQUENCE public.users_age_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1;\n" +
		"CREATE TABLE public.users (\n    id integer NOT NULL,\n    age integer DEFAULT nextval('public.users_age_seq'::regclass) NOT NULL\n);\n" +
		"ALTER SEQUENCE public.users_age_seq OWNED BY public.users.age;\n"
	after := "SET default_table_access_method = heap;\n\nCREATE TABLE public.users (\n    id integer NOT NULL\n);\n"
	ddl, err := GeneratePGUndo(before, after)
	require.NoError(t, err)
	require.Len(t, ddl, 3)
	assert.Equal(t, "CREATE SEQUENCE public.users_age_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1;", ddl[0])
	assert.Equal(t, "ALTER TABLE public.users ADD COLUMN age integer DEFAULT nextval('public.users_age_seq'::regclass) NOT NULL;", ddl[1])
	assert.Equal(t, "ALTER SEQUENCE public.users_age_seq OWNED BY public.users.age;", ddl[2])
}

func TestGeneratePGUndoSequenceOptionChangeRefused(t *testing.T) {
	// A sequence whose options changed is refused, not guessed.
	before := "SET default_table_access_method = heap;\n\nCREATE SEQUENCE public.users_id_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1;\n" +
		"CREATE TABLE public.users (\n    id integer NOT NULL\n);\n"
	after := "SET default_table_access_method = heap;\n\nCREATE SEQUENCE public.users_id_seq START WITH 1 INCREMENT BY 2 NO MINVALUE NO MAXVALUE CACHE 1;\n" +
		"CREATE TABLE public.users (\n    id integer NOT NULL\n);\n"
	_, err := GeneratePGUndo(before, after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sequence redefinition is not in the safe subset")
}

func TestGeneratePGUndoOwnershipChangeRefused(t *testing.T) {
	// Re-pointing a sequence at a different column is
	// refused.
	before := "SET default_table_access_method = heap;\n\nCREATE SEQUENCE public.users_id_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1;\n" +
		"CREATE TABLE public.users (\n    id integer NOT NULL\n);\nALTER SEQUENCE public.users_id_seq OWNED BY public.users.id;\n"
	after := "SET default_table_access_method = heap;\n\nCREATE SEQUENCE public.users_id_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1;\n" +
		"CREATE TABLE public.users (\n    id integer NOT NULL\n);\nALTER SEQUENCE public.users_id_seq OWNED BY public.users.email;\n"
	_, err := GeneratePGUndo(before, after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ownership redefinition is not in the safe subset")
}

func TestGeneratePGUndoOwnershipDetach(t *testing.T) {
	// The change detached an existing sequence from its
	// column; the undo re-attaches it with the before
	// statement.
	before := "SET default_table_access_method = heap;\n\nCREATE SEQUENCE public.users_id_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1;\n" +
		"CREATE TABLE public.users (\n    id integer NOT NULL\n);\nALTER SEQUENCE public.users_id_seq OWNED BY public.users.id;\n"
	after := "SET default_table_access_method = heap;\n\nCREATE SEQUENCE public.users_id_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1;\n" +
		"CREATE TABLE public.users (\n    id integer NOT NULL\n);\n"
	ddl, err := GeneratePGUndo(before, after)
	require.NoError(t, err)
	require.Len(t, ddl, 1)
	assert.Equal(t, "ALTER SEQUENCE public.users_id_seq OWNED BY public.users.id;", ddl[0])
}

func TestGeneratePGUndoRealisticDumpAccepted(t *testing.T) {
	// A realistic pg_dump snapshot carries ALTER TABLE ADD
	// CONSTRAINT and ALTER SEQUENCE OWNED BY; the generator
	// must accept it, not refuse the whole dump.
	before := "SET default_table_access_method = heap;\n" +
		"\nCREATE SEQUENCE public.users_id_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1;\n" +
		"CREATE TABLE public.users (\n" +
		"    id integer DEFAULT nextval('public.users_id_seq'::regclass) NOT NULL,\n" +
		"    email text NOT NULL\n" +
		");\n" +
		"ALTER SEQUENCE public.users_id_seq OWNED BY public.users.id;\n" +
		"ALTER TABLE ONLY public.users ADD CONSTRAINT users_pkey PRIMARY KEY (id);\n" +
		"CREATE INDEX users_email_idx ON public.users USING btree (email);\n"
	after := "SET default_table_access_method = heap;\n" +
		"\nCREATE SEQUENCE public.users_id_seq START WITH 1 INCREMENT BY 1 NO MINVALUE NO MAXVALUE CACHE 1;\n" +
		"CREATE TABLE public.users (\n" +
		"    id integer DEFAULT nextval('public.users_id_seq'::regclass) NOT NULL,\n" +
		"    email text NOT NULL,\n" +
		"    age integer\n" +
		");\n" +
		"ALTER SEQUENCE public.users_id_seq OWNED BY public.users.id;\n" +
		"ALTER TABLE ONLY public.users ADD CONSTRAINT users_pkey PRIMARY KEY (id);\n" +
		"CREATE INDEX users_email_idx ON public.users USING btree (email);\n"
	ddl, err := GeneratePGUndo(before, after)
	require.NoError(t, err)
	require.Len(t, ddl, 1)
	assert.Equal(t, "ALTER TABLE public.users DROP COLUMN age;", ddl[0])
}
