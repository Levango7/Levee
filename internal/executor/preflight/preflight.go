// Package preflight normalizes the live EXPLAIN output of the MySQL and
// PostgreSQL preflight probes into one structured report (D-7).
//
// The numbers are optimizer/catalog ESTIMATES: EXPLAIN does not execute the
// statement and cannot yield a measured lock duration. Every rendered report
// says so in its header and in the JSON "notice" field; lock duration is never
// emitted as a number.
//
// Fail-closed: a probe output that cannot be split into per-table sections or
// whose EXPLAIN JSON cannot be parsed is an error, never an empty or guessed
// report.
package preflight

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

const (
	// Notice states what the numbers are — and what they are not. It is
	// prepended to the step stdout by Attach because SQL comments in the probe
	// script never reach the client's output.
	Notice = "EXPLAIN rows = optimizer ESTIMATE; row_estimate = catalog estimate; NOT measured lock time"

	// Header is the first line of every rendered preflight stdout.
	Header = "-- levee.preflight: " + Notice

	// StructuredMarker prefixes the single-line JSON report appended after the
	// raw client output.
	StructuredMarker = "-- levee.preflight.structured: "

	// SentinelPrefix is the first column of the per-table marker row the probe
	// selects before each EXPLAIN. It lets the parser split one client stdout
	// into per-table (row estimate, plan JSON) sections regardless of whether
	// the client separates fields with tabs (mysql -B) or pipes (psql -A).
	SentinelPrefix = "LEVEE_PREFLIGHT_TABLE"
)

// Report is the structured form of one preflight probe across all tables.
type Report struct {
	Engine string  `json:"engine"`
	Notice string  `json:"notice"`
	Tables []Table `json:"tables"`
}

// Table is one probed table: its catalog row estimate plus the optimizer plan.
type Table struct {
	Table             string     `json:"table"`
	RowEstimate       *int64     `json:"row_estimate"`
	RowEstimateSource string     `json:"row_estimate_source"`
	Plan              []PlanNode `json:"plan"`
}

// PlanNode is one plan node in the engine's own vocabulary (MySQL access_type
// or PostgreSQL Node Type). Operation names are deliberately not translated
// into a shared enum: "ALL" and "Seq Scan" are different engines' words for a
// scan, and mapping them would invent equivalence the output never stated.
type PlanNode struct {
	Operation       string     `json:"operation"`
	Relation        string     `json:"relation,omitempty"`
	Index           string     `json:"index,omitempty"`
	RowsEstimate    *int64     `json:"rows_estimate"`
	FilteredPercent *float64   `json:"filtered_percent,omitempty"`
	Detail          string     `json:"detail,omitempty"`
	Children        []PlanNode `json:"children,omitempty"`
}

// Attach renders the final step stdout: the honesty header, the raw client
// output verbatim, then one line carrying the structured report as JSON.
func Attach(raw string, rep Report) (string, error) {
	encoded, err := json.Marshal(rep)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(Header)
	b.WriteByte('\n')
	if trimmed := strings.TrimRight(raw, "\n"); trimmed != "" {
		b.WriteString(trimmed)
		b.WriteByte('\n')
	}
	b.WriteString(StructuredMarker)
	b.Write(encoded)
	b.WriteByte('\n')
	return b.String(), nil
}

// --- section splitting ------------------------------------------------------

type section struct {
	table    string
	rawValue string
	body     strings.Builder
}

func splitSections(stdout string) ([]*section, error) {
	var sections []*section
	var cur *section
	for _, line := range strings.Split(stdout, "\n") {
		if strings.HasPrefix(line, SentinelPrefix) {
			fields := splitSentinel(line)
			if len(fields) != 4 || fields[0] != SentinelPrefix || fields[2] != "row_estimate" {
				return nil, fmt.Errorf("malformed preflight sentinel row %q", line)
			}
			cur = &section{table: fields[1], rawValue: fields[3]}
			sections = append(sections, cur)
			continue
		}
		if cur != nil {
			cur.body.WriteString(line)
			cur.body.WriteByte('\n')
		}
	}
	if len(sections) == 0 {
		return nil, fmt.Errorf("no %s sentinel rows in preflight output", SentinelPrefix)
	}
	return sections, nil
}

func splitSentinel(line string) []string {
	// mysql -B separates fields with tabs, psql -A with pipes. Table names are
	// validated by sqlguard.TableList and can contain neither.
	if strings.Contains(line, "\t") {
		return strings.Split(line, "\t")
	}
	return strings.Split(line, "|")
}

// parseRowEstimate parses the catalog row estimate. NULL/empty and PostgreSQL's
// reltuples = -1 ("never analyzed / unknown") become null rather than a number
// the engine never claimed.
func parseRowEstimate(raw string) (*int64, error) {
	v := strings.TrimSpace(raw)
	if v == "" || strings.EqualFold(v, "NULL") {
		return nil, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("row_estimate %q is not an integer: %w", raw, err)
	}
	if n < 0 {
		return nil, nil
	}
	return &n, nil
}

// --- MySQL ------------------------------------------------------------------

// ParseMySQL parses the probe output produced by mysql -N -B -r: one sentinel
// row followed by one EXPLAIN FORMAT=JSON document per table.
func ParseMySQL(stdout string) (Report, error) {
	sections, err := splitSections(stdout)
	if err != nil {
		return Report{}, err
	}
	rep := Report{Engine: "mysql", Notice: Notice, Tables: make([]Table, 0, len(sections))}
	for _, sec := range sections {
		est, err := parseRowEstimate(sec.rawValue)
		if err != nil {
			return Report{}, fmt.Errorf("table %q: %w", sec.table, err)
		}
		var doc any
		if err := json.Unmarshal([]byte(strings.TrimSpace(sec.body.String())), &doc); err != nil {
			return Report{}, fmt.Errorf("table %q: EXPLAIN JSON: %w", sec.table, err)
		}
		nodes := mysqlPlanNodes(doc)
		if len(nodes) == 0 {
			return Report{}, fmt.Errorf("table %q: EXPLAIN JSON carries no table plan node", sec.table)
		}
		rep.Tables = append(rep.Tables, Table{
			Table:             sec.table,
			RowEstimate:       est,
			RowEstimateSource: "information_schema.TABLES.TABLE_ROWS",
			Plan:              nodes,
		})
	}
	return rep, nil
}

// mysqlPlanNodes walks the EXPLAIN FORMAT=JSON document and collects every
// table node in a deterministic order. Map keys are sorted so the traversal
// order does not depend on Go's randomised map iteration.
func mysqlPlanNodes(v any) []PlanNode {
	var out []PlanNode
	switch n := v.(type) {
	case map[string]any:
		if name, ok := n["table_name"].(string); ok && name != "" {
			node := PlanNode{Relation: name}
			if op, ok := n["access_type"].(string); ok {
				node.Operation = op
			}
			if key, ok := n["key"].(string); ok {
				node.Index = key
			}
			if rows, ok := jsonInt64(n["rows_examined_per_scan"]); ok {
				node.RowsEstimate = &rows
			}
			if f, ok := jsonFloat(n["filtered"]); ok {
				node.FilteredPercent = &f
			}
			if msg, ok := n["message"].(string); ok {
				node.Detail = msg
			}
			return append(out, node)
		}
		keys := make([]string, 0, len(n))
		for k := range n {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			out = append(out, mysqlPlanNodes(n[k])...)
		}
	case []any:
		for _, item := range n {
			out = append(out, mysqlPlanNodes(item)...)
		}
	}
	return out
}

// jsonInt64 accepts a JSON number (decoded as float64) or a numeric string.
func jsonInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if n != float64(int64(n)) {
			return 0, false
		}
		return int64(n), true
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		if err != nil {
			return 0, false
		}
		return parsed, true
	default:
		return 0, false
	}
}

// jsonFloat accepts a JSON number or a numeric string (MySQL renders
// "filtered" as a string such as "100.00").
func jsonFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		if err != nil {
			return 0, false
		}
		return parsed, true
	default:
		return 0, false
	}
}

// --- PostgreSQL -------------------------------------------------------------

// pgExplainDoc is the top-level element of EXPLAIN (FORMAT JSON): an array
// with one document holding the plan tree.
type pgExplainDoc struct {
	Plan pgPlanNode `json:"Plan"`
}

type pgPlanNode struct {
	NodeType     string       `json:"Node Type"`
	RelationName string       `json:"Relation Name"`
	IndexName    string       `json:"Index Name"`
	PlanRows     *int64       `json:"Plan Rows"`
	JoinType     string       `json:"Join Type"`
	IndexCond    string       `json:"Index Cond"`
	Filter       string       `json:"Filter"`
	Plans        []pgPlanNode `json:"Plans"`
}

// ParsePostgres parses the probe output produced by psql -X -q -t -A: one
// pipe-separated sentinel row followed by one EXPLAIN (FORMAT JSON) document
// per table.
func ParsePostgres(stdout string) (Report, error) {
	sections, err := splitSections(stdout)
	if err != nil {
		return Report{}, err
	}
	rep := Report{Engine: "postgresql", Notice: Notice, Tables: make([]Table, 0, len(sections))}
	for _, sec := range sections {
		est, err := parseRowEstimate(sec.rawValue)
		if err != nil {
			return Report{}, fmt.Errorf("table %q: %w", sec.table, err)
		}
		var docs []pgExplainDoc
		if err := json.Unmarshal([]byte(strings.TrimSpace(sec.body.String())), &docs); err != nil {
			return Report{}, fmt.Errorf("table %q: EXPLAIN JSON: %w", sec.table, err)
		}
		if len(docs) == 0 || docs[0].Plan.NodeType == "" {
			return Report{}, fmt.Errorf("table %q: EXPLAIN JSON carries no plan node", sec.table)
		}
		rep.Tables = append(rep.Tables, Table{
			Table:             sec.table,
			RowEstimate:       est,
			RowEstimateSource: "pg_class.reltuples",
			Plan:              []PlanNode{convertPGPlan(docs[0].Plan)},
		})
	}
	return rep, nil
}

func convertPGPlan(p pgPlanNode) PlanNode {
	n := PlanNode{
		Operation:    p.NodeType,
		Relation:     p.RelationName,
		Index:        p.IndexName,
		RowsEstimate: p.PlanRows,
	}
	var details []string
	if p.JoinType != "" {
		details = append(details, "Join Type: "+p.JoinType)
	}
	if p.IndexCond != "" {
		details = append(details, "Index Cond: "+p.IndexCond)
	}
	if p.Filter != "" {
		details = append(details, "Filter: "+p.Filter)
	}
	n.Detail = strings.Join(details, "; ")
	for _, child := range p.Plans {
		n.Children = append(n.Children, convertPGPlan(child))
	}
	return n
}
