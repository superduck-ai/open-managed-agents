package cloudharness

import (
	"context"
	"errors"
	"slices"
	"testing"
)

type funcExtension struct {
	name     string
	register func(b *ExtensionBuilder) error
}

func (f funcExtension) Name() string {
	return f.name
}

func (f funcExtension) Register(b *ExtensionBuilder) error {
	if f.register == nil {
		return nil
	}
	return f.register(b)
}

func TestExtensionBuilderRejectsInvalidRegistrations(t *testing.T) {
	if _, err := NewExtensionBuilder().Use(nil).Build(); !errors.Is(err, ErrInvalidExtension) {
		t.Fatalf("nil extension err = %v, want ErrInvalidExtension", err)
	}
	if _, err := NewExtensionBuilder().Use(funcExtension{name: ""}).Build(); !errors.Is(err, ErrInvalidExtension) {
		t.Fatalf("empty extension name err = %v, want ErrInvalidExtension", err)
	}
	if _, err := NewExtensionBuilder().Use(funcExtension{name: "dup"}, funcExtension{name: "dup"}).Build(); !errors.Is(err, ErrInvalidExtension) {
		t.Fatalf("duplicate extension err = %v, want ErrInvalidExtension", err)
	}
	if _, err := NewExtensionBuilder().UsePreStep("", 1, func(ctx context.Context, req PreStepRequest, next PreStepNext) (PreStepDecision, error) {
		return next(ctx, req)
	}).Build(); !errors.Is(err, ErrInvalidExtension) {
		t.Fatalf("empty pre-step name err = %v, want ErrInvalidExtension", err)
	}
	if _, err := NewExtensionBuilder().UsePreStep("bad", 1, nil).Build(); !errors.Is(err, ErrInvalidExtension) {
		t.Fatalf("nil pre-step handler err = %v, want ErrInvalidExtension", err)
	}
	if _, err := NewExtensionBuilder().UsePostModel("bad", 1, nil).Build(); !errors.Is(err, ErrInvalidExtension) {
		t.Fatalf("nil post-model handler err = %v, want ErrInvalidExtension", err)
	}
	if _, err := NewExtensionBuilder().UseModelError("bad", 1, nil).Build(); !errors.Is(err, ErrInvalidExtension) {
		t.Fatalf("nil model-error handler err = %v, want ErrInvalidExtension", err)
	}
	regErr := errors.New("register failed")
	if _, err := NewExtensionBuilder().Use(funcExtension{name: "broken", register: func(*ExtensionBuilder) error { return regErr }}).Build(); !errors.Is(err, regErr) {
		t.Fatalf("register error = %v, want %v", err, regErr)
	}
}

func TestStepPipelinePreStepWaterfallAndRejection(t *testing.T) {
	var order []string
	pipeline, err := NewExtensionBuilder().
		Use(funcExtension{
			name: "ext-b",
			register: func(b *ExtensionBuilder) error {
				b.UsePreStep("second", 200, func(ctx context.Context, req PreStepRequest, next PreStepNext) (PreStepDecision, error) {
					order = append(order, "second")
					decision, err := next(ctx, req)
					if err != nil {
						return decision, err
					}
					decision.InjectedMessages = append([]InjectedMessage{{ID: "m2", Message: UserMessage{Text: "two"}}}, decision.InjectedMessages...)
					return decision, nil
				})
				return nil
			},
		}).
		Use(funcExtension{
			name: "ext-a",
			register: func(b *ExtensionBuilder) error {
				b.UsePreStep("first", 100, func(ctx context.Context, req PreStepRequest, next PreStepNext) (PreStepDecision, error) {
					order = append(order, "first")
					req.Prompt.System += "\nrewritten"
					decision, err := next(ctx, req)
					if err != nil {
						return decision, err
					}
					decision.InjectedMessages = append([]InjectedMessage{{ID: "m1", Message: UserMessage{Text: "one"}}}, decision.InjectedMessages...)
					return decision, nil
				})
				return nil
			},
		}).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(pipeline.ExtensionNames(), []string{"ext-b", "ext-a"}) {
		t.Fatalf("extension names = %v", pipeline.ExtensionNames())
	}
	decision, err := pipeline.RunPreStep(t.Context(), PreStepRequest{
		ThreadID: "t1",
		Prompt:   AssembledPrompt{System: "base"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(order, []string{"first", "second"}) {
		t.Fatalf("execution order = %v, want [first second]", order)
	}
	if decision.Reject || decision.Prompt.System != "base\nrewritten" || len(decision.InjectedMessages) != 2 ||
		decision.InjectedMessages[0].ID != "m1" || decision.InjectedMessages[1].ID != "m2" {
		t.Fatalf("unexpected pre-step decision: %+v", decision)
	}

	calledDownstream := false
	rejecting, err := NewExtensionBuilder().
		UsePreStep("guard", 10, func(context.Context, PreStepRequest, PreStepNext) (PreStepDecision, error) {
			return PreStepDecision{Reject: true, RejectReason: "blocked"}, nil
		}).
		UsePreStep("after", 20, func(ctx context.Context, req PreStepRequest, next PreStepNext) (PreStepDecision, error) {
			calledDownstream = true
			return next(ctx, req)
		}).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	rejected, err := rejecting.RunPreStep(t.Context(), PreStepRequest{})
	if err != nil || !rejected.Reject || rejected.RejectReason != "blocked" || calledDownstream {
		t.Fatalf("unexpected reject result: decision=%+v err=%v calledDownstream=%t", rejected, err, calledDownstream)
	}
}

func TestStepPipelinePostModelAndModelErrorRecovery(t *testing.T) {
	pipeline, err := NewExtensionBuilder().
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
		UseModelError("overflow-retry", 100, func(ctx context.Context, req ModelErrorRequest, next ModelErrorNext) (ModelErrorDecision, error) {
			if req.ErrorType == "context_overflow" && req.Attempt == 0 {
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

	post, err := pipeline.RunPostModel(t.Context(), PostModelRequest{
		ContextWindow: 100_000,
		Usage:         &Usage{InputTokens: 78_000, OutputTokens: 2_000},
	})
	if err != nil || !post.RequestCompaction || post.PreCompactionTokens != 80_000 {
		t.Fatalf("post-model auto-compaction = %+v, err=%v", post, err)
	}

	retryDecision, err := pipeline.RunModelError(t.Context(), ModelErrorRequest{
		Attempt:   0,
		Error:     errors.New("too long"),
		ErrorType: "context_overflow",
		History:   []Message{UserMessage{Text: "old"}, UserMessage{Text: "recent"}},
	})
	if err != nil || retryDecision.Action != ModelErrorRetry || len(retryDecision.History) != 1 {
		t.Fatalf("retry decision = %+v, err=%v", retryDecision, err)
	}

	origErr := errors.New("upstream 500")
	propDecision, err := pipeline.RunModelError(t.Context(), ModelErrorRequest{
		Attempt:   1,
		Error:     origErr,
		ErrorType: "http_error",
	})
	if err != nil || propDecision.Action != ModelErrorPropagate || !errors.Is(propDecision.Err, origErr) {
		t.Fatalf("propagate decision = %+v, err=%v", propDecision, err)
	}
}
