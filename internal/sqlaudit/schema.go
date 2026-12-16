package sqlaudit

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

type IsolatedDatabase struct {
	DB          *sql.DB
	PgxConn     *pgx.Conn
	AdminURL    string
	Database    string
	IsolatedURL string
}

func OpenIsolatedDatabase(ctx context.Context, baseURL, migrationsDir string) (*IsolatedDatabase, error) {
	adminURL, err := replaceDatabaseName(baseURL, "postgres")
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	adminDB, err := sql.Open("pgx", adminURL)
	if err != nil {
		return nil, fmt.Errorf("open admin db: %w", err)
	}
	defer adminDB.Close()

	dbName := fmt.Sprintf("oma_sql_audit_%d", time.Now().UnixNano())
	if _, err := adminDB.ExecContext(ctx, fmt.Sprintf(`CREATE DATABASE %q`, dbName)); err != nil {
		return nil, fmt.Errorf("create isolated database %s: %w", dbName, err)
	}

	isolatedURL, err := replaceDatabaseName(baseURL, dbName)
	if err != nil {
		dropIsolatedDatabase(context.Background(), adminURL, dbName)
		return nil, err
	}
	db, err := sql.Open("pgx", isolatedURL)
	if err != nil {
		dropIsolatedDatabase(context.Background(), adminURL, dbName)
		return nil, fmt.Errorf("open isolated database: %w", err)
	}

	provider, err := goose.NewProvider(
		goose.DialectPostgres,
		db,
		os.DirFS(migrationsDir),
		goose.WithDisableGlobalRegistry(true),
		goose.WithLogger(goose.NopLogger()),
	)
	if err != nil {
		db.Close()
		dropIsolatedDatabase(context.Background(), adminURL, dbName)
		return nil, fmt.Errorf("create goose provider: %w", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		db.Close()
		dropIsolatedDatabase(context.Background(), adminURL, dbName)
		return nil, fmt.Errorf("apply migrations: %w", err)
	}

	pgxConn, err := pgx.Connect(ctx, isolatedURL)
	if err != nil {
		db.Close()
		dropIsolatedDatabase(context.Background(), adminURL, dbName)
		return nil, fmt.Errorf("open pgx isolated conn: %w", err)
	}

	return &IsolatedDatabase{
		DB:          db,
		PgxConn:     pgxConn,
		AdminURL:    adminURL,
		Database:    dbName,
		IsolatedURL: isolatedURL,
	}, nil
}

func (iso *IsolatedDatabase) Close() error {
	if iso == nil {
		return nil
	}
	var firstErr error
	if iso.PgxConn != nil {
		if err := iso.PgxConn.Close(context.Background()); err != nil {
			firstErr = err
		}
	}
	if iso.DB != nil {
		if err := iso.DB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	dropIsolatedDatabase(context.Background(), iso.AdminURL, iso.Database)
	return firstErr
}

func dropIsolatedDatabase(ctx context.Context, adminURL, dbName string) {
	if adminURL == "" || dbName == "" {
		return
	}
	adminDB, err := sql.Open("pgx", adminURL)
	if err != nil {
		return
	}
	defer adminDB.Close()
	_, _ = adminDB.ExecContext(ctx, fmt.Sprintf(`DROP DATABASE IF EXISTS %q WITH (FORCE)`, dbName))
}

func replaceDatabaseName(rawURL, dbName string) (string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	parsed.Path = "/" + dbName
	q := parsed.Query()
	q.Del("search_path")
	parsed.RawQuery = q.Encode()
	return parsed.String(), nil
}

func LoadSchemaCatalog(ctx context.Context, db *sql.DB) (*SchemaCatalog, error) {
	catalog := &SchemaCatalog{
		Tables:   make(map[string]*TableInfo),
		Routines: make(map[string]RoutineInfo),
	}

	if err := loadTablesAndColumns(ctx, db, catalog); err != nil {
		return nil, err
	}
	if err := loadIndexes(ctx, db, catalog); err != nil {
		return nil, err
	}
	if err := loadForeignKeys(ctx, db, catalog); err != nil {
		return nil, err
	}
	if err := loadRoutines(ctx, db, catalog); err != nil {
		return nil, err
	}
	return catalog, nil
}

func loadTablesAndColumns(ctx context.Context, db *sql.DB, catalog *SchemaCatalog) error {
	rows, err := db.QueryContext(ctx, `
		SELECT
			c.relname,
			a.attname,
			pg_catalog.format_type(a.atttypid, a.atttypmod),
			a.attnotnull
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid
		WHERE n.nspname = 'public'
		  AND c.relkind IN ('r', 'p')
		  AND a.attnum > 0
		  AND NOT a.attisdropped
		ORDER BY c.relname, a.attnum
	`)
	if err != nil {
		return fmt.Errorf("query tables and columns: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var tableName, colName, dataType string
		var notNull bool
		if err := rows.Scan(&tableName, &colName, &dataType, &notNull); err != nil {
			return err
		}
		if tableName == "goose_db_version" {
			continue
		}
		tbl, ok := catalog.Tables[tableName]
		if !ok {
			scale, tuples, pages := DefaultTableScale(tableName)
			tbl = &TableInfo{
				Name:      tableName,
				Scale:     scale,
				RelTuples: tuples,
				RelPages:  pages,
				Columns:   make(map[string]ColumnInfo),
			}
			catalog.Tables[tableName] = tbl
		}
		tbl.Columns[colName] = ColumnInfo{
			Name:     colName,
			DataType: dataType,
			NotNull:  notNull,
		}
	}
	return rows.Err()
}

func loadIndexes(ctx context.Context, db *sql.DB, catalog *SchemaCatalog) error {
	rows, err := db.QueryContext(ctx, `
		SELECT
			t.relname AS table_name,
			ic.relname AS index_name,
			am.amname AS access_type,
			i.indisunique,
			i.indisprimary,
			i.indisvalid,
			i.indpred IS NOT NULL AS is_partial,
			COALESCE(pg_catalog.pg_get_expr(i.indpred, i.indrelid), '') AS predicate,
			i.indnkeyatts,
			pg_catalog.to_json(COALESCE(
				ARRAY(
					SELECT pg_catalog.pg_get_indexdef(i.indexrelid, k, true)
					FROM generate_series(1, i.indnatts) AS k
				),
				ARRAY[]::text[]
			)) AS all_cols,
			pg_catalog.pg_get_indexdef(i.indexrelid) AS definition
		FROM pg_catalog.pg_index i
		JOIN pg_catalog.pg_class t ON t.oid = i.indrelid
		JOIN pg_catalog.pg_class ic ON ic.oid = i.indexrelid
		JOIN pg_catalog.pg_namespace n ON n.oid = t.relnamespace
		JOIN pg_catalog.pg_am am ON am.oid = ic.relam
		WHERE n.nspname = 'public'
		  AND t.relkind IN ('r', 'p')
		ORDER BY t.relname, ic.relname
	`)
	if err != nil {
		return fmt.Errorf("query indexes: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var idx IndexInfo
		var keyCount int
		var allColsJSON []byte
		if err := rows.Scan(
			&idx.TableName,
			&idx.IndexName,
			&idx.AccessType,
			&idx.IsUnique,
			&idx.IsPrimary,
			&idx.IsValid,
			&idx.IsPartial,
			&idx.Predicate,
			&keyCount,
			&allColsJSON,
			&idx.Definition,
		); err != nil {
			return err
		}
		var allCols []string
		if err := json.Unmarshal(allColsJSON, &allCols); err != nil {
			return err
		}
		if keyCount > len(allCols) {
			keyCount = len(allCols)
		}
		idx.KeyColumns = cleanIndexColumns(allCols[:keyCount])
		if keyCount < len(allCols) {
			idx.Include = cleanIndexColumns(allCols[keyCount:])
		}
		if tbl, ok := catalog.Tables[idx.TableName]; ok {
			tbl.Indexes = append(tbl.Indexes, idx)
		}
	}
	return rows.Err()
}

func loadForeignKeys(ctx context.Context, db *sql.DB, catalog *SchemaCatalog) error {
	rows, err := db.QueryContext(ctx, `
		SELECT
			con.conname,
			rel.relname AS table_name,
			pg_catalog.to_json(COALESCE(
				ARRAY(
					SELECT a.attname
					FROM unnest(con.conkey) WITH ORDINALITY AS u(attnum, ord)
					JOIN pg_catalog.pg_attribute a ON a.attrelid = con.conrelid AND a.attnum = u.attnum
					ORDER BY u.ord
				),
				ARRAY[]::text[]
			)) AS cols,
			frel.relname AS ref_table_name,
			pg_catalog.to_json(COALESCE(
				ARRAY(
					SELECT a.attname
					FROM unnest(con.confkey) WITH ORDINALITY AS u(attnum, ord)
					JOIN pg_catalog.pg_attribute a ON a.attrelid = con.confrelid AND a.attnum = u.attnum
					ORDER BY u.ord
				),
				ARRAY[]::text[]
			)) AS ref_cols
		FROM pg_catalog.pg_constraint con
		JOIN pg_catalog.pg_class rel ON rel.oid = con.conrelid
		JOIN pg_catalog.pg_class frel ON frel.oid = con.confrelid
		JOIN pg_catalog.pg_namespace n ON n.oid = rel.relnamespace
		WHERE n.nspname = 'public'
		  AND con.contype = 'f'
		ORDER BY rel.relname, con.conname
	`)
	if err != nil {
		return fmt.Errorf("query foreign keys: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var fk ForeignKeyInfo
		var colsJSON, refColsJSON []byte
		if err := rows.Scan(&fk.ConstraintName, &fk.TableName, &colsJSON, &fk.RefTableName, &refColsJSON); err != nil {
			return err
		}
		if err := json.Unmarshal(colsJSON, &fk.Columns); err != nil {
			return err
		}
		if err := json.Unmarshal(refColsJSON, &fk.RefColumns); err != nil {
			return err
		}
		if tbl, ok := catalog.Tables[fk.TableName]; ok {
			tbl.ForeignKeys = append(tbl.ForeignKeys, fk)
		}
	}
	return rows.Err()
}

func loadRoutines(ctx context.Context, db *sql.DB, catalog *SchemaCatalog) error {
	rows, err := db.QueryContext(ctx, `
		SELECT
			p.proname,
			l.lanname,
			p.provolatile::text,
			COALESCE(p.prosrc, '')
		FROM pg_catalog.pg_proc p
		JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
		JOIN pg_catalog.pg_language l ON l.oid = p.prolang
		WHERE n.nspname = 'public'
		ORDER BY p.proname
	`)
	if err != nil {
		return fmt.Errorf("query routines: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var r RoutineInfo
		if err := rows.Scan(&r.Name, &r.Language, &r.Volatility, &r.Definition); err != nil {
			return err
		}
		upper := strings.ToUpper(r.Definition)
		r.HasQuery = strings.Contains(upper, "SELECT") && strings.Contains(upper, "FROM")
		catalog.Routines[strings.ToLower(r.Name)] = r
	}
	return rows.Err()
}

func cleanIndexColumns(cols []string) []string {
	out := make([]string, 0, len(cols))
	for _, col := range cols {
		cleaned := strings.TrimSpace(col)
		cleaned = strings.Trim(cleaned, `"`)
		out = append(out, strings.ToLower(cleaned))
	}
	return out
}

func AnalyzeSchema(catalog *SchemaCatalog) []Finding {
	if catalog == nil {
		return nil
	}
	tableNames := make([]string, 0, len(catalog.Tables))
	for name := range catalog.Tables {
		tableNames = append(tableNames, name)
	}
	sort.Strings(tableNames)

	var findings []Finding
	for _, tableName := range tableNames {
		tbl := catalog.Tables[tableName]
		findings = append(findings, checkInvalidIndexes(tbl)...)
		findings = append(findings, checkForeignKeyIndexes(tbl)...)
		findings = append(findings, checkRedundantIndexes(tbl)...)
		if len(tbl.Indexes) > 10 {
			findings = append(findings, Finding{
				Severity:       SeverityLow,
				Rule:           "too_many_indexes",
				Table:          tbl.Name,
				Message:        fmt.Sprintf("Table %s has %d indexes, increasing write amplification", tbl.Name, len(tbl.Indexes)),
				Recommendation: "Review index usage via pg_stat_user_indexes and consolidate overlapping indexes",
			})
		}
	}
	return findings
}

func checkInvalidIndexes(tbl *TableInfo) []Finding {
	var findings []Finding
	for _, idx := range tbl.Indexes {
		if idx.IsValid {
			continue
		}
		findings = append(findings, Finding{
			Severity:       SeverityCritical,
			Rule:           "invalid_index",
			Table:          tbl.Name,
			Index:          idx.IndexName,
			Message:        fmt.Sprintf("Index %s on %s is invalid (indisvalid=false), likely left behind by an interrupted CREATE INDEX CONCURRENTLY", idx.IndexName, tbl.Name),
			Recommendation: fmt.Sprintf("Drop invalid index with DROP INDEX CONCURRENTLY IF EXISTS %s and recreate it", idx.IndexName),
		})
	}
	return findings
}

func checkForeignKeyIndexes(tbl *TableInfo) []Finding {
	var findings []Finding
	for _, fk := range tbl.ForeignKeys {
		if hasLeadingIndexForColumns(tbl.Indexes, fk.Columns) {
			continue
		}
		sev := SeverityMedium
		if tbl.Scale == ScaleXLarge || tbl.Scale == ScaleLarge {
			sev = SeverityHigh
		}
		findings = append(findings, Finding{
			Severity:       sev,
			Rule:           "fk_missing_index",
			Table:          tbl.Name,
			Message:        fmt.Sprintf("Foreign key %s (%s -> %s) has no matching leading index", fk.ConstraintName, strings.Join(fk.Columns, ", "), fk.RefTableName),
			Recommendation: fmt.Sprintf("Consider CREATE INDEX ON %s (%s)", tbl.Name, strings.Join(fk.Columns, ", ")),
		})
	}
	return findings
}

func hasLeadingIndexForColumns(indexes []IndexInfo, fkCols []string) bool {
	if len(fkCols) == 0 {
		return true
	}
	for _, idx := range indexes {
		if !idx.IsValid || idx.AccessType != "btree" || idx.IsPartial {
			continue
		}
		if len(idx.KeyColumns) < len(fkCols) {
			continue
		}
		match := true
		for i, col := range fkCols {
			if normalizeKeyColumn(idx.KeyColumns[i]) != strings.ToLower(col) {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func checkRedundantIndexes(tbl *TableInfo) []Finding {
	var findings []Finding
	for i := 0; i < len(tbl.Indexes); i++ {
		a := tbl.Indexes[i]
		if !a.IsValid || a.AccessType != "btree" || a.IsPrimary || a.IsUnique {
			continue
		}
		for j := 0; j < len(tbl.Indexes); j++ {
			if i == j {
				continue
			}
			b := tbl.Indexes[j]
			if !b.IsValid || b.AccessType != "btree" {
				continue
			}
			if a.Predicate != b.Predicate {
				continue
			}
			if isKeyPrefix(a.KeyColumns, b.KeyColumns) && len(a.Include) == 0 {
				if len(a.KeyColumns) == len(b.KeyColumns) && !b.IsUnique && !b.IsPrimary && a.IndexName > b.IndexName {
					continue
				}
				findings = append(findings, Finding{
					Severity:       SeverityMedium,
					Rule:           "redundant_index",
					Table:          tbl.Name,
					Index:          a.IndexName,
					Message:        fmt.Sprintf("Index %s (%s) is covered by %s (%s)", a.IndexName, strings.Join(a.KeyColumns, ", "), b.IndexName, strings.Join(b.KeyColumns, ", ")),
					Recommendation: fmt.Sprintf("Verify via pg_stat_user_indexes before dropping redundant index %s", a.IndexName),
				})
				break
			}
		}
	}
	return findings
}

func isKeyPrefix(shorter, longer []string) bool {
	if len(shorter) == 0 || len(shorter) > len(longer) {
		return false
	}
	for i := range shorter {
		if shorter[i] != longer[i] {
			return false
		}
	}
	return true
}

func normalizeKeyColumn(col string) string {
	fields := strings.Fields(col)
	if len(fields) == 0 {
		return col
	}
	return strings.Trim(fields[0], `"`)
}
