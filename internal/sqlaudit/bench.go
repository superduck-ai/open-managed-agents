package sqlaudit

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/superduck-ai/yourbatis"
	"github.com/superduck-ai/yourbatis/inspect"
)

type BenchScale struct {
	Name       string `json:"name"`
	BaseRows   int    `json:"base_rows"`
	XLargeRows int    `json:"xlarge_rows"`
}

var DefaultBenchScales = []BenchScale{
	{Name: "small", BaseRows: 2_000, XLargeRows: 5_000},
	{Name: "medium", BaseRows: 10_000, XLargeRows: 25_000},
	{Name: "large", BaseRows: 40_000, XLargeRows: 100_000},
}

type AnalyzePlanNode struct {
	NodeType            string            `json:"Node Type"`
	RelationName        string            `json:"Relation Name,omitempty"`
	IndexName           string            `json:"Index Name,omitempty"`
	ActualRows          float64           `json:"Actual Rows"`
	ActualLoops         float64           `json:"Actual Loops"`
	RowsRemovedByFilter float64           `json:"Rows Removed by Filter"`
	RowsRemovedByIdxRec float64           `json:"Rows Removed by Index Recheck"`
	SharedHitBlocks     int64             `json:"Shared Hit Blocks"`
	SharedReadBlocks    int64             `json:"Shared Read Blocks"`
	TempReadBlocks      int64             `json:"Temp Read Blocks"`
	TempWrittenBlocks   int64             `json:"Temp Written Blocks"`
	SortMethod          string            `json:"Sort Method,omitempty"`
	SortKey             []string          `json:"Sort Key,omitempty"`
	Filter              string            `json:"Filter,omitempty"`
	IndexCond           string            `json:"Index Cond,omitempty"`
	TotalCost           float64           `json:"Total Cost"`
	ActualTotalTime     float64           `json:"Actual Total Time"`
	Plans               []AnalyzePlanNode `json:"Plans,omitempty"`
}

type analyzeEnvelope struct {
	Plan          AnalyzePlanNode `json:"Plan"`
	PlanningTime  float64         `json:"Planning Time"`
	ExecutionTime float64         `json:"Execution Time"`
}

type ScaleMetric struct {
	Scale             string   `json:"scale"`
	TableRows         int      `json:"table_rows"`
	ExecutionMs       float64  `json:"execution_ms"`
	PlanningMs        float64  `json:"planning_ms"`
	ReturnedRows      int64    `json:"returned_rows"`
	RowsRemovedFilter int64    `json:"rows_removed_by_filter"`
	TotalBuffers      int64    `json:"total_buffers"`
	SharedHitBlocks   int64    `json:"shared_hit_blocks"`
	SharedReadBlocks  int64    `json:"shared_read_blocks"`
	TempBlocks        int64    `json:"temp_blocks"`
	SeqScanTables     []string `json:"seq_scan_tables,omitempty"`
	IndexScanNames    []string `json:"index_scan_names,omitempty"`
	HasExplicitSort   bool     `json:"has_explicit_sort"`
	RootNodeType      string   `json:"root_node_type"`
	Error             string   `json:"error,omitempty"`
}

type BenchCaseResult struct {
	ID             string        `json:"id"`
	Mapper         string        `json:"mapper"`
	StatementID    string        `json:"statement_id"`
	Source         string        `json:"source"`
	PrimaryTable   string        `json:"primary_table"`
	Category       string        `json:"category"`
	Verdict        string        `json:"verdict"`
	GrowthFactor   float64       `json:"growth_factor_buffers"`
	TimeGrowth     float64       `json:"growth_factor_time"`
	Metrics        []ScaleMetric `json:"metrics"`
	Summary        string        `json:"summary"`
	Recommendation string        `json:"recommendation"`
}

type BenchReport struct {
	GeneratedAt time.Time         `json:"generated_at"`
	Scales      []BenchScale      `json:"scales"`
	Cases       []BenchCaseResult `json:"cases"`
}

type benchCaseSpec struct {
	id             string
	mapper         string
	statementID    string
	variantLabel   string
	matchVariant   func(inspect.SQLVariant) bool
	customSQL      string
	transformSQL   func(string) string
	source         string
	primaryTable   string
	category       string
	useXLargeCount bool
	bind           func(args []inspect.BoundArg, now time.Time, scale BenchScale) []any
	recommendation string
}

const (
	benchOrgUUID     = "10000000-0000-4000-8000-000000000001"
	benchHotWSUUID   = "20000000-0000-4000-8000-000000000001"
	benchHotSessUUID = "30000000-0000-4000-8000-000000000001"
	benchHotCodeUUID = "40000000-0000-4000-8000-000000000001"
	benchHotThrdUUID = "50000000-0000-4000-8000-000000000001"
	benchEnvUUID     = "60000000-0000-4000-8000-000000000001"
)

type resolvedBenchCase struct {
	spec benchCaseSpec
	sql  string
	args []inspect.BoundArg
}

func RunBenchmarks(ctx context.Context, dbDir, baseURL, migrationsDir string) (*BenchReport, error) {
	resolved, err := resolveBenchCases(dbDir)
	if err != nil {
		return nil, err
	}

	report := &BenchReport{
		GeneratedAt: time.Now().UTC(),
		Scales:      DefaultBenchScales,
		Cases:       make([]BenchCaseResult, len(resolved)),
	}
	for i, rc := range resolved {
		report.Cases[i] = BenchCaseResult{
			ID:             rc.spec.id,
			Mapper:         rc.spec.mapper,
			StatementID:    rc.spec.statementID,
			Source:         rc.spec.source,
			PrimaryTable:   rc.spec.primaryTable,
			Category:       rc.spec.category,
			Recommendation: rc.spec.recommendation,
		}
	}

	for _, scale := range DefaultBenchScales {
		isoDB, err := OpenIsolatedDatabase(ctx, baseURL, migrationsDir)
		if err != nil {
			return nil, fmt.Errorf("open isolated db for scale %s: %w", scale.Name, err)
		}
		if err := seedSkewedBenchDataset(ctx, isoDB.DB, scale); err != nil {
			isoDB.Close()
			return nil, fmt.Errorf("seed dataset for scale %s: %w", scale.Name, err)
		}

		var dbNow time.Time
		if err := isoDB.DB.QueryRowContext(ctx, `SELECT now()`).Scan(&dbNow); err != nil {
			isoDB.Close()
			return nil, fmt.Errorf("read db now: %w", err)
		}

		for i, rc := range resolved {
			rowCount := scale.BaseRows
			if rc.spec.useXLargeCount {
				rowCount = scale.XLargeRows
			}
			vals := rc.spec.bind(rc.args, dbNow, scale)
			metric := runSingleAnalyzeCase(ctx, isoDB.DB, scale.Name, rowCount, rc.sql, vals)
			report.Cases[i].Metrics = append(report.Cases[i].Metrics, metric)
		}
		isoDB.Close()
	}

	for i := range report.Cases {
		classifyBenchCase(&report.Cases[i])
	}
	return report, nil
}

func resolveBenchCases(dbDir string) ([]resolvedBenchCase, error) {
	mappers, err := inspect.InspectPackage(dbDir)
	if err != nil {
		return nil, fmt.Errorf("inspect mappers for bench: %w", err)
	}
	lookup := make(map[string]*inspect.Statement)
	paramLookup := make(map[string]map[string]string)
	for _, m := range mappers {
		for _, stmt := range m.Mapper.Statements {
			key := m.Mapper.Namespace + "." + stmt.ID
			lookup[key] = stmt
			if method, ok := m.Methods[stmt.ID]; ok {
				paramLookup[key] = method.ParamTypes
			}
		}
	}

	specs := buildBenchCaseSpecs()
	resolved := make([]resolvedBenchCase, 0, len(specs))
	for _, sp := range specs {
		if sp.customSQL != "" {
			resolved = append(resolved, resolvedBenchCase{spec: sp, sql: sp.customSQL})
			continue
		}
		key := sp.mapper + "." + sp.statementID
		stmt, ok := lookup[key]
		if !ok {
			return nil, fmt.Errorf("bench statement %s not found in %s", key, dbDir)
		}
		variants, err := inspect.ExpandVariants(stmt, paramLookup[key], yourbatis.DialectPostgres, inspect.ExpandOptions{
			ForeachCount: 2,
			MaxVariants:  16,
		})
		if err != nil {
			return nil, fmt.Errorf("expand %s: %w", key, err)
		}
		chosen := pickBenchVariant(variants, sp.variantLabel, sp.matchVariant)
		selectedSQL := chosen.SQL
		if sp.transformSQL != nil {
			selectedSQL = sp.transformSQL(selectedSQL)
		}
		resolved = append(resolved, resolvedBenchCase{
			spec: sp,
			sql:  selectedSQL,
			args: chosen.Args,
		})
	}
	return resolved, nil
}

func pickBenchVariant(variants []inspect.SQLVariant, wantLabel string, matcher func(inspect.SQLVariant) bool) inspect.SQLVariant {
	if matcher != nil {
		for _, v := range variants {
			if matcher(v) {
				return v
			}
		}
	}
	for _, v := range variants {
		if v.Label == wantLabel {
			return v
		}
	}
	return variants[0]
}

func seedSkewedBenchDataset(ctx context.Context, db *sql.DB, scale BenchScale) error {
	if err := dropNonIndexConstraints(ctx, db); err != nil {
		return err
	}

	stmts := []string{
		fmt.Sprintf(`
			INSERT INTO organizations (uuid, name)
			VALUES ('%s', 'Hot Org') ON CONFLICT DO NOTHING
		`, benchOrgUUID),
		fmt.Sprintf(`
			INSERT INTO workspaces (uuid, external_id, organization_uuid, name)
			SELECT
				CASE WHEN gs = 1 THEN '%s'::uuid ELSE ('20000000-0000-4000-8000-' || lpad(gs::text, 12, '0'))::uuid END,
				'wrk_' || gs,
				'%s'::uuid,
				'Workspace ' || gs
			FROM generate_series(1, 20) gs
			ON CONFLICT DO NOTHING
		`, benchHotWSUUID, benchOrgUUID),
		fmt.Sprintf(`
			INSERT INTO environments (uuid, external_id, organization_uuid, workspace_uuid, name, config)
			VALUES ('%s'::uuid, 'env_hot', '%s'::uuid, '%s'::uuid, 'Cloud Env', '{"type":"cloud"}'::jsonb)
			ON CONFLICT DO NOTHING
		`, benchEnvUUID, benchOrgUUID, benchHotWSUUID),
		fmt.Sprintf(`
			INSERT INTO sessions (
				uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id,
				agent_uuid, agent_external_id, agent_version, agent_snapshot, status,
				created_at, updated_at, archived_at, deleted_at
			)
			SELECT
				CASE WHEN gs = 1 THEN '%s'::uuid ELSE ('30000000-0000-4000-8000-' || lpad(gs::text, 12, '0'))::uuid END,
				'sesn_' || gs,
				'%s'::uuid,
				CASE WHEN gs = 1 OR gs %% 2 = 0 THEN '%s'::uuid ELSE ('20000000-0000-4000-8000-' || lpad(((gs %% 19) + 2)::text, 12, '0'))::uuid END,
				'%s'::uuid,
				'env_hot',
				gen_random_uuid(),
				'agent_1',
				1,
				'{}'::jsonb,
				CASE WHEN gs <= 20 THEN 'running' WHEN gs %% 5 = 0 THEN 'terminated' ELSE 'idle' END,
				now() - (gs || ' seconds')::interval,
				now() - ((gs * 2) || ' seconds')::interval,
				CASE WHEN gs %% 4 = 0 AND gs > 20 THEN now() - interval '10 days' ELSE NULL END,
				CASE WHEN gs %% 10 = 0 AND gs > 20 THEN now() - interval '15 days' ELSE NULL END
			FROM generate_series(1, %d) gs
		`, benchHotSessUUID, benchOrgUUID, benchHotWSUUID, benchEnvUUID, scale.BaseRows),
		fmt.Sprintf(`
			INSERT INTO session_threads (
				uuid, external_id, session_external_id, organization_uuid, workspace_uuid, session_uuid,
				agent_snapshot, status, usage, stats, stats_initialized, usage_initialized, public_event_seq,
				created_at, updated_at
			)
			SELECT
				CASE WHEN gs = 1 THEN '%s'::uuid ELSE ('50000000-0000-4000-8000-' || lpad(gs::text, 12, '0'))::uuid END,
				'thrd_' || gs,
				'sesn_' || gs,
				'%s'::uuid,
				CASE WHEN gs = 1 OR gs %% 2 = 0 THEN '%s'::uuid ELSE ('20000000-0000-4000-8000-' || lpad(((gs %% 19) + 2)::text, 12, '0'))::uuid END,
				CASE WHEN gs = 1 THEN '%s'::uuid ELSE ('30000000-0000-4000-8000-' || lpad(gs::text, 12, '0'))::uuid END,
				'{}'::jsonb,
				'idle',
				'{}'::jsonb,
				'{}'::jsonb,
				true,
				true,
				0,
				now() - (gs || ' seconds')::interval,
				now() - (gs || ' seconds')::interval
			FROM generate_series(1, %d) gs
		`, benchHotThrdUUID, benchOrgUUID, benchHotWSUUID, benchHotSessUUID, scale.BaseRows),
		fmt.Sprintf(`
			INSERT INTO code_sessions (
				uuid, external_id, session_external_id, environment_external_id, work_dir, permission_mode, model,
				organization_uuid, workspace_uuid, session_uuid, environment_uuid,
				status, metadata, connection_status, current_worker_epoch, worker_binding, worker_status,
				worker_external_metadata, last_internal_sequence_num, worker_turn_started, worker_claim_attempts,
				created_at, updated_at, deleted_at
			)
			SELECT
				CASE WHEN gs = 1 THEN '%s'::uuid ELSE ('40000000-0000-4000-8000-' || lpad(gs::text, 12, '0'))::uuid END,
				'cse_' || gs,
				'sesn_' || gs,
				'env_hot',
				'/workspace',
				'default',
				'claude',
				'%s'::uuid,
				CASE WHEN gs = 1 OR gs %% 2 = 0 THEN '%s'::uuid ELSE ('20000000-0000-4000-8000-' || lpad(((gs %% 19) + 2)::text, 12, '0'))::uuid END,
				CASE WHEN gs = 1 THEN '%s'::uuid ELSE ('30000000-0000-4000-8000-' || lpad(gs::text, 12, '0'))::uuid END,
				'%s'::uuid,
				CASE WHEN gs <= 50 THEN 'active' ELSE 'ended' END,
				'{}'::jsonb,
				'disconnected',
				1,
				'{}'::jsonb,
				'idle',
				'{}'::jsonb,
				0,
				false,
				0,
				now() - (gs || ' seconds')::interval,
				now() - (gs || ' seconds')::interval,
				CASE WHEN gs %% 10 = 0 AND gs > 50 THEN now() - interval '15 days' ELSE NULL END
			FROM generate_series(1, %d) gs
		`, benchHotCodeUUID, benchOrgUUID, benchHotWSUUID, benchHotSessUUID, benchEnvUUID, scale.BaseRows),
		fmt.Sprintf(`
			INSERT INTO session_events (
				uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
				thread_uuid, thread_external_id, event_type, payload, thread_seq, created_at, processed_at, deleted_at
			)
			SELECT
				gen_random_uuid(),
				'evt_' || gs,
				'%s'::uuid,
				'%s'::uuid,
				CASE WHEN gs %% 5 = 0 THEN '%s'::uuid ELSE ('30000000-0000-4000-8000-' || lpad(((gs %% %d) + 1)::text, 12, '0'))::uuid END,
				CASE WHEN gs %% 5 = 0 THEN 'sesn_1' ELSE 'sesn_' || ((gs %% %d) + 1) END,
				CASE WHEN gs %% 5 = 0 THEN '%s'::uuid ELSE ('50000000-0000-4000-8000-' || lpad(((gs %% %d) + 1)::text, 12, '0'))::uuid END,
				CASE WHEN gs %% 5 = 0 THEN 'thrd_1' ELSE 'thrd_' || ((gs %% %d) + 1) END,
				CASE WHEN gs %% 10 = 0 THEN 'user.message' ELSE 'agent.message' END,
				jsonb_build_object('session_thread_id', CASE WHEN gs %% 5 = 0 THEN 'thrd_1' ELSE 'thrd_' || ((gs %% %d) + 1) END),
				gs,
				now() - (gs || ' seconds')::interval,
				now() - (gs || ' seconds')::interval,
				CASE WHEN gs %% 10 = 0 THEN now() - interval '5 days' ELSE NULL END
			FROM generate_series(1, %d) gs
		`, benchOrgUUID, benchHotWSUUID, benchHotSessUUID, scale.BaseRows, scale.BaseRows, benchHotThrdUUID, scale.BaseRows, scale.BaseRows, scale.BaseRows, scale.XLargeRows),
		fmt.Sprintf(`
			INSERT INTO session_events (
				uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
				thread_uuid, thread_external_id, event_type, payload, thread_seq, created_at, processed_at, deleted_at
			)
			SELECT
				gen_random_uuid(),
				'evt_act_' || s_idx || '_' || pair_idx || '_' || phase,
				'%s'::uuid,
				'%s'::uuid,
				CASE WHEN s_idx = 1 THEN '%s'::uuid ELSE ('30000000-0000-4000-8000-' || lpad(s_idx::text, 12, '0'))::uuid END,
				'sesn_' || s_idx,
				CASE WHEN s_idx = 1 THEN '%s'::uuid ELSE ('50000000-0000-4000-8000-' || lpad(s_idx::text, 12, '0'))::uuid END,
				'thrd_' || s_idx,
				CASE WHEN phase = 0 THEN 'session.thread_status_running' ELSE 'session.thread_status_idle' END,
				jsonb_build_object('session_thread_id', 'thrd_' || s_idx),
				%d + (s_idx * 20) + (pair_idx * 2) + phase,
				now() - ((600 - pair_idx * 100 - phase * 40) || ' seconds')::interval,
				now() - ((600 - pair_idx * 100 - phase * 40) || ' seconds')::interval,
				NULL
			FROM (
				SELECT 1 AS s_idx
				UNION ALL
				SELECT n * 2 FROM generate_series(1, 60) n
			) hot_sessions
			CROSS JOIN generate_series(1, 4) pair_idx
			CROSS JOIN (VALUES (0), (1)) AS phases(phase)
		`, benchOrgUUID, benchHotWSUUID, benchHotSessUUID, benchHotThrdUUID, scale.XLargeRows),
		fmt.Sprintf(`
			INSERT INTO sandbox_tool_calls (
				uuid, external_id, organization_uuid, workspace_uuid, code_session_uuid,
				thread_id, worker_epoch, attempt, tool_name, state, deadline_at, lease_expires_at,
				finalize_timeout_ms, created_at, updated_at
			)
			SELECT
				gen_random_uuid(),
				'stc_' || gs,
				'%s'::uuid,
				'%s'::uuid,
				'%s'::uuid,
				'thrd_1',
				1,
				1,
				'bash',
				CASE WHEN gs <= 10 THEN 'pending' WHEN gs <= 20 THEN 'dispatched' ELSE 'succeeded' END,
				CASE WHEN gs <= 20 THEN now() - interval '5 minutes' ELSE now() - (gs || ' seconds')::interval END,
				CASE WHEN gs <= 20 THEN now() - interval '5 minutes' ELSE now() - (gs || ' seconds')::interval END,
				5000,
				now() - (gs || ' seconds')::interval,
				now() - (gs || ' seconds')::interval
			FROM generate_series(1, %d) gs
		`, benchOrgUUID, benchHotWSUUID, benchHotCodeUUID, scale.XLargeRows),
		fmt.Sprintf(`
			INSERT INTO harness_turns (
				turn_uuid, organization_uuid, session_uuid, thread_uuid, input_message, state, created_at
			)
			SELECT
				gen_random_uuid(),
				'%s'::uuid,
				CASE WHEN gs <= 5 THEN '%s'::uuid ELSE ('30000000-0000-4000-8000-' || lpad(((gs %% %d) + 1)::text, 12, '0'))::uuid END,
				CASE WHEN gs <= 5 THEN '%s'::uuid ELSE ('50000000-0000-4000-8000-' || lpad(((gs %% %d) + 1)::text, 12, '0'))::uuid END,
				'{}'::jsonb,
				'claimed',
				now() - (gs || ' seconds')::interval
			FROM generate_series(1, %d) gs
		`, benchOrgUUID, benchHotSessUUID, scale.BaseRows, benchHotThrdUUID, scale.BaseRows, scale.BaseRows),
		fmt.Sprintf(`
			INSERT INTO files (
				uuid, external_id, workspace_uuid,
				filename, mime_type, size_bytes, sha256, s3_bucket, s3_key,
				downloadable, scope_type, metadata, authorization_metadata, tags, created_at, deleted_at
			)
			SELECT
				('70000000-0000-4000-8000-' || lpad(gs::text, 12, '0'))::uuid,
				'file_' || gs,
				CASE WHEN gs = 1 OR gs %% 2 = 0 THEN '%s'::uuid ELSE ('20000000-0000-4000-8000-' || lpad(((gs %% 19) + 2)::text, 12, '0'))::uuid END,
				'doc_' || gs || '.txt',
				'text/plain',
				128,
				lpad(to_hex(gs), 64, '0'),
				'files',
				'files/' || gs,
				true,
				'workspace',
				'{}'::jsonb,
				'{}'::jsonb,
				ARRAY[]::text[],
				now() - (gs || ' seconds')::interval,
				CASE WHEN gs %% 20 = 0 THEN now() - interval '2 days' ELSE NULL END
			FROM generate_series(1, %d) gs
		`, benchHotWSUUID, scale.BaseRows),
		fmt.Sprintf(`
			INSERT INTO code_session_internal_events (
				uuid, external_id, organization_uuid, workspace_uuid,
				code_session_uuid, code_session_external_id,
				sequence_num, event_type, payload_uuid, payload, payload_hash, idempotency_key,
				is_compaction, created_at, updated_at, deleted_at
			)
			SELECT
				gen_random_uuid(),
				'csie_' || gs,
				'%s'::uuid,
				'%s'::uuid,
				CASE WHEN gs <= %d THEN '%s'::uuid ELSE ('40000000-0000-4000-8000-' || lpad(((gs %% %d) + 1)::text, 12, '0'))::uuid END,
				CASE WHEN gs <= %d THEN 'cse_1' ELSE 'cse_' || ((gs %% %d) + 1) END,
				gs,
				'message',
				gen_random_uuid()::text,
				'{}'::jsonb,
				lpad(to_hex(gs), 64, '0'),
				'',
				(gs %% 200 = 1),
				now() - ((gs + 86400) || ' seconds')::interval,
				now() - ((gs + 86400) || ' seconds')::interval,
				CASE WHEN gs %% 5 = 0 AND gs %% 200 <> 1 THEN now() - interval '20 days' ELSE NULL END
			FROM generate_series(1, %d) gs
		`, benchOrgUUID, benchHotWSUUID, scale.XLargeRows/5, benchHotCodeUUID, scale.BaseRows, scale.XLargeRows/5, scale.BaseRows, scale.XLargeRows),
		fmt.Sprintf(`
			INSERT INTO transcript_archives (
				uuid, external_id, organization_uuid, workspace_uuid, code_session_uuid, code_session_external_id,
				from_sequence_num, to_sequence_num, event_count, codec, bucket, object_key,
				size_bytes, raw_bytes, sha256, state, created_at, updated_at
			)
			SELECT
				gen_random_uuid(),
				'tarc_' || gs,
				'%s'::uuid,
				'%s'::uuid,
				('40000000-0000-4000-8000-' || lpad((((gs * 2 - 1) %% %d) + 1)::text, 12, '0'))::uuid,
				'cse_' || (((gs * 2 - 1) %% %d) + 1),
				1,
				100,
				100,
				'zstd',
				'archives',
				'archives/' || gs,
				512,
				2048,
				lpad(to_hex(gs), 64, '0'),
				CASE WHEN gs %% 10 = 0 THEN 'deleting' ELSE 'attached' END,
				now() - (gs || ' seconds')::interval,
				now() - (gs || ' seconds')::interval
			FROM generate_series(1, %d) gs
		`, benchOrgUUID, benchHotWSUUID, scale.BaseRows, scale.BaseRows, scale.BaseRows/2),
	}

	for _, stmt := range stmts {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("seed statement failed (%s): %w", truncateString(strings.TrimSpace(stmt), 80), err)
		}
	}
	if _, err := db.ExecContext(ctx, `VACUUM ANALYZE`); err != nil {
		return fmt.Errorf("vacuum analyze: %w", err)
	}
	return nil
}

func bindByArgNames(args []inspect.BoundArg, values map[string]any) []any {
	out := make([]any, len(args))
	for i, arg := range args {
		if v, ok := values[arg.Path]; ok {
			out[i] = v
		} else {
			out[i] = dummyValueForArg(BoundArgInfo{
				Position: arg.Position,
				Path:     arg.Path,
				GoType:   arg.GoType,
			}, time.Now().UTC())
		}
	}
	return out
}

func buildBenchCaseSpecs() []benchCaseSpec {
	return []benchCaseSpec{
		{
			id:             "sandbox_tool_call_claim_due_active",
			mapper:         "SandboxToolCallMapper",
			statementID:    "ClaimDue",
			variantLabel:   "default",
			source:         "internal/db/sandbox_tool_call_mapper.xml:191",
			primaryTable:   "sandbox_tool_calls",
			category:       "High-Frequency Worker Poll (with due rows)",
			useXLargeCount: true,
			bind: func(args []inspect.BoundArg, now time.Time, _ BenchScale) []any {
				return bindByArgNames(args, map[string]any{
					"now":         now,
					"leaseCutoff": now.Add(-30 * time.Second),
					"limit":       10,
				})
			},
			recommendation: "Partial index on active states + hoist active state filter + pass leaseCutoff parameter",
		},
		{
			id:             "sandbox_tool_call_claim_due_empty",
			mapper:         "SandboxToolCallMapper",
			statementID:    "ClaimDue",
			variantLabel:   "default",
			source:         "internal/db/sandbox_tool_call_mapper.xml:191",
			primaryTable:   "sandbox_tool_calls",
			category:       "High-Frequency Worker Poll (empty poll)",
			useXLargeCount: true,
			bind: func(args []inspect.BoundArg, now time.Time, _ BenchScale) []any {
				past := now.Add(-1 * time.Hour)
				return bindByArgNames(args, map[string]any{
					"now":         past,
					"leaseCutoff": past.Add(-30 * time.Second),
					"limit":       10,
				})
			},
			recommendation: "Partial index on active states + hoist active state filter + pass leaseCutoff parameter",
		},
		{
			id:             "harness_turn_delete_by_thread",
			mapper:         "HarnessTurnMapper",
			statementID:    "DeleteByThread",
			variantLabel:   "default",
			source:         "internal/db/harness_turn_mapper.xml:96",
			primaryTable:   "harness_turns",
			category:       "DML Row Lookup",
			useXLargeCount: false,
			bind: func(args []inspect.BoundArg, _ time.Time, _ BenchScale) []any {
				return bindByArgNames(args, map[string]any{
					"sessionUUID": benchHotSessUUID,
					"threadUUID":  benchHotThrdUUID,
				})
			},
			recommendation: "Create B-tree index harness_turns_session_thread_idx (session_uuid, thread_uuid)",
		},
		{
			id:             "harness_turn_delete_by_session",
			mapper:         "HarnessTurnMapper",
			statementID:    "DeleteBySession",
			variantLabel:   "default",
			source:         "internal/db/harness_turn_mapper.xml:99",
			primaryTable:   "harness_turns",
			category:       "DML Row Lookup",
			useXLargeCount: false,
			bind: func(args []inspect.BoundArg, _ time.Time, _ BenchScale) []any {
				return bindByArgNames(args, map[string]any{
					"ref.SessionUUID": benchHotSessUUID,
				})
			},
			recommendation: "Covered by harness_turns_session_thread_idx (session_uuid, thread_uuid)",
		},
		{
			id:             "file_list_page_deep_cursor",
			mapper:         "FileMapper",
			statementID:    "ListFilesPage",
			variantLabel:   "if_1",
			source:         "internal/db/file_mapper.xml:205",
			primaryTable:   "files",
			category:       "Cursor Pagination (with visibleFilePredicate)",
			useXLargeCount: false,
			bind: func(args []inspect.BoundArg, now time.Time, scale BenchScale) []any {
				mid := scale.BaseRows / 2
				cursorTime := now.Add(-time.Duration(mid) * time.Second)
				cursorUUID := fmt.Sprintf("70000000-0000-4000-8000-%012d", mid)
				return bindByArgNames(args, map[string]any{
					"params.WorkspaceUUID":   benchHotWSUUID,
					"params.CursorCreatedAt": cursorTime,
					"params.CursorUUID":      cursorUUID,
					"params.Limit":           20,
				})
			},
			recommendation: "Rewrite OR predicate to PostgreSQL row-value comparison (created_at, uuid) < ($2, $3)",
		},
		{
			id:             "transcript_read_archive_range",
			mapper:         "CodeSessionInternalEventMapper",
			statementID:    "ReadArchiveRange",
			variantLabel:   "default",
			source:         "internal/db/code_session_internal_event_mapper.xml:176",
			primaryTable:   "code_session_internal_events",
			category:       "Transcript Read (includes soft-deleted rows)",
			useXLargeCount: true,
			bind: func(args []inspect.BoundArg, _ time.Time, scale BenchScale) []any {
				return bindByArgNames(args, map[string]any{
					"query.Scope.OrganizationUUID": benchOrgUUID,
					"query.Scope.WorkspaceUUID":    benchHotWSUUID,
					"query.Scope.CodeSessionUUID":  benchHotCodeUUID,
					"query.AfterSequence":          int64(0),
					"query.ToSequence":             int64(scale.XLargeRows / 2),
					"query.Limit":                  100,
				})
			},
			recommendation: "Create non-unique index code_session_internal_events_range_idx (workspace_uuid, code_session_uuid, sequence_num)",
		},
		{
			id:           "transcript_list_archive_candidates",
			mapper:       "CodeSessionInternalEventMapper",
			statementID:  "ListArchiveCandidates",
			variantLabel: "if_2",
			matchVariant: func(v inspect.SQLVariant) bool {
				return strings.Contains(v.SQL, "is_compaction") && !strings.Contains(v.SQL, "archived_at")
			},
			source:         "internal/db/code_session_internal_event_mapper.xml:153",
			primaryTable:   "code_session_internal_events",
			category:       "Background Archive Sweep (with compaction boundary)",
			useXLargeCount: true,
			bind: func(args []inspect.BoundArg, now time.Time, _ BenchScale) []any {
				return bindByArgNames(args, map[string]any{
					"query.Cutoff": now.Add(-24 * time.Hour),
					"query.Limit":  50,
				})
			},
			recommendation: "Batch 2.1: UNION split + compaction partial index",
		},
		{
			id:           "transcript_list_archive_candidates_archive_only",
			mapper:       "CodeSessionInternalEventMapper",
			statementID:  "ListArchiveCandidates",
			variantLabel: "if_2",
			matchVariant: func(v inspect.SQLVariant) bool {
				return strings.Contains(v.SQL, "is_compaction") && !strings.Contains(v.SQL, "archived_at")
			},
			source:         "internal/db/code_session_internal_event_mapper.xml:153",
			primaryTable:   "code_session_internal_events",
			category:       "Background Archive Sweep (distant cutoff, archive branch only)",
			useXLargeCount: true,
			bind: func(args []inspect.BoundArg, now time.Time, _ BenchScale) []any {
				return bindByArgNames(args, map[string]any{
					"query.Cutoff": now.Add(-365 * 24 * time.Hour),
					"query.Limit":  50,
				})
			},
			recommendation: "Batch 2.1: UNION split + compaction partial index",
		},
		{
			id:             "session_list_page_with_projection_fn",
			mapper:         "SessionMapper",
			statementID:    "ListPage",
			variantLabel:   "if_0",
			source:         "internal/db/session_mapper.xml:240",
			primaryTable:   "sessions",
			category:       "Core API List (batched activity aggregation)",
			useXLargeCount: false,
			bind: func(args []inspect.BoundArg, _ time.Time, _ BenchScale) []any {
				return bindByArgNames(args, map[string]any{
					"params.WorkspaceUUID": benchHotWSUUID,
					"params.FetchLimit":    50,
				})
			},
			recommendation: "Batch 2.2: WITH page AS MATERIALIZED + batched activity CTE",
		},
		{
			id:          "session_list_page_without_projection_fn",
			mapper:      "SessionMapper",
			statementID: "ListPage (control: identical full columns, no activity)",
			customSQL: `
				SELECT
					s.uuid, s.external_id, s.organization_uuid, s.workspace_uuid,
					s.created_by_api_key_uuid, s.environment_uuid, s.environment_external_id,
					s.agent_uuid, s.agent_external_id, s.agent_version, s.agent_snapshot,
					s.deployment_uuid, s.deployment_external_id, s.title,
					s.metadata - '_oma_runtime_user_uuid' AS metadata,
					s.metadata->>'_oma_runtime_user_uuid' AS runtime_user_uuid,
					s.execution_runtime, s.vault_ids, s.status, s.budget,
					s.budget_reached_at, s.budget_removed_at, s.usage, s.stats,
					CAST('{}' AS jsonb) AS activity,
					s.outcome_evaluations, s.created_at, s.updated_at, s.archived_at, s.deleted_at
				FROM sessions s
				WHERE s.workspace_uuid = $1
				  AND s.deleted_at IS NULL
				  AND s.archived_at IS NULL
				ORDER BY s.created_at DESC, s.uuid DESC
				LIMIT $2
			`,
			source:         "internal/db/session_mapper.xml:240",
			primaryTable:   "sessions",
			category:       "Control Baseline (identical full columns, no activity query)",
			useXLargeCount: false,
			bind: func(_ []inspect.BoundArg, _ time.Time, _ BenchScale) []any {
				return []any{benchHotWSUUID, 50}
			},
			recommendation: "Control baseline for measuring activity aggregation overhead with identical columns",
		},
	}
}

func runSingleAnalyzeCase(ctx context.Context, db *sql.DB, scaleName string, tableRows int, query string, args []any) ScaleMetric {
	metric := ScaleMetric{
		Scale:     scaleName,
		TableRows: tableRows,
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		metric.Error = err.Error()
		return metric
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `SET LOCAL statement_timeout = '30s'`); err != nil {
		metric.Error = err.Error()
		return metric
	}

	var raw []byte
	if err := tx.QueryRowContext(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+query, args...).Scan(&raw); err != nil {
		metric.Error = err.Error()
		return metric
	}

	var envelopes []analyzeEnvelope
	if err := json.Unmarshal(raw, &envelopes); err != nil || len(envelopes) == 0 {
		metric.Error = fmt.Sprintf("decode analyze json: %v", err)
		return metric
	}

	env := envelopes[0]
	metric.ExecutionMs = env.ExecutionTime
	metric.PlanningMs = env.PlanningTime
	metric.ReturnedRows = int64(env.Plan.ActualRows)
	metric.RootNodeType = env.Plan.NodeType
	metric.SharedHitBlocks = env.Plan.SharedHitBlocks
	metric.SharedReadBlocks = env.Plan.SharedReadBlocks
	metric.TotalBuffers = env.Plan.SharedHitBlocks + env.Plan.SharedReadBlocks
	metric.TempBlocks = env.Plan.TempReadBlocks + env.Plan.TempWrittenBlocks

	seqSet := make(map[string]bool)
	idxSet := make(map[string]bool)
	var walk func(*AnalyzePlanNode)
	walk = func(n *AnalyzePlanNode) {
		if n == nil {
			return
		}
		loops := max(n.ActualLoops, 1)
		metric.RowsRemovedFilter += int64((n.RowsRemovedByFilter + n.RowsRemovedByIdxRec) * loops)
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
			metric.HasExplicitSort = true
		}
		for i := range n.Plans {
			walk(&n.Plans[i])
		}
	}
	walk(&env.Plan)
	metric.SeqScanTables = sortedKeys(seqSet)
	metric.IndexScanNames = sortedKeys(idxSet)
	return metric
}

func classifyBenchCase(c *BenchCaseResult) {
	if len(c.Metrics) < 2 {
		c.Verdict = "INCONCLUSIVE"
		return
	}
	first := c.Metrics[0]
	last := c.Metrics[len(c.Metrics)-1]
	if first.Error != "" || last.Error != "" {
		c.Verdict = "ERROR"
		c.Summary = fmt.Sprintf("Execution error: small=%q large=%q", first.Error, last.Error)
		return
	}

	if first.TotalBuffers > 0 {
		c.GrowthFactor = float64(last.TotalBuffers) / float64(first.TotalBuffers)
	}
	if first.ExecutionMs > 0 {
		c.TimeGrowth = last.ExecutionMs / first.ExecutionMs
	}

	switch {
	case (len(last.SeqScanTables) > 0 && last.TotalBuffers >= 300) || (c.GrowthFactor >= 5.0 && last.TotalBuffers >= 200) || last.RowsRemovedFilter >= 10_000:
		c.Verdict = "CONFIRMED_CRITICAL"
		c.Summary = fmt.Sprintf("Large scale touched %d buffers, removed %d filtered rows (%.1fx buffer growth, %.1fx latency growth), SeqScans=%v, Sort=%t",
			last.TotalBuffers, last.RowsRemovedFilter, c.GrowthFactor, c.TimeGrowth, last.SeqScanTables, last.HasExplicitSort)
	case (last.HasExplicitSort && last.TotalBuffers >= 100) || (c.GrowthFactor >= 2.5 && last.TotalBuffers >= 100) || last.RowsRemovedFilter >= 1_000:
		c.Verdict = "CONFIRMED_HIGH"
		c.Summary = fmt.Sprintf("Large scale touched %d buffers, removed %d filtered rows (%.1fx buffer growth), Sort=%t, Indexes=%v",
			last.TotalBuffers, last.RowsRemovedFilter, c.GrowthFactor, last.HasExplicitSort, last.IndexScanNames)
	case last.ExecutionMs >= 10.0 && last.TotalBuffers >= 50:
		c.Verdict = "WATCH"
		c.Summary = fmt.Sprintf("Moderate cost at large scale (%.2f ms, %d buffers, %.1fx buffer growth), Indexes=%v",
			last.ExecutionMs, last.TotalBuffers, c.GrowthFactor, last.IndexScanNames)
	default:
		c.Verdict = "ACCEPTABLE"
		c.Summary = fmt.Sprintf("Scalable under 20x data growth (%.2f ms, %d buffers, %d filtered rows), Indexes=%v",
			last.ExecutionMs, last.TotalBuffers, last.RowsRemovedFilter, last.IndexScanNames)
	}
}

func WriteBenchReports(outDir string, report *BenchReport) (string, string, error) {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", "", err
	}
	jsonPath := filepath.Join(outDir, "verified-report.json")
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return "", "", err
	}
	if err := os.WriteFile(jsonPath, encoded, 0o644); err != nil {
		return "", "", err
	}

	mdPath := filepath.Join(outDir, "verified-report.md")
	if err := os.WriteFile(mdPath, []byte(RenderBenchMarkdown(report)), 0o644); err != nil {
		return "", "", err
	}
	return mdPath, jsonPath, nil
}

func RenderBenchMarkdown(report *BenchReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Stage 2 Verified PostgreSQL Performance Report (`EXPLAIN ANALYZE, BUFFERS`)\n\n")
	fmt.Fprintf(&b, "Generated at: `%s`\n\n", report.GeneratedAt.Format("2006-01-02T15:04:05Z"))
	fmt.Fprintf(&b, "Scales tested (live Mapper XML SQL + skewed hot workspace + realistic status/compaction/deleted ratios):\n")
	for _, sc := range report.Scales {
		fmt.Fprintf(&b, "- **%s**: base tables = `%d` rows, xlarge tables = `%d` rows\n", sc.Name, sc.BaseRows, sc.XLargeRows)
	}
	fmt.Fprintf(&b, "\n## Executive Summary\n\n")
	fmt.Fprintf(&b, "| Verdict | Case | Table | Large Time (ms) | Large Buffers | Rows Removed | Buffer Growth (20x data) | SeqScan / Sort |\n")
	fmt.Fprintf(&b, "| :--- | :--- | :--- | ---: | ---: | ---: | ---: | :--- |\n")

	for _, c := range report.Cases {
		if len(c.Metrics) == 0 {
			continue
		}
		last := c.Metrics[len(c.Metrics)-1]
		flags := []string{}
		if len(last.SeqScanTables) > 0 {
			flags = append(flags, "SeqScan("+strings.Join(last.SeqScanTables, ",")+")")
		}
		if last.HasExplicitSort {
			flags = append(flags, "Sort")
		}
		if len(flags) == 0 {
			flags = append(flags, "Index")
		}
		fmt.Fprintf(&b, "| **%s** | `%s.%s` (%s) | `%s` | %.2f | %d | %d | %.1fx | %s |\n",
			c.Verdict, c.Mapper, c.StatementID, c.Category, c.PrimaryTable, last.ExecutionMs, last.TotalBuffers, last.RowsRemovedFilter, c.GrowthFactor, strings.Join(flags, " + "))
	}

	fmt.Fprintf(&b, "\n## Per-Case Growth Curves\n\n")
	for _, c := range report.Cases {
		fmt.Fprintf(&b, "### `%s.%s` — **%s**\n\n", c.Mapper, c.StatementID, c.Verdict)
		fmt.Fprintf(&b, "- Source: `%s` | Category: %s\n", c.Source, c.Category)
		fmt.Fprintf(&b, "- Finding: %s\n", c.Summary)
		fmt.Fprintf(&b, "- Recommendation: %s\n\n", c.Recommendation)
		fmt.Fprintf(&b, "| Scale | Rows | Time (ms) | Returned | Rows Removed | Buffers (Hit+Read) | Root Node | Indexes Used | Seq Scans |\n")
		fmt.Fprintf(&b, "| :--- | ---: | ---: | ---: | ---: | ---: | :--- | :--- | :--- |\n")
		for _, m := range c.Metrics {
			if m.Error != "" {
				fmt.Fprintf(&b, "| %s | %d | ERROR | - | - | - | - | - | %s |\n", m.Scale, m.TableRows, escapePipe(m.Error))
				continue
			}
			fmt.Fprintf(&b, "| %s | %d | %.3f | %d | %d | %d (%d+%d) | `%s` | `%s` | `%s` |\n",
				m.Scale, m.TableRows, m.ExecutionMs, m.ReturnedRows, m.RowsRemovedFilter, m.TotalBuffers, m.SharedHitBlocks, m.SharedReadBlocks,
				m.RootNodeType, strings.Join(m.IndexScanNames, ", "), strings.Join(m.SeqScanTables, ", "))
		}
		fmt.Fprintf(&b, "\n")
	}

	return b.String()
}
