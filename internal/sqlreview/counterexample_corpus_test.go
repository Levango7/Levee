package sqlreview

// counterexample_corpus_test.go replays the JSON corpus in
// testdata/counterexamples.json. Each case asserts the gate consequence
// (verdict + required/forbidden rules), not the exact finding list, so adding
// a correct new finding does not require rewriting the corpus.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type counterexample struct {
	ID      string   `json:"id"`
	Engine  string   `json:"engine"`
	SQL     string   `json:"sql"`
	Verdict string   `json:"verdict"`
	Must    []string `json:"must"`
	MustNot []string `json:"must_not"`
	Why     string   `json:"why"`
}

type counterexampleFile struct {
	Note  string           `json:"note"`
	Cases []counterexample `json:"cases"`
}

// TestCounterexampleCorpus is the factory gate: a case that regresses the
// consequence it pins (e.g. MySQL WHERE 1 going back to warn-only, a PG
// data-modifying CTE going back to SELECT) turns this red.
func TestCounterexampleCorpus(t *testing.T) {
	path := filepath.Join("testdata", "counterexamples.json")
	raw, err := os.ReadFile(path)
	require.NoError(t, err, "counterexample corpus must exist")

	var file counterexampleFile
	require.NoError(t, json.Unmarshal(raw, &file))
	require.NotEmpty(t, file.Note, "corpus needs a note pointing at the doc and its provenance")
	require.NotEmpty(t, file.Cases)

	seen := map[string]bool{}
	perEngine := map[string]int{}
	for i, c := range file.Cases {
		require.NotEmpty(t, c.ID, "case %d has no id", i)
		require.False(t, seen[c.ID], "duplicate counterexample id %q", c.ID)
		seen[c.ID] = true
		require.NotEmpty(t, c.SQL, "case %q has no sql", c.ID)
		require.NotEmpty(t, c.Why, "case %q needs a why: a case without a reason is weight, not a counterexample", c.ID)
		require.Contains(t, []string{"mysql", "postgres"}, c.Engine, "case %q has an unknown engine", c.ID)
		require.Contains(t, []string{"pass", "warn", "fail"}, c.Verdict, "case %q has an unknown verdict", c.ID)
		for _, m := range append(append([]string{}, c.Must...), c.MustNot...) {
			require.NotEmpty(t, m, "case %q has an empty rule assertion", c.ID)
		}
		perEngine[c.Engine]++

		t.Run(c.ID, func(t *testing.T) {
			var res *ReviewResult
			var rerr error
			switch c.Engine {
			case "mysql":
				res, rerr = Review(c.SQL)
			case "postgres":
				res, rerr = ReviewPostgres(c.SQL)
			}
			require.NoError(t, rerr)
			require.NotNil(t, res)
			assert.Equal(t, c.Verdict, string(res.Verdict), "verdict for %q; findings=%v", c.ID, findingsSummary(res))

			for _, want := range c.Must {
				assert.True(t, ruleAssertionMatches(ruleAssertions(res), want),
					"case %q must produce %s; findings=%v", c.ID, want, findingsSummary(res))
			}
			for _, forbidden := range c.MustNot {
				if ruleAssertionMatches(ruleAssertions(res), forbidden) {
					t.Errorf("case %q must not produce %s; findings=%v", c.ID, forbidden, findingsSummary(res))
				}
			}
		})
	}
	// Both engines must stay represented; a corpus that silently loses one
	// dialect would still pass every remaining case.
	assert.GreaterOrEqual(t, perEngine["mysql"], 10, "MySQL counterexample coverage shrank")
	assert.GreaterOrEqual(t, perEngine["postgres"], 8, "PostgreSQL counterexample coverage shrank")
}

func ruleAssertions(res *ReviewResult) []string {
	var out []string
	for _, f := range res.Findings {
		out = append(out, string(f.Rule)+":"+string(f.Severity))
	}
	return out
}

// TestCounterexamplePGCTEDMLImpact pins the second half of the data-modifying
// CTE fix: the review says fail, and the impact surface must not simultaneously
// claim the statement writes to nothing and is a plain select.
func TestCounterexamplePGCTEDMLImpact(t *testing.T) {
	res, err := ReviewPostgres("WITH c AS (DELETE FROM t RETURNING *) SELECT * FROM c")
	require.NoError(t, err)
	require.Len(t, res.Statements, 1)
	imp := res.Statements[0].Impact
	assert.Contains(t, imp.Writes, "t", "writes must include the CTE's target table")
	assert.NotEqual(t, "select", imp.Operation, "a data-modifying CTE is not a plain select")
	assert.Equal(t, "select+cte-dml", imp.Operation)
}

// ruleAssertionMatches accepts "SR-04" (rule only) as well as "SR-04:fail".
func ruleAssertionMatches(have []string, want string) bool {
	for _, h := range have {
		if h == want || strings.HasPrefix(h, want+":") {
			return true
		}
	}
	return false
}

func findingsSummary(res *ReviewResult) string {
	var parts []string
	for _, f := range res.Findings {
		parts = append(parts, string(f.Rule)+"("+string(f.Severity)+")")
	}
	return "[" + strings.Join(parts, " ") + "]"
}
