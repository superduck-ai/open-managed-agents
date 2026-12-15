//go:build integration

package db

import (
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/pressly/goose/v3"
)

func TestBudgetMigrationsUpgradeFromMainPostgres(t *testing.T) {
	databaseURL := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("未设置 TEST_MIGRATION_DATABASE_URL")
	}
	for _, baselineVersion := range []int64{95, 99, 167} {
		t.Run(fmt.Sprint(baselineVersion), func(t *testing.T) {
			ctx, database, _ := newIsolatedMigrationTestDatabase(t, databaseURL)
			baseline := fstest.MapFS{}
			entries, err := fs.ReadDir(embeddedMigrations, "migrations")
			if err != nil {
				t.Fatal(err)
			}
			additionalMigrations := int64(0)
			latestVersion := baselineVersion
			for _, entry := range entries {
				versionText, name, _ := strings.Cut(entry.Name(), "_")
				version, err := strconv.ParseInt(versionText, 10, 64)
				if err != nil {
					t.Fatal(err)
				}
				if version > baselineVersion {
					additionalMigrations++
					latestVersion = max(latestVersion, version)
					continue
				}
				if baselineVersion == 95 {
					switch name {
					case "session_budget.sql", "usage_records.sql", "llm_model_prices.sql", "model_price_catalog.sql":
						continue
					}
				}
				data, err := fs.ReadFile(embeddedMigrations, "migrations/"+entry.Name())
				if err != nil {
					t.Fatal(err)
				}
				baseline[entry.Name()] = &fstest.MapFile{Data: data}
			}
			provider, err := goose.NewProvider(goose.DialectPostgres, database, baseline, goose.WithDisableGlobalRegistry(true), goose.WithLogger(goose.NopLogger()))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := provider.Up(ctx); err != nil {
				t.Fatalf("初始化 main 数据库：%v", err)
			}
			var version, historyCount int64
			if err := database.QueryRowContext(ctx, `SELECT max(version_id), count(*) FROM goose_db_version WHERE is_applied`).Scan(&version, &historyCount); err != nil || version != baselineVersion {
				t.Fatalf("main 迁移版本=%d，预期 %d：%v", version, baselineVersion, err)
			}
			expectedBudgetColumns := 0
			if baselineVersion >= 99 {
				expectedBudgetColumns = 1
			}
			var budgetColumns int
			if err := database.QueryRowContext(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='sessions' AND column_name='budget'`).Scan(&budgetColumns); err != nil || budgetColumns != expectedBudgetColumns {
				t.Fatalf("main 基线预算字段不符：%d/%v", budgetColumns, err)
			}
			assertMigrationColumnNullable(t, ctx, database, "llm_providers", "models", "NO")
			if baselineVersion <= 99 {
				assertMigrationColumnNullable(t, ctx, database, "llm_providers", "workspace_uuid", "YES")
			}
			if baselineVersion >= 99 {
				if _, err := database.ExecContext(ctx, `INSERT INTO model_price_catalog (source, model, price, original) VALUES ('openrouter', 'example/model', '{"source_model":"example/model"}', '{}')`); err != nil {
					t.Fatalf("写入旧标价目录：%v", err)
				}
			}
			seedEnvironmentWorkMigrationSessions(t, ctx, database)
			for range 2 {
				if err := runGooseMigrations(ctx, database); err != nil {
					t.Fatalf("从 main 升级或重复启动失败：%v", err)
				}
			}
			var finalVersion, finalCount int64
			if err := database.QueryRowContext(ctx, `SELECT max(version_id), count(*) FROM goose_db_version WHERE is_applied`).Scan(&finalVersion, &finalCount); err != nil || finalVersion != latestVersion || finalCount != historyCount+additionalMigrations {
				t.Fatalf("升级历史=%d/%d，预期 %d/%d：%v", finalVersion, finalCount, latestVersion, historyCount+additionalMigrations, err)
			}
			for _, column := range []string{"budget", "budget_reached_at", "budget_removed_at"} {
				assertMigrationColumnNullable(t, ctx, database, "sessions", column, "YES")
			}
			assertMigrationColumnNullable(t, ctx, database, "deployments", "budget", "YES")
			assertMigrationColumnNullable(t, ctx, database, "code_sessions", "worker_claim_requested_at", "YES")
			assertMigrationColumnNullable(t, ctx, database, "llm_providers", "api_backend", "NO")
			assertMigrationColumnNullable(t, ctx, database, "llm_providers", "slug", "NO")
			assertMigrationColumnNullable(t, ctx, database, "llm_providers", "models", "NO")
			assertMigrationColumnExists(t, ctx, database, "llm_providers", "workspace_uuid", false)
			assertMigrationColumnNullable(t, ctx, database, "llm_providers", "secret_workspace_uuid", "YES")
			assertMigrationColumnExists(t, ctx, database, "llm_providers", "model_ids", false)
			for _, table := range []string{"usage_records", "llm_model_prices", "model_price_catalog"} {
				var exists bool
				if err := database.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil || !exists {
					t.Fatalf("升级后缺少表 %s：%v", table, err)
				}
			}
			if baselineVersion >= 99 {
				var model, sourceModel string
				if err := database.QueryRowContext(ctx, `SELECT model, price->>'source_model' FROM model_price_catalog WHERE source = 'openrouter' AND model = 'example/model'`).Scan(&model, &sourceModel); err != nil || model != "example/model" || sourceModel != model {
					t.Fatalf("升级后无法读取原标价：%q/%q：%v", model, sourceModel, err)
				}
			}
			var sessions int
			if err := database.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE external_id IN ('sesn_migration_work_active','sesn_migration_work_deleted') AND budget IS NULL AND budget_reached_at IS NULL AND budget_removed_at IS NULL`).Scan(&sessions); err != nil || sessions != 2 {
				t.Fatalf("升级未保留原会话：%d/%v", sessions, err)
			}
		})
	}
}
