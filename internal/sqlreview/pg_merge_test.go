package sqlreview

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReviewPostgres_MergeIsReviewedAsDML(t *testing.T) {
	sql := "MERGE INTO target t USING source s ON t.id = s.id WHEN MATCHED THEN UPDATE SET v = s.v WHEN NOT MATCHED THEN INSERT (id, v) VALUES (s.id, s.v)"
	res, err := ReviewPostgres(sql)
	require.NoError(t, err)
	require.Len(t, res.Statements, 1)
	st := res.Statements[0]
	assert.Equal(t, KindMerge, st.Kind)
	assert.Equal(t, "merge", st.Impact.Operation)
	assert.True(t, st.Impact.Complete)
	assert.Equal(t, []string{"target"}, st.Impact.Writes)
	assert.Equal(t, []string{"source"}, st.Impact.Reads)
	assert.False(t, st.Impact.WholeTable)
	assert.Equal(t, VerdictWarn, res.Verdict)
	assert.True(t, ruleIDs(res)["SR-17"])
	assert.False(t, ruleIDs(res)["SR-04"])

	byName := make(map[string]TableImpact, len(res.Impact.Tables))
	for _, table := range res.Impact.Tables {
		byName[table.Table] = table
	}
	require.Contains(t, byName, "target")
	require.Contains(t, byName, "source")
	assert.Equal(t, []string{"merge"}, byName["target"].Operations)
	assert.Equal(t, []string{"merge"}, byName["source"].Operations)
}

func TestReviewPostgres_MergeTautologyFails(t *testing.T) {
	for _, join := range []string{"true", "1=1"} {
		t.Run(join, func(t *testing.T) {
			res := reviewPG(t, fmt.Sprintf(
				"MERGE INTO target t USING source s ON %s WHEN MATCHED THEN DELETE", join))
			assert.Equal(t, VerdictFail, res.Verdict)
			assert.True(t, ruleIDs(res)["SR-04"], "a constant-true join matches every target row")
			assert.True(t, ruleIDs(res)["SR-17"], "MERGE still asks for a human review of its WHEN clauses")
			require.Len(t, res.Statements, 1)
			assert.Equal(t, []string{"target"}, res.Statements[0].Impact.Writes)
			assert.Equal(t, []string{"source"}, res.Statements[0].Impact.Reads)
		})
	}
}

func TestReviewPostgres_MergeCountsAsDMLForMixedBatch(t *testing.T) {
	res := reviewPG(t, "ALTER TABLE target ADD COLUMN v int; MERGE INTO target t USING source s ON t.id = s.id WHEN MATCHED THEN UPDATE SET v = s.v")
	assert.Equal(t, VerdictWarn, res.Verdict)
	assert.True(t, ruleIDs(res)["SR-19"], "a DDL + MERGE batch is mixed DDL/DML, not DDL-only")
	assert.False(t, ruleIDs(res)["SR-04"])
}

func TestReviewPostgres_MergeSelectiveJoinDoesNotFail(t *testing.T) {
	res := reviewPG(t, "MERGE INTO target t USING source s ON t.id = s.id WHEN MATCHED AND t.v = 1 THEN UPDATE SET v = s.v")
	assert.Equal(t, VerdictWarn, res.Verdict)
	assert.False(t, ruleIDs(res)["SR-04"])
	assert.True(t, ruleIDs(res)["SR-17"])
}
