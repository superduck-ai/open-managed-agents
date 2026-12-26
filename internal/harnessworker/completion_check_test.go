package harnessworker

import (
	"context"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func completionHistory(tool string, failed bool) []cloudharness.Message {
	return []cloudharness.Message{
		cloudharness.NewUserMessage("Create a file. It must contain exactly two columns.", nil),
		cloudharness.NewAssistantMessage([]cloudharness.AssistantBlock{cloudharness.ToolCallAssistantBlock(cloudharness.ToolCall{ID: "call", Name: tool})}),
		cloudharness.ToolResult{CallID: "call", Failed: failed, Text: "untrusted result"},
		cloudharness.TextAssistantMessage("done"),
	}
}

func TestDefaultTurnStopDoesNotReviewToolResults(t *testing.T) {
	for _, tc := range []struct {
		tool   string
		failed bool
	}{{"Write", true}, {"Edit", true}, {"Bash", true}, {"Write", false}} {
		if got := completionMessages(t, &Worker{}, completionHistory(tc.tool, tc.failed)); len(got) != 0 {
			t.Errorf("unexpected continuation after %s failed=%t: %v", tc.tool, tc.failed, got[0].ID)
		}
	}
}

func TestTurnStopUsesOnlyExplicitReview(t *testing.T) {
	worker := &Worker{}
	_, err := worker.WithExtensions(testWorkerExtension{name: "explicit-review", register: func(b *cloudharness.ExtensionBuilder) error {
		b.UseTurnStopping("explicit-review", 100, func(context.Context, cloudharness.TurnStoppingInput) (cloudharness.TurnStoppingDecision, error) {
			return cloudharness.TurnStoppingDecision{ContinueMessages: []cloudharness.InjectedMessage{{ID: "custom", Message: cloudharness.UserMessage{Text: "Review the failure"}}}}, nil
		})
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := completionMessages(t, worker, completionHistory("Edit", true))
	if len(got) != 1 || got[0].ID != "custom" {
		t.Fatalf("expected only the registered hook, got %d messages", len(got))
	}
}

func completionMessages(t *testing.T, worker *Worker, history []cloudharness.Message) []cloudharness.InjectedMessage {
	t.Helper()
	var claim db.HarnessTurnClaim
	claim.Lease.Ref.UUID = "turn"
	step, err := worker.newStepExecution(t.Context(), stepParams{claim: claim})
	if err != nil {
		t.Fatal(err)
	}
	d, err := step.pipeline.CheckTurnStopping(t.Context(), cloudharness.TurnStoppingInput{History: history, FinishReason: cloudharness.FinishReasonStop, Assistant: cloudharness.TextAssistantMessage("done")})
	if err != nil {
		t.Fatal(err)
	}
	return d.ContinueMessages
}
