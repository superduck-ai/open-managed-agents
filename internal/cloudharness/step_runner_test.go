package cloudharness

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type fakePromptModel struct {
	requests []ModelRequest
	handler  func(attempt int, req ModelRequest) (ModelCompleted, error)
}

func (m *fakePromptModel) Complete(ctx context.Context, history []Message) (ModelCompleted, error) {
	return m.CompletePrompt(ctx, ModelRequest{History: history})
}

func (m *fakePromptModel) CompletePrompt(_ context.Context, req ModelRequest) (ModelCompleted, error) {
	attempt := len(m.requests)
	m.requests = append(m.requests, req)
	return m.handler(attempt, req)
}

func TestStepRunnerRejectsPreStepAndPropagatesHookErrors(t *testing.T) {
	if _, err := NewExtensionBuilder().UseHistoryProjector("", 10, func(_ context.Context, _ HistoryProjectionInput, h []Message) ([]Message, error) {
		return h, nil
	}).Build(); !errors.Is(err, ErrInvalidExtension) {
		t.Fatalf("empty projector name err = %v, want ErrInvalidExtension", err)
	}
	if _, err := NewExtensionBuilder().UseTurnStopping("", 10, func(context.Context, TurnStoppingInput) (TurnStoppingDecision, error) {
		return TurnStoppingDecision{}, nil
	}).Build(); !errors.Is(err, ErrInvalidExtension) {
		t.Fatalf("empty turn-stopping name err = %v, want ErrInvalidExtension", err)
	}

	called := false
	model := &fakePromptModel{
		handler: func(int, ModelRequest) (ModelCompleted, error) {
			called = true
			return ModelCompleted{Message: AssistantMessage{Text: "unexpected"}}, nil
		},
	}
	pipeline, err := NewExtensionBuilder().
		UsePreStep("reject", 10, func(context.Context, PreStepRequest, PreStepNext) (PreStepDecision, error) {
			return PreStepDecision{Reject: true, RejectReason: "policy denied"}, nil
		}).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	system := NewAgentSystem(NewMemoryStore(), model, nil, nil).WithStepPipeline(pipeline)
	_, err = system.Step(t.Context(), []StepInput{{
		Message: InputMessage{GroupID: "t1", Content: UserMessage{Text: "hello"}},
		DedupID: "u1",
	}}, nil, nil)
	if !errors.Is(err, ErrStepRejected) || called {
		t.Fatalf("rejected step err=%v called=%t, want ErrStepRejected and called=false", err, called)
	}
}

func TestStandaloneAgentSystemRunsFullStepPipelineWithoutHostDependencies(t *testing.T) {
	model := &fakePromptModel{
		handler: func(attempt int, req ModelRequest) (ModelCompleted, error) {
			if attempt == 0 {
				return ModelCompleted{}, errors.New("context overflow")
			}
			return ModelCompleted{
				Message:       AssistantMessage{Text: "done"},
				Usage:         &Usage{InputTokens: 82_000, OutputTokens: 2_000},
				ContextWindow: 100_000,
			}, nil
		},
	}
	pipeline, err := NewExtensionBuilder().
		PromptSection(PromptSection{
			Name:  "system:base",
			Order: 100,
			Render: func(context.Context, PromptAssembleInput) (string, error) {
				return "Standalone harness base prompt.", nil
			},
		}).
		PromptContext(PromptContext{
			Name:  "context:time",
			Order: 100,
			Render: func(context.Context, PromptAssembleInput) (string, error) {
				return "2026-12-08T12:00:00Z", nil
			},
		}).
		UsePreStep("inject", 100, func(ctx context.Context, req PreStepRequest, next PreStepNext) (PreStepDecision, error) {
			decision, err := next(ctx, req)
			if err != nil {
				return decision, err
			}
			decision.InjectedMessages = append(decision.InjectedMessages, InjectedMessage{
				ID:      "inj-1",
				Message: UserMessage{Text: "injected catalog"},
			})
			return decision, nil
		}).
		UsePostModel("auto-compact", 100, func(ctx context.Context, req PostModelRequest, next PostModelNext) (PostModelDecision, error) {
			decision, err := next(ctx, req)
			if err != nil {
				return decision, err
			}
			used := StepContextTokens(req.Usage, req.EstimatedInput, req.EstimatedOutput)
			if ShouldAutoCompact(req.ContextWindow, used) {
				decision.RequestCompaction = true
				decision.PreCompactionTokens = used
			}
			return decision, nil
		}).
		UseModelError("recover-overflow", 100, func(ctx context.Context, req ModelErrorRequest, next ModelErrorNext) (ModelErrorDecision, error) {
			if req.Attempt == 0 {
				return ModelErrorDecision{
					Action:  ModelErrorRetry,
					History: req.History[len(req.History)-1:],
					Prompt:  req.Prompt,
				}, nil
			}
			return next(ctx, req)
		}).
		Build()
	if err != nil {
		t.Fatal(err)
	}

	store := NewMemoryStore()
	system := NewAgentSystem(store, model, nil, nil).WithStepPipeline(pipeline)
	outcomes, err := system.Step(t.Context(), []StepInput{{
		Message: InputMessage{GroupID: "t1", Content: UserMessage{Text: "run task"}},
		DedupID: "u1",
	}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(outcomes) != 1 {
		t.Fatalf("outcomes len = %d, want 1", len(outcomes))
	}
	completed, ok := outcomes[0].Outcome.(Completed)
	if !ok || !completed.RequestCompaction || completed.PreCompactionTokens != 84_000 {
		t.Fatalf("unexpected outcome = %+v", outcomes[0].Outcome)
	}
	if len(model.requests) != 2 {
		t.Fatalf("model attempts = %d, want 2", len(model.requests))
	}
	firstReq := model.requests[0]
	if firstReq.Prompt.System != "Standalone harness base prompt." || firstReq.Prompt.RuntimeReminder != "2026-12-08T12:00:00Z" {
		t.Fatalf("unexpected assembled prompt: %+v", firstReq.Prompt)
	}
	if len(firstReq.History) != 2 || !strings.Contains(firstReq.History[1].(UserMessage).Text, "injected catalog") {
		t.Fatalf("first attempt history = %+v", firstReq.History)
	}
	if len(model.requests[1].History) != 1 {
		t.Fatalf("retried attempt history len = %d, want 1", len(model.requests[1].History))
	}
	persisted, _, err := store.LoadHistory(t.Context(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if len(persisted) != 3 {
		t.Fatalf("persisted history len = %d, want 3 (user + injected + assistant)", len(persisted))
	}
}

func TestStepRunnerPropagatesMaxTokensFinishReasonWithoutToolDispatch(t *testing.T) {
	model := &fakePromptModel{
		handler: func(int, ModelRequest) (ModelCompleted, error) {
			return ModelCompleted{
				Message: AssistantMessage{
					Text:  "truncated answer",
					Calls: []ToolCall{{ID: "call-1", Name: "read", Arguments: "{}"}},
				},
				FinishReason: FinishReasonMaxTokens,
			}, nil
		},
	}
	var seenStopping TurnStoppingInput
	pipeline, err := NewExtensionBuilder().
		UseTurnStopping("inspect", 10, func(_ context.Context, input TurnStoppingInput) (TurnStoppingDecision, error) {
			seenStopping = input
			return TurnStoppingDecision{}, nil
		}).
		Build()
	if err != nil {
		t.Fatal(err)
	}

	store := NewMemoryStore()
	system := NewAgentSystem(store, model, nil, nil).WithStepPipeline(pipeline)
	outcomes, err := system.Step(t.Context(), []StepInput{{
		Message: InputMessage{GroupID: "t1", Content: UserMessage{Text: "write long text"}},
		DedupID: "u1",
	}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	completed, ok := outcomes[0].Outcome.(Completed)
	if !ok || completed.FinishReason != FinishReasonMaxTokens {
		t.Fatalf("outcome = %+v, want Completed with FinishReasonMaxTokens", outcomes[0].Outcome)
	}
	if seenStopping.FinishReason != FinishReasonMaxTokens || len(seenStopping.Assistant.Calls) != 0 || seenStopping.Assistant.Text != "truncated answer" {
		t.Fatalf("turn stopping input = %+v, want max_tokens with stripped calls", seenStopping)
	}
	persisted, _, err := store.LoadHistory(t.Context(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if len(persisted) != 2 {
		t.Fatalf("persisted history len = %d, want 2", len(persisted))
	}
	assistant, ok := persisted[1].(AssistantMessage)
	if !ok || assistant.Text != "truncated answer" || len(assistant.Calls) != 0 {
		t.Fatalf("persisted assistant = %#v, want text-only truncated answer", persisted[1])
	}
}
