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

type fakeModel struct {
	attempts int
	handler  func(attempt int, history []harness.Message) (harness.ModelCompleted, error)
}

func (m *fakeModel) Complete(_ context.Context, history []harness.Message) (harness.ModelCompleted, error) {
	attempt := m.attempts
	m.attempts++
	return m.handler(attempt, history)
}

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

	model := &fakeModel{
		handler: func(attempt int, _ []harness.Message) (harness.ModelCompleted, error) {
			if attempt == 0 {
				return harness.ModelCompleted{Message: harness.AssistantMessage{Text: "draft"}}, nil
			}
			return harness.ModelCompleted{Message: harness.AssistantMessage{Text: "final"}}, nil
		},
	}
	queue := &harness.MemoryInputQueue{}
	system := harness.NewAgentSystem(harness.NewMemoryStore(), model, nil, queue).WithStepPipeline(pipeline)
	outcomes, err := system.Step(t.Context(), []harness.StepInput{{
		Message: harness.InputMessage{GroupID: "t1", Content: harness.UserMessage{Text: "go"}},
		DedupID: "u1",
	}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(hookOrder, []string{"goal-check", "deliverable-check"}) {
		t.Fatalf("serial hook order = %v", hookOrder)
	}
	completed := outcomes[0].Outcome.(harness.Completed)
	if len(completed.ContinueMessages) != 1 || completed.ContinueMessages[0].ID != "cont-1" {
		t.Fatalf("unexpected continuation messages: %+v", completed.ContinueMessages)
	}
	var secondOutcomes []harness.ThreadStepOutcome
	if err := queue.DeliverPending(t.Context(), 5, func(ctx context.Context, batch []harness.StepInput) error {
		var stepErr error
		secondOutcomes, stepErr = system.Step(ctx, batch, nil, nil)
		return stepErr
	}); err != nil {
		t.Fatal(err)
	}
	if len(secondOutcomes[0].Outcome.(harness.Completed).ContinueMessages) != 0 {
		t.Fatalf("expected second turn to stop naturally: %+v", secondOutcomes[0].Outcome)
	}
}
