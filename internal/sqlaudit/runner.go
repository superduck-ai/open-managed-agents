package sqlaudit

import (
	"context"
	"fmt"
	"sort"
	"time"
)

type RunOptions struct {
	RepoRoot      string
	DBDir         string
	MigrationsDir string
	DatabaseURL   string
	MapperFilter  string
	SkipExplain   bool
	ForeachCount  int
	MaxVariants   int
}

func Run(ctx context.Context, opts RunOptions) (*AuditReport, error) {
	statements, mapperCount, err := BuildInventory(InventoryOptions{
		DBDir:        opts.DBDir,
		MapperFilter: opts.MapperFilter,
		RepoRoot:     opts.RepoRoot,
		ForeachCount: opts.ForeachCount,
		MaxVariants:  opts.MaxVariants,
	})
	if err != nil {
		return nil, err
	}

	report := &AuditReport{
		Summary: AuditSummary{
			GeneratedAt:     time.Now().UTC(),
			MapperFiles:     mapperCount,
			StatementsTotal: len(statements),
		},
		Statements: statements,
	}

	var catalog *SchemaCatalog
	var isoDB *IsolatedDatabase
	if !opts.SkipExplain && opts.DatabaseURL != "" {
		isoDB, err = OpenIsolatedDatabase(ctx, opts.DatabaseURL, opts.MigrationsDir)
		if err != nil {
			return nil, fmt.Errorf("prepare isolated postgres: %w", err)
		}
		defer isoDB.Close()

		catalog, err = LoadSchemaCatalog(ctx, isoDB.DB)
		if err != nil {
			return nil, fmt.Errorf("load schema catalog: %w", err)
		}
		if err := InjectSyntheticStats(ctx, isoDB.DB, catalog); err != nil {
			return nil, fmt.Errorf("inject synthetic stats: %w", err)
		}

		report.Summary.TablesTotal = len(catalog.Tables)
		for _, tbl := range catalog.Tables {
			report.Summary.IndexesTotal += len(tbl.Indexes)
		}
		report.SchemaFindings = AnalyzeSchema(catalog)
	}

	for i := range report.Statements {
		stmt := &report.Statements[i]
		if stmt.Dynamic {
			report.Summary.DynamicStatements++
		}
		if stmt.ExpandError != "" {
			report.Uncovered = append(report.Uncovered, UncoveredItem{
				Mapper:      stmt.Mapper,
				StatementID: stmt.StatementID,
				Source:      stmt.Source,
				Stage:       "expand",
				Reason:      stmt.ExpandError,
			})
			continue
		}
		for j := range stmt.Variants {
			variant := &stmt.Variants[j]
			report.Summary.VariantsTotal++
			if variant.AST.Parsed {
				report.Summary.ASTParsed++
			} else {
				report.Summary.ASTFailed++
				report.Uncovered = append(report.Uncovered, UncoveredItem{
					Mapper:      stmt.Mapper,
					StatementID: stmt.StatementID,
					Variant:     variant.Label,
					Source:      stmt.Source,
					Stage:       "ast_parse",
					Reason:      variant.AST.ParseError,
				})
				continue
			}

			if isoDB != nil {
				variant.Explain = RunExplainForVariant(ctx, isoDB, variant)
				if variant.Explain.Executed {
					report.Summary.ExplainSucceeded++
				} else {
					report.Summary.ExplainFailed++
					report.Uncovered = append(report.Uncovered, UncoveredItem{
						Mapper:      stmt.Mapper,
						StatementID: stmt.StatementID,
						Variant:     variant.Label,
						Source:      stmt.Source,
						Stage:       "explain",
						Reason:      variant.Explain.Error,
					})
				}
			}

			findings := EvaluateVariantFindings(*stmt, *variant, catalog)
			variant.Findings = findings
			report.SQLFindings = append(report.SQLFindings, findings...)
		}
	}

	sortFindings(report.SchemaFindings)
	sortFindings(report.SQLFindings)
	countSeverities(report)
	return report, nil
}

func severityRank(s Severity) int {
	switch s {
	case SeverityCritical:
		return 0
	case SeverityHigh:
		return 1
	case SeverityMedium:
		return 2
	default:
		return 3
	}
}

func sortFindings(findings []Finding) {
	sort.Slice(findings, func(i, j int) bool {
		ri, rj := severityRank(findings[i].Severity), severityRank(findings[j].Severity)
		if ri != rj {
			return ri < rj
		}
		if findings[i].TotalCost != findings[j].TotalCost {
			return findings[i].TotalCost > findings[j].TotalCost
		}
		if findings[i].Mapper != findings[j].Mapper {
			return findings[i].Mapper < findings[j].Mapper
		}
		if findings[i].StatementID != findings[j].StatementID {
			return findings[i].StatementID < findings[j].StatementID
		}
		return findings[i].Table < findings[j].Table
	})
}

func countSeverities(report *AuditReport) {
	countOne := func(s Severity) {
		switch s {
		case SeverityCritical:
			report.Summary.CriticalCount++
		case SeverityHigh:
			report.Summary.HighCount++
		case SeverityMedium:
			report.Summary.MediumCount++
		case SeverityLow:
			report.Summary.LowCount++
		}
	}
	for _, f := range report.SchemaFindings {
		countOne(f.Severity)
	}
	for _, f := range report.SQLFindings {
		countOne(f.Severity)
	}
}
