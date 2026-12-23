package sqlaudit

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
)

var tableScaleOverrides = map[string]TableScale{
	"session_events":               ScaleXLarge,
	"code_session_internal_events": ScaleXLarge,
	"harness_conversation_history": ScaleXLarge,
	"harness_tool_calls":           ScaleXLarge,
	"usage_records":                ScaleXLarge,
	"event_payload_blobs":          ScaleXLarge,
	"sandbox_tool_calls":           ScaleXLarge,

	"sessions":                ScaleLarge,
	"code_sessions":           ScaleLarge,
	"session_threads":         ScaleLarge,
	"session_resources":       ScaleLarge,
	"session_resource_files":  ScaleLarge,
	"files":                   ScaleLarge,
	"filestore_entries":       ScaleLarge,
	"filestore_filesystems":   ScaleLarge,
	"harness_turns":           ScaleLarge,
	"harness_inputs":          ScaleLarge,
	"harness_thread_state":    ScaleLarge,
	"harness_thread_context":  ScaleLarge,
	"harness_thread_leases":   ScaleSmall,
	"harness_thread_wakes":    ScaleSmall,
	"harness_tool_tasks":      ScaleLarge,
	"transcript_archives":     ScaleLarge,
	"brain_image_attachments": ScaleLarge,
	"deployment_runs":         ScaleLarge,
	"channel_records":         ScaleLarge,
	"batch_requests":          ScaleLarge,

	"organizations":            ScaleSmall,
	"workspaces":               ScaleSmall,
	"users":                    ScaleSmall,
	"platform_admins":          ScaleSmall,
	"organization_members":     ScaleSmall,
	"workspace_members":        ScaleSmall,
	"llm_providers":            ScaleSmall,
	"system_skills":            ScaleSmall,
	"platform_oauth_providers": ScaleSmall,
	"telemetry_destinations":   ScaleSmall,
	"webhook_endpoints":        ScaleSmall,
}

func DefaultTableScale(tableName string) (TableScale, int64, int64) {
	scale, ok := tableScaleOverrides[tableName]
	if !ok {
		scale = ScaleMedium
	}
	switch scale {
	case ScaleXLarge:
		return ScaleXLarge, 10_000, 400
	case ScaleLarge:
		return ScaleLarge, 5_000, 200
	case ScaleSmall:
		return ScaleSmall, 200, 10
	default:
		return ScaleMedium, 1_500, 60
	}
}

type seedColumn struct {
	name       string
	dataType   string
	notNull    bool
	isIdentity bool
	isGen      bool
}

func InjectSyntheticStats(ctx context.Context, db *sql.DB, catalog *SchemaCatalog) error {
	if err := dropNonIndexConstraints(ctx, db); err != nil {
		return err
	}

	colsByTable, err := loadSeedColumns(ctx, db)
	if err != nil {
		return err
	}

	tableNames := make([]string, 0, len(catalog.Tables))
	for name := range catalog.Tables {
		tableNames = append(tableNames, name)
	}
	sort.Strings(tableNames)

	for _, tableName := range tableNames {
		tbl := catalog.Tables[tableName]
		cols := colsByTable[tableName]
		if len(cols) == 0 {
			continue
		}
		if err := seedTableRows(ctx, db, tbl, cols); err != nil {
			continue
		}
	}

	if _, err := db.ExecContext(ctx, `ANALYZE`); err != nil {
		return fmt.Errorf("analyze seeded database: %w", err)
	}
	return nil
}

func dropNonIndexConstraints(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `
		SELECT rel.relname, con.conname
		FROM pg_catalog.pg_constraint con
		JOIN pg_catalog.pg_class rel ON rel.oid = con.conrelid
		JOIN pg_catalog.pg_namespace n ON n.oid = rel.relnamespace
		WHERE n.nspname = 'public'
		  AND con.contype IN ('f', 'c')
		  AND rel.relkind IN ('r', 'p')
		ORDER BY con.contype DESC, rel.relname, con.conname
	`)
	if err != nil {
		return fmt.Errorf("query constraints to relax: %w", err)
	}
	defer rows.Close()
	type item struct {
		table string
		name  string
	}
	var items []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.table, &it.name); err != nil {
			return err
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, it := range items {
		_, _ = db.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %q DROP CONSTRAINT IF EXISTS %q`, it.table, it.name))
	}
	return nil
}

func loadSeedColumns(ctx context.Context, db *sql.DB) (map[string][]seedColumn, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT
			c.relname,
			a.attname,
			pg_catalog.format_type(a.atttypid, a.atttypmod),
			a.attnotnull,
			a.attidentity <> '',
			a.attgenerated <> ''
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid
		WHERE n.nspname = 'public'
		  AND c.relkind = 'r'
		  AND a.attnum > 0
		  AND NOT a.attisdropped
		ORDER BY c.relname, a.attnum
	`)
	if err != nil {
		return nil, fmt.Errorf("query seed columns: %w", err)
	}
	defer rows.Close()

	out := make(map[string][]seedColumn)
	for rows.Next() {
		var tableName string
		var col seedColumn
		if err := rows.Scan(&tableName, &col.name, &col.dataType, &col.notNull, &col.isIdentity, &col.isGen); err != nil {
			return nil, err
		}
		if tableName == "goose_db_version" {
			continue
		}
		out[tableName] = append(out[tableName], col)
	}
	return out, rows.Err()
}

func seedTableRows(ctx context.Context, db *sql.DB, tbl *TableInfo, cols []seedColumn) error {
	colNames := make([]string, 0, len(cols))
	colExprs := make([]string, 0, len(cols))
	for _, col := range cols {
		if col.isIdentity || col.isGen {
			continue
		}
		colNames = append(colNames, fmt.Sprintf(`%q`, col.name))
		colExprs = append(colExprs, syntheticExprForColumn(col))
	}
	if len(colNames) == 0 {
		return nil
	}

	insertSQL := fmt.Sprintf(
		`INSERT INTO %q (%s) SELECT %s FROM generate_series(1, %d) AS gs ON CONFLICT DO NOTHING`,
		tbl.Name,
		strings.Join(colNames, ", "),
		strings.Join(colExprs, ", "),
		tbl.RelTuples,
	)
	if _, err := db.ExecContext(ctx, insertSQL); err != nil {
		return fmt.Errorf("seed %s: %w", tbl.Name, err)
	}
	return nil
}

func syntheticExprForColumn(col seedColumn) string {
	lowerName := strings.ToLower(col.name)
	dt := strings.ToLower(col.dataType)

	if !col.notNull && isSoftDeleteTimestampColumn(lowerName) {
		return `CASE WHEN gs % 5 = 0 THEN now() - (gs || ' seconds')::interval ELSE NULL END`
	}
	if expr, ok := syntheticScalarExpr(lowerName, dt); ok {
		return expr
	}
	if strings.HasSuffix(dt, "[]") {
		return syntheticArrayExpr(dt)
	}
	if strings.Contains(dt, "char") || dt == "text" {
		return syntheticTextExpr(lowerName)
	}
	if !col.notNull {
		return `NULL`
	}
	return fmt.Sprintf(`'v_' || gs::%s`, dt)
}

func isSoftDeleteTimestampColumn(lowerName string) bool {
	switch lowerName {
	case "deleted_at", "archived_at", "revoked_at", "expired_at":
		return true
	default:
		return false
	}
}

func syntheticScalarExpr(lowerName, dt string) (string, bool) {
	switch {
	case dt == "uuid":
		return syntheticUUIDExpr(lowerName), true
	case dt == "boolean":
		return `(gs % 2 = 0)`, true
	case dt == "smallint":
		return `(gs % 30000)::smallint`, true
	case dt == "integer":
		return `gs::integer`, true
	case dt == "bigint":
		return `gs::bigint`, true
	case strings.HasPrefix(dt, "numeric") || dt == "double precision" || dt == "real":
		return `(gs::numeric / 10.0)`, true
	case strings.HasPrefix(dt, "timestamp"):
		return `now() - (gs || ' seconds')::interval`, true
	case dt == "date":
		return `current_date - (gs % 365)`, true
	case dt == "interval":
		return `(gs || ' seconds')::interval`, true
	case dt == "jsonb":
		return `jsonb_build_object('k', gs)`, true
	case dt == "json":
		return `json_build_object('k', gs)`, true
	case dt == "bytea":
		return `decode(lpad(to_hex(gs), 16, '0'), 'hex')`, true
	case dt == "inet" || dt == "cidr":
		return `'127.0.0.1'::inet`, true
	default:
		return "", false
	}
}

func syntheticUUIDExpr(lowerName string) string {
	switch lowerName {
	case "organization_uuid":
		return `('00000000-0000-4000-8000-' || lpad(((gs % 20) + 1)::text, 12, '0'))::uuid`
	case "workspace_uuid":
		return `('00000000-0000-4000-8001-' || lpad(((gs % 100) + 1)::text, 12, '0'))::uuid`
	case "session_uuid", "code_session_uuid":
		return `('00000000-0000-4000-8002-' || lpad(((gs % 500) + 1)::text, 12, '0'))::uuid`
	default:
		return `gen_random_uuid()`
	}
}

func syntheticArrayExpr(dt string) string {
	elemType := strings.TrimSuffix(dt, "[]")
	switch elemType {
	case "uuid":
		return `ARRAY[gen_random_uuid()]`
	case "integer", "bigint":
		return fmt.Sprintf(`ARRAY[gs::%s]`, elemType)
	default:
		return fmt.Sprintf(`ARRAY['v_' || gs]::%s`, dt)
	}
}

func syntheticTextExpr(lowerName string) string {
	switch lowerName {
	case "status", "state", "role", "pool", "dispatch_state", "event_type":
		return `CASE (gs % 4) WHEN 0 THEN 'active' WHEN 1 THEN 'running' WHEN 2 THEN 'pending' ELSE 'completed' END`
	case "email":
		return `'user_' || gs || '@example.com'`
	default:
		return `'v_' || gs`
	}
}
