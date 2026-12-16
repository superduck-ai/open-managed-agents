package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/sqlaudit"
	"go.yaml.in/yaml/v3"
)

type minimalConfig struct {
	Database struct {
		URL string `yaml:"url"`
	} `yaml:"database"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "oma-sql-audit: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		dbDir         string
		migrationsDir string
		databaseURL   string
		mapperFilter  string
		outDir        string
		skipExplain   bool
		runBench      bool
		timeout       time.Duration
	)

	flag.StringVar(&dbDir, "db-dir", "internal/db", "Go package directory containing Yourbatis mappers")
	flag.StringVar(&migrationsDir, "migrations-dir", "internal/db/migrations", "Directory containing goose SQL migrations")
	flag.StringVar(&databaseURL, "database-url", "", "PostgreSQL connection URL (auto-detected from .run/generated/config.yaml if empty)")
	flag.StringVar(&mapperFilter, "mapper", "", "Optional mapper namespace filter")
	flag.StringVar(&outDir, "out-dir", "tmp/sql-audit", "Output directory for report.md and report.json")
	flag.BoolVar(&skipExplain, "skip-explain", false, "Skip isolated PostgreSQL schema & EXPLAIN checks")
	flag.BoolVar(&runBench, "bench", false, "Run Stage 2 multi-scale EXPLAIN (ANALYZE, BUFFERS) verification benchmarks")
	flag.DurationVar(&timeout, "timeout", 5*time.Minute, "Overall audit timeout")
	flag.Parse()

	cwd, err := os.Getwd()
	if err != nil {
		return err
	}

	if (!skipExplain || runBench) && strings.TrimSpace(databaseURL) == "" {
		databaseURL = detectDatabaseURL(cwd)
		if databaseURL == "" {
			return fmt.Errorf("database-url not provided and could not auto-detect from DATABASE_URL or .run config")
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	if runBench {
		benchReport, err := sqlaudit.RunBenchmarks(ctx, dbDir, strings.TrimSpace(databaseURL), migrationsDir)
		if err != nil {
			return err
		}
		mdPath, jsonPath, err := sqlaudit.WriteBenchReports(outDir, benchReport)
		if err != nil {
			return err
		}
		fmt.Printf("Stage 2 verification complete (%d cases across %d scales):\n", len(benchReport.Cases), len(benchReport.Scales))
		fmt.Printf("  Reports: %s , %s\n", mdPath, jsonPath)
		return nil
	}

	report, err := sqlaudit.Run(ctx, sqlaudit.RunOptions{
		RepoRoot:      cwd,
		DBDir:         dbDir,
		MigrationsDir: migrationsDir,
		DatabaseURL:   strings.TrimSpace(databaseURL),
		MapperFilter:  mapperFilter,
		SkipExplain:   skipExplain,
	})
	if err != nil {
		return err
	}

	mdPath, jsonPath, err := sqlaudit.WriteReports(outDir, report)
	if err != nil {
		return err
	}

	s := report.Summary
	fmt.Printf("Audit complete:\n")
	fmt.Printf("  Mappers: %d | Statements: %d (dynamic: %d) | Variants: %d\n", s.MapperFiles, s.StatementsTotal, s.DynamicStatements, s.VariantsTotal)
	fmt.Printf("  AST parsed: %d/%d | EXPLAIN succeeded: %d/%d\n", s.ASTParsed, s.VariantsTotal, s.ExplainSucceeded, s.ASTParsed)
	fmt.Printf("  Tables: %d | Indexes: %d\n", s.TablesTotal, s.IndexesTotal)
	fmt.Printf("  Findings: critical=%d high=%d medium=%d low=%d | uncovered=%d\n", s.CriticalCount, s.HighCount, s.MediumCount, s.LowCount, len(report.Uncovered))
	fmt.Printf("  Reports: %s , %s\n", mdPath, jsonPath)
	return nil
}

func detectDatabaseURL(repoRoot string) string {
	if envURL := strings.TrimSpace(os.Getenv("DATABASE_URL")); envURL != "" {
		return envURL
	}
	if envURL := strings.TrimSpace(os.Getenv("TEST_MIGRATION_DATABASE_URL")); envURL != "" {
		return envURL
	}
	candidates := []string{
		filepath.Join(repoRoot, ".run", "generated", "config.yaml"),
		filepath.Join(repoRoot, ".run", "config.yaml"),
	}
	for _, path := range candidates {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var cfg minimalConfig
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			continue
		}
		if url := strings.TrimSpace(cfg.Database.URL); url != "" {
			return url
		}
	}
	return ""
}
