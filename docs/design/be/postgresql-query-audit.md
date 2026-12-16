# PostgreSQL Query & Index Audit (`oma-sql-audit`)

## Background

All runtime SQL in Open Managed Agents is centralized in Yourbatis Mapper XML files under `internal/db/*.xml` (~100 files, ~988 statements) and managed by goose migrations under `internal/db/migrations/`. As table sizes grow (`session_events`, `harness_tool_calls`, `sandbox_tool_calls`, `sessions`, etc.), missing indexes, partial-index predicate mismatches, redundant indexes, explicit sorts on paginated queries, and SQL-executing scalar functions can silently degrade latency.

`oma-sql-audit` provides an automated, repeatable auditing pipeline combining Yourbatis IR inspection, PostgreSQL 17 AST analysis, isolated PostgreSQL 17 `EXPLAIN` scanning, and schema/index health checks.

## Architecture

```mermaid
flowchart TD
    A["internal/db/*.xml + *_mapper.go"] --> B["yourbatis/inspect<br/>XML Parse + include Expansion + Go Param Types"]
    B --> C["Variant Expander<br/>minimal / full / choose / foreach -> $1..$n"]
    C --> D["pg_query_go/v6<br/>PG 17 SQL AST Analysis"]
    E["Isolated PG 17 Temp DB<br/>(201 goose migrations)"] --> F["pg_catalog Introspection<br/>Tables / Indexes / FKs / pg_proc"]
    E --> G["Layered Synthetic Seeding + ANALYZE<br/>(xlarge / large / medium / small)"]
    C --> H["EXPLAIN (FORMAT JSON, GENERIC_PLAN)<br/>SimpleProtocol + Typed Dummy Fallback"]
    G --> H
    D --> I["Unified Risk Engine<br/>(Critical / High / Medium / Low)"]
    F --> I
    H --> I
    I --> J["tmp/sql-audit/report.md & report.json<br/>+ Honest Uncovered List"]
```

## Four-Layer Governance Model

1. **L1 Static Inventory, AST & Schema Audit (Implemented)**
   - Uses `github.com/superduck-ai/yourbatis/inspect` to parse all Mapper XMLs, expand `<include>`, associate Go interface parameter types, and generate representative dynamic SQL variants (`minimal`, `full`, `<choose>` branches, `<foreach>` expansion).
   - Uses `github.com/pganalyze/pg_query_go/v6` (PG 17 C parser) to extract tables, `WHERE`/`JOIN`/`ORDER BY` columns, function-wrapped predicates, `OFFSET` usage, JSONB filters, custom function calls, and data-modifying CTEs inside `<select>`.
   - Inspects `pg_catalog` on a freshly migrated isolated database to detect invalid indexes (`invalid_index`, e.g., left behind by an interrupted `CREATE INDEX CONCURRENTLY`), missing FK leading indexes (`fk_missing_index`), redundant B-tree indexes (`redundant_index`), high index counts (`too_many_indexes`), and SQL-executing custom routines (`pg_proc`).

## Concurrent Index Migration Recovery

PostgreSQL forbids running `CREATE/DROP INDEX CONCURRENTLY` inside a transaction or `DO` block, so concurrent index migrations use `-- +goose NO TRANSACTION` with `IF NOT EXISTS`. If an index build is interrupted mid-flight, PostgreSQL leaves an `INVALID` index (`pg_index.indisvalid = false`) that subsequent `IF NOT EXISTS` retries would skip. After applying concurrent index migrations in production, verify `SELECT indexrelid::regclass FROM pg_index WHERE NOT indisvalid`; if any invalid index is found, run `DROP INDEX CONCURRENTLY IF EXISTS <name>` and recreate it.
2. **L2a Full-Coverage `EXPLAIN` Fast Screening (Implemented)**
   - Creates a temporary database (`oma_sql_audit_<ts>`) on the configured PostgreSQL 17 instance, applies all migrations, relaxes FK/CHECK constraints (preserving all PK/UNIQUE/indexes), seeds layered synthetic physical rows (`xlarge`: 10k, `large`: 5k, `medium`: 1.5k, `small`: 200) with soft-delete distribution, and runs `ANALYZE` so the planner uses realistic page costs rather than 0-block empty-table `Seq Scan`.
   - Runs `EXPLAIN (FORMAT JSON, GENERIC_PLAN)` via `pgx.QueryExecModeSimpleProtocol` inside a rolled-back transaction (`statement_timeout = 5s`), falling back to typed dummy arguments when parameter types cannot be inferred.
   - Drops the temporary database automatically on exit without touching development data.
3. **L2b / L3 Deep `EXPLAIN (ANALYZE, BUFFERS)` Verification & Regression Tests (Implemented for Batch 0 + Batch 1)**
   - `just sql-audit -bench` resolves live Mapper XML SQL via `yourbatis/inspect` (no hand-written SQL drift), seeds multi-scale skewed datasets (including real status events, compaction boundaries, soft-deleted records, and per-scale `now()` for both active and empty-poll scenarios), and outputs growth curves to `tmp/sql-audit/verified-report.md`.
   - Batch 1 optimizations (`00213_query_performance_indexes.sql`, `FileMapper.ListFilesPage` row-value cursor, `SandboxToolCallMapper.ClaimDue` active partial index + precomputed `leaseCutoff`) are permanently guarded by `TestBatch1QueryPerformancePlansPostgres` in `internal/db/query_performance_plan_postgres_test.go`.
4. **L4 Runtime Telemetry Closure (Next Phase)**
   - Cross-references `pg_stat_statements`, `pg_stat_user_tables`, and `pg_stat_user_indexes` from staging/production workloads to prioritize fixes and retire unused indexes.

## Usage

```bash
just sql-audit
go run ./cmd/oma-sql-audit -mapper SessionEventMapper
go run ./cmd/oma-sql-audit -skip-explain
```

Outputs are written to `tmp/sql-audit/report.md` and `tmp/sql-audit/report.json`. Any statement or variant that fails expansion, AST parsing, or `EXPLAIN` is explicitly listed in the `Uncovered Statements` section.
