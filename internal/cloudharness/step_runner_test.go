package cloudharness

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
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

func TestBuiltinExtensionsRejectInvalidConfigurationAndPreStepRejection(t *testing.T) {
	if _, err := NewExtensionBuilder().Use(NewBasePromptExtension(nil)).Build(); !errors.Is(err, ErrInvalidPromptRegistration) {
		t.Fatalf("nil base prompt err = %v, want ErrInvalidPromptRegistration", err)
	}
	if _, err := NewExtensionBuilder().Use(NewPreStepInjectorExtension("skills", 10, nil)).Build(); !errors.Is(err, ErrInvalidExtension) {
		t.Fatalf("nil injector err = %v, want ErrInvalidExtension", err)
	}
	if _, err := NewExtensionBuilder().Use(NewPreStepInjectorExtension("", 10, func(context.Context, PreStepRequest) ([]InjectedMessage, error) {
		return nil, nil
	})).Build(); !errors.Is(err, ErrInvalidExtension) {
		t.Fatalf("empty injector name err = %v, want ErrInvalidExtension", err)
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
	fixedTime := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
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
		Use(
			NewBasePromptExtension(func(context.Context, PromptAssembleInput) (string, error) {
				return "Standalone harness base prompt.", nil
			}),
			NewTimeContextExtension(func() time.Time { return fixedTime }, nil),
			NewPreStepInjectorExtension("context-injector", 100, func(context.Context, PreStepRequest) ([]InjectedMessage, error) {
				return []InjectedMessage{{
					ID:      "inj-1",
					Message: UserMessage{Text: "injected catalog"},
				}}, nil
			}),
			NewAutoCompactionExtension(),
		).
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
	persisted, _, _, err := store.LoadHistoryWithAncestors(t.Context(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if len(persisted) != 3 {
		t.Fatalf("persisted history len = %d, want 3 (user + injected + assistant)", len(persisted))
	}
}
