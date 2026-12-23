package sessioncontract

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSubagentReportBoundaries(t *testing.T) {
	rejected := RejectedSubagent("child", "")
	if !rejected.Failed || rejected.StopReason != "end_turn" || rejected.Text != "The subagent step was rejected." || rejected.PublicResult != rejected.ModelResult {
		t.Fatalf("unexpected rejection: %+v", rejected)
	}
	text := strings.Repeat("报告🧪", HarnessToolResultMaxBytes/4)
	report := CompletedSubagent("child", text, true)
	if report.Text != text || report.Failed || report.PublicResult != report.ModelResult || !utf8.ValidString(report.ModelResult) || len(report.ModelResult) > HarnessToolResultMaxBytes || !strings.HasSuffix(report.ModelResult, "\n[Subagent report truncated]"+SubagentMaxTokensNotice) {
		t.Fatal("truncation changed the report or lost the output limit marker")
	}
	plain := CompletedSubagent("child", " leading\x00\n", false)
	if plain.Text != " leading\n" || plain.ModelResult != "Subagent child:\n leading\n" || plain.PublicResult != plain.ModelResult {
		t.Fatalf("unexpected normalization: %+v", plain)
	}
}
