package fantasy

import (
	"context"
	"testing"

	fantasysdk "charm.land/fantasy"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

type captureCallModel struct {
	fantasysdk.LanguageModel
	lastCall fantasysdk.Call
}

func (m *captureCallModel) Generate(_ context.Context, call fantasysdk.Call) (*fantasysdk.Response, error) {
	m.lastCall = call
	return &fantasysdk.Response{}, nil
}

func (m *captureCallModel) Stream(_ context.Context, call fantasysdk.Call) (fantasysdk.StreamResponse, error) {
	m.lastCall = call
	return func(yield func(fantasysdk.StreamPart) bool) {
		if !yield(fantasysdk.StreamPart{Type: fantasysdk.StreamPartTypeTextDelta, Delta: "summary"}) {
			return
		}
		yield(fantasysdk.StreamPart{
			Type:         fantasysdk.StreamPartTypeFinish,
			FinishReason: fantasysdk.FinishReasonStop,
		})
	}, nil
}

func (m *captureCallModel) Provider() string { return "anthropic" }
func (m *captureCallModel) Model() string    { return "claude-test" }

func TestFantasyModelDisableToolCallsSetsToolChoiceNone(t *testing.T) {
	tools, err := ProjectTools([]harness.ToolSchema{{Name: "bash", Description: "run"}})
	if err != nil {
		t.Fatalf("ProjectTools failed: %v", err)
	}

	captureAuto := &captureCallModel{}
	if _, err := NewModel(captureAuto, tools).Complete(context.Background(), []harness.Message{
		harness.UserMessage{Text: "hello"},
	}); err != nil {
		t.Fatalf("Complete(auto) failed: %v", err)
	}
	if captureAuto.lastCall.ToolChoice == nil || *captureAuto.lastCall.ToolChoice != fantasysdk.ToolChoiceAuto {
		t.Fatalf("default ToolChoice = %v, want auto", captureAuto.lastCall.ToolChoice)
	}

	captureNone := &captureCallModel{}
	if _, err := NewModel(captureNone, tools).WithDisableToolCalls(true).Complete(context.Background(), []harness.Message{
		harness.UserMessage{Text: "summarize"},
	}); err != nil {
		t.Fatalf("Complete(none) failed: %v", err)
	}
	if captureNone.lastCall.ToolChoice == nil || *captureNone.lastCall.ToolChoice != fantasysdk.ToolChoiceNone {
		t.Fatalf("DisableToolCalls ToolChoice = %v, want none", captureNone.lastCall.ToolChoice)
	}
	if len(captureNone.lastCall.Tools) != 1 {
		t.Fatalf("expected tools preserved for prompt cache, got %d", len(captureNone.lastCall.Tools))
	}
}
