package plan

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/dsl"
)

func planForPreflightTest(t *testing.T, steps ...dsl.Step) *Plan {
	t.Helper()
	wf := &dsl.Workflow{Meta: dsl.WorkflowMeta{Name: "preflight-test"}, Steps: steps}
	p, err := NewGenerator().Generate(wf, []string{"db-host"})
	require.NoError(t, err)
	require.NotEmpty(t, p.Batches)
	return p
}

func TestGenerateInjectsMandatoryPreflightBeforeMySQLQuery(t *testing.T) {
	p := planForPreflightTest(t, dsl.Step{
		Name: "update-orders", Module: "mysql", Action: "query",
		Args: map[string]any{
			"sql": "UPDATE orders SET a=1 WHERE id=1", "database": "app", "password": "must-not-copy",
		},
	})
	steps := p.Batches[0].Steps
	require.Len(t, steps, 2)
	pf := steps[0]
	assert.Equal(t, "update-orders__levee_preflight", pf.Name)
	assert.Equal(t, "mysql", pf.Module)
	assert.Equal(t, "preflight", pf.Action)
	assert.True(t, pf.ReadOnly, "the injected preflight step is read-only: its rollback skip must be benign")
	assert.Equal(t, []string{"orders"}, pf.Args["tables"])
	assert.Equal(t, "app", pf.Args["database"])
	_, hasPassword := pf.Args["password"]
	assert.False(t, hasPassword, "preflight must never receive the query password")
	assert.Equal(t, "update-orders", steps[1].Name)
	assert.Equal(t, "query", steps[1].Action)
}

func TestGenerateInjectsPGPreflightWithSchemaAndMultipleTables(t *testing.T) {
	p := planForPreflightTest(t, dsl.Step{
		Name: "update-join", Module: "pg", Action: "query",
		Args: map[string]any{
			"sql": "UPDATE orders o SET a=1 FROM users u WHERE u.id=o.id", "database": "app", "schema": "public",
		},
	})
	steps := p.Batches[0].Steps
	require.Len(t, steps, 2)
	pf := steps[0]
	assert.Equal(t, "update-join__levee_preflight", pf.Name)
	assert.Equal(t, "pg", pf.Module)
	assert.Equal(t, []string{"orders", "users"}, pf.Args["tables"])
	assert.Equal(t, "public", pf.Args["schema"])
	assert.Equal(t, "app", pf.Args["database"])
}

func TestGenerateSkipsPreflightForTablesCreatedOrRenamedByBatch(t *testing.T) {
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"create", "CREATE TABLE t (id INT PRIMARY KEY) ENGINE=InnoDB"},
		{"rename", "RENAME TABLE a TO b"},
		{"incomplete-create-as-select", "CREATE TABLE t2 AS SELECT * FROM t"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := planForPreflightTest(t, dsl.Step{
				Name: "q", Module: "mysql", Action: "query", Args: map[string]any{"sql": tc.sql},
			})
			steps := p.Batches[0].Steps
			require.Len(t, steps, 1, "no fabricated preflight for a table that does not exist yet")
			assert.Equal(t, "q", steps[0].Name)
		})
	}
}

func TestGeneratePreflightForEveryQueryKeepsOrderAndUniqueNames(t *testing.T) {
	p := planForPreflightTest(t,
		dsl.Step{Name: "q1", Module: "mysql", Action: "query", Args: map[string]any{"sql": "UPDATE a SET x=1 WHERE id=1"}},
		dsl.Step{Name: "q2", Module: "mysql", Action: "query", Args: map[string]any{"sql": "DELETE FROM b WHERE id=1"}},
	)
	steps := p.Batches[0].Steps
	require.Len(t, steps, 4)
	assert.Equal(t, []string{
		"q1__levee_preflight", "q1", "q2__levee_preflight", "q2",
	}, []string{steps[0].Name, steps[1].Name, steps[2].Name, steps[3].Name})
}

func TestGeneratePreflightIncludesPGMergeTargetAndSource(t *testing.T) {
	p := planForPreflightTest(t, dsl.Step{
		Name: "merge", Module: "pg", Action: "query",
		Args: map[string]any{
			"sql": "MERGE INTO target t USING source s ON t.id = s.id WHEN MATCHED THEN DELETE",
		},
	})
	steps := p.Batches[0].Steps
	require.Len(t, steps, 2)
	assert.Equal(t, "merge__levee_preflight", steps[0].Name)
	assert.Equal(t, "pg", steps[0].Module)
	assert.Equal(t, "preflight", steps[0].Action)
	assert.Equal(t, []string{"source", "target"}, steps[0].Args["tables"],
		"MERGE must preflight both the written target and the read source")
	assert.Equal(t, "merge", steps[1].Name)
}
