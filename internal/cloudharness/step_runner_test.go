package cloudharness

import (
	"context"
	"errors"
	"strings"
	"testing"
)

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
	pipeline, err := NewExtensionBuilder().
		UsePreStep("reject", 10, func(context.Context, PreStepRequest, PreStepNext) (PreStepDecision, error) {
			return PreStepDecision{Reject: true, RejectReason: "policy denied"}, nil
		}).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	_, err = pipeline.RunModelStep(t.Context(), ModelStepInput{
		ThreadID: "t1",
		Inputs: []StepInput{{
			Message: InputMessage{GroupID: "t1", Content: UserMessage{Text: "hello"}},
			DedupID: "u1",
		}},
		History: []Message{UserMessage{Text: "hello"}},
	}, ModelStepHooks{
		Attempt: func(context.Context, ModelRequest) (ModelAttemptResult, error) {
			called = true
			return ModelAttemptResult{Completed: ModelCompleted{Message: TextAssistantMessage("unexpected")}}, nil
		},
	})
	if !errors.Is(err, ErrStepRejected) || called {
		t.Fatalf("rejected step err=%v called=%t, want ErrStepRejected and called=false", err, called)
	}
	var rejected *StepRejectedError
	if !errors.As(err, &rejected) || rejected.Reason != "policy denied" {
		t.Fatalf("rejected error = %#v, want StepRejectedError with reason %q", err, "policy denied")
	}
}

func TestStepPipelineRunsFullLifecycleWithoutHostDependencies(t *testing.T) {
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

	var requests []ModelRequest
	var committed ModelStepCommit
	outcome, err := pipeline.RunModelStep(t.Context(), ModelStepInput{
		ThreadID: "t1",
		Inputs: []StepInput{{
			Message: InputMessage{GroupID: "t1", Content: UserMessage{Text: "run task"}},
			DedupID: "u1",
		}},
		History: []Message{UserMessage{Text: "run task"}},
	}, ModelStepHooks{
		Attempt: func(_ context.Context, req ModelRequest) (ModelAttemptResult, error) {
			attempt := len(requests)
			requests = append(requests, req)
			if attempt == 0 {
				return ModelAttemptResult{}, errors.New("context overflow")
			}
			return ModelAttemptResult{
				Completed: ModelCompleted{
					Message:       TextAssistantMessage("done"),
					Usage:         &Usage{InputTokens: 82_000, OutputTokens: 2_000},
					ContextWindow: 100_000,
				},
			}, nil
		},
		Commit: func(_ context.Context, commit ModelStepCommit) error {
			committed = commit
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !outcome.PostModel.RequestCompaction || outcome.PostModel.PreCompactionTokens != 84_000 {
		t.Fatalf("unexpected post-model decision = %+v", outcome.PostModel)
	}
	if len(requests) != 2 {
		t.Fatalf("model attempts = %d, want 2", len(requests))
	}
	firstReq := requests[0]
	if firstReq.Prompt.System != "Standalone harness base prompt." || firstReq.Prompt.RuntimeReminder != "2026-12-08T12:00:00Z" {
		t.Fatalf("unexpected assembled prompt: %+v", firstReq.Prompt)
	}
	if len(firstReq.History) != 2 || !strings.Contains(firstReq.History[1].(UserMessage).Text, "injected catalog") {
		t.Fatalf("first attempt history = %+v", firstReq.History)
	}
	if len(requests[1].History) != 1 {
		t.Fatalf("retried attempt history len = %d, want 1", len(requests[1].History))
	}
	if len(committed.Injected) != 1 || len(committed.Transition.Messages) != 1 {
		t.Fatalf("committed = %+v, want 1 injected and 1 assistant message", committed)
	}
}

func TestStepRunnerPropagatesMaxTokensFinishReasonWithoutToolDispatch(t *testing.T) {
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

	var committed ModelStepCommit
	outcome, err := pipeline.RunModelStep(t.Context(), ModelStepInput{
		ThreadID: "t1",
		Inputs: []StepInput{{
			Message: InputMessage{GroupID: "t1", Content: UserMessage{Text: "write long text"}},
			DedupID: "u1",
		}},
		History: []Message{UserMessage{Text: "write long text"}},
	}, ModelStepHooks{
		Attempt: func(context.Context, ModelRequest) (ModelAttemptResult, error) {
			return ModelAttemptResult{
				Completed: ModelCompleted{
					Message: NewAssistantMessage([]AssistantBlock{TextAssistantBlock("truncated answer"), ToolCallAssistantBlock(ToolCall{ID: "call-1",
						Name: "read", Arguments: "{}"})}),

					FinishReason: FinishReasonMaxTokens,
				},
			}, nil
		},
		Commit: func(_ context.Context, commit ModelStepCommit) error {
			committed = commit
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Completed.FinishReason != FinishReasonMaxTokens || outcome.Transition.Pending != nil {
		t.Fatalf("outcome = %+v, want FinishReasonMaxTokens with nil pending", outcome)
	}
	if seenStopping.FinishReason != FinishReasonMaxTokens || len(seenStopping.Assistant.ToolCalls()) != 0 || seenStopping.Assistant.TextContent("\n") != "truncated answer" {
		t.Fatalf("turn stopping input = %+v, want max_tokens with stripped calls", seenStopping)
	}
	if len(committed.Transition.Messages) != 1 {
		t.Fatalf("committed messages len = %d, want 1", len(committed.Transition.Messages))
	}
	assistant, ok := committed.Transition.Messages[0].(AssistantMessage)
	if !ok || assistant.TextContent("\n") != "truncated answer" || len(assistant.ToolCalls()) != 0 {
		t.Fatalf("committed assistant = %#v, want text-only truncated answer", committed.Transition.Messages[0])
	}
}

func TestStepPipelineRefreshesContextAndReprojectsHistoryOnRetry(t *testing.T) {
	ctxVersion := "v1"
	projectCalls := 0
	var retrySawAttempt int
	pipeline, err := NewExtensionBuilder().
		PromptSection(PromptSection{
			Name:   "base",
			Order:  10,
			Render: func(context.Context, PromptAssembleInput) (string, error) { return "Base prompt.", nil },
		}).
		PromptContext(PromptContext{
			Name:     "dynamic",
			Order:    10,
			Required: true,
			Render:   func(context.Context, PromptAssembleInput) (string, error) { return "ctx=" + ctxVersion, nil },
		}).
		UseRetryContext("retry-inject", 10, func(_ context.Context, req RetryContextRequest, next RetryContextNext) (RetryContextDecision, error) {
			retrySawAttempt = req.Attempt
			decision, err := next(t.Context(), req)
			if err != nil {
				return RetryContextDecision{}, err
			}
			decision.InjectedMessages = append(decision.InjectedMessages, InjectedMessage{
				ID:      "retry-ctx-1",
				Message: UserMessage{Text: "refreshed:" + decision.Prompt.RuntimeReminder},
			})
			return decision, nil
		}).
		UseHistoryProjector("tag-projected", 10, func(_ context.Context, _ HistoryProjectionInput, history []Message) ([]Message, error) {
			projectCalls++
			out := make([]Message, len(history))
			for i, msg := range history {
				if user, ok := msg.(UserMessage); ok {
					user.Text = "[proj]" + user.Text
					out[i] = user
					continue
				}
				out[i] = msg
			}
			return out, nil
		}).
		UseModelError("compact-retry", 10, func(_ context.Context, req ModelErrorRequest, _ ModelErrorNext) (ModelErrorDecision, error) {
			ctxVersion = "v2"
			return ModelErrorDecision{
				Action:  ModelErrorRetry,
				History: []Message{UserMessage{Text: "checkpoint"}, UserMessage{Text: "latest"}},
				Prompt:  req.Prompt,
			}, nil
		}).
		Build()
	if err != nil {
		t.Fatal(err)
	}

	var attempts []ModelRequest
	var committed ModelStepCommit
	var onInjected []InjectedMessage
	_, err = pipeline.RunModelStep(t.Context(), ModelStepInput{
		ThreadID: "t-retry",
		ModelID:  "model-a",
		History:  []Message{UserMessage{Text: "initial"}},
	}, ModelStepHooks{
		OnInjected: func(_ context.Context, item InjectedMessage) error {
			onInjected = append(onInjected, item)
			return nil
		},
		Attempt: func(_ context.Context, req ModelRequest) (ModelAttemptResult, error) {
			attempts = append(attempts, req)
			if len(attempts) == 1 {
				return ModelAttemptResult{}, errors.New("context overflow")
			}
			return ModelAttemptResult{Completed: ModelCompleted{Message: TextAssistantMessage("ok")}}, nil
		},
		Commit: func(_ context.Context, commit ModelStepCommit) error {
			committed = commit
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 2 || retrySawAttempt != 1 || projectCalls != 2 {
		t.Fatalf("attempts=%d retrySawAttempt=%d projectCalls=%d, want 2/1/2", len(attempts), retrySawAttempt, projectCalls)
	}
	if attempts[1].Prompt.RuntimeReminder != "ctx=v2" {
		t.Fatalf("retry runtime reminder = %q, want ctx=v2", attempts[1].Prompt.RuntimeReminder)
	}
	if len(attempts[1].History) != 3 {
		t.Fatalf("retry history len = %d, want 3: %#v", len(attempts[1].History), attempts[1].History)
	}
	wantTexts := []string{"[proj]checkpoint", "[proj]latest", "[proj]refreshed:ctx=v2"}
	for i, want := range wantTexts {
		user, ok := attempts[1].History[i].(UserMessage)
		if !ok || user.Text != want {
			t.Fatalf("retry history[%d] = %#v, want %q", i, attempts[1].History[i], want)
		}
	}
	if len(onInjected) != 1 || len(committed.Injected) != 1 || committed.Injected[0].ID != "retry-ctx-1" {
		t.Fatalf("injected mismatch: onInjected=%+v committed=%+v", onInjected, committed.Injected)
	}
}
