package sqlaudit

import (
	"strings"
	"testing"
)

func TestAnalyzeSQLAST(t *testing.T) {
	t.Run("extracts tables, predicates, ordering, and functions", func(t *testing.T) {
		sqlText := `
			SELECT s.uuid, oma_session_activity_projection(s.workspace_uuid, s.uuid, NULL, NOW(), s.usage, s.stats)
			FROM sessions s
			JOIN workspaces w ON w.uuid = s.workspace_uuid
			WHERE s.workspace_uuid = $1
			  AND lower(s.title) = $2
			  AND s.metadata->>'_oma_runtime_user_uuid' = $3
			ORDER BY s.created_at DESC, s.uuid DESC
			LIMIT $4 OFFSET $5
		`
		ast := AnalyzeSQLAST(sqlText)
		if !ast.Parsed {
			t.Fatalf("AnalyzeSQLAST failed: %s", ast.ParseError)
		}
		if ast.StatementKind != "select" {
			t.Fatalf("kind = %q, want select", ast.StatementKind)
		}
		if !ast.HasLimit || !ast.HasOffset || !ast.HasJSONFilter {
			t.Fatalf("flags = limit:%t offset:%t json:%t, want all true", ast.HasLimit, ast.HasOffset, ast.HasJSONFilter)
		}
		if len(ast.Tables) != 2 || ast.Tables[0] != "sessions" || ast.Tables[1] != "workspaces" {
			t.Fatalf("tables = %v, want [sessions workspaces]", ast.Tables)
		}
		if len(ast.FunctionWrapped) == 0 || ast.FunctionWrapped[0] != "lower(title)" {
			t.Fatalf("function_wrapped = %v, want lower(title)", ast.FunctionWrapped)
		}
	})

	t.Run("detects data-modifying CTE inside select", func(t *testing.T) {
		sqlText := `
			WITH claimed AS (
				UPDATE sandbox_tool_calls SET state = 'running' WHERE uuid = $1 RETURNING uuid
			)
			SELECT uuid FROM claimed
		`
		ast := AnalyzeSQLAST(sqlText)
		if !ast.Parsed {
			t.Fatalf("AnalyzeSQLAST failed: %s", ast.ParseError)
		}
		if !ast.HasWriteCTE {
			t.Fatal("expected HasWriteCTE = true")
		}
		if len(ast.Tables) != 1 || ast.Tables[0] != "sandbox_tool_calls" {
			t.Fatalf("tables = %v, want [sandbox_tool_calls]", ast.Tables)
		}
	})
}

func TestAnalyzeSchemaFindings(t *testing.T) {
	catalog := &SchemaCatalog{
		Tables: map[string]*TableInfo{
			"session_events": {
				Name:  "session_events",
				Scale: ScaleXLarge,
				Indexes: []IndexInfo{
					{
						TableName:  "session_events",
						IndexName:  "idx_prefix",
						AccessType: "btree",
						IsValid:    true,
						KeyColumns: []string{"workspace_uuid", "session_uuid"},
					},
					{
						TableName:  "session_events",
						IndexName:  "idx_wider_unique",
						AccessType: "btree",
						IsUnique:   true,
						IsValid:    true,
						KeyColumns: []string{"workspace_uuid", "session_uuid", "id"},
					},
				},
				ForeignKeys: []ForeignKeyInfo{
					{
						ConstraintName: "fk_thread",
						TableName:      "session_events",
						Columns:        []string{"thread_uuid"},
						RefTableName:   "session_threads",
						RefColumns:     []string{"uuid"},
					},
				},
			},
		},
	}

	findings := AnalyzeSchema(catalog)
	var sawFK, sawRedundant bool
	for _, f := range findings {
		if f.Rule == "fk_missing_index" && f.Severity == SeverityHigh {
			sawFK = true
		}
		if f.Rule == "redundant_index" && f.Index == "idx_prefix" {
			sawRedundant = true
		}
	}
	if !sawFK || !sawRedundant {
		t.Fatalf("expected fk_missing_index and redundant_index, got %+v", findings)
	}
}

func TestEvaluateVariantFindingsAndMarkdown(t *testing.T) {
	catalog := &SchemaCatalog{
		Tables: map[string]*TableInfo{
			"session_events": {Name: "session_events", Scale: ScaleXLarge},
		},
		Routines: map[string]RoutineInfo{
			"oma_session_activity_projection": {
				Name:       "oma_session_activity_projection",
				Volatility: "s",
				HasQuery:   true,
			},
		},
	}

	stmt := StatementReport{
		Mapper:      "SessionEventMapper",
		StatementID: "ListRecent",
		Command:     "select",
		Source:      "internal/db/session_event_mapper.xml:42",
	}
	variant := SQLVariantReport{
		Label: "default",
		AST: ASTSummary{
			Parsed:          true,
			Tables:          []string{"session_events"},
			CalledFunctions: []string{"oma_session_activity_projection"},
			HasLimit:        true,
		},
		Explain: &ExplainResult{
			Executed: true,
			Mode:     "generic_plan",
			Plan: &PlanNode{
				NodeType:     "Seq Scan",
				RelationName: "session_events",
				TotalCost:    450.5,
				PlanRows:     1000,
				Filter:       "(deleted_at IS NULL)",
			},
		},
	}

	findings := EvaluateVariantFindings(stmt, variant, catalog)
	if len(findings) != 2 {
		t.Fatalf("expected 2 findings, got %d: %+v", len(findings), findings)
	}

	report := &AuditReport{
		Summary: AuditSummary{
			MapperFiles:     1,
			StatementsTotal: 1,
			VariantsTotal:   1,
			ASTParsed:       1,
		},
		SQLFindings: findings,
	}
	countSeverities(report)
	md := RenderMarkdown(report)
	if !strings.Contains(md, "SessionEventMapper.ListRecent") || !strings.Contains(md, "seq_scan_large_table") {
		t.Fatalf("rendered markdown missing expected details:\n%s", md)
	}
}
