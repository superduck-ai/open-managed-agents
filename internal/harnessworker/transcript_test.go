package harnessworker

import (
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

func TestTranscriptHint(t *testing.T) {
	checkpoint := cloudharness.UserMessage{Text: "original", Source: &cloudharness.UserMessageSource{Kind: cloudharness.MessageSourceCompactionCheckpoint}}
	history := []cloudharness.Message{checkpoint, cloudharness.NewUserMessage("question", nil)}
	if plain, meta := modelHistory(history, nil, true); !meta.Checkpoint || meta.TranscriptHint || plain[0].(cloudharness.UserMessage).Text != "original" {
		t.Fatal("hint without tools")
	}
	out, meta := modelHistory(history, []cloudharness.ToolSchema{{Name: "Grep"}}, true)
	if !meta.TranscriptHint || meta.VisibleReferences || history[0].(cloudharness.UserMessage).Text != "original" || !strings.Contains(out[0].(cloudharness.UserMessage).Text, "/mnt/transcripts/compaction") || out[1].(cloudharness.UserMessage).Text != "question" {
		t.Fatal("invalid projection")
	}
}

func TestTranscriptVisibleReferences(t *testing.T) {
	checkpoint := cloudharness.UserMessage{Text: "INC-040", Source: &cloudharness.UserMessageSource{Kind: cloudharness.MessageSourceCompactionCheckpoint}}
	history := []cloudharness.Message{checkpoint, cloudharness.NewUserMessage("INC-0500 XINC-050 JOB_718-B record JOB_820", nil), cloudharness.NewUserMessage("Compare INC-040, INC-050 and JOB_718-B with JOB_820 and JOB_820", nil)}
	out, meta := modelHistory(history, []cloudharness.ToolSchema{{Name: "Grep"}}, true)
	if !meta.VisibleReferences || len(out) != 4 || out[3].(cloudharness.UserMessage).Text != history[2].(cloudharness.UserMessage).Text {
		t.Fatal("query changed or reminder missing")
	}
	hint := out[2].(cloudharness.UserMessage)
	if hint.SourceKind() != cloudharness.MessageSourceRuntimeContext || strings.Contains(hint.Text, "INC-") || !strings.Contains(hint.Text, "JOB_718-B") || strings.Count(hint.Text, "JOB_820") != 1 {
		t.Fatal(hint.Text)
	}
}
