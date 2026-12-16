package sqlaudit

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func WriteReports(outDir string, report *AuditReport) (string, string, error) {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", "", fmt.Errorf("create output dir %s: %w", outDir, err)
	}

	jsonPath := filepath.Join(outDir, "report.json")
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return "", "", fmt.Errorf("encode report json: %w", err)
	}
	if err := os.WriteFile(jsonPath, encoded, 0o644); err != nil {
		return "", "", fmt.Errorf("write %s: %w", jsonPath, err)
	}

	mdPath := filepath.Join(outDir, "report.md")
	mdContent := RenderMarkdown(report)
	if err := os.WriteFile(mdPath, []byte(mdContent), 0o644); err != nil {
		return "", "", fmt.Errorf("write %s: %w", mdPath, err)
	}

	return mdPath, jsonPath, nil
}

func RenderMarkdown(report *AuditReport) string {
	var b strings.Builder
	s := report.Summary

	fmt.Fprintf(&b, "# PostgreSQL Query & Index Audit Report\n\n")
	fmt.Fprintf(&b, "Generated at: `%s`\n\n", s.GeneratedAt.Format("2006-01-02T15:04:05Z"))

	fmt.Fprintf(&b, "## Overview\n\n")
	fmt.Fprintf(&b, "| Metric | Count |\n| :--- | ---: |\n")
	fmt.Fprintf(&b, "| Mapper XML files | %d |\n", s.MapperFiles)
	fmt.Fprintf(&b, "| Total SQL statements | %d |\n", s.StatementsTotal)
	fmt.Fprintf(&b, "| Dynamic SQL statements | %d |\n", s.DynamicStatements)
	fmt.Fprintf(&b, "| Expanded SQL variants | %d |\n", s.VariantsTotal)
	fmt.Fprintf(&b, "| AST parsed | %d |\n", s.ASTParsed)
	fmt.Fprintf(&b, "| AST failed | %d |\n", s.ASTFailed)
	fmt.Fprintf(&b, "| EXPLAIN succeeded | %d |\n", s.ExplainSucceeded)
	fmt.Fprintf(&b, "| EXPLAIN failed | %d |\n", s.ExplainFailed)
	fmt.Fprintf(&b, "| Schema tables / indexes | %d / %d |\n", s.TablesTotal, s.IndexesTotal)
	fmt.Fprintf(&b, "| Critical findings | %d |\n", s.CriticalCount)
	fmt.Fprintf(&b, "| High findings | %d |\n", s.HighCount)
	fmt.Fprintf(&b, "| Medium findings | %d |\n", s.MediumCount)
	fmt.Fprintf(&b, "| Low findings | %d |\n\n", s.LowCount)

	writeFindingsSection(&b, "## High-Risk SQL Findings (Critical & High)", filterFindings(report.SQLFindings, SeverityCritical, SeverityHigh), 80)
	writeFindingsSection(&b, "## Schema & Index Findings", report.SchemaFindings, 80)
	writeFindingsSection(&b, "## Medium SQL Findings", filterFindings(report.SQLFindings, SeverityMedium), 50)

	if len(report.Uncovered) > 0 {
		fmt.Fprintf(&b, "## Uncovered Statements (%d)\n\n", len(report.Uncovered))
		fmt.Fprintf(&b, "| Mapper | Statement | Variant | Stage | Source | Reason |\n| :--- | :--- | :--- | :--- | :--- | :--- |\n")
		limit := min(len(report.Uncovered), 50)
		for _, u := range report.Uncovered[:limit] {
			fmt.Fprintf(&b, "| `%s` | `%s` | `%s` | `%s` | `%s` | %s |\n",
				u.Mapper, u.StatementID, u.Variant, u.Stage, u.Source, escapePipe(truncateString(u.Reason, 140)))
		}
		if len(report.Uncovered) > limit {
			fmt.Fprintf(&b, "\n*... and %d more uncovered items (see `report.json`).*\n", len(report.Uncovered)-limit)
		}
		fmt.Fprintf(&b, "\n")
	}

	return b.String()
}

func writeFindingsSection(b *strings.Builder, title string, findings []Finding, maxRows int) {
	fmt.Fprintf(b, "%s (%d)\n\n", title, len(findings))
	if len(findings) == 0 {
		fmt.Fprintf(b, "None.\n\n")
		return
	}
	fmt.Fprintf(b, "| Severity | Rule | Location | Table/Index | Est. Cost | Detail |\n| :--- | :--- | :--- | :--- | ---: | :--- |\n")
	limit := min(len(findings), maxRows)
	for _, f := range findings[:limit] {
		loc := f.Source
		if f.Mapper != "" && f.StatementID != "" {
			loc = fmt.Sprintf("`%s.%s` (%s)", f.Mapper, f.StatementID, f.Variant)
		}
		target := f.Table
		if f.Index != "" {
			target = f.Table + " / " + f.Index
		}
		costStr := "-"
		if f.TotalCost > 0 {
			costStr = fmt.Sprintf("%.1f", f.TotalCost)
		}
		fmt.Fprintf(b, "| **%s** | `%s` | %s | `%s` | %s | %s |\n",
			strings.ToUpper(string(f.Severity)),
			f.Rule,
			loc,
			target,
			costStr,
			escapePipe(f.Message),
		)
	}
	if len(findings) > limit {
		fmt.Fprintf(b, "\n*... and %d more findings (see `report.json`).*\n", len(findings)-limit)
	}
	fmt.Fprintf(b, "\n")
}

func filterFindings(all []Finding, allowed ...Severity) []Finding {
	set := make(map[Severity]bool, len(allowed))
	for _, s := range allowed {
		set[s] = true
	}
	var out []Finding
	for _, f := range all {
		if set[f.Severity] {
			out = append(out, f)
		}
	}
	return out
}

func escapePipe(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.ReplaceAll(s, "|", `\|`)
}
