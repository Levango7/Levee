package preflight

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const mysqlProbeFixture = "LEVEE_PREFLIGHT_TABLE\tusers\trow_estimate\t100\n" +
	"{\n" +
	"  \"query_block\": {\n" +
	"    \"select_id\": 1,\n" +
	"    \"cost_info\": {\"query_cost\": \"0.55\"},\n" +
	"    \"table\": {\n" +
	"      \"table_name\": \"users\",\n" +
	"      \"access_type\": \"ALL\",\n" +
	"      \"rows_examined_per_scan\": 100,\n" +
	"      \"rows_produced_per_join\": 100,\n" +
	"      \"filtered\": \"100.00\",\n" +
	"      \"cost_info\": {\"read_cost\": \"0.25\", \"eval_cost\": \"0.30\"}\n" +
	"    }\n" +
	"  }\n" +
	"}\n" +
	"LEVEE_PREFLIGHT_TABLE\tshop.orders\trow_estimate\tNULL\n" +
	"{\n" +
	"  \"query_block\": {\n" +
	"    \"select_id\": 1,\n" +
	"    \"table\": {\n" +
	"      \"table_name\": \"orders\",\n" +
	"      \"access_type\": \"const\",\n" +
	"      \"possible_keys\": [\"PRIMARY\"],\n" +
	"      \"key\": \"PRIMARY\",\n" +
	"      \"rows_examined_per_scan\": 1,\n" +
	"      \"filtered\": \"100.00\"\n" +
	"    }\n" +
	"  }\n" +
	"}\n"

const pgProbeFixture = "LEVEE_PREFLIGHT_TABLE|public.orders|row_estimate|-1\n" +
	"[\n" +
	"  {\n" +
	"    \"Plan\": {\n" +
	"      \"Node Type\": \"Seq Scan\",\n" +
	"      \"Relation Name\": \"orders\",\n" +
	"      \"Alias\": \"orders\",\n" +
	"      \"Startup Cost\": 0.00,\n" +
	"      \"Total Cost\": 35.50,\n" +
	"      \"Plan Rows\": 2550,\n" +
	"      \"Plan Width\": 4\n" +
	"    }\n" +
	"  }\n" +
	"]\n" +
	"LEVEE_PREFLIGHT_TABLE|users|row_estimate|42\n" +
	"[\n" +
	"  {\n" +
	"    \"Plan\": {\n" +
	"      \"Node Type\": \"Gather\",\n" +
	"      \"Plan Rows\": 10,\n" +
	"      \"Plans\": [\n" +
	"        {\n" +
	"          \"Node Type\": \"Index Scan\",\n" +
	"          \"Relation Name\": \"users\",\n" +
	"          \"Index Name\": \"users_pkey\",\n" +
	"          \"Plan Rows\": 1,\n" +
	"          \"Index Cond\": \"(id > 0)\",\n" +
	"          \"Filter\": \"(name <> '')\"\n" +
	"        }\n" +
	"      ]\n" +
	"    }\n" +
	"  }\n" +
	"]\n"

func TestParseMySQL(t *testing.T) {
	rep, err := ParseMySQL(mysqlProbeFixture)
	require.NoError(t, err)
	assert.Equal(t, "mysql", rep.Engine)
	assert.Equal(t, Notice, rep.Notice)
	require.Len(t, rep.Tables, 2)

	users := rep.Tables[0]
	assert.Equal(t, "users", users.Table)
	assert.Equal(t, "information_schema.TABLES.TABLE_ROWS", users.RowEstimateSource)
	require.NotNil(t, users.RowEstimate)
	assert.Equal(t, int64(100), *users.RowEstimate)
	require.Len(t, users.Plan, 1)
	assert.Equal(t, "ALL", users.Plan[0].Operation)
	assert.Equal(t, "users", users.Plan[0].Relation)
	require.NotNil(t, users.Plan[0].RowsEstimate)
	assert.Equal(t, int64(100), *users.Plan[0].RowsEstimate)
	require.NotNil(t, users.Plan[0].FilteredPercent)
	assert.Equal(t, 100.0, *users.Plan[0].FilteredPercent)

	orders := rep.Tables[1]
	assert.Equal(t, "shop.orders", orders.Table)
	assert.Nil(t, orders.RowEstimate, "NULL TABLE_ROWS must stay null, not become 0")
	require.Len(t, orders.Plan, 1)
	assert.Equal(t, "const", orders.Plan[0].Operation)
	assert.Equal(t, "PRIMARY", orders.Plan[0].Index)
	require.NotNil(t, orders.Plan[0].RowsEstimate)
	assert.Equal(t, int64(1), *orders.Plan[0].RowsEstimate)
}

func TestParsePostgres(t *testing.T) {
	rep, err := ParsePostgres(pgProbeFixture)
	require.NoError(t, err)
	assert.Equal(t, "postgresql", rep.Engine)
	assert.Equal(t, Notice, rep.Notice)
	require.Len(t, rep.Tables, 2)

	orders := rep.Tables[0]
	assert.Equal(t, "public.orders", orders.Table)
	assert.Equal(t, "pg_class.reltuples", orders.RowEstimateSource)
	assert.Nil(t, orders.RowEstimate, "reltuples = -1 means unknown and must stay null")
	require.Len(t, orders.Plan, 1)
	assert.Equal(t, "Seq Scan", orders.Plan[0].Operation)
	assert.Equal(t, "orders", orders.Plan[0].Relation)
	require.NotNil(t, orders.Plan[0].RowsEstimate)
	assert.Equal(t, int64(2550), *orders.Plan[0].RowsEstimate)

	users := rep.Tables[1]
	require.NotNil(t, users.RowEstimate)
	assert.Equal(t, int64(42), *users.RowEstimate)
	require.Len(t, users.Plan, 1)
	root := users.Plan[0]
	assert.Equal(t, "Gather", root.Operation)
	require.Len(t, root.Children, 1)
	child := root.Children[0]
	assert.Equal(t, "Index Scan", child.Operation)
	assert.Equal(t, "users", child.Relation)
	assert.Equal(t, "users_pkey", child.Index)
	require.NotNil(t, child.RowsEstimate)
	assert.Equal(t, int64(1), *child.RowsEstimate)
	assert.Contains(t, child.Detail, "Index Cond: (id > 0)")
	assert.Contains(t, child.Detail, "Filter: (name <> '')")
}

func TestParseMySQL_FailClosed(t *testing.T) {
	cases := map[string]string{
		"empty output":       "",
		"no sentinel":        "{\"query_block\": {}}",
		"malformed sentinel": "LEVEE_PREFLIGHT_TABLE\tusers\twrong\t1\n{}",
		"bad row estimate":   "LEVEE_PREFLIGHT_TABLE\tusers\trow_estimate\tmany\n{}",
		"invalid json":       "LEVEE_PREFLIGHT_TABLE\tusers\trow_estimate\t1\nnot-json",
		"no table node":      "LEVEE_PREFLIGHT_TABLE\tusers\trow_estimate\t1\n{\"query_block\": {\"message\": \"Impossible WHERE\"}}",
	}
	for name, fixture := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseMySQL(fixture)
			require.Error(t, err)
		})
	}
}

func TestParsePostgres_FailClosed(t *testing.T) {
	cases := map[string]string{
		"empty output":      "",
		"no sentinel":       "[]",
		"invalid json":      "LEVEE_PREFLIGHT_TABLE|users|row_estimate|1\nnot-json",
		"empty array":       "LEVEE_PREFLIGHT_TABLE|users|row_estimate|1\n[]",
		"missing node type": "LEVEE_PREFLIGHT_TABLE|users|row_estimate|1\n[{\"Plan\": {}}]",
	}
	for name, fixture := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParsePostgres(fixture)
			require.Error(t, err)
		})
	}
}

func TestAttach(t *testing.T) {
	rep, err := ParseMySQL(mysqlProbeFixture)
	require.NoError(t, err)

	out, err := Attach(mysqlProbeFixture, rep)
	require.NoError(t, err)

	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	assert.Equal(t, Header, lines[0], "the honesty header must be the first line of stdout")
	assert.Contains(t, out, mysqlProbeFixture, "raw probe output must be preserved verbatim")
	assert.Contains(t, out, StructuredMarker)

	idx := strings.Index(out, StructuredMarker)
	require.Greater(t, idx, 0)
	var decoded Report
	require.NoError(t, json.Unmarshal([]byte(out[idx+len(StructuredMarker):]), &decoded))
	assert.Equal(t, "mysql", decoded.Engine)
	require.Len(t, decoded.Tables, 2)
}
