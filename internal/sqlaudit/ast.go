package sqlaudit

import (
	"sort"
	"strings"

	pg_query "github.com/pganalyze/pg_query_go/v6"
)

type astCollector struct {
	tables        map[string]bool
	cteNames      map[string]bool
	whereCols     map[string]bool
	joinCols      map[string]bool
	orderCols     map[string]bool
	funcWrapped   map[string]bool
	calledFuncs   map[string]bool
	hasWriteCTE   bool
	hasLimit      bool
	hasOffset     bool
	hasJSONFilter bool
}

func AnalyzeSQLAST(sqlText string) ASTSummary {
	result, err := pg_query.Parse(sqlText)
	if err != nil {
		return ASTSummary{
			Parsed:     false,
			ParseError: err.Error(),
		}
	}
	summary := ASTSummary{Parsed: true}
	if len(result.Stmts) == 0 || result.Stmts[0].Stmt == nil {
		return summary
	}

	collector := &astCollector{
		tables:      make(map[string]bool),
		cteNames:    make(map[string]bool),
		whereCols:   make(map[string]bool),
		joinCols:    make(map[string]bool),
		orderCols:   make(map[string]bool),
		funcWrapped: make(map[string]bool),
		calledFuncs: make(map[string]bool),
	}

	root := result.Stmts[0].Stmt
	summary.StatementKind = statementKindFromNode(root)
	collector.walkStmt(root, false)

	for cte := range collector.cteNames {
		delete(collector.tables, cte)
	}

	summary.HasWriteCTE = collector.hasWriteCTE
	summary.Tables = sortedKeys(collector.tables)
	summary.WhereColumns = sortedKeys(collector.whereCols)
	summary.JoinColumns = sortedKeys(collector.joinCols)
	summary.OrderByColumns = sortedKeys(collector.orderCols)
	summary.FunctionWrapped = sortedKeys(collector.funcWrapped)
	summary.CalledFunctions = sortedKeys(collector.calledFuncs)
	summary.HasLimit = collector.hasLimit
	summary.HasOffset = collector.hasOffset
	summary.HasJSONFilter = collector.hasJSONFilter
	return summary
}

func statementKindFromNode(node *pg_query.Node) string {
	switch node.GetNode().(type) {
	case *pg_query.Node_SelectStmt:
		return "select"
	case *pg_query.Node_InsertStmt:
		return "insert"
	case *pg_query.Node_UpdateStmt:
		return "update"
	case *pg_query.Node_DeleteStmt:
		return "delete"
	default:
		return "other"
	}
}

func (c *astCollector) walkStmt(node *pg_query.Node, inCTE bool) {
	if node == nil {
		return
	}
	switch typed := node.GetNode().(type) {
	case *pg_query.Node_SelectStmt:
		c.walkSelect(typed.SelectStmt)
	case *pg_query.Node_InsertStmt:
		if inCTE {
			c.hasWriteCTE = true
		}
		c.walkInsert(typed.InsertStmt)
	case *pg_query.Node_UpdateStmt:
		if inCTE {
			c.hasWriteCTE = true
		}
		c.walkUpdate(typed.UpdateStmt)
	case *pg_query.Node_DeleteStmt:
		if inCTE {
			c.hasWriteCTE = true
		}
		c.walkDelete(typed.DeleteStmt)
	}
}

func (c *astCollector) walkWithClause(wc *pg_query.WithClause) {
	if wc == nil {
		return
	}
	for _, cteNode := range wc.Ctes {
		cte := cteNode.GetCommonTableExpr()
		if cte == nil {
			continue
		}
		if cte.Ctename != "" {
			c.cteNames[strings.ToLower(cte.Ctename)] = true
		}
		c.walkStmt(cte.Ctequery, true)
	}
}

func (c *astCollector) walkSelect(stmt *pg_query.SelectStmt) {
	if stmt == nil {
		return
	}
	c.walkWithClause(stmt.WithClause)
	for _, target := range stmt.TargetList {
		c.walkExpr(target, exprContextTarget)
	}
	for _, from := range stmt.FromClause {
		c.walkFrom(from)
	}
	if stmt.WhereClause != nil {
		c.walkExpr(stmt.WhereClause, exprContextWhere)
	}
	for _, sortItem := range stmt.SortClause {
		if sb := sortItem.GetSortBy(); sb != nil {
			c.walkExpr(sb.Node, exprContextOrder)
		}
	}
	if stmt.LimitCount != nil {
		c.hasLimit = true
	}
	if stmt.LimitOffset != nil {
		c.hasOffset = true
	}
	if stmt.Larg != nil {
		c.walkSelect(stmt.Larg)
	}
	if stmt.Rarg != nil {
		c.walkSelect(stmt.Rarg)
	}
}

func (c *astCollector) walkInsert(stmt *pg_query.InsertStmt) {
	if stmt == nil {
		return
	}
	c.walkWithClause(stmt.WithClause)
	if stmt.Relation != nil && stmt.Relation.Relname != "" {
		c.tables[strings.ToLower(stmt.Relation.Relname)] = true
	}
	if stmt.SelectStmt != nil {
		c.walkStmt(stmt.SelectStmt, false)
	}
	for _, ret := range stmt.ReturningList {
		c.walkExpr(ret, exprContextTarget)
	}
}

func (c *astCollector) walkUpdate(stmt *pg_query.UpdateStmt) {
	if stmt == nil {
		return
	}
	c.walkWithClause(stmt.WithClause)
	if stmt.Relation != nil && stmt.Relation.Relname != "" {
		c.tables[strings.ToLower(stmt.Relation.Relname)] = true
	}
	for _, from := range stmt.FromClause {
		c.walkFrom(from)
	}
	if stmt.WhereClause != nil {
		c.walkExpr(stmt.WhereClause, exprContextWhere)
	}
	for _, ret := range stmt.ReturningList {
		c.walkExpr(ret, exprContextTarget)
	}
}

func (c *astCollector) walkDelete(stmt *pg_query.DeleteStmt) {
	if stmt == nil {
		return
	}
	c.walkWithClause(stmt.WithClause)
	if stmt.Relation != nil && stmt.Relation.Relname != "" {
		c.tables[strings.ToLower(stmt.Relation.Relname)] = true
	}
	for _, usingItem := range stmt.UsingClause {
		c.walkFrom(usingItem)
	}
	if stmt.WhereClause != nil {
		c.walkExpr(stmt.WhereClause, exprContextWhere)
	}
	for _, ret := range stmt.ReturningList {
		c.walkExpr(ret, exprContextTarget)
	}
}

func (c *astCollector) walkFrom(node *pg_query.Node) {
	if node == nil {
		return
	}
	switch typed := node.GetNode().(type) {
	case *pg_query.Node_RangeVar:
		if typed.RangeVar != nil && typed.RangeVar.Relname != "" {
			c.tables[strings.ToLower(typed.RangeVar.Relname)] = true
		}
	case *pg_query.Node_JoinExpr:
		if typed.JoinExpr != nil {
			c.walkFrom(typed.JoinExpr.Larg)
			c.walkFrom(typed.JoinExpr.Rarg)
			if typed.JoinExpr.Quals != nil {
				c.walkExpr(typed.JoinExpr.Quals, exprContextJoin)
			}
		}
	case *pg_query.Node_RangeSubselect:
		if typed.RangeSubselect != nil {
			c.walkStmt(typed.RangeSubselect.Subquery, false)
		}
	case *pg_query.Node_RangeFunction:
		if typed.RangeFunction != nil {
			for _, fnList := range typed.RangeFunction.Functions {
				c.walkExpr(fnList, exprContextTarget)
			}
		}
	}
}

type exprContext int

const (
	exprContextTarget exprContext = iota
	exprContextWhere
	exprContextJoin
	exprContextOrder
)

func (c *astCollector) walkExpr(node *pg_query.Node, ctx exprContext) {
	if node == nil {
		return
	}
	switch typed := node.GetNode().(type) {
	case *pg_query.Node_ResTarget:
		if typed.ResTarget != nil {
			c.walkExpr(typed.ResTarget.Val, ctx)
		}
	case *pg_query.Node_List:
		if typed.List != nil {
			c.walkExprSlice(typed.List.Items, ctx)
		}
	case *pg_query.Node_BoolExpr:
		if typed.BoolExpr != nil {
			c.walkExprSlice(typed.BoolExpr.Args, ctx)
		}
	case *pg_query.Node_AExpr:
		c.walkAExpr(typed.AExpr, ctx)
	case *pg_query.Node_NullTest:
		if typed.NullTest != nil {
			c.walkExpr(typed.NullTest.Arg, ctx)
		}
	case *pg_query.Node_TypeCast:
		if typed.TypeCast != nil {
			c.walkExpr(typed.TypeCast.Arg, ctx)
		}
	case *pg_query.Node_CoalesceExpr:
		c.walkCoalesce(typed.CoalesceExpr, ctx)
	case *pg_query.Node_FuncCall:
		c.walkFuncCall(typed.FuncCall, ctx)
	case *pg_query.Node_SubLink:
		c.walkSubLink(typed.SubLink, ctx)
	case *pg_query.Node_CaseExpr:
		c.walkCaseExpr(typed.CaseExpr, ctx)
	case *pg_query.Node_RowExpr:
		if typed.RowExpr != nil {
			c.walkExprSlice(typed.RowExpr.Args, ctx)
		}
	case *pg_query.Node_ColumnRef:
		c.recordColumnRef(typed.ColumnRef, ctx)
	}
}

func (c *astCollector) walkExprSlice(nodes []*pg_query.Node, ctx exprContext) {
	for _, n := range nodes {
		c.walkExpr(n, ctx)
	}
}

func (c *astCollector) walkCoalesce(expr *pg_query.CoalesceExpr, ctx exprContext) {
	if expr == nil {
		return
	}
	if ctx == exprContextWhere {
		c.recordWrappedColumns(expr.Args, "coalesce")
	}
	c.walkExprSlice(expr.Args, ctx)
}

func (c *astCollector) walkSubLink(link *pg_query.SubLink, ctx exprContext) {
	if link == nil {
		return
	}
	c.walkExpr(link.Testexpr, ctx)
	c.walkStmt(link.Subselect, false)
}

func (c *astCollector) walkCaseExpr(expr *pg_query.CaseExpr, ctx exprContext) {
	if expr == nil {
		return
	}
	c.walkExpr(expr.Arg, ctx)
	for _, w := range expr.Args {
		if cw := w.GetCaseWhen(); cw != nil {
			c.walkExpr(cw.Expr, ctx)
			c.walkExpr(cw.Result, ctx)
		}
	}
	c.walkExpr(expr.Defresult, ctx)
}

func (c *astCollector) recordColumnRef(ref *pg_query.ColumnRef, ctx exprContext) {
	col := columnRefName(ref)
	if col == "" {
		return
	}
	switch ctx {
	case exprContextWhere:
		c.whereCols[col] = true
	case exprContextJoin:
		c.joinCols[col] = true
	case exprContextOrder:
		c.orderCols[col] = true
	}
}

func (c *astCollector) walkAExpr(expr *pg_query.A_Expr, ctx exprContext) {
	if expr == nil {
		return
	}
	op := operatorName(expr.Name)
	if ctx == exprContextWhere && (op == "->>" || op == "->" || op == "#>>" || op == "#>" || op == "@>" || op == "?") {
		c.hasJSONFilter = true
	}
	c.walkExpr(expr.Lexpr, ctx)
	c.walkExpr(expr.Rexpr, ctx)
}

func (c *astCollector) walkFuncCall(fn *pg_query.FuncCall, ctx exprContext) {
	if fn == nil {
		return
	}
	name := qualifiedName(fn.Funcname)
	if name != "" {
		c.calledFuncs[name] = true
	}
	if ctx == exprContextWhere && name != "" {
		c.recordWrappedColumns(fn.Args, name)
	}
	for _, arg := range fn.Args {
		c.walkExpr(arg, ctx)
	}
}

func (c *astCollector) recordWrappedColumns(args []*pg_query.Node, fnName string) {
	for _, arg := range args {
		if colRef := arg.GetColumnRef(); colRef != nil {
			if col := columnRefName(colRef); col != "" {
				c.funcWrapped[fnName+"("+col+")"] = true
			}
		}
	}
}

func columnRefName(ref *pg_query.ColumnRef) string {
	if ref == nil || len(ref.Fields) == 0 {
		return ""
	}
	parts := make([]string, 0, len(ref.Fields))
	for _, field := range ref.Fields {
		if s := field.GetString_(); s != nil {
			parts = append(parts, strings.ToLower(s.Sval))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return parts[len(parts)-1]
}

func qualifiedName(nodes []*pg_query.Node) string {
	parts := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if s := n.GetString_(); s != nil {
			parts = append(parts, strings.ToLower(s.Sval))
		}
	}
	return strings.Join(parts, ".")
}

func operatorName(nodes []*pg_query.Node) string {
	for _, n := range nodes {
		if s := n.GetString_(); s != nil {
			return s.Sval
		}
	}
	return ""
}

func sortedKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
