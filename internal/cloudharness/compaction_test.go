package cloudharness

import (
	"errors"
	"testing"
)

func TestShouldAutoCompactMatchesCrushThresholds(t *testing.T) {
	cases := []struct {
		name          string
		contextWindow int64
		usedTokens    int64
		want          bool
	}{
		{name: "unknown window", contextWindow: 0, usedTokens: 100_000, want: false},
		{name: "zero usage", contextWindow: 100_000, usedTokens: 0, want: false},
		{name: "small window below threshold", contextWindow: 100_000, usedTokens: 79_999, want: false},
		{name: "small window at threshold", contextWindow: 100_000, usedTokens: 80_000, want: true},
		{name: "boundary 200k below ratio", contextWindow: 200_000, usedTokens: 159_999, want: false},
		{name: "boundary 200k at ratio", contextWindow: 200_000, usedTokens: 160_000, want: true},
		{name: "large window below buffer", contextWindow: 1_000_000, usedTokens: 979_999, want: false},
		{name: "large window at buffer", contextWindow: 1_000_000, usedTokens: 980_000, want: true},
		{name: "overflow usage", contextWindow: 128_000, usedTokens: 150_000, want: true},
	}
	for _, tc := range cases {
		if got := ShouldAutoCompact(tc.contextWindow, tc.usedTokens); got != tc.want {
			t.Errorf("%s: ShouldAutoCompact(%d, %d) = %t, want %t", tc.name, tc.contextWindow, tc.usedTokens, got, tc.want)
		}
	}
}

func TestStepContextTokensUsesAllCacheBucketsOrFallback(t *testing.T) {
	usage := &Usage{
		InputTokens:         1_000,
		CachedInputTokens:   50_000,
		CacheCreationTokens: 10_000,
		OutputTokens:        2_000,
	}
	if got := StepContextTokens(usage, 10, 20); got != 63_000 {
		t.Fatalf("StepContextTokens with usage = %d, want 63000", got)
	}
	if got := StepContextTokens(&Usage{}, 120, 30); got != 150 {
		t.Fatalf("StepContextTokens zero fallback = %d, want 150", got)
	}
	if got := StepContextTokens(nil, 120, 30); got != 150 {
		t.Fatalf("StepContextTokens nil fallback = %d, want 150", got)
	}
}

func TestEstimatePromptAndAssistantTokens(t *testing.T) {
	history := []Message{
		UserMessage{Text: "hello world"}, NewAssistantMessage([]AssistantBlock{TextAssistantBlock("running"), ToolCallAssistantBlock(ToolCall{ID: "c1", Name: "Bash",
			Arguments: `{"command":"pwd"}`,
		})}),

		ToolResult{CallID: "c1", Text: "/workspace"},
	}
	promptTokens := EstimatePromptTokens("system prompt", history, "time reminder")
	assistantTokens := EstimateAssistantTokens(TextAssistantMessage("finished"))
	if promptTokens <= 0 || assistantTokens <= 0 {
		t.Fatalf("estimated tokens must be positive: prompt=%d assistant=%d", promptTokens, assistantTokens)
	}
	if got := CompactionContinuationPrompt("fix tests"); got != "The previous session was interrupted because it got too long, the initial user request was: `fix tests`" {
		t.Fatalf("unexpected continuation prompt: %q", got)
	}
}

func TestSummaryMessageUsesUserRole(t *testing.T) {
	var msg Message = SummaryMessage("checkpoint")
	user, ok := msg.(UserMessage)
	if !ok || user.Text != "[Compacted conversation summary]\ncheckpoint" {
		t.Fatalf("summary message = %#v, want UserMessage", msg)
	}
}

func TestValidateCompactionCheckpoint(t *testing.T) {
	if err := ValidateCompactionCheckpoint("", 1, 0, 2); !errors.Is(err, ErrInvalidHistoryOrder) {
		t.Fatalf("empty summary err = %v, want ErrInvalidHistoryOrder", err)
	}
	if err := ValidateCompactionCheckpoint("overflow", 5, 0, 2); !errors.Is(err, ErrInvalidHistoryOrder) {
		t.Fatalf("overflow cut err = %v, want ErrInvalidHistoryOrder", err)
	}
	if err := ValidateCompactionCheckpoint("regressed", 1, 2, 3); !errors.Is(err, ErrInvalidHistoryOrder) {
		t.Fatalf("regressed cut err = %v, want ErrInvalidHistoryOrder", err)
	}
	if err := ValidateCompactionCheckpoint("valid", 2, 1, 3); err != nil {
		t.Fatalf("valid checkpoint err = %v, want nil", err)
	}
}
