package compaction

import (
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"strings"
)

const (
	SummaryOpenTag     = "<compacted-summary>"
	SummaryCloseTag    = "</compacted-summary>"
	CheckpointPreamble = "This is an automatically generated checkpoint condensing an earlier span of the conversation to free up context. Treat the captured context as established background and build on it without restating it. Continue the task directly from the messages that follow, without acknowledging this checkpoint."
)

func FrameSummary(summary string) string {
	return CheckpointPreamble + "\n\n" + SummaryOpenTag + "\n" + summary + "\n" + SummaryCloseTag
}

func RestoreSummary(summary string) harness.UserMessage {
	framed := strings.HasPrefix(summary, CheckpointPreamble+"\n\n"+SummaryOpenTag+"\n") || strings.HasPrefix(summary, SummaryOpenTag)
	if !framed || !strings.HasSuffix(summary, SummaryCloseTag) {
		return harness.SummaryMessage(summary)
	}
	return harness.UserMessage{Text: summary, Source: &harness.UserMessageSource{Kind: harness.MessageSourceCompactionCheckpoint}}
}

func CheckpointMessage(summary, compactionID, sourceCommandID string) harness.UserMessage {
	return harness.UserMessage{
		Text: FrameSummary(summary),
		Source: &harness.UserMessageSource{
			Kind:            harness.MessageSourceCompactionCheckpoint,
			CompactionID:    compactionID,
			SourceCommandID: sourceCommandID,
		},
	}
}

func IsCompactCheckpointSource(source *harness.UserMessageSource) bool {
	return source != nil && source.Kind == harness.MessageSourceCompactionCheckpoint
}
