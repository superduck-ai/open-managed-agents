package sqlaudit

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type explainEnvelope struct {
	Plan PlanNode `json:"Plan"`
}

func RunExplainForVariant(ctx context.Context, isoDB *IsolatedDatabase, variant *SQLVariantReport) *ExplainResult {
	if !variant.AST.Parsed {
		return &ExplainResult{
			Executed: false,
			Error:    "skipped because AST parse failed",
		}
	}
	plan, err := execExplainSimpleJSON(ctx, isoDB.PgxConn, "EXPLAIN (FORMAT JSON, GENERIC_PLAN) "+variant.SQL)
	if err == nil {
		return buildExplainResult("generic_plan", plan)
	}
	genericErr := err

	if len(variant.Args) > 0 {
		dummyArgs := buildDummyArgs(variant.Args)
		plan, err = execExplainJSON(ctx, isoDB.DB, "EXPLAIN (FORMAT JSON) "+variant.SQL, dummyArgs)
		if err == nil {
			return buildExplainResult("typed_dummy", plan)
		}
		return &ExplainResult{
			Executed: false,
			Mode:     "failed",
			Error:    fmt.Sprintf("generic_plan: %v; typed_dummy: %v", genericErr, err),
		}
	}

	return &ExplainResult{
		Executed: false,
		Mode:     "failed",
		Error:    genericErr.Error(),
	}
}

func execExplainSimpleJSON(ctx context.Context, conn *pgx.Conn, explainSQL string) (*PlanNode, error) {
	if conn == nil {
		return nil, fmt.Errorf("pgx connection is nil")
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = '5s'`); err != nil {
		return nil, err
	}
	results, err := conn.PgConn().Exec(ctx, explainSQL).ReadAll()
	if err != nil {
		return nil, err
	}
	if len(results) == 0 || len(results[0].Rows) == 0 || len(results[0].Rows[0]) == 0 {
		return nil, fmt.Errorf("empty simple protocol explain result")
	}
	return decodeExplainJSON(results[0].Rows[0][0])
}

func execExplainJSON(ctx context.Context, db *sql.DB, explainSQL string, args []any) (*PlanNode, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: false})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `SET LOCAL statement_timeout = '5s'`); err != nil {
		return nil, err
	}
	var raw []byte
	if err := tx.QueryRowContext(ctx, explainSQL, args...).Scan(&raw); err != nil {
		return nil, err
	}
	return decodeExplainJSON(raw)
}

func decodeExplainJSON(raw []byte) (*PlanNode, error) {
	var envelopes []explainEnvelope
	if err := json.Unmarshal(raw, &envelopes); err != nil {
		return nil, fmt.Errorf("decode explain json: %w", err)
	}
	if len(envelopes) == 0 {
		return nil, fmt.Errorf("empty explain json")
	}
	plan := envelopes[0].Plan
	return &plan, nil
}

func buildExplainResult(mode string, root *PlanNode) *ExplainResult {
	res := &ExplainResult{
		Executed:     true,
		Mode:         mode,
		TotalCost:    root.TotalCost,
		PlanRows:     root.PlanRows,
		RootNodeType: root.NodeType,
		Plan:         root,
	}
	seqSet := make(map[string]bool)
	idxSet := make(map[string]bool)

	var walk func(*PlanNode)
	walk = func(n *PlanNode) {
		if n == nil {
			return
		}
		switch n.NodeType {
		case "Seq Scan":
			if n.RelationName != "" {
				seqSet[n.RelationName] = true
			}
		case "Index Scan", "Index Only Scan", "Bitmap Index Scan":
			if n.IndexName != "" {
				idxSet[n.IndexName] = true
			}
		case "Sort":
			res.SortNodes++
		case "Nested Loop":
			res.NestedLoops++
		}
		for i := range n.Plans {
			walk(&n.Plans[i])
		}
	}
	walk(root)

	res.SeqScans = sortedKeys(seqSet)
	res.IndexScans = sortedKeys(idxSet)
	return res
}

func buildDummyArgs(args []BoundArgInfo) []any {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	out := make([]any, len(args))
	for i, arg := range args {
		out[i] = dummyValueForArg(arg, now)
	}
	return out
}

func dummyValueForArg(arg BoundArgInfo, now time.Time) any {
	goType := strings.TrimPrefix(strings.TrimSpace(arg.GoType), "*")
	lowerPath := strings.ToLower(arg.Path)

	if val, ok := dummyValueByGoType(goType, lowerPath, now); ok {
		return val
	}
	return dummyValueByPath(goType, lowerPath, now)
}

func dummyValueByGoType(goType, lowerPath string, now time.Time) (any, bool) {
	switch goType {
	case "bool":
		return true, true
	case "int", "int32", "int64", "uint", "uint64":
		return int64(20), true
	case "float32", "float64":
		return float64(1.0), true
	case "time.Time":
		return now, true
	case "[]byte", "json.RawMessage":
		return []byte(`{}`), true
	case "[]string":
		if strings.Contains(lowerPath, "uuid") {
			return []string{"00000000-0000-4000-8000-000000000001"}, true
		}
		return []string{"sample"}, true
	case "[]int64", "[]int":
		return []int64{1}, true
	}
	if strings.HasPrefix(goType, "uuid.") {
		return "00000000-0000-4000-8000-000000000001", true
	}
	return nil, false
}

func dummyValueByPath(goType, lowerPath string, now time.Time) any {
	if strings.Contains(lowerPath, "uuid") {
		return "00000000-0000-4000-8000-000000000001"
	}
	if (goType == "" || goType == "string") && containsAnySubstring(lowerPath, "time", "since", "before", "after") || ((goType == "" || goType == "string") && strings.HasSuffix(lowerPath, "at")) {
		return now
	}
	if goType == "" && containsAnySubstring(lowerPath, "limit", "offset", "count", "seq", "version", "epoch") {
		return int64(20)
	}
	if containsAnySubstring(lowerPath, "json", "metadata", "payload", "snapshot", "usage", "stats", "budget") {
		return `{}`
	}
	return "sample"
}

func containsAnySubstring(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func EvaluateVariantFindings(stmt StatementReport, variant SQLVariantReport, catalog *SchemaCatalog) []Finding {
	var findings []Finding

	if stmt.Command == "select" && variant.AST.HasWriteCTE {
		findings = append(findings, Finding{
			Severity:       SeverityLow,
			Rule:           "write_cte_in_select",
			Mapper:         stmt.Mapper,
			StatementID:    stmt.StatementID,
			Variant:        variant.Label,
			Source:         stmt.Source,
			Message:        "Statement is declared as <select> but contains a data-modifying CTE",
			Recommendation: "Ensure L2b EXPLAIN ANALYZE runs only inside an isolated rollback transaction",
		})
	}

	if catalog != nil {
		for _, fn := range variant.AST.CalledFunctions {
			if routine, ok := catalog.Routines[fn]; ok && routine.HasQuery {
				findings = append(findings, Finding{
					Severity:       SeverityMedium,
					Rule:           "custom_routine_in_query",
					Mapper:         stmt.Mapper,
					StatementID:    stmt.StatementID,
					Variant:        variant.Label,
					Source:         stmt.Source,
					Message:        fmt.Sprintf("Query calls SQL-executing custom function %s() (volatility=%s), which can hide per-row subqueries", routine.Name, routine.Volatility),
					Recommendation: "Verify per-row cost under list queries; consider JOIN/LATERAL or precomputed projection",
				})
			}
		}
	}

	if variant.AST.HasOffset && touchesLargeTable(variant.AST.Tables, catalog) {
		findings = append(findings, Finding{
			Severity:       SeverityMedium,
			Rule:           "offset_pagination",
			Mapper:         stmt.Mapper,
			StatementID:    stmt.StatementID,
			Variant:        variant.Label,
			Source:         stmt.Source,
			Message:        "Query uses OFFSET on a large table; deep pages degrade linearly",
			Recommendation: "Prefer keyset/cursor pagination aligned with a composite index",
		})
	}

	if variant.Explain != nil && variant.Explain.Executed && variant.Explain.Plan != nil {
		findings = append(findings, evaluatePlanTree(stmt, variant, catalog)...)
	}

	return findings
}

func evaluatePlanTree(stmt StatementReport, variant SQLVariantReport, catalog *SchemaCatalog) []Finding {
	var findings []Finding
	seen := make(map[string]bool)

	add := func(f Finding) {
		key := f.Rule + "|" + f.Table + "|" + f.Index
		if seen[key] {
			return
		}
		seen[key] = true
		findings = append(findings, f)
	}

	var walk func(node *PlanNode, insideNestedLoop bool)
	walk = func(node *PlanNode, insideNestedLoop bool) {
		if node == nil {
			return
		}
		scale := tableScaleFromCatalog(node.RelationName, catalog)

		switch node.NodeType {
		case "Seq Scan":
			if (scale == ScaleXLarge || scale == ScaleLarge) && node.TotalCost > 50 {
				sev := SeverityHigh
				if scale == ScaleXLarge || insideNestedLoop {
					sev = SeverityCritical
				}
				msg := fmt.Sprintf("Seq Scan on %s table %s (est. cost=%.1f, rows=%.0f)", scale, node.RelationName, node.TotalCost, node.PlanRows)
				if node.Filter != "" {
					msg += fmt.Sprintf(" with Filter: %s", truncateString(node.Filter, 120))
				}
				rec := "Add or align composite/partial index covering the filter predicates"
				if len(variant.AST.FunctionWrapped) > 0 {
					rec = fmt.Sprintf("Expression-wrapped WHERE column(s) %s may prevent index usage; consider expression index or rewriting predicate", strings.Join(variant.AST.FunctionWrapped, ", "))
				}
				add(Finding{
					Severity:       sev,
					Rule:           "seq_scan_large_table",
					Mapper:         stmt.Mapper,
					StatementID:    stmt.StatementID,
					Variant:        variant.Label,
					Source:         stmt.Source,
					Table:          node.RelationName,
					TotalCost:      node.TotalCost,
					Message:        msg,
					Recommendation: rec,
				})
			} else if scale == ScaleMedium && node.TotalCost > 80 && node.Filter != "" {
				add(Finding{
					Severity:       SeverityMedium,
					Rule:           "seq_scan_medium_table",
					Mapper:         stmt.Mapper,
					StatementID:    stmt.StatementID,
					Variant:        variant.Label,
					Source:         stmt.Source,
					Table:          node.RelationName,
					TotalCost:      node.TotalCost,
					Message:        fmt.Sprintf("Seq Scan on medium table %s (est. cost=%.1f) with Filter: %s", node.RelationName, node.TotalCost, truncateString(node.Filter, 120)),
					Recommendation: "Confirm table growth bound or add an index for the filter predicate",
				})
			}

		case "Index Scan", "Index Only Scan":
			if (scale == ScaleXLarge || scale == ScaleLarge) && node.Filter != "" && isTenantOnlyIndexCond(node.IndexCond) && node.TotalCost > 100 {
				add(Finding{
					Severity:       SeverityHigh,
					Rule:           "index_scan_heavy_filter",
					Mapper:         stmt.Mapper,
					StatementID:    stmt.StatementID,
					Variant:        variant.Label,
					Source:         stmt.Source,
					Table:          node.RelationName,
					Index:          node.IndexName,
					TotalCost:      node.TotalCost,
					Message:        fmt.Sprintf("%s via %s on %s only matches tenant prefix (%s) and applies post-filter (%s), est. cost=%.1f", node.NodeType, node.IndexName, node.RelationName, truncateString(node.IndexCond, 80), truncateString(node.Filter, 100), node.TotalCost),
					Recommendation: "Extend composite index or add partial predicate to push Filter into Index Cond",
				})
			}

		case "Sort":
			if node.TotalCost > 150 && touchesLargeTable(variant.AST.Tables, catalog) {
				sev := SeverityMedium
				if variant.AST.HasLimit || node.TotalCost > 1000 {
					sev = SeverityHigh
				}
				add(Finding{
					Severity:       sev,
					Rule:           "sort_without_index",
					Mapper:         stmt.Mapper,
					StatementID:    stmt.StatementID,
					Variant:        variant.Label,
					Source:         stmt.Source,
					TotalCost:      node.TotalCost,
					Message:        fmt.Sprintf("Explicit Sort (%s) on large table query (est. cost=%.1f, limit=%t)", strings.Join(node.SortKey, ", "), node.TotalCost, variant.AST.HasLimit),
					Recommendation: "Align composite index trailing columns and sort direction with ORDER BY to avoid sorting",
				})
			}

		case "Nested Loop":
			if node.TotalCost > 5000 {
				add(Finding{
					Severity:       SeverityHigh,
					Rule:           "nested_loop_high_cost",
					Mapper:         stmt.Mapper,
					StatementID:    stmt.StatementID,
					Variant:        variant.Label,
					Source:         stmt.Source,
					TotalCost:      node.TotalCost,
					Message:        fmt.Sprintf("High-cost Nested Loop (est. cost=%.1f, rows=%.0f)", node.TotalCost, node.PlanRows),
					Recommendation: "Check join key indexes and predicate selectivity on both sides of the join",
				})
			}
		}

		nextNested := insideNestedLoop || node.NodeType == "Nested Loop"
		for i := range node.Plans {
			walk(&node.Plans[i], nextNested)
		}
	}

	walk(variant.Explain.Plan, false)
	return findings
}

func tableScaleFromCatalog(tableName string, catalog *SchemaCatalog) TableScale {
	if catalog != nil {
		if tbl, ok := catalog.Tables[tableName]; ok {
			return tbl.Scale
		}
	}
	scale, _, _ := DefaultTableScale(tableName)
	return scale
}

func touchesLargeTable(tables []string, catalog *SchemaCatalog) bool {
	for _, t := range tables {
		scale := tableScaleFromCatalog(t, catalog)
		if scale == ScaleXLarge || scale == ScaleLarge {
			return true
		}
	}
	return false
}

func isTenantOnlyIndexCond(cond string) bool {
	lower := strings.ToLower(cond)
	if lower == "" {
		return false
	}
	hasTenant := strings.Contains(lower, "workspace_uuid") || strings.Contains(lower, "organization_uuid")
	if !hasTenant {
		return false
	}
	return !strings.Contains(lower, " and ")
}

func truncateString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
