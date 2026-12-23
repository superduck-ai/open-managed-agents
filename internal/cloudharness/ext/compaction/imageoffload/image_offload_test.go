package imageoffload_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/basic"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/imageoffload"
)

func boolPtr(v bool) *bool {
	return &v
}

func testImageBlock(name string) harness.UserContentBlock {
	return harness.UserContentBlock{
		Type:      "image",
		MediaType: "image/png",
		Data:      "img-" + name,
		FileID:    name,
	}
}

func markedImageFlags(history []harness.Message) []bool {
	var flags []bool
	for _, msg := range history {
		switch value := msg.(type) {
		case harness.UserMessage:
			for _, block := range value.Blocks {
				if block.Type == "image" {
					flags = append(flags, block.Offloaded)
				}
			}
		case harness.ToolResult:
			for _, item := range value.Media {
				flags = append(flags, item.Offloaded)
			}
		}
	}
	return flags
}

func offloadedFileIDs(history []harness.Message) []string {
	var names []string
	for _, msg := range history {
		switch value := msg.(type) {
		case harness.UserMessage:
			for _, block := range value.Blocks {
				if block.Type == "image" && block.Offloaded {
					names = append(names, block.FileID)
				}
			}
		case harness.ToolResult:
			for _, item := range value.Media {
				if item.Offloaded {
					names = append(names, item.Data)
				}
			}
		}
	}
	return names
}

func TestImageOffloadRejectsInvalidRecentLimitAndMalformedSelections(t *testing.T) {
	if _, err := harness.NewExtensionBuilder().Use(imageoffload.NewRecentLimitExtension("img", 10, -1, "")).Build(); !errors.Is(err, harness.ErrInvalidExtension) {
		t.Fatalf("negative maxRecentImages err = %v, want ErrInvalidExtension", err)
	}

	base := []harness.Message{
		harness.UserMessage{Blocks: []harness.UserContentBlock{testImageBlock("a"), testImageBlock("b")}},
	}
	badTargets := [][]imageoffload.Target{
		nil,
		{},
		{{MessageIndex: 0, ImageIndexes: nil}},
		{{MessageIndex: -1, ImageIndexes: []int{0}}},
		{{MessageIndex: 0, ImageIndexes: []int{-1}}},
		{{MessageIndex: 0, ImageIndexes: []int{1, 0}}},
		{{MessageIndex: 0, ImageIndexes: []int{0, 0}}},
		{{MessageIndex: 0, ImageIndexes: []int{2}}},
		{{MessageIndex: 1, ImageIndexes: []int{0}}},
		{{MessageIndex: 0, ImageIndexes: []int{0}}, {MessageIndex: 0, ImageIndexes: []int{1}}},
	}
	for i, targets := range badTargets {
		if _, err := imageoffload.ApplyTargets(base, targets); !errors.Is(err, imageoffload.ErrInvalidSelection) {
			t.Fatalf("case %d: ApplyTargets(%+v) err = %v, want ErrInvalidSelection", i, targets, err)
		}
	}
	if flags := markedImageFlags(base); flags[0] || flags[1] {
		t.Fatalf("failed validations mutated input: %v", flags)
	}

	first, err := imageoffload.ApplyTargets(base, []imageoffload.Target{{MessageIndex: 0, ImageIndexes: []int{0}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := imageoffload.ApplyTargets(first, []imageoffload.Target{{MessageIndex: 0, ImageIndexes: []int{0}}}); !errors.Is(err, imageoffload.ErrInvalidSelection) || !strings.Contains(err.Error(), "already offloaded") {
		t.Fatalf("repeated offload err = %v, want already offloaded", err)
	}

	assistantHistory := []harness.Message{harness.TextAssistantMessage("hi")}
	if _, err := imageoffload.ApplyTargets(assistantHistory, []imageoffload.Target{{MessageIndex: 0, ImageIndexes: []int{0}}}); !errors.Is(err, imageoffload.ErrInvalidSelection) || !strings.Contains(err.Error(), "must be user message or tool result") {
		t.Fatalf("assistant target err = %v, want user/tool target rejection", err)
	}
}

func TestImageOffloadDelegatesUnhandledExhaustedAndCancelledErrors(t *testing.T) {
	engine := imageoffload.NewEngine(imageoffload.EngineOptions{})
	var delegated []error
	pipeline, err := harness.NewExtensionBuilder().
		Use(engine).
		UseModelError("observer", 200, func(ctx context.Context, req harness.ModelErrorRequest, next harness.ModelErrorNext) (harness.ModelErrorDecision, error) {
			delegated = append(delegated, req.Error)
			return next(ctx, req)
		}).
		Build()
	if err != nil {
		t.Fatal(err)
	}

	serverErr := errors.New("provider outage")
	_, err = pipeline.ExecuteModel(t.Context(), harness.ModelExecutionInput{
		ThreadID: "t-other",
		History:  []harness.Message{harness.UserMessage{Blocks: []harness.UserContentBlock{testImageBlock("a")}}},
	}, func(context.Context, harness.ModelRequest) (harness.ModelAttemptResult, error) {
		return harness.ModelAttemptResult{ErrorType: "SERVER"}, serverErr
	})
	if !errors.Is(err, serverErr) || len(delegated) != 1 || len(engine.Decisions("t-other")) != 0 {
		t.Fatalf("non-offload failure: err=%v delegated=%v decisions=%v", err, delegated, engine.Decisions("t-other"))
	}

	exhaustedErr := &imageoffload.RequiredError{OffloadImages: 1}
	_, err = pipeline.ExecuteModel(t.Context(), harness.ModelExecutionInput{
		ThreadID: "t-empty",
		History:  []harness.Message{harness.UserMessage{Text: "no images"}},
	}, func(context.Context, harness.ModelRequest) (harness.ModelAttemptResult, error) {
		return harness.ModelAttemptResult{ErrorType: imageoffload.RequiredCode}, exhaustedErr
	})
	if !errors.Is(err, exhaustedErr) || len(delegated) != 2 || len(engine.Decisions("t-empty")) != 0 {
		t.Fatalf("exhausted offload failure: err=%v delegated=%v decisions=%v", err, delegated, engine.Decisions("t-empty"))
	}

	cancelledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = pipeline.RunModelError(cancelledCtx, harness.ModelErrorRequest{
		ThreadID: "t-cancel-before",
		Error:    &imageoffload.RequiredError{OffloadImages: 1},
		History:  []harness.Message{harness.UserMessage{Blocks: []harness.UserContentBlock{testImageBlock("orig")}}},
	})
	if err != nil || len(engine.Decisions("t-cancel-before")) != 0 {
		t.Fatalf("cancelled before record should not record decision: err=%v decisions=%v", err, engine.Decisions("t-cancel-before"))
	}

	cancelAfterCtx, cancelAfter := context.WithCancel(t.Context())
	cancelEngine := imageoffload.NewEngine(imageoffload.EngineOptions{
		OnDecision: func(context.Context, harness.ThreadID, imageoffload.Decision) {
			cancelAfter()
		},
	})
	cancelPipeline, err := harness.NewExtensionBuilder().Use(cancelEngine).Build()
	if err != nil {
		t.Fatal(err)
	}
	attempts := 0
	_, err = cancelPipeline.ExecuteModel(cancelAfterCtx, harness.ModelExecutionInput{
		ThreadID: "t-cancel-after",
		History:  []harness.Message{harness.UserMessage{Blocks: []harness.UserContentBlock{testImageBlock("orig")}}},
	}, func(context.Context, harness.ModelRequest) (harness.ModelAttemptResult, error) {
		attempts++
		return harness.ModelAttemptResult{}, &imageoffload.RequiredError{OffloadImages: 1}
	})
	if !errors.Is(err, context.Canceled) || attempts != 1 || len(cancelEngine.Decisions("t-cancel-after")) != 1 {
		t.Fatalf("cancel after record: err=%v attempts=%d decisions=%d", err, attempts, len(cancelEngine.Decisions("t-cancel-after")))
	}
}

func TestImageOffloadRecentLimitPreservesDurableHistory(t *testing.T) {
	pipeline, err := harness.NewExtensionBuilder().
		Use(imageoffload.NewRecentLimitExtension("image-offload", 100, 1, "[omitted]")).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	durable := []harness.Message{
		harness.UserMessage{
			Text: "first",
			Blocks: []harness.UserContentBlock{
				{Type: "image", MediaType: "image/png", Data: "img1"},
				{Type: "text", Text: "first"},
			},
		},
		harness.ToolResult{
			CallID: "c1",
			Text:   "tool img",
			Media:  []harness.ToolMedia{{MediaType: "image/png", Data: "img2"}},
		},
		harness.UserMessage{
			Text:   "latest",
			Blocks: []harness.UserContentBlock{{Type: "image", MediaType: "image/png", Data: "img3"}},
		},
	}
	projected, err := pipeline.ProjectHistory(t.Context(), harness.HistoryProjectionInput{ThreadID: "t1"}, durable)
	if err != nil {
		t.Fatal(err)
	}
	if projected[0].(harness.UserMessage).Blocks[0].Text != "[omitted]" ||
		len(projected[1].(harness.ToolResult).Media) != 0 ||
		!strings.Contains(projected[1].(harness.ToolResult).Text, "[omitted]") ||
		projected[2].(harness.UserMessage).Blocks[0].Data != "img3" {
		t.Fatalf("unexpected projected history: %+v", projected)
	}
	if durable[0].(harness.UserMessage).Blocks[0].Type != "image" || len(durable[1].(harness.ToolResult).Media) != 1 {
		t.Fatal("ProjectHistory mutated caller durable history slice")
	}
}

func TestImageOffloadPreservesImmutabilityAndAdvancesAcrossRetries(t *testing.T) {
	durable := []harness.Message{
		harness.UserMessage{
			Blocks: []harness.UserContentBlock{
				{Type: "text", Text: "before"},
				testImageBlock("a"),
				testImageBlock("b"),
				{Type: "text", Text: "after"},
				testImageBlock("c"),
			},
		},
	}
	step1, err := imageoffload.ApplyTargets(durable, []imageoffload.Target{{MessageIndex: 0, ImageIndexes: []int{1}}})
	if err != nil {
		t.Fatal(err)
	}
	if flags := markedImageFlags(step1); len(flags) != 3 || flags[0] || !flags[1] || flags[2] {
		t.Fatalf("step1 flags = %v, want [false true false]", flags)
	}
	if flags := markedImageFlags(durable); flags[0] || flags[1] || flags[2] {
		t.Fatalf("durable history was mutated: %v", flags)
	}
	step2, err := imageoffload.ApplyTargets(step1, []imageoffload.Target{{MessageIndex: 0, ImageIndexes: []int{0, 2}}})
	if err != nil {
		t.Fatal(err)
	}
	if flags := markedImageFlags(step2); !flags[0] || !flags[1] || !flags[2] {
		t.Fatalf("step2 flags = %v, want all true", flags)
	}

	engine := imageoffload.NewEngine(imageoffload.EngineOptions{})
	pipeline, err := harness.NewExtensionBuilder().Use(engine).Build()
	if err != nil {
		t.Fatal(err)
	}
	var seenOffloaded [][]string
	script := []error{
		&imageoffload.RequiredError{OffloadImages: 1},
		&imageoffload.RequiredError{OffloadImages: 1},
		nil,
	}
	outcome, err := pipeline.ExecuteModel(t.Context(), harness.ModelExecutionInput{
		ThreadID: "t-repeat",
		History: []harness.Message{
			harness.UserMessage{Blocks: []harness.UserContentBlock{testImageBlock("first"), testImageBlock("second"), testImageBlock("third")}},
		},
	}, func(_ context.Context, req harness.ModelRequest) (harness.ModelAttemptResult, error) {
		seenOffloaded = append(seenOffloaded, offloadedFileIDs(req.History))
		nextErr := script[0]
		script = script[1:]
		if nextErr != nil {
			return harness.ModelAttemptResult{}, nextErr
		}
		return harness.ModelAttemptResult{Completed: harness.ModelCompleted{Message: harness.TextAssistantMessage("sent")}}, nil
	})
	if err != nil || outcome.Attempts != 3 {
		t.Fatalf("repeat offload outcome = (%+v, %v), want 3 attempts", outcome, err)
	}
	if len(seenOffloaded[0]) != 0 ||
		strings.Join(seenOffloaded[1], ",") != "first" ||
		strings.Join(seenOffloaded[2], ",") != "first,second" {
		t.Fatalf("unexpected offloaded progression: %+v", seenOffloaded)
	}
	decisions := engine.Decisions("t-repeat")
	if len(decisions) != 2 || decisions[0].Targets[0].ImageIndexes[0] != 0 || decisions[1].Targets[0].ImageIndexes[0] != 1 {
		t.Fatalf("unexpected recorded decisions: %+v", decisions)
	}

	nextTurnHistory := []harness.Message{
		harness.UserMessage{Blocks: []harness.UserContentBlock{testImageBlock("first"), testImageBlock("second"), testImageBlock("third")}},
		harness.UserMessage{Text: "follow-up"},
	}
	projected, err := pipeline.ProjectHistory(t.Context(), harness.HistoryProjectionInput{ThreadID: "t-repeat"}, nextTurnHistory)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(offloadedFileIDs(projected), ","); got != "first,second" {
		t.Fatalf("replayed next-turn offloaded = %q, want first,second", got)
	}
}

func TestImageOffloadHandlesToolResultsAndSummarySpanRecovery(t *testing.T) {
	engine := imageoffload.NewEngine(imageoffload.EngineOptions{})
	pipeline, err := harness.NewExtensionBuilder().Use(engine).Build()
	if err != nil {
		t.Fatal(err)
	}
	history := []harness.Message{harness.NewAssistantMessage([]harness.
		AssistantBlock{harness.
		ToolCallAssistantBlock(harness.ToolCall{ID: "empty", Name: "read_image", Arguments: "{}"}), harness.ToolCallAssistantBlock(harness.
		ToolCall{ID: "shot",
		Name: "read_image",

		Arguments: "{}"}), harness.ToolCallAssistantBlock(harness.ToolCall{ID: "inner",
		Name: "read_image", Arguments: "{}"})}),

		harness.ToolResult{CallID: "empty", Text: "no image"},
		harness.ToolResult{CallID: "shot", Media: []harness.ToolMedia{{MediaType: "image/png", Data: "first"}}},
		harness.ToolResult{CallID: "inner", Media: []harness.ToolMedia{{MediaType: "image/png", Data: "second"}}},
	}
	attempts := 0
	var retryHistory []harness.Message
	_, err = pipeline.ExecuteModel(t.Context(), harness.ModelExecutionInput{
		ThreadID: "t-tool",
		History:  history,
	}, func(_ context.Context, req harness.ModelRequest) (harness.ModelAttemptResult, error) {
		attempts++
		if attempts == 1 {
			return harness.ModelAttemptResult{}, &imageoffload.RequiredError{OffloadImages: 1}
		}
		retryHistory = req.History
		return harness.ModelAttemptResult{Completed: harness.ModelCompleted{Message: harness.TextAssistantMessage("ok")}}, nil
	})
	if err != nil || attempts != 2 {
		t.Fatalf("tool image offload err=%v attempts=%d", err, attempts)
	}
	if got := strings.Join(offloadedFileIDs(retryHistory), ","); got != "first" {
		t.Fatalf("tool offloaded = %q, want first", got)
	}
	if retryHistory[2].(harness.ToolResult).CallID != "shot" {
		t.Fatal("tool result callID changed")
	}

	spanEngine := imageoffload.NewEngine(imageoffload.EngineOptions{})
	spanHistory := []harness.Message{
		harness.UserMessage{Blocks: []harness.UserContentBlock{{Type: "text", Text: strings.Repeat("before ", 60)}, testImageBlock("outside-before")}}, harness.TextAssistantMessage("before"), harness.UserMessage{Blocks: []harness.UserContentBlock{{Type: "text", Text: strings.Repeat("selected ", 120)}, testImageBlock("first"), testImageBlock("second")}}, harness.TextAssistantMessage("selected"), harness.UserMessage{Blocks: []harness.UserContentBlock{{Type: "text", Text: strings.Repeat("after ", 60)}, testImageBlock("outside-after")}}, harness.TextAssistantMessage("after"),
	}
	var summaryOffloaded [][]string
	compactEngine, err := basic.NewEngine(basic.Options{
		Config:           basic.Config{Auto: boolPtr(false)},
		SummaryRecoverer: spanEngine.RecoverSummaryError,
		Summarizer: basic.SummarizerFunc(func(_ context.Context, input basic.SummarizationInput) (basic.SummaryResult, error) {
			summaryOffloaded = append(summaryOffloaded, offloadedFileIDs(input.Messages))
			return basic.SummaryResult{}, &imageoffload.RequiredError{OffloadImages: 1}
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = compactEngine.CompactRegion(t.Context(), basic.CompactRequest{
		ThreadID: "t-span",
		Target:   basic.ModelTarget{Provider: "mock", Model: "mock"},
		History:  spanHistory,
	}, 2, 3)
	var offloadErr *imageoffload.RequiredError
	if !errors.As(err, &offloadErr) {
		t.Fatalf("exhausted summary span err = %v, want RequiredError", err)
	}
	if len(summaryOffloaded) != 3 ||
		len(summaryOffloaded[0]) != 0 ||
		strings.Join(summaryOffloaded[1], ",") != "first" ||
		strings.Join(summaryOffloaded[2], ",") != "first,second" {
		t.Fatalf("summary span offload progression = %+v", summaryOffloaded)
	}
	spanDecisions := spanEngine.Decisions("t-span")
	if len(spanDecisions) != 2 ||
		spanDecisions[0].Targets[0].MessageIndex != 2 || spanDecisions[0].Targets[0].ImageIndexes[0] != 0 ||
		spanDecisions[1].Targets[0].MessageIndex != 2 || spanDecisions[1].Targets[0].ImageIndexes[0] != 1 {
		t.Fatalf("span decisions touched wrong messages: %+v", spanDecisions)
	}

	recoverEngine := imageoffload.NewEngine(imageoffload.EngineOptions{})
	summaryCalls := 0
	recoverBasic, err := basic.NewEngine(basic.Options{
		Config:           basic.Config{Auto: boolPtr(false)},
		SummaryRecoverer: recoverEngine.RecoverSummaryError,
		Summarizer: basic.SummarizerFunc(func(_ context.Context, input basic.SummarizationInput) (basic.SummaryResult, error) {
			summaryCalls++
			if summaryCalls == 1 {
				return basic.SummaryResult{}, &imageoffload.RequiredError{OffloadImages: 2}
			}
			if got := strings.Join(offloadedFileIDs(input.Messages), ","); got != "first,second" {
				t.Errorf("recovered summary saw offloaded %q, want first,second", got)
			}
			return basic.SummaryResult{Summary: "checkpoint"}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := recoverBasic.CompactNow(t.Context(), basic.CompactRequest{
		ThreadID: "t-recover",
		Target:   basic.ModelTarget{Provider: "mock", Model: "mock"},
		History: []harness.Message{
			harness.UserMessage{Blocks: []harness.UserContentBlock{{Type: "text", Text: strings.Repeat("details ", 400)}, testImageBlock("first"), testImageBlock("second")}}, harness.TextAssistantMessage("answer"),
		},
	}, "")
	if err != nil || res == nil || summaryCalls != 2 {
		t.Fatalf("summary recovery result = (%+v, %v), calls=%d", res, err, summaryCalls)
	}
}

func TestRequiredOffloadCountQuanta(t *testing.T) {
	if got := imageoffload.RequiredOffloadCount([]int64{4, 4, 4, 4, 4}, imageoffload.RequestBudget{
		MaxImages:    4,
		CountQuantum: 2,
	}); got != 2 {
		t.Fatalf("count quantum offload = %d, want 2", got)
	}
	if got := imageoffload.RequiredOffloadCount([]int64{4, 4, 4, 4, 1}, imageoffload.RequestBudget{
		MaxBytes:    16,
		ByteQuantum: 5,
	}); got != 2 {
		t.Fatalf("byte quantum offload = %d, want 2", got)
	}
	if got := imageoffload.RequiredOffloadCount([]int64{4, 4, 4, 4, 1}, imageoffload.RequestBudget{
		MaxBytes:    16,
		ByteQuantum: 1,
	}); got != 1 {
		t.Fatalf("unit byte quantum offload = %d, want 1", got)
	}
	if got := imageoffload.RequiredOffloadCount([]int64{4, 4, 4}, imageoffload.RequestBudget{
		MaxImages:    4,
		MaxBytes:     16,
		CountQuantum: 2,
		ByteQuantum:  5,
	}); got != 0 {
		t.Fatalf("within-budget offload = %d, want 0", got)
	}
}

func TestImageOffloadPreStepPriorityAndTextOnlyProjection(t *testing.T) {
	engine := imageoffload.NewEngine(imageoffload.EngineOptions{
		Priority:        50,
		PreStepPriority: 5,
	})
	engine.ReplaceRecorded("t-pre", []imageoffload.Decision{{
		Targets: []imageoffload.Target{{MessageIndex: 0, ImageIndexes: []int{0}}},
	}})
	var preStepSawOffloaded bool
	pipeline, err := harness.NewExtensionBuilder().
		Use(engine).
		Use(testPreStepExtension{
			name:     "observer",
			priority: 10,
			fn: func(ctx context.Context, req harness.PreStepRequest, next harness.PreStepNext) (harness.PreStepDecision, error) {
				if user, ok := req.History[0].(harness.UserMessage); ok && len(user.Blocks) > 0 {
					preStepSawOffloaded = user.Blocks[0].Offloaded
				}
				return next(ctx, req)
			},
		}).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	history := []harness.Message{
		harness.UserMessage{Blocks: []harness.UserContentBlock{testImageBlock("old"), testImageBlock("new")}},
	}
	if _, err := pipeline.PrepareStep(t.Context(), harness.PrepareStepInput{
		ThreadID: "t-pre",
		History:  history,
	}); err != nil {
		t.Fatal(err)
	}
	if !preStepSawOffloaded {
		t.Fatal("expected downstream PreStep middleware to see Offloaded=true from imageoffload PreStepPriority")
	}

	textOnly := imageoffload.ProjectTextOnlyImages(history, "")
	user := textOnly[0].(harness.UserMessage)
	if len(user.Blocks) != 2 || user.Blocks[0].Type != "text" || user.Blocks[0].Text != imageoffload.DefaultTextOnlyPlaceholder || user.Blocks[1].Text != imageoffload.DefaultTextOnlyPlaceholder {
		t.Fatalf("unexpected text-only projection: %+v", user.Blocks)
	}
}

type testPreStepExtension struct {
	name     string
	priority int
	fn       harness.PreStepMiddleware
}

func (e testPreStepExtension) Name() string { return e.name }
func (e testPreStepExtension) Register(b *harness.ExtensionBuilder) error {
	b.UsePreStep(e.name, e.priority, e.fn)
	return nil
}

func TestImageOffloadEngineIsolatesActiveThreadDecisions(t *testing.T) {
	engine := imageoffload.NewEngine(imageoffload.EngineOptions{})
	pipeline, err := harness.NewExtensionBuilder().Use(engine).Build()
	if err != nil {
		t.Fatal(err)
	}

	history := []harness.Message{
		harness.UserMessage{Blocks: []harness.UserContentBlock{testImageBlock("img")}},
	}
	if _, err := pipeline.RunModelError(t.Context(), harness.ModelErrorRequest{
		ThreadID: "t1",
		History:  history,
		Error:    &imageoffload.RequiredError{OffloadImages: 1},
	}); err != nil {
		t.Fatal(err)
	}

	if !markedImageFlags(engine.ApplyRecorded("t1", history))[0] {
		t.Fatal("expected t1 recorded decision to apply")
	}
	if got := engine.Decisions("t2"); got != nil {
		t.Fatalf("expected inactive thread t2 decisions to be nil, got %+v", got)
	}
	if markedImageFlags(engine.ApplyRecorded("t2", history))[0] {
		t.Fatal("expected inactive thread t2 history to remain unmarked")
	}

	engine.ReplaceRecorded("t2", []imageoffload.Decision{{
		Targets: []imageoffload.Target{{MessageIndex: 0, ImageIndexes: []int{0}}},
	}})

	if got := engine.Decisions("t1"); got != nil {
		t.Fatalf("expected previous thread t1 decisions to be replaced, got %+v", got)
	}
	if got := engine.Decisions("t2"); len(got) != 1 {
		t.Fatalf("expected active thread t2 decisions to remain, got %+v", got)
	}

	engine.Reset("t1")
	if got := engine.Decisions("t2"); len(got) != 1 {
		t.Fatalf("resetting non-active thread t1 must not clear t2, got %+v", got)
	}
	engine.Reset("t2")
	if got := engine.Decisions("t2"); got != nil {
		t.Fatalf("expected Reset(t2) to clear decisions, got %+v", got)
	}
}
