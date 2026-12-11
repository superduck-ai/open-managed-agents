package retry_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	compactionbasic "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/basic"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/imageoffload"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm/retry"
)

func TestRetryExtensionNormalModeBudgetAndReset(t *testing.T) {
	var scheduled []retry.RetryEvent
	var started []retry.RetryEvent
	var sleepDelays []time.Duration

	policy := llm.RetryPolicy{
		Mode:           llm.RetryModeNormal,
		MaxRetries:     2,
		RetryableCodes: []llm.Code{llm.CodeRateLimit, llm.CodeServer},
		InitialDelay:   100 * time.Millisecond,
		MaxDelay:       500 * time.Millisecond,
		JitterRatio:    0,
	}
	ext, err := retry.New(retry.Options{
		Policy: &policy,
		Sleep: func(_ context.Context, d time.Duration) error {
			sleepDelays = append(sleepDelays, d)
			return nil
		},
		OnRetryScheduled: func(_ context.Context, event retry.RetryEvent) {
			scheduled = append(scheduled, event)
		},
		OnRetryStarted: func(_ context.Context, event retry.RetryEvent) {
			started = append(started, event)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pipeline, err := harness.NewExtensionBuilder().Use(ext).Build()
	if err != nil {
		t.Fatal(err)
	}

	attempt := 0
	outcome, err := pipeline.ExecuteModel(t.Context(), harness.ModelExecutionInput{
		ThreadID: "t1",
		Provider: "anthropic",
		ModelID:  "claude",
		History:  []harness.Message{harness.UserMessage{Text: "hi"}},
	}, func(_ context.Context, _ harness.ModelRequest) (harness.ModelAttemptResult, error) {
		attempt++
		switch attempt {
		case 1:
			return harness.ModelAttemptResult{}, llm.FromFailure(llm.Failure{
				Code:       llm.CodeRateLimit,
				Message:    "rate limited",
				Status:     429,
				RetryAfter: 250 * time.Millisecond,
			}, nil)
		case 2:
			return harness.ModelAttemptResult{}, llm.NewError(llm.CodeServer, "502", nil)
		default:
			return harness.ModelAttemptResult{
				Completed: harness.ModelCompleted{Message: harness.AssistantMessage{Text: "recovered"}},
			}, nil
		}
	})
	if err != nil {
		t.Fatalf("ExecuteModel failed: %v", err)
	}
	if outcome.Attempts != 3 || outcome.Completed.Message.Text != "recovered" {
		t.Fatalf("unexpected outcome: %+v", outcome)
	}
	if !slices.Equal(sleepDelays, []time.Duration{250 * time.Millisecond, 200 * time.Millisecond}) {
		t.Fatalf("sleep delays = %v, want [250ms 200ms]", sleepDelays)
	}
	if len(scheduled) != 2 || len(started) != 2 || scheduled[0].Retry != 1 || scheduled[1].Retry != 2 {
		t.Fatalf("events mismatch scheduled=%+v started=%+v", scheduled, started)
	}

	attempt = 0
	_, err = pipeline.ExecuteModel(t.Context(), harness.ModelExecutionInput{
		ThreadID: "t1",
		Provider: "anthropic",
		ModelID:  "claude",
		History:  []harness.Message{harness.UserMessage{Text: "again"}},
	}, func(_ context.Context, _ harness.ModelRequest) (harness.ModelAttemptResult, error) {
		attempt++
		return harness.ModelAttemptResult{}, llm.NewError(llm.CodeServer, "still failing", nil)
	})
	if llm.CodeOf(err) != llm.CodeServer || attempt != 3 {
		t.Fatalf("exhausted budget attempt=%d err=%v, want 3 and CodeServer", attempt, err)
	}
}

func TestRetryExtensionGuardsStreamedAbortedAndIneligibleCodes(t *testing.T) {
	policy := llm.RetryPolicy{
		Mode:           llm.RetryModeNormal,
		MaxRetries:     3,
		RetryableCodes: []llm.Code{llm.CodeServer},
		InitialDelay:   10 * time.Millisecond,
		MaxDelay:       50 * time.Millisecond,
	}
	ext, err := retry.New(retry.Options{
		Policy: &policy,
		Sleep:  func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	pipeline, err := harness.NewExtensionBuilder().Use(ext).Build()
	if err != nil {
		t.Fatal(err)
	}

	d, err := pipeline.RunModelError(t.Context(), harness.ModelErrorRequest{
		ThreadID: "t1",
		Attempt:  0,
		Streamed: true,
		Error:    llm.NewError(llm.CodeServer, "mid-stream fail", nil),
	})
	if err != nil || d.Action != harness.ModelErrorPropagate {
		t.Fatalf("streamed request should not retry: %+v, err=%v", d, err)
	}

	d, err = pipeline.RunModelError(t.Context(), harness.ModelErrorRequest{
		ThreadID: "t1",
		Attempt:  0,
		Error:    llm.NewError(llm.CodeAuth, "bad key", nil),
	})
	if err != nil || d.Action != harness.ModelErrorPropagate {
		t.Fatalf("ineligible code should not retry: %+v, err=%v", d, err)
	}

	d, err = pipeline.RunModelError(t.Context(), harness.ModelErrorRequest{
		ThreadID: "t1",
		Attempt:  0,
		Error:    llm.NewError(llm.CodeAborted, "aborted", nil),
	})
	if err != nil || d.Action != harness.ModelErrorPropagate {
		t.Fatalf("aborted code should not retry: %+v, err=%v", d, err)
	}
}

func TestRetryExtensionCancelDuringSleepAndAllowStreamed(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	policy := llm.RetryPolicy{
		Mode:           llm.RetryModeNormal,
		MaxRetries:     3,
		RetryableCodes: []llm.Code{llm.CodeServer},
		InitialDelay:   time.Second,
		MaxDelay:       time.Second,
	}
	ext, err := retry.New(retry.Options{
		Policy:        &policy,
		AllowStreamed: true,
		Sleep: func(sleepCtx context.Context, _ time.Duration) error {
			cancel()
			return sleepCtx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pipeline, err := harness.NewExtensionBuilder().Use(ext).Build()
	if err != nil {
		t.Fatal(err)
	}
	d, err := pipeline.RunModelError(ctx, harness.ModelErrorRequest{
		ThreadID: "t1",
		Attempt:  0,
		Streamed: true,
		Error:    llm.NewError(llm.CodeServer, "fail", nil),
	})
	if err != nil || d.Action != harness.ModelErrorPropagate || !errors.Is(d.Err, context.Canceled) {
		t.Fatalf("cancelled sleep = %+v, err=%v", d, err)
	}
}

func TestRetryExtensionAlwaysModeDelegatesDownstreamFirstAndComposesWithRecovery(t *testing.T) {
	always := llm.RetryPolicy{
		Mode:         llm.RetryModeAlways,
		InitialDelay: time.Millisecond,
		MaxDelay:     5 * time.Millisecond,
	}
	var retryCount int
	retryExt, err := retry.New(retry.Options{
		Priority: 10,
		Policy:   &always,
		Sleep:    func(context.Context, time.Duration) error { return nil },
		OnRetryStarted: func(context.Context, retry.RetryEvent) {
			retryCount++
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	offloadExt := imageoffload.NewEngine(imageoffload.EngineOptions{Priority: 50})
	auto := true
	retainTokens := 1
	headroomTokens := 10
	compactExt, err := compactionbasic.NewEngine(compactionbasic.Options{
		Priority: 200,
		Config: compactionbasic.Config{
			Auto: &auto,
			PolicyConfig: compactionbasic.PolicyConfig{
				RetainTokens:   &retainTokens,
				HeadroomTokens: &headroomTokens,
			},
		},
		Summarizer: compactionbasic.SummarizerFunc(func(_ context.Context, input compactionbasic.SummarizationInput) (compactionbasic.SummaryResult, error) {
			return compactionbasic.SummaryResult{Summary: "compacted"}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}

	pipeline, err := harness.NewExtensionBuilder().Use(retryExt, offloadExt, compactExt).Build()
	if err != nil {
		t.Fatal(err)
	}

	history := []harness.Message{
		harness.UserMessage{
			Text: "img",
			Blocks: []harness.UserContentBlock{
				{Type: "image", MediaType: "image/png", Data: "YWJj"},
				{Type: "text", Text: strings.Repeat("old context ", 80)},
			},
		},
		harness.AssistantMessage{Text: strings.Repeat("ack ", 80)},
		harness.UserMessage{Text: strings.Repeat("next ", 80)},
		harness.AssistantMessage{Text: strings.Repeat("ack2 ", 80)},
		harness.UserMessage{Text: "latest"},
	}

	attempt := 0
	outcome, err := pipeline.ExecuteModel(t.Context(), harness.ModelExecutionInput{
		ThreadID:      "t-compose",
		Provider:      "anthropic",
		ModelID:       "claude",
		ContextWindow: 100_000,
		History:       history,
	}, func(_ context.Context, req harness.ModelRequest) (harness.ModelAttemptResult, error) {
		attempt++
		switch attempt {
		case 1:
			return harness.ModelAttemptResult{}, &imageoffload.RequiredError{OffloadImages: 1}
		case 2:
			return harness.ModelAttemptResult{}, llm.NewError(llm.CodeContextWindowExceeded, "prompt is too long", nil)
		case 3:
			return harness.ModelAttemptResult{}, llm.NewError(llm.CodeInvalidRequest, "transient gateway quirk", nil)
		default:
			if len(req.History) == 0 {
				t.Fatal("expected compacted history")
			}
			return harness.ModelAttemptResult{
				Completed: harness.ModelCompleted{Message: harness.AssistantMessage{Text: "all recovered"}},
			}, nil
		}
	})
	if err != nil {
		t.Fatalf("composed ExecuteModel failed: %v", err)
	}
	if outcome.Attempts != 4 || retryCount != 1 || outcome.Completed.Message.Text != "all recovered" {
		t.Fatalf("composed outcome=%+v retryCount=%d", outcome, retryCount)
	}
}

func TestRetryExtensionPolicyResolverSkipsWhenDisabled(t *testing.T) {
	ext, err := retry.New(retry.Options{
		ResolvePolicy: func(_ context.Context, req harness.ModelErrorRequest) (llm.RetryPolicy, bool) {
			if req.Provider == "no-retry" {
				return llm.RetryPolicy{}, false
			}
			return llm.RetryPolicy{
				Mode:           llm.RetryModeNormal,
				MaxRetries:     1,
				RetryableCodes: []llm.Code{llm.CodeServer},
				InitialDelay:   time.Millisecond,
				MaxDelay:       time.Millisecond,
			}, true
		},
		Sleep: func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	pipeline, err := harness.NewExtensionBuilder().Use(ext).Build()
	if err != nil {
		t.Fatal(err)
	}

	d, err := pipeline.RunModelError(t.Context(), harness.ModelErrorRequest{
		ThreadID: "t1",
		Provider: "no-retry",
		Error:    llm.NewError(llm.CodeServer, "500", nil),
	})
	if err != nil || d.Action != harness.ModelErrorPropagate {
		t.Fatalf("expected disabled resolver to propagate: %+v, err=%v", d, err)
	}

	d, err = pipeline.RunModelError(t.Context(), harness.ModelErrorRequest{
		ThreadID: "t1",
		Provider: "other",
		Error:    llm.NewError(llm.CodeServer, "500", nil),
	})
	if err != nil || d.Action != harness.ModelErrorRetry {
		t.Fatalf("expected enabled resolver to retry: %+v, err=%v", d, err)
	}
}

func TestRetryExtensionRetryAfterExceedsMaxDelayNormalVsAlways(t *testing.T) {
	normal := llm.RetryPolicy{
		Mode:           llm.RetryModeNormal,
		MaxRetries:     3,
		RetryableCodes: []llm.Code{llm.CodeRateLimit},
		InitialDelay:   10 * time.Millisecond,
		MaxDelay:       50 * time.Millisecond,
	}
	sleepCalled := false
	normalExt, err := retry.New(retry.Options{
		Policy: &normal,
		Sleep: func(context.Context, time.Duration) error {
			sleepCalled = true
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	normalPipeline, err := harness.NewExtensionBuilder().Use(normalExt).Build()
	if err != nil {
		t.Fatal(err)
	}
	long429 := llm.FromFailure(llm.Failure{
		Code:       llm.CodeRateLimit,
		Message:    "slow down",
		Status:     429,
		RetryAfter: time.Second,
	}, nil)
	d, err := normalPipeline.RunModelError(t.Context(), harness.ModelErrorRequest{
		ThreadID: "t-fast-fail",
		Error:    long429,
	})
	if err != nil || d.Action != harness.ModelErrorPropagate || sleepCalled {
		t.Fatalf("expected normal mode to fail fast without sleeping: decision=%+v, err=%v, sleepCalled=%t", d, err, sleepCalled)
	}

	always := llm.RetryPolicy{
		Mode:         llm.RetryModeAlways,
		InitialDelay: 10 * time.Millisecond,
		MaxDelay:     50 * time.Millisecond,
	}
	var alwaysDelays []time.Duration
	alwaysExt, err := retry.New(retry.Options{
		Policy: &always,
		Sleep: func(_ context.Context, d time.Duration) error {
			alwaysDelays = append(alwaysDelays, d)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	alwaysPipeline, err := harness.NewExtensionBuilder().Use(alwaysExt).Build()
	if err != nil {
		t.Fatal(err)
	}
	d, err = alwaysPipeline.RunModelError(t.Context(), harness.ModelErrorRequest{
		ThreadID: "t-always-fallback",
		Error:    long429,
	})
	if err != nil || d.Action != harness.ModelErrorRetry || !slices.Equal(alwaysDelays, []time.Duration{10 * time.Millisecond}) {
		t.Fatalf("expected always mode to fall back to local delay: decision=%+v, err=%v, delays=%v", d, err, alwaysDelays)
	}
}

func TestRetryExtensionRetryIDContinuityAndReset(t *testing.T) {
	var ids []string
	seq := 0
	policy := llm.RetryPolicy{
		Mode:           llm.RetryModeNormal,
		MaxRetries:     3,
		RetryableCodes: []llm.Code{llm.CodeServer},
		InitialDelay:   time.Millisecond,
		MaxDelay:       5 * time.Millisecond,
	}
	ext, err := retry.New(retry.Options{
		Policy: &policy,
		NewRetryID: func() string {
			seq++
			return "rid-" + string(rune('0'+seq))
		},
		Sleep: func(context.Context, time.Duration) error { return nil },
		OnRetryScheduled: func(_ context.Context, event retry.RetryEvent) {
			ids = append(ids, event.RetryID)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pipeline, err := harness.NewExtensionBuilder().Use(ext).Build()
	if err != nil {
		t.Fatal(err)
	}

	d1, _ := pipeline.RunModelError(t.Context(), harness.ModelErrorRequest{ThreadID: "t1", Provider: "anthropic", Attempt: 0, Error: llm.NewError(llm.CodeServer, "1", nil)})
	d2, _ := pipeline.RunModelError(t.Context(), harness.ModelErrorRequest{ThreadID: "t1", Provider: "anthropic", Attempt: 1, Error: llm.NewError(llm.CodeServer, "2", nil)})
	d3, _ := pipeline.RunModelError(t.Context(), harness.ModelErrorRequest{ThreadID: "t1", Provider: "openai", Attempt: 2, Error: llm.NewError(llm.CodeServer, "3", nil)})
	if d1.Action != harness.ModelErrorRetry || d2.Action != harness.ModelErrorRetry || d3.Action != harness.ModelErrorRetry {
		t.Fatalf("expected retries: %+v %+v %+v", d1, d2, d3)
	}
	if _, err := pipeline.RunPreStep(t.Context(), harness.PreStepRequest{ThreadID: "t1"}); err != nil {
		t.Fatal(err)
	}
	d4, _ := pipeline.RunModelError(t.Context(), harness.ModelErrorRequest{ThreadID: "t1", Provider: "anthropic", Attempt: 0, Error: llm.NewError(llm.CodeServer, "4", nil)})
	if d4.Action != harness.ModelErrorRetry {
		t.Fatalf("expected retry after pre-step reset: %+v", d4)
	}
	want := []string{"rid-1", "rid-1", "rid-2", "rid-3"}
	if !slices.Equal(ids, want) {
		t.Fatalf("retry IDs = %v, want %v", ids, want)
	}
}

func TestRetryExtensionAlwaysDownstreamErrorCallbackAndDeadlineGuard(t *testing.T) {
	downstreamErr := errors.New("compaction broke")
	var captured []error
	always := llm.RetryPolicy{
		Mode:         llm.RetryModeAlways,
		InitialDelay: 500 * time.Millisecond,
		MaxDelay:     time.Second,
	}
	sleepCalled := false
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	ext, err := retry.New(retry.Options{
		Priority: 10,
		Policy:   &always,
		Now:      func() time.Time { return now },
		Sleep: func(context.Context, time.Duration) error {
			sleepCalled = true
			return nil
		},
		OnDownstreamError: func(_ context.Context, _ harness.ModelErrorRequest, err error) {
			captured = append(captured, err)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	b := harness.NewExtensionBuilder().
		Use(ext).
		UseModelError("broken-recovery", 20, func(context.Context, harness.ModelErrorRequest, harness.ModelErrorNext) (harness.ModelErrorDecision, error) {
			return harness.ModelErrorDecision{}, downstreamErr
		})
	pipeline, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}

	d, err := pipeline.RunModelError(t.Context(), harness.ModelErrorRequest{
		ThreadID: "t-always-err",
		Error:    llm.NewError(llm.CodeServer, "500", nil),
	})
	if err != nil || d.Action != harness.ModelErrorRetry || !sleepCalled {
		t.Fatalf("expected retry after downstream error: d=%+v err=%v sleepCalled=%t", d, err, sleepCalled)
	}
	if len(captured) != 1 || !errors.Is(captured[0], downstreamErr) {
		t.Fatalf("captured downstream errors = %v, want %v", captured, downstreamErr)
	}

	sleepCalled = false
	deadlineCtx, cancel := context.WithDeadline(t.Context(), now.Add(100*time.Millisecond))
	defer cancel()
	d, err = pipeline.RunModelError(deadlineCtx, harness.ModelErrorRequest{
		ThreadID: "t-deadline",
		Error:    llm.NewError(llm.CodeServer, "500", nil),
	})
	if err != nil || d.Action != harness.ModelErrorPropagate || llm.CodeOf(d.Err) != llm.CodeServer || sleepCalled {
		t.Fatalf("expected deadline guard to skip sleep and propagate req error: d=%+v err=%v sleepCalled=%t", d, err, sleepCalled)
	}
}

func TestRetryExtensionDeferredAndPersistedResume(t *testing.T) {
	policy := llm.RetryPolicy{
		Mode:           llm.RetryModeNormal,
		MaxRetries:     2,
		RetryableCodes: []llm.Code{llm.CodeRateLimit},
		InitialDelay:   100 * time.Millisecond,
		MaxDelay:       10 * time.Second,
	}
	persisted := make(map[harness.ThreadID]retry.RetryState)
	var savedCalls []retry.RetryState
	var startedCount int
	var slept []time.Duration

	opts := func() retry.Options {
		return retry.Options{
			Policy:         &policy,
			InlineMaxDelay: 5 * time.Second,
			NewRetryID:     func() string { return "rid-deferred" },
			Sleep: func(_ context.Context, d time.Duration) error {
				slept = append(slept, d)
				return nil
			},
			LoadState: func(_ context.Context, threadID harness.ThreadID) (retry.RetryState, bool) {
				s, ok := persisted[threadID]
				return s, ok
			},
			SaveState: func(_ context.Context, threadID harness.ThreadID, state retry.RetryState) error {
				savedCalls = append(savedCalls, state)
				persisted[threadID] = state
				return nil
			},
			OnRetryStarted: func(context.Context, retry.RetryEvent) {
				startedCount++
			},
		}
	}

	ext1, err := retry.New(opts())
	if err != nil {
		t.Fatal(err)
	}
	p1, err := harness.NewExtensionBuilder().Use(ext1).Build()
	if err != nil {
		t.Fatal(err)
	}

	cause := llm.FromFailure(llm.Failure{
		Code:       llm.CodeRateLimit,
		Message:    "slow down 7s",
		Status:     429,
		RetryAfter: 7 * time.Second,
	}, nil)
	d1, err := p1.RunModelError(t.Context(), harness.ModelErrorRequest{
		ThreadID: "t-cross-worker",
		Provider: "anthropic",
		Attempt:  0,
		Error:    cause,
	})
	var deferred *retry.DeferredRetryError
	if err != nil || d1.Action != harness.ModelErrorPropagate || !errors.As(d1.Err, &deferred) {
		t.Fatalf("expected DeferredRetryError: d=%+v err=%v", d1, err)
	}
	if deferred.Delay != 7*time.Second || deferred.State.Retry != 1 || deferred.State.RetryID != "rid-deferred" {
		t.Fatalf("unexpected deferred payload: %+v", deferred)
	}
	if llm.CodeOf(deferred) != llm.CodeRateLimit || len(slept) != 0 || startedCount != 0 {
		t.Fatalf("deferred retry should preserve cause code and skip sleep/start: slept=%v started=%d", slept, startedCount)
	}
	persisted["t-cross-worker"] = deferred.State

	ext2, err := retry.New(opts())
	if err != nil {
		t.Fatal(err)
	}
	p2, err := harness.NewExtensionBuilder().Use(ext2).Build()
	if err != nil {
		t.Fatal(err)
	}
	d2, err := p2.RunModelError(t.Context(), harness.ModelErrorRequest{
		ThreadID: "t-cross-worker",
		Provider: "anthropic",
		Attempt:  0,
		Error: llm.FromFailure(llm.Failure{
			Code:       llm.CodeRateLimit,
			Message:    "short 200ms",
			Status:     429,
			RetryAfter: 200 * time.Millisecond,
		}, nil),
	})
	if err != nil || d2.Action != harness.ModelErrorRetry {
		t.Fatalf("expected second worker inline retry: d=%+v err=%v", d2, err)
	}
	if len(savedCalls) != 1 || savedCalls[0].Retry != 2 || savedCalls[0].RetryID != "rid-deferred" {
		t.Fatalf("expected SaveState with retry=2 and same retry_id, got %+v", savedCalls)
	}
	if !slices.Equal(slept, []time.Duration{200 * time.Millisecond}) || startedCount != 1 {
		t.Fatalf("unexpected sleep=%v started=%d", slept, startedCount)
	}

	d3, err := p2.RunModelError(t.Context(), harness.ModelErrorRequest{
		ThreadID: "t-cross-worker",
		Provider: "anthropic",
		Attempt:  1,
		Error:    cause,
	})
	if err != nil || d3.Action != harness.ModelErrorPropagate || errors.As(d3.Err, &deferred) {
		t.Fatalf("expected budget exhaustion after 2 total retries (1 deferred + 1 inline), got d=%+v err=%v", d3, err)
	}
}
