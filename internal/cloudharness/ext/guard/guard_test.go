package guard_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/guard"
)

func TestGuardExtensionsRejectInvalidRegistrations(t *testing.T) {
	if _, err := harness.NewExtensionBuilder().Use(guard.NewToolApprovalExtension("approval", 10, nil)).Build(); !errors.Is(err, harness.ErrInvalidExtension) {
		t.Fatalf("nil approval evaluator err = %v, want ErrInvalidExtension", err)
	}
	if _, err := harness.NewExtensionBuilder().Use(guard.NewRepeatToolReminderExtension(1, "")).Build(); !errors.Is(err, harness.ErrInvalidExtension) {
		t.Fatalf("threshold < 2 err = %v, want ErrInvalidExtension", err)
	}
	if _, err := harness.NewExtensionBuilder().Use(guard.NewTurnStoppingExtension("stop", 10, nil)).Build(); !errors.Is(err, harness.ErrInvalidExtension) {
		t.Fatalf("nil turn-stopping hook err = %v, want ErrInvalidExtension", err)
	}
}

func TestGuardExtensionsApprovalRepeatReminderAndSerialTurnStopping(t *testing.T) {
	var hookOrder []string
	pipeline, err := harness.NewExtensionBuilder().
		Tool(harness.ToolDefinition{
			Name:        "Echo",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Pool:        harness.ToolPoolBuiltin,
			Execute: func(_ context.Context, exec harness.ToolExecution) (harness.ToolResult, error) {
				return harness.ToolResult{CallID: exec.Call.ID, Text: "ok"}, nil
			},
		}).
		Use(
			guard.NewToolApprovalExtension("ask-approval", 50, func(_ context.Context, exec harness.ToolExecution) (harness.PreToolDecision, error) {
				if exec.Call.Arguments == `{"ask":true}` {
					return harness.PreToolDecision{Kind: harness.PreToolAsk, Reason: "needs confirmation"}, nil
				}
				return harness.PreToolDecision{Kind: harness.PreToolAllow}, nil
			}),
			guard.NewRepeatToolReminderExtension(2, "stop repeating"),
			guard.NewTurnStoppingExtension("goal-check", 100, func(_ context.Context, input harness.TurnStoppingInput) (harness.TurnStoppingDecision, error) {
				hookOrder = append(hookOrder, "goal-check")
				if input.Assistant.Text == "draft" {
					return harness.TurnStoppingDecision{
						ContinueMessages: []harness.InjectedMessage{{
							ID:      "cont-1",
							Message: harness.UserMessage{Text: "verify"},
						}},
					}, nil
				}
				return harness.TurnStoppingDecision{}, nil
			}),
			guard.NewTurnStoppingExtension("deliverable-check", 200, func(context.Context, harness.TurnStoppingInput) (harness.TurnStoppingDecision, error) {
				hookOrder = append(hookOrder, "deliverable-check")
				return harness.TurnStoppingDecision{}, nil
			}),
		).
		Build()
	if err != nil {
		t.Fatal(err)
	}

	step := pipeline.Tools().Snapshot()
	ask, err := pipeline.ToolPipeline().BeforeDispatch(t.Context(), harness.ToolExecution{
		ThreadID: "t1",
		Call:     harness.ToolCall{ID: "c0", Name: "Echo", Arguments: `{"ask":true}`},
		Step:     step,
	})
	if err != nil || ask.Kind != harness.PreToolAsk {
		t.Fatalf("ask decision = (%+v, %v)", ask, err)
	}

	first := pipeline.ToolPipeline().Execute(t.Context(), harness.ToolExecution{
		ThreadID: "t1",
		Call:     harness.ToolCall{ID: "c1", Name: "Echo", Arguments: `{"v":1}`},
		Step:     step,
	})
	second := pipeline.ToolPipeline().Execute(t.Context(), harness.ToolExecution{
		ThreadID: "t1",
		Call:     harness.ToolCall{ID: "c2", Name: "Echo", Arguments: `{"v":1}`},
		Step:     step,
	})
	if len(first.AdditionalContexts) != 0 || len(second.AdditionalContexts) != 1 || second.AdditionalContexts[0].Text != "stop repeating" {
		t.Fatalf("repeat reminder contexts = first:%+v second:%+v", first.AdditionalContexts, second.AdditionalContexts)
	}

	var continued []harness.InjectedMessage
	firstOutcome, err := pipeline.RunModelStep(t.Context(), harness.ModelStepInput{
		ThreadID: "t1",
		History:  []harness.Message{harness.UserMessage{Text: "go"}},
	}, harness.ModelStepHooks{
		Attempt: func(context.Context, harness.ModelRequest) (harness.ModelAttemptResult, error) {
			return harness.ModelAttemptResult{
				Completed: harness.ModelCompleted{Message: harness.AssistantMessage{Text: "draft"}},
			}, nil
		},
		OnContinue: func(_ context.Context, messages []harness.InjectedMessage) error {
			continued = slices.Clone(messages)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(hookOrder, []string{"goal-check", "deliverable-check"}) {
		t.Fatalf("serial hook order = %v", hookOrder)
	}
	if len(firstOutcome.ContinueMessages) != 1 || firstOutcome.ContinueMessages[0].ID != "cont-1" || len(continued) != 1 || continued[0].ID != "cont-1" {
		t.Fatalf("unexpected continuation messages: outcome=%+v callback=%+v", firstOutcome.ContinueMessages, continued)
	}

	secondOutcome, err := pipeline.RunModelStep(t.Context(), harness.ModelStepInput{
		ThreadID: "t1",
		History:  []harness.Message{harness.UserMessage{Text: "go"}, firstOutcome.Completed.Message, continued[0].Message},
	}, harness.ModelStepHooks{
		Attempt: func(context.Context, harness.ModelRequest) (harness.ModelAttemptResult, error) {
			return harness.ModelAttemptResult{
				Completed: harness.ModelCompleted{Message: harness.AssistantMessage{Text: "final"}},
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(secondOutcome.ContinueMessages) != 0 {
		t.Fatalf("expected second turn to stop naturally: %+v", secondOutcome)
	}
}
