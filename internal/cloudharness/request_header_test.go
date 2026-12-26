package cloudharness

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestPrepareRequestHeaderLifecycle(t *testing.T) {
	cfg := RequestModelConfig{
		Provider:        "anthropic",
		Model:           "anthropic/claude-sonnet-4-6",
		APIBackend:      "messages",
		Effort:          "high",
		MaxOutputTokens: 16384,
		ContextWindow:   200000,
	}
	tools := []ToolSchema{
		{
			Name:        "Bash",
			Description: "Run shell command",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"}}}`),
		},
	}

	initial, changed := PrepareRequestHeader(nil, false, cfg, "system v1", tools)
	if !changed || initial == nil {
		t.Fatal("expected initial request header")
	}
	if initial.Reason != RequestHeaderReasonInitial {
		t.Fatalf("reason = %q, want %q", initial.Reason, RequestHeaderReasonInitial)
	}
	if initial.Digest == "" || initial.System != "system v1" || !reflect.DeepEqual(initial.Tools, tools) {
		t.Fatalf("unexpected initial header: %#v", initial)
	}

	history := []Message{
		*initial,
		UserMessage{Text: "hi"}, TextAssistantMessage("hello"),
	}
	if dup, ok := PrepareRequestHeader(history, false, cfg, "system v1", tools); ok || dup != nil {
		t.Fatalf("expected unchanged header to be skipped, got %#v", dup)
	}

	changedSystem, ok := PrepareRequestHeader(history, false, cfg, "system v2", tools)
	if !ok || changedSystem == nil {
		t.Fatal("expected changed system prompt to emit new request header")
	}
	if changedSystem.Reason != RequestHeaderReasonChange || changedSystem.Digest == initial.Digest {
		t.Fatalf("unexpected changed header: %#v", changedSystem)
	}

	tools2 := append(cloneToolSchemas(tools), ToolSchema{Name: "Read", Description: "Read file"})
	changedTools, ok := PrepareRequestHeader(history, false, cfg, "system v1", tools2)
	if !ok || changedTools == nil || changedTools.Reason != RequestHeaderReasonChange {
		t.Fatalf("expected changed tools to emit change header, got %#v", changedTools)
	}

	cfg2 := cfg
	cfg2.Effort = "max"
	changedCfg, ok := PrepareRequestHeader(history, false, cfg2, "system v1", tools)
	if !ok || changedCfg == nil || changedCfg.Reason != RequestHeaderReasonChange {
		t.Fatalf("expected changed config to emit change header, got %#v", changedCfg)
	}

	afterCompactionCheckpoint := []Message{
		*initial,
		UserMessage{
			Text:   "summary",
			Source: &UserMessageSource{Kind: MessageSourceCompactionCheckpoint, CompactionID: "cmp-1"},
		},
		UserMessage{Text: "continue"},
	}
	postCompaction, ok := PrepareRequestHeader(afterCompactionCheckpoint, false, cfg, "system v1", tools)
	if !ok || postCompaction == nil {
		t.Fatal("expected request header after compaction checkpoint")
	}
	if postCompaction.Reason != RequestHeaderReasonCompaction || postCompaction.Digest != initial.Digest {
		t.Fatalf("unexpected post-compaction header: %#v", postCompaction)
	}

	afterSummaryFlag, ok := PrepareRequestHeader([]Message{UserMessage{Text: "continue"}}, true, cfg, "system v1", tools)
	if !ok || afterSummaryFlag == nil || afterSummaryFlag.Reason != RequestHeaderReasonCompaction {
		t.Fatalf("expected compaction reason when compacted flag is true, got %#v", afterSummaryFlag)
	}

	recompactedWithSurvivingHeader := []Message{
		UserMessage{
			Text:   "summary v2",
			Source: &UserMessageSource{Kind: MessageSourceCompactionCheckpoint, CompactionID: "cmp-2"},
		},
		*postCompaction,
		UserMessage{Text: "continue"},
	}
	recompactedHeader, ok := PrepareRequestHeader(recompactedWithSurvivingHeader, true, cfg, "system v1", tools)
	if !ok || recompactedHeader == nil || recompactedHeader.Reason != RequestHeaderReasonCompaction || recompactedHeader.Digest != initial.Digest {
		t.Fatalf("expected compaction header reset despite surviving header with matching digest, got (%#v, %t)", recompactedHeader, ok)
	}
	recompactedChanged, ok := PrepareRequestHeader(recompactedWithSurvivingHeader, true, cfg, "system v2", tools)
	if !ok || recompactedChanged == nil || recompactedChanged.Reason != RequestHeaderReasonCompaction {
		t.Fatalf("expected compaction header reset even when system also changed, got (%#v, %t)", recompactedChanged, ok)
	}
}
