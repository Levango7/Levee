package sqlreview

// pg_review.go audits PostgreSQL with PostgreSQL's own AST. The default Review
// entry point remains MySQL-only; only an explicit pg.query route reaches this
// file. A parse failure is still SR-01/fail, never a clean pass.
//
// MySQL-only rules are deliberately not copied: SR-10 (InnoDB row id), SR-11
// (ENGINE), and SR-16 (SET GLOBAL) have no PostgreSQL meaning. SR-14/SR-15
// keep their warning but name PostgreSQL's actual batching mechanism rather
// than recommending UPDATE/DELETE ... LIMIT, which PostgreSQL does not accept.

import (
	"fmt"
	"strings"

	pg_query "github.com/sqlc-dev/oliphant"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// ReviewPostgres scores one PostgreSQL batch. It never changes the semantics
// of the existing MySQL Review entry point.
func ReviewPostgres(batch string) (*ReviewResult, error) {
	if strings.TrimSpace(batch) == "" {
		return nil, fmt.Errorf("sqlreview: empty review input")
	}
	tree, err := pg_query.Parse(batch)
	if err != nil {
		sr := StatementReview{Index: 1, Text: batch, Kind: KindUnknown, Impact: unreadImpact(1)}
		sr.Findings = append(sr.Findings, Finding{
			Rule: "SR-01", Severity: SeverityFail, Statement: 1, Dialect: DialectPostgres,
			Message: fmt.Sprintf("PostgreSQL statement does not parse; it was not audited and must not run: %v", err),
		})
		res := &ReviewResult{Statements: []StatementReview{sr}, Findings: sr.Findings, FailCount: 1, Verdict: VerdictFail}
		res.Impact = aggregateImpact(res.Statements)
		return res, nil
	}

	res := &ReviewResult{Findings: []Finding{}}
	var sawDDL, sawDML bool
	for i, raw := range tree.GetStmts() {
		text := pgStatementText(batch, raw)
		sr := reviewPGStatement(raw, text, i+1)
		res.Statements = append(res.Statements, sr)
		switch sr.Kind {
		case KindDDL, KindDBDDL:
			sawDDL = true
		case KindInsert, KindUpdate, KindDelete, KindMerge:
			sawDML = true
		}
		// A SELECT whose WITH clause contains DELETE/UPDATE/INSERT is a data-
		// modifying statement even though its top-level node is a SelectStmt.
		// Count it as DML so SR-19 (mixed DDL+DML batch) still fires.
		if pgHasModifyingCTE(raw.GetStmt()) {
			sawDML = true
		}
	}
	if len(res.Statements) == 0 {
		return nil, fmt.Errorf("sqlreview: empty review input")
	}
	for _, sr := range res.Statements {
		res.Findings = append(res.Findings, sr.Findings...)
	}
	res.Findings = append(res.Findings, pgBatchRules(res.Statements, sawDDL, sawDML)...)
	res.Impact = aggregateImpact(res.Statements)
	for _, f := range res.Findings {
		switch f.Severity {
		case SeverityFail:
			res.FailCount++
		case SeverityWarn:
			res.WarnCount++
		}
	}
	switch {
	case res.FailCount > 0:
		res.Verdict = VerdictFail
	case res.WarnCount > 0:
		res.Verdict = VerdictWarn
	default:
		res.Verdict = VerdictPass
	}
	return res, nil
}

func pgStatementText(batch string, raw *pg_query.RawStmt) string {
	start := int(raw.GetStmtLocation())
	if start < 0 || start > len(batch) {
		return strings.TrimSpace(batch)
	}
	end := start + int(raw.GetStmtLen())
	if end <= start || end > len(batch) {
		end = len(batch)
	}
	return strings.TrimSpace(batch[start:end])
}

func reviewPGStatement(raw *pg_query.RawStmt, text string, index int) StatementReview {
	node := raw.GetStmt()
	sr := StatementReview{Index: index, Text: text, Kind: pgClassify(node), Findings: []Finding{}}
	sr.Impact = pgStatementImpact(node, sr.Kind, index)
	sr.Findings = append(sr.Findings, pgStatementRules(node, sr.Kind, index)...)
	return sr
}

func pgClassify(node *pg_query.Node) StatementKind {
	switch node.GetNode().(type) {
	case *pg_query.Node_InsertStmt:
		return KindInsert
	case *pg_query.Node_UpdateStmt:
		return KindUpdate
	case *pg_query.Node_DeleteStmt:
		return KindDelete
	case *pg_query.Node_MergeStmt:
		return KindMerge
	case *pg_query.Node_SelectStmt:
		return KindSelect
	case *pg_query.Node_CreateStmt, *pg_query.Node_AlterTableStmt, *pg_query.Node_IndexStmt,
		*pg_query.Node_DropStmt, *pg_query.Node_TruncateStmt, *pg_query.Node_RenameStmt,
		*pg_query.Node_CreateTableAsStmt, *pg_query.Node_ViewStmt, *pg_query.Node_CreateSeqStmt:
		return KindDDL
	case *pg_query.Node_CreatedbStmt, *pg_query.Node_DropdbStmt:
		return KindDBDDL
	case *pg_query.Node_VariableSetStmt:
		return KindSet
	case *pg_query.Node_VariableShowStmt:
		return KindShow
	case *pg_query.Node_TransactionStmt:
		return KindTxn
	default:
		// A parsed but unsupported administrative statement is not a clean pass:
		// SR-17 names the human confirmation it still needs.
		return KindOtherAdmin
	}
}

func pgStatementRules(node *pg_query.Node, kind StatementKind, index int) []Finding {
	var out []Finding
	add := func(id RuleID, sev Severity, message string) {
		out = append(out, Finding{Rule: id, Severity: sev, Statement: index, Message: message})
	}

	switch s := node.GetNode().(type) {
	case *pg_query.Node_DeleteStmt:
		out = append(out, pgDeleteRules(s.DeleteStmt, index)...)
	case *pg_query.Node_UpdateStmt:
		out = append(out, pgUpdateRules(s.UpdateStmt, index)...)
	case *pg_query.Node_InsertStmt:
		out = append(out, pgInsertRules(s.InsertStmt, index)...)
	case *pg_query.Node_MergeStmt:
		if pgTautology(s.MergeStmt.GetJoinCondition()) {
			add("SR-04", SeverityFail, "MERGE join condition is always true (for example ON true or ON 1=1), so every source row matches every target row; rewrite the ON predicate so it actually selects rows")
		}
		add("SR-17", SeverityWarn, "MERGE modifies its target through INSERT/UPDATE/DELETE WHEN clauses; this engine classified the target and source tables but cannot prove each WHEN branch's row bound — review the clauses, batch size and row estimate")
	case *pg_query.Node_DoStmt:
		add("SR-22", SeverityFail, "DO executes an anonymous PL/pgSQL block; this engine does not parse or review its body, so it can run arbitrary SQL or DDL. Split the logic into reviewable statements or review it manually in a change window")
	case *pg_query.Node_CopyStmt:
		if s.CopyStmt.GetIsProgram() {
			add("SR-22", SeverityFail, "COPY ... PROGRAM runs an operating-system command on the database server; the review engine cannot inspect that command. Use COPY from a client stream or file, or review the command manually")
		} else {
			add("SR-17", SeverityWarn, "administrative statement; the engine parsed it but does not claim to classify its semantics — a human must confirm intent and the maintenance window")
		}
	case *pg_query.Node_SelectStmt:
		if pgSelectHasStar(s.SelectStmt) {
			add("SR-12", SeverityWarn, "SELECT * returns every column including ones added later; list the columns the consumer actually reads so schema drift cannot change the result shape")
		}
		if len(s.SelectStmt.GetLockingClause()) > 0 {
			add("SR-18", SeverityWarn, "locking read (FOR UPDATE / FOR SHARE) holds row locks until the transaction ends and blocks concurrent writers; confirm the transaction is short and the isolation level is intended")
		}
	case *pg_query.Node_CreateTableAsStmt:
		if pgSelectHasStar(s.CreateTableAsStmt.GetQuery().GetSelectStmt()) {
			add("SR-12", SeverityWarn, "CREATE TABLE AS SELECT * copies every current and future source column; list the columns the new table actually needs")
		}
	case *pg_query.Node_TruncateStmt:
		add("SR-05", SeverityFail, "TRUNCATE removes every row and cannot be rolled back row-by-row; it belongs in an irreversible-marked run with a verified backup")
	case *pg_query.Node_DropdbStmt:
		add("SR-06", SeverityFail, "DROP DATABASE destroys every object in the database; refuse it in ordinary change runs and require a dedicated irreversible-marked run")
	case *pg_query.Node_DropStmt:
		add("SR-07", SeverityWarn, "DROP removes a schema object permanently; require a verified backup and an irreversible-marked run before execution")
	case *pg_query.Node_AlterTableStmt, *pg_query.Node_IndexStmt:
		add("SR-08", SeverityWarn, "this schema change rewrites an existing object or its access path; review the clause body, lock window and rollback evidence before approval")
	case *pg_query.Node_RenameStmt:
		add("SR-09", SeverityWarn, "RENAME changes the name every caller references; confirm downstream queries, views and scheduled jobs before execution")
	case *pg_query.Node_LockStmt:
		add("SR-23", SeverityFail, "LOCK TABLE takes an explicit table-level lock that can block readers and writers for the rest of the transaction; this engine does not analyze the lock mode, wait behavior or lifetime. Remove the explicit lock from the change batch or run it in a separately approved maintenance window")
	case *pg_query.Node_CreateExtensionStmt:
		add("SR-23", SeverityFail, "CREATE EXTENSION installs server-side code and may execute with database-owner privileges; this engine does not inspect the extension or its version. Install extensions through a reviewed server setup, not an ordinary change batch")
	case *pg_query.Node_AlterSystemStmt:
		add("SR-23", SeverityFail, "ALTER SYSTEM changes persistent cluster-wide PostgreSQL settings that affect every database and session; this engine cannot verify the setting or its blast radius. Move it to the reviewed server-configuration workflow")
	case *pg_query.Node_GrantStmt, *pg_query.Node_GrantRoleStmt:
		add("SR-23", SeverityFail, "GRANT/REVOKE changes database privileges or role membership; this engine does not classify the grantee, privilege or grant option. Review privilege changes in a dedicated access-control change rather than this batch")
	default:
		if kind == KindOtherAdmin {
			add("SR-17", SeverityWarn, "administrative statement; the engine parsed it but does not claim to classify its semantics — a human must confirm intent and the maintenance window")
		}
	}
	// Data-modifying CTEs: WITH c AS (DELETE FROM t RETURNING *) SELECT ...
	// classifies as a SELECT at the top level, so without this walk the DELETE
	// body would never meet SR-02/03/04 (a whole-table DELETE reported as a
	// plain SELECT with an SR-12 warning). Handles CTEs on SELECT, INSERT,
	// UPDATE and DELETE, including a nested WITH inside a CTE query.
	out = append(out, pgCTEDMLRules(node, index)...)
	// SR-10/SR-11 (InnoDB row id / ENGINE), SR-16 (SET GLOBAL) are MySQL-only.
	return out
}

// pgDeleteRules holds the SR-02/SR-04/SR-14 logic for one DELETE statement.
// It is shared by a top-level DELETE and a DELETE inside a data-modifying CTE.
func pgDeleteRules(st *pg_query.DeleteStmt, index int) []Finding {
	var out []Finding
	where := st.GetWhereClause()
	if where == nil {
		out = append(out, Finding{Rule: "SR-02", Severity: SeverityFail, Statement: index,
			Message: "DELETE without WHERE deletes every row of the table; add a WHERE predicate, or run it inside an irreversible-marked run with an explicit row-count estimate and a verified backup"})
		return out
	}
	if pgTautology(where) {
		out = append(out, Finding{Rule: "SR-04", Severity: SeverityFail, Statement: index,
			Message: "WHERE clause is always true (constant tautology such as 1=1, or an OR arm that is always true), so the statement matches every row; rewrite it with a predicate that actually selects rows"})
	}
	out = append(out, Finding{Rule: "SR-14", Severity: SeverityWarn, Statement: index,
		Message: "DELETE has a WHERE but no batch bound; PostgreSQL has no DELETE LIMIT, so bound the keys in a subquery (ctid or a unique key) or split the change into batches"})
	return out
}

// pgUpdateRules holds the SR-03/SR-04/SR-15 logic for one UPDATE statement.
func pgUpdateRules(st *pg_query.UpdateStmt, index int) []Finding {
	var out []Finding
	where := st.GetWhereClause()
	if where == nil {
		out = append(out, Finding{Rule: "SR-03", Severity: SeverityFail, Statement: index,
			Message: "UPDATE without WHERE rewrites every row of the table; add a WHERE predicate, or run it inside an irreversible-marked run with an explicit row-count estimate and a verified backup"})
		return out
	}
	if pgTautology(where) {
		out = append(out, Finding{Rule: "SR-04", Severity: SeverityFail, Statement: index,
			Message: "WHERE clause is always true (constant tautology such as 1=1, or an OR arm that is always true), so the statement matches every row; rewrite it with a predicate that actually selects rows"})
	}
	out = append(out, Finding{Rule: "SR-15", Severity: SeverityWarn, Statement: index,
		Message: "UPDATE has a WHERE but no batch bound; PostgreSQL has no UPDATE LIMIT, so bound the keys in a subquery (ctid or a unique key) or split the change into batches"})
	return out
}

// pgInsertRules holds the SR-13 column-list warning for one INSERT. Shared by
// a top-level INSERT and an INSERT inside a data-modifying CTE: the CTE walk
// originally inspected only DELETE/UPDATE, so the same INSERT shape warned at
// top level and stayed silent inside WITH.
func pgInsertRules(st *pg_query.InsertStmt, index int) []Finding {
	if len(st.GetCols()) != 0 || !pgIsValuesInsert(st) {
		return nil
	}
	return []Finding{{Rule: "SR-13", Severity: SeverityWarn, Statement: index,
		Message: "INSERT without a column list binds values by table order, so adding a column later silently reorders the insert; name the columns explicitly"}}
}

// pgCTEDMLRules walks the WITH clause attached to node and applies the DELETE /
// UPDATE rules to any data-modifying CTE query it finds. A CTE query that is
// itself a SELECT with another WITH clause is followed recursively (nested
// WITH is valid inside a CTE); INSERT is skipped here because the existing
// INSERT rule (SR-13) is a column-list warning with no whole-table variant.
// The returned findings carry the enclosing statement's index: the operator
// sees one statement row, and its message names the rule that the deletion or
// rewrite inside the WITH would have triggered on its own.
func pgCTEDMLRules(node *pg_query.Node, index int) []Finding {
	wc := pgWithClauseOf(node)
	if wc == nil {
		return nil
	}
	var out []Finding
	for _, c := range wc.GetCtes() {
		cte := c.GetCommonTableExpr()
		if cte == nil {
			continue
		}
		q := cte.GetCtequery()
		switch v := q.GetNode().(type) {
		case *pg_query.Node_DeleteStmt:
			out = append(out, pgDeleteRules(v.DeleteStmt, index)...)
		case *pg_query.Node_UpdateStmt:
			out = append(out, pgUpdateRules(v.UpdateStmt, index)...)
		case *pg_query.Node_InsertStmt:
			out = append(out, pgInsertRules(v.InsertStmt, index)...)
		default:
			out = append(out, pgCTEDMLRules(q, index)...)
		}
	}
	return out
}

// pgWithClauseOf returns the WITH clause carried by the top-level statement
// kinds PostgreSQL allows a data-modifying CTE on, or nil.
func pgWithClauseOf(node *pg_query.Node) *pg_query.WithClause {
	switch v := node.GetNode().(type) {
	case *pg_query.Node_SelectStmt:
		return v.SelectStmt.GetWithClause()
	case *pg_query.Node_InsertStmt:
		return v.InsertStmt.GetWithClause()
	case *pg_query.Node_UpdateStmt:
		return v.UpdateStmt.GetWithClause()
	case *pg_query.Node_DeleteStmt:
		return v.DeleteStmt.GetWithClause()
	case *pg_query.Node_MergeStmt:
		return v.MergeStmt.GetWithClause()
	}
	return nil
}

// pgHasModifyingCTE reports whether the WITH clause (recursively) contains a
// DELETE, UPDATE or INSERT CTE. It is the classification half of the CTE
// counterexample; pgCTEDMLRules is the finding half.
func pgHasModifyingCTE(node *pg_query.Node) bool {
	wc := pgWithClauseOf(node)
	if wc == nil {
		return false
	}
	for _, c := range wc.GetCtes() {
		cte := c.GetCommonTableExpr()
		if cte == nil {
			continue
		}
		q := cte.GetCtequery()
		switch q.GetNode().(type) {
		case *pg_query.Node_DeleteStmt, *pg_query.Node_UpdateStmt, *pg_query.Node_InsertStmt:
			return true
		}
		if pgHasModifyingCTE(q) {
			return true
		}
	}
	return false
}

func pgIsValuesInsert(stmt *pg_query.InsertStmt) bool {
	sel := stmt.GetSelectStmt().GetSelectStmt()
	return sel != nil && len(sel.GetValuesLists()) > 0
}

func pgSelectHasStar(stmt *pg_query.SelectStmt) bool {
	if stmt == nil {
		return false
	}
	for _, target := range stmt.GetTargetList() {
		res := target.GetResTarget()
		if res == nil {
			continue
		}
		col := res.GetVal().GetColumnRef()
		if col == nil {
			continue
		}
		for _, field := range col.GetFields() {
			if _, ok := field.GetNode().(*pg_query.Node_AStar); ok {
				return true
			}
		}
	}
	return false
}

func pgTautology(node *pg_query.Node) bool {
	if node == nil {
		return false
	}
	switch v := node.GetNode().(type) {
	case *pg_query.Node_BoolExpr:
		args := v.BoolExpr.GetArgs()
		switch v.BoolExpr.GetBoolop() {
		case pg_query.BoolExprType_OR_EXPR:
			for _, arg := range args {
				if pgTautology(arg) {
					return true
				}
			}
		case pg_query.BoolExprType_AND_EXPR:
			if len(args) == 0 {
				return false
			}
			for _, arg := range args {
				if !pgTautology(arg) {
					return false
				}
			}
			return true
		}
	case *pg_query.Node_AExpr:
		if v.AExpr.GetKind() != pg_query.A_Expr_Kind_AEXPR_OP || pgOperatorName(v.AExpr.GetName()) != "=" {
			return false
		}
		left, lok := pgConstKey(v.AExpr.GetLexpr())
		right, rok := pgConstKey(v.AExpr.GetRexpr())
		return lok && rok && left == right
	case *pg_query.Node_AConst:
		return v.AConst.GetBoolval() != nil && v.AConst.GetBoolval().GetBoolval()
	case *pg_query.Node_TypeCast:
		return pgTautology(v.TypeCast.GetArg())
	}
	return false
}

func pgOperatorName(nodes []*pg_query.Node) string {
	parts := make([]string, 0, len(nodes))
	for _, node := range nodes {
		if s := node.GetString_(); s != nil {
			parts = append(parts, s.GetSval())
		}
	}
	return strings.Join(parts, ".")
}

func pgConstKey(node *pg_query.Node) (string, bool) {
	c := node.GetAConst()
	if c == nil || c.GetIsnull() {
		return "", false
	}
	switch v := c.GetVal().(type) {
	case *pg_query.A_Const_Ival:
		return fmt.Sprintf("i:%d", v.Ival.GetIval()), true
	case *pg_query.A_Const_Fval:
		return fmt.Sprintf("f:%s", v.Fval.GetFval()), true
	case *pg_query.A_Const_Boolval:
		return fmt.Sprintf("b:%t", v.Boolval.GetBoolval()), true
	case *pg_query.A_Const_Sval:
		return fmt.Sprintf("s:%s", v.Sval.GetSval()), true
	case *pg_query.A_Const_Bsval:
		return fmt.Sprintf("bits:%s", v.Bsval.GetBsval()), true
	default:
		return "", false
	}
}

func pgStatementImpact(node *pg_query.Node, kind StatementKind, index int) StatementImpact {
	imp := StatementImpact{Statement: index, Operation: pgOperation(node, kind), Complete: true}
	imp.Writes = pgWriteTargets(node)
	if cteWrites := pgCTEDMLWriteTargets(node); len(cteWrites) > 0 {
		// The findings now read the CTE body; the impact surface must too,
		// otherwise the same statement that fails SR-02 would still display
		// "writes: []" in the review/approval view.
		imp.Writes = dedupSorted(append(append([]string{}, imp.Writes...), cteWrites...))
		if imp.Operation == string(KindSelect) || imp.Operation == "select" {
			imp.Operation = "select+cte-dml"
		}
	}
	all := pgRangeNames(node)
	imp.Reads = subtract(all, imp.Writes)
	imp.WholeTable = pgWholeTable(node)
	return imp
}

// pgCTEDMLWriteTargets collects the write targets of data-modifying CTE
// queries (recursively through nested WITH clauses). It mirrors the finding
// walk pgCTEDMLRules so the impact surface cannot disagree with the verdict.
func pgCTEDMLWriteTargets(node *pg_query.Node) []string {
	wc := pgWithClauseOf(node)
	if wc == nil {
		return nil
	}
	var out []string
	for _, c := range wc.GetCtes() {
		cte := c.GetCommonTableExpr()
		if cte == nil {
			continue
		}
		q := cte.GetCtequery()
		switch q.GetNode().(type) {
		case *pg_query.Node_DeleteStmt, *pg_query.Node_UpdateStmt, *pg_query.Node_InsertStmt:
			out = append(out, pgWriteTargets(q)...)
		default:
			out = append(out, pgCTEDMLWriteTargets(q)...)
		}
	}
	return out
}

func pgOperation(node *pg_query.Node, kind StatementKind) string {
	switch node.GetNode().(type) {
	case *pg_query.Node_CreateStmt, *pg_query.Node_CreateTableAsStmt:
		return "create"
	case *pg_query.Node_AlterTableStmt:
		return "alter"
	case *pg_query.Node_IndexStmt:
		return "create index"
	case *pg_query.Node_DropStmt:
		return "drop"
	case *pg_query.Node_TruncateStmt:
		return "truncate"
	case *pg_query.Node_RenameStmt:
		return "rename"
	case *pg_query.Node_MergeStmt:
		return "merge"
	case *pg_query.Node_CreatedbStmt:
		return "create database"
	case *pg_query.Node_DropdbStmt:
		return "drop database"
	default:
		return string(kind)
	}
}

func pgWriteTargets(node *pg_query.Node) []string {
	switch s := node.GetNode().(type) {
	case *pg_query.Node_InsertStmt:
		return pgRangeName(s.InsertStmt.GetRelation())
	case *pg_query.Node_UpdateStmt:
		return pgRangeName(s.UpdateStmt.GetRelation())
	case *pg_query.Node_DeleteStmt:
		return pgRangeName(s.DeleteStmt.GetRelation())
	case *pg_query.Node_MergeStmt:
		return pgRangeName(s.MergeStmt.GetRelation())
	case *pg_query.Node_CreateStmt:
		return pgRangeName(s.CreateStmt.GetRelation())
	case *pg_query.Node_AlterTableStmt:
		return pgRangeName(s.AlterTableStmt.GetRelation())
	case *pg_query.Node_IndexStmt:
		return pgRangeName(s.IndexStmt.GetRelation())
	case *pg_query.Node_CreateTableAsStmt:
		return pgRangeName(s.CreateTableAsStmt.GetInto().GetRel())
	case *pg_query.Node_TruncateStmt:
		var out []string
		for _, rel := range s.TruncateStmt.GetRelations() {
			out = append(out, pgRangeName(rel.GetRangeVar())...)
		}
		return dedupSorted(out)
	case *pg_query.Node_DropStmt:
		return pgDropObjectNames(s.DropStmt)
	case *pg_query.Node_RenameStmt, *pg_query.Node_ViewStmt, *pg_query.Node_CreateSeqStmt:
		// These DDL statements act on the relations they name. Plain SELECT and
		// administrative statements have no write target and must not land here.
		return pgRangeNames(node)
	default:
		return nil
	}
}

func pgWholeTable(node *pg_query.Node) bool {
	switch s := node.GetNode().(type) {
	case *pg_query.Node_UpdateStmt:
		return s.UpdateStmt.GetWhereClause() == nil
	case *pg_query.Node_DeleteStmt:
		return s.DeleteStmt.GetWhereClause() == nil
	case *pg_query.Node_SelectStmt:
		return s.SelectStmt.GetWhereClause() == nil
	case *pg_query.Node_InsertStmt:
		return !pgIsValuesInsert(s.InsertStmt)
	case *pg_query.Node_AlterTableStmt, *pg_query.Node_IndexStmt, *pg_query.Node_DropStmt,
		*pg_query.Node_TruncateStmt, *pg_query.Node_RenameStmt, *pg_query.Node_DropdbStmt:
		return true
	case *pg_query.Node_CreateStmt, *pg_query.Node_CreateTableAsStmt, *pg_query.Node_CreatedbStmt,
		*pg_query.Node_ViewStmt, *pg_query.Node_CreateSeqStmt:
		// A newly created object has no existing row set to be unbounded over.
		return false
	default:
		return false
	}
}

func pgRangeName(rel *pg_query.RangeVar) []string {
	if rel == nil {
		return nil
	}
	parts := make([]string, 0, 3)
	for _, part := range []string{rel.GetCatalogname(), rel.GetSchemaname(), rel.GetRelname()} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	if len(parts) == 0 {
		return nil
	}
	return []string{strings.Join(parts, ".")}
}

func pgRangeNames(node *pg_query.Node) []string {
	ctes := map[string]bool{}
	pgWalk(node, func(n *pg_query.Node) {
		if cte := n.GetCommonTableExpr(); cte != nil {
			ctes[cte.GetCtename()] = true
		}
	})
	var out []string
	pgWalk(node, func(n *pg_query.Node) {
		if rel := n.GetRangeVar(); rel != nil && !ctes[rel.GetRelname()] {
			out = append(out, pgRangeName(rel)...)
		}
	})
	return dedupSorted(out)
}

func pgDropObjectNames(stmt *pg_query.DropStmt) []string {
	var out []string
	for _, object := range stmt.GetObjects() {
		var parts []string
		pgWalk(object, func(n *pg_query.Node) {
			if s := n.GetString_(); s != nil {
				parts = append(parts, s.GetSval())
			}
		})
		if len(parts) > 0 {
			out = append(out, strings.Join(parts, "."))
		}
	}
	return dedupSorted(out)
}

// pgWalk traverses every protobuf message rather than maintaining a second,
// hand-written copy of the PostgreSQL node hierarchy. Some fields are *Node,
// while others (CTAS's SelectStmt, for example) are concrete messages; both
// must be descended into or the source table disappears from the impact.
func pgWalk(node *pg_query.Node, visit func(*pg_query.Node)) {
	if node == nil {
		return
	}
	pgWalkMessage(node.ProtoReflect(), visit)
}

func pgWalkMessage(message protoreflect.Message, visit func(*pg_query.Node)) {
	if message == nil {
		return
	}
	if node, ok := message.Interface().(*pg_query.Node); ok {
		visit(node)
	}
	message.Range(func(fd protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		if fd.Kind() != protoreflect.MessageKind && fd.Kind() != protoreflect.GroupKind {
			return true
		}
		if fd.IsList() {
			list := value.List()
			for i := 0; i < list.Len(); i++ {
				pgWalkMessage(list.Get(i).Message(), visit)
			}
			return true
		}
		pgWalkMessage(value.Message(), visit)
		return true
	})
}

func pgBatchRules(stmts []StatementReview, sawDDL, sawDML bool) []Finding {
	var out []Finding
	if sawDDL && sawDML {
		out = append(out, Finding{
			Rule: "SR-19", Severity: SeverityWarn, Statement: 0,
			Message: "batch mixes DDL and DML; PostgreSQL can roll back many DDL statements, but object locks and side effects still differ by statement — split schema and data changes when one atomic unit is required",
		})
	}
	if len(stmts) > 1 {
		out = append(out, Finding{
			Rule: "SR-20", Severity: SeverityWarn, Statement: 0,
			Message: fmt.Sprintf("batch carries %d statements; each was scored on its own and cross-statement atomicity is not asserted — wrap the batch in an explicit transaction if it must be atomic", len(stmts)),
		})
	}
	return out
}
