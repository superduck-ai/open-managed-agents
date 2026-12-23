package sessioncontract

import (
	"strings"
	"unicode/utf8"
)

const (
	HarnessInterruptedToolPublicText = "Tool execution was interrupted before completion. Please retry."
	SubagentMaxTokensNotice          = "\n[Subagent reached its max output token limit before finishing; send a follow-up message if needed.]"
)

type SubagentReport struct {
	Text         string
	ModelResult  string
	PublicResult string
	StopReason   string
	Failed       bool
}

func CompletedSubagent(threadID, text string, hitMaxTokens bool) SubagentReport {
	text = strings.ReplaceAll(text, "\x00", "")
	result := subagentResultText(threadID, text, hitMaxTokens)
	return SubagentReport{Text: text, ModelResult: result, PublicResult: result, StopReason: "end_turn"}
}

func RejectedSubagent(threadID, reason string) SubagentReport {
	if reason == "" {
		reason = "The subagent step was rejected."
	}
	report := CompletedSubagent(threadID, reason, false)
	report.Failed = true
	return report
}

func ExhaustedSubagent(threadID string) SubagentReport {
	report := CompletedSubagent(threadID, "The subagent exhausted its model retries.", false)
	report.StopReason = "retries_exhausted"
	report.Failed = true
	return report
}

func InterruptedSubagent(modelResult string) SubagentReport {
	return SubagentReport{ModelResult: modelResult, PublicResult: HarnessInterruptedToolPublicText, StopReason: "interrupted", Failed: true}
}

func subagentResultText(threadID, report string, hitMaxTokens bool) string {
	text := "Subagent " + threadID + ":\n" + report
	suffix := ""
	if hitMaxTokens {
		suffix = SubagentMaxTokensNotice
	}
	if len(text)+len(suffix) <= HarnessToolResultMaxBytes {
		return text + suffix
	}
	tail := "\n[Subagent report truncated]" + suffix
	end := HarnessToolResultMaxBytes - len(tail)
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + tail
}
