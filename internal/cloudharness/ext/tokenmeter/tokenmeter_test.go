package tokenmeter_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/tokenmeter"
)

func readToolSchema() harness.ToolSchema {
	return harness.ToolSchema{
		Name:        "read",
		Description: "read",
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}
}

func mockEnvelope(model string, tools ...harness.ToolSchema) tokenmeter.RequestEnvelope {
	return tokenmeter.RequestEnvelope{
		Provider: "mock",
		Model:    model,
		Tools:    tools,
	}
}

func assertSurfaceTotal(t *testing.T, m tokenmeter.Measurement) {
	t.Helper()
	total := m.SystemTokens
	for _, node := range m.Nodes {
		total += node.Tokens
	}
	if total != m.SurfaceTokens {
		t.Fatalf("system(%d) + sum(nodes) = %d, want surfaceTokens %d", m.SystemTokens, total, m.SurfaceTokens)
	}
}

func TestTokenMeterPricingBuiltInAndUnknownShapes(t *testing.T) {
	meter := tokenmeter.New(tokenmeter.Options{})
	assistant := harness.NewAssistantMessage([]harness.
		AssistantBlock{harness.
		ReasoningAssistantBlock(harness.ReasoningBlock{Text: "ab"}),
		harness.TextAssistantBlock("abcd"), harness.
			ToolCallAssistantBlock(harness.ToolCall{ID: "c", Name: "read",
				Arguments: `{"x":1}`})})

	if got := meter.EstimateMessage(assistant); got <= 20 {
		t.Fatalf("EstimateMessage(assistant) = %d, want > 20", got)
	}
	userWithUnknown := harness.UserMessage{
		Blocks: []harness.UserContentBlock{
			{Type: "text", Text: "abcd"},
			{Type: "future-block", Text: "payload"},
		},
	}
	if got := meter.EstimateMessage(userWithUnknown); got <= 20 {
		t.Fatalf("EstimateMessage(userWithUnknown) = %d, want > 20", got)
	}
	if got := meter.EstimateMessage(harness.UserMessage{Text: "abcd"}); got != 9 {
		t.Fatalf("EstimateMessage(text 'abcd') = %d, want 9", got)
	}
	userTextAndBlocks := harness.UserMessage{
		Text: "first image",
		Blocks: []harness.UserContentBlock{
			{Type: "text", Text: "first image"},
			{Type: "text", Text: "second block"},
		},
	}
	onlyBlocks := harness.UserMessage{
		Blocks: userTextAndBlocks.Blocks,
	}
	if got, want := meter.EstimateMessage(userTextAndBlocks), meter.EstimateMessage(onlyBlocks); got != want {
		t.Fatalf("UserMessage with Text and Blocks = %d, want %d (must price Blocks without double-counting Text)", got, want)
	}
	cjk := harness.UserMessage{Text: strings.Repeat("中文", 20)}
	if got := meter.EstimateMessage(cjk); got < 30 {
		t.Fatalf("UTF-8 CJK EstimateMessage = %d, want >= 30", got)
	}
}

func TestTokenMeterEmptyAndDetachedSnapshots(t *testing.T) {
	meter := tokenmeter.New(tokenmeter.Options{})
	empty, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if empty.Baseline.Kind != tokenmeter.BaselineNone || empty.Baseline.Tokens != 0 ||
		empty.SurfaceDeltaTokens != 0 || empty.TotalTokens != 0 || empty.SurfaceTokens != 0 || len(empty.Nodes) != 0 {
		t.Fatalf("unexpected empty measurement: %+v", empty)
	}
	assertSurfaceTotal(t, empty)

	firstHistory := []harness.Message{harness.UserMessage{Text: "first"}}
	snap1, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-detach",
		Envelope: mockEnvelope("m1"),
		History:  firstHistory,
	})
	if err != nil {
		t.Fatal(err)
	}
	origNode0 := snap1.Nodes[0]
	snap1.Nodes[0].Tokens = 999999

	secondHistory := append(firstHistory, harness.UserMessage{Text: "second"})
	snap2, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-detach",
		Envelope: mockEnvelope("m1"),
		History:  secondHistory,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(snap2.Nodes) != 2 || snap2.Nodes[0] != origNode0 {
		t.Fatalf("detached snapshot mutation leaked: snap2=%+v orig=%+v", snap2.Nodes, origNode0)
	}
	assertSurfaceTotal(t, snap2)
}

func TestTokenMeterPricesToolsSystemAndSurfaceWithoutUsage(t *testing.T) {
	meter := tokenmeter.New(tokenmeter.Options{})
	m, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-heuristic",
		Envelope: mockEnvelope("deepseek-v4-flash", readToolSchema()),
		Prompt:   harness.AssembledPrompt{System: "system"},
		History:  []harness.Message{harness.UserMessage{Text: "question"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if m.Baseline.Kind != tokenmeter.BaselineEstimated {
		t.Fatalf("baseline.Kind = %q, want estimated", m.Baseline.Kind)
	}
	if m.ToolsTokens <= 0 || m.TotalTokens <= m.SurfaceTokens {
		t.Fatalf("expected tools tokens in total: %+v", m)
	}
	if m.TotalTokens != m.ToolsTokens+m.SurfaceTokens {
		t.Fatalf("total=%d, want tools(%d)+surface(%d)", m.TotalTokens, m.ToolsTokens, m.SurfaceTokens)
	}
	assertSurfaceTotal(t, m)
}

func TestTokenMeterSystemPromptReplacementAndClearing(t *testing.T) {
	meter := tokenmeter.New(tokenmeter.Options{})
	question := harness.UserMessage{Text: "question"}
	before, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		Prompt:  harness.AssembledPrompt{System: "You are terse."},
		History: []harness.Message{question},
	})
	if err != nil {
		t.Fatal(err)
	}
	if before.SystemTokens != 8 {
		t.Fatalf("SystemTokens('You are terse.') = %d, want 8", before.SystemTokens)
	}
	if before.SurfaceTokens != 8+meter.EstimateMessage(question) {
		t.Fatalf("SurfaceTokens = %d, want %d", before.SurfaceTokens, 8+meter.EstimateMessage(question))
	}
	assertSurfaceTotal(t, before)

	longer := "You are terse and answer in one line."
	replaced, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		Prompt:  harness.AssembledPrompt{System: longer},
		History: []harness.Message{question},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantLonger := int64((len(longer)+3)/4 + tokenmeter.RoleOverhead)
	if replaced.SystemTokens != wantLonger {
		t.Fatalf("SystemTokens(longer) = %d, want %d", replaced.SystemTokens, wantLonger)
	}
	assertSurfaceTotal(t, replaced)

	padded := "  You are terse.  "
	paddedM, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		Prompt:  harness.AssembledPrompt{System: padded},
		History: []harness.Message{question},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantPadded := int64((len(padded)+3)/4 + tokenmeter.RoleOverhead)
	if paddedM.SystemTokens != wantPadded {
		t.Fatalf("SystemTokens(padded) = %d, want %d (must preserve sent whitespace)", paddedM.SystemTokens, wantPadded)
	}

	whitespaceOnly := "    "
	wsM, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		Prompt:  harness.AssembledPrompt{System: whitespaceOnly},
		History: []harness.Message{question},
	})
	if err != nil {
		t.Fatal(err)
	}
	if wsM.SystemTokens != 1+tokenmeter.RoleOverhead {
		t.Fatalf("SystemTokens(whitespaceOnly) = %d, want %d", wsM.SystemTokens, 1+tokenmeter.RoleOverhead)
	}

	emptied, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		Prompt:  harness.AssembledPrompt{System: ""},
		History: []harness.Message{question},
	})
	if err != nil {
		t.Fatal(err)
	}
	if emptied.SystemTokens != 0 || emptied.SurfaceTokens != meter.EstimateMessage(question) {
		t.Fatalf("emptied prompt = %+v", emptied)
	}
}

func TestTokenMeterEnvelopeOverrideKeepsSurfaceUnchanged(t *testing.T) {
	meter := tokenmeter.New(tokenmeter.Options{})
	history := []harness.Message{harness.UserMessage{Text: "question"}}
	logged, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		Envelope: mockEnvelope("m1"),
		History:  history,
	})
	if err != nil {
		t.Fatal(err)
	}
	bigTool := readToolSchema()
	bigTool.Description = strings.Repeat("large override ", 100)
	overridden, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		Envelope: mockEnvelope("another-model", bigTool),
		History:  history,
	})
	if err != nil {
		t.Fatal(err)
	}
	if overridden.TotalTokens <= logged.TotalTokens {
		t.Fatalf("overridden total=%d should exceed logged total=%d", overridden.TotalTokens, logged.TotalTokens)
	}
	if overridden.SurfaceTokens != logged.SurfaceTokens || len(overridden.Nodes) != len(logged.Nodes) || overridden.Nodes[0] != logged.Nodes[0] {
		t.Fatalf("override mutated surface: overridden=%+v logged=%+v", overridden, logged)
	}
	assertSurfaceTotal(t, overridden)
}

func TestTokenMeterUsageAnchorAndSignedDurableRewriteDelta(t *testing.T) {
	meter := tokenmeter.New(tokenmeter.Options{})
	usage := &harness.Usage{
		InputTokens:         20,
		CachedInputTokens:   3,
		CacheCreationTokens: 4,
		OutputTokens:        7,
	}
	env := mockEnvelope("deepseek-v4-flash")
	pre := []harness.Message{harness.UserMessage{Text: "before"}}
	providerAns := harness.TextAssistantMessage("short")
	durableAns := harness.TextAssistantMessage("a much longer rewritten durable assistant answer")
	if _, err := meter.RecordAnchor(t.Context(), "t-usage", tokenmeter.RecordAnchorInput{
		Envelope:            env,
		PreAssistantHistory: pre,
		Assistant:           durableAns,
		ProviderAssistant:   &providerAns,
		Usage:               usage,
	}); err != nil {
		t.Fatal(err)
	}
	res, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-usage",
		Envelope: env,
		History:  append(pre, durableAns),
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Baseline.Kind != tokenmeter.BaselineUsage || res.Baseline.Tokens != 34 {
		t.Fatalf("baseline = %+v, want usage(34)", res.Baseline)
	}
	if res.SurfaceDeltaTokens <= 0 || res.TotalTokens != 34+res.SurfaceDeltaTokens {
		t.Fatalf("expected positive rewrite delta: %+v", res)
	}
	res.Baseline.Usage.InputTokens = 9999
	res2, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-usage",
		Envelope: env,
		History:  append(pre, durableAns),
	})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Baseline.Usage.InputTokens != 20 {
		t.Fatalf("baseline usage mutation leaked into stored anchor: %+v", res2.Baseline.Usage)
	}
}

func TestTokenMeterFallsBackToEstimatedAnchorWhenProviderUsageUndercutsScale(t *testing.T) {
	meter := tokenmeter.New(tokenmeter.Options{})
	env := mockEnvelope("deepseek-v4-flash")
	prompt := harness.AssembledPrompt{System: "system context"}
	hugeAssistant := harness.TextAssistantMessage(strings.Repeat("abcd", 512))
	if _, err := meter.RecordAnchor(t.Context(), "t-low", tokenmeter.RecordAnchorInput{
		Envelope:  env,
		Prompt:    prompt,
		Assistant: hugeAssistant,
		Usage:     &harness.Usage{InputTokens: 20, OutputTokens: 7},
	}); err != nil {
		t.Fatal(err)
	}
	anchored, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-low",
		Envelope: env,
		Prompt:   prompt,
		History:  []harness.Message{hugeAssistant},
	})
	if err != nil {
		t.Fatal(err)
	}
	if anchored.Baseline.Kind != tokenmeter.BaselineEstimated {
		t.Fatalf("baseline.Kind = %q, want estimated when usage undercuts scale", anchored.Baseline.Kind)
	}

	shrunkenHistory := []harness.Message{harness.UserMessage{Text: "short"}}
	shrunken, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-low",
		Envelope: env,
		Prompt:   prompt,
		History:  shrunkenHistory,
	})
	if err != nil {
		t.Fatal(err)
	}
	otherModel, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-low",
		Envelope: mockEnvelope("different-model"),
		Prompt:   prompt,
		History:  shrunkenHistory,
	})
	if err != nil {
		t.Fatal(err)
	}
	if 27+shrunken.SurfaceDeltaTokens >= 0 {
		t.Fatalf("expected raw 27+delta < 0, got delta=%d", shrunken.SurfaceDeltaTokens)
	}
	if shrunken.TotalTokens <= 0 || shrunken.TotalTokens != otherModel.TotalTokens {
		t.Fatalf("shrunken total=%d, want %d (>0)", shrunken.TotalTokens, otherModel.TotalTokens)
	}
}

func TestTokenMeterEstimatedAnchorWhenUsageAbsent(t *testing.T) {
	meter := tokenmeter.New(tokenmeter.Options{})
	env := mockEnvelope("deepseek-v4-flash")
	ans := harness.TextAssistantMessage("rewritten")
	if _, err := meter.RecordAnchor(t.Context(), "t-no-usage", tokenmeter.RecordAnchorInput{
		Envelope:  env,
		Assistant: ans,
		Usage:     nil,
	}); err != nil {
		t.Fatal(err)
	}
	anchored, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-no-usage",
		Envelope: env,
		History:  []harness.Message{ans},
	})
	if err != nil {
		t.Fatal(err)
	}
	if anchored.Baseline.Kind != tokenmeter.BaselineEstimated || anchored.SurfaceDeltaTokens != 0 {
		t.Fatalf("anchored = %+v, want estimated with delta 0", anchored)
	}
	advanced, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-no-usage",
		Envelope: env,
		History:  []harness.Message{ans, harness.UserMessage{Text: "later"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if advanced.SurfaceDeltaTokens <= 0 {
		t.Fatalf("advanced delta = %d, want > 0", advanced.SurfaceDeltaTokens)
	}
}

func TestTokenMeterKeepsOnlyLatestAnchorAcrossModelSwitches(t *testing.T) {
	meter := tokenmeter.New(tokenmeter.Options{})
	alpha := mockEnvelope("alpha", readToolSchema())
	beta := mockEnvelope("beta")
	alphaAns := harness.TextAssistantMessage("alpha")
	if _, err := meter.RecordAnchor(t.Context(), "t-switch", tokenmeter.RecordAnchorInput{
		Envelope:  alpha,
		Assistant: alphaAns,
		Usage:     &harness.Usage{InputTokens: 20, CachedInputTokens: 3, CacheCreationTokens: 4, OutputTokens: 7},
	}); err != nil {
		t.Fatal(err)
	}
	mAlpha, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-switch",
		Envelope: alpha,
		History:  []harness.Message{alphaAns},
	})
	if err != nil || mAlpha.Baseline.Kind != tokenmeter.BaselineUsage || mAlpha.Baseline.Tokens != 34 {
		t.Fatalf("alpha measurement = (%+v, %v)", mAlpha, err)
	}

	betaAns := harness.TextAssistantMessage("beta response")
	if _, err := meter.RecordAnchor(t.Context(), "t-switch", tokenmeter.RecordAnchorInput{
		Envelope:            beta,
		PreAssistantHistory: []harness.Message{alphaAns},
		Assistant:           betaAns,
		Usage:               &harness.Usage{InputTokens: 100, OutputTokens: 50},
	}); err != nil {
		t.Fatal(err)
	}
	mBeta, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-switch",
		Envelope: beta,
		History:  []harness.Message{alphaAns, betaAns},
	})
	if err != nil || mBeta.Baseline.Kind != tokenmeter.BaselineUsage || mBeta.Baseline.Tokens != 150 {
		t.Fatalf("beta measurement = (%+v, %v)", mBeta, err)
	}

	switchedBack, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-switch",
		Envelope: alpha,
		History:  []harness.Message{alphaAns, betaAns},
	})
	if err != nil || switchedBack.Baseline.Kind != tokenmeter.BaselineEstimated || switchedBack.SurfaceDeltaTokens != 0 {
		t.Fatalf("switched back = (%+v, %v), want estimated with delta 0", switchedBack, err)
	}
}

func TestTokenMeterInvalidatesUsageOnCanonicalEnvelopeChange(t *testing.T) {
	meter := tokenmeter.New(tokenmeter.Options{})
	base := tokenmeter.RequestEnvelope{
		Provider:        "mock",
		Model:           "deepseek-v4-flash",
		MaxOutputTokens: 4096,
	}
	ans := harness.TextAssistantMessage("ok")
	if _, err := meter.RecordAnchor(t.Context(), "t-env", tokenmeter.RecordAnchorInput{
		Envelope:  base,
		Assistant: ans,
		Usage:     &harness.Usage{InputTokens: 20, OutputTokens: 14},
	}); err != nil {
		t.Fatal(err)
	}

	emptyToolsSlice := base
	emptyToolsSlice.Tools = []harness.ToolSchema{}
	if m, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-env", Envelope: emptyToolsSlice, History: []harness.Message{ans},
	}); err != nil || m.Baseline.Kind != tokenmeter.BaselineUsage {
		t.Fatalf("empty tools slice should match nil tools: (%+v, %v)", m, err)
	}

	differentModel := base
	differentModel.Model = "deepseek-v4-pro"
	if m, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-env", Envelope: differentModel, History: []harness.Message{ans},
	}); err != nil || m.Baseline.Kind != tokenmeter.BaselineEstimated {
		t.Fatalf("different model should invalidate usage: (%+v, %v)", m, err)
	}

	differentEffort := base
	differentEffort.Effort = "high"
	if m, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-env", Envelope: differentEffort, History: []harness.Message{ans},
	}); err != nil || m.Baseline.Kind != tokenmeter.BaselineEstimated {
		t.Fatalf("different effort should invalidate usage: (%+v, %v)", m, err)
	}

	withTool := base
	withTool.Tools = []harness.ToolSchema{readToolSchema()}
	if m, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-env", Envelope: withTool, History: []harness.Message{ans},
	}); err != nil || m.Baseline.Kind != tokenmeter.BaselineEstimated {
		t.Fatalf("added tool should invalidate usage: (%+v, %v)", m, err)
	}

	reorderedToolA := harness.ToolSchema{
		Name:        "search",
		InputSchema: json.RawMessage(`{"b":2, "a": 1}`),
	}
	reorderedToolB := harness.ToolSchema{
		Name:        "search",
		InputSchema: json.RawMessage(`{"a":1,"b":2}`),
	}
	if !tokenmeter.EnvelopeEquals(mockEnvelope("m", reorderedToolA), mockEnvelope("m", reorderedToolB)) {
		t.Fatal("expected canonical JSON schema key order normalization to match")
	}
}

func TestTokenMeterSignedDeltasAcrossAppendReplaceAndEmptyAssistant(t *testing.T) {
	meter := tokenmeter.New(tokenmeter.Options{})
	env := mockEnvelope("deepseek-v4-flash")
	longAns := harness.TextAssistantMessage(strings.Repeat("long provider answer ", 100))
	if _, err := meter.RecordAnchor(t.Context(), "t-delta", tokenmeter.RecordAnchorInput{
		Envelope:  env,
		Assistant: longAns,
		Usage:     &harness.Usage{InputTokens: 5000, OutputTokens: 800},
	}); err != nil {
		t.Fatal(err)
	}
	appended, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-delta",
		Envelope: env,
		History:  []harness.Message{longAns, harness.UserMessage{Text: "new tail"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if appended.Baseline.Kind != tokenmeter.BaselineUsage || appended.SurfaceDeltaTokens <= 0 {
		t.Fatalf("appended = %+v, want usage baseline with positive delta", appended)
	}

	replaced, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-delta",
		Envelope: env,
		History:  []harness.Message{harness.UserMessage{Text: "replacement"}, harness.UserMessage{Text: "new tail"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if replaced.SurfaceDeltaTokens >= 0 || replaced.TotalTokens >= appended.TotalTokens {
		t.Fatalf("replaced = %+v, want negative delta and lower total than %d", replaced, appended.TotalTokens)
	}
	assertSurfaceTotal(t, replaced)

	emptyAns := harness.AssistantMessage{}
	emptyM, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		Envelope: env,
		History:  []harness.Message{emptyAns},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(emptyM.Nodes) != 1 || emptyM.Nodes[0].Tokens != 0 || emptyM.Nodes[0].HeuristicTokens != 0 || emptyM.SurfaceTokens != 0 {
		t.Fatalf("empty assistant measurement = %+v, want 0", emptyM)
	}
}

func TestTokenMeterExtensionPostModelAndCrossWorkerHydration(t *testing.T) {
	var persisted *tokenmeter.Anchor
	meter1 := tokenmeter.New(tokenmeter.Options{
		OnAnchor: func(_ context.Context, _ harness.ThreadID, anchor tokenmeter.Anchor) {
			copied := anchor
			persisted = &copied
		},
	})
	pipeline, err := harness.NewExtensionBuilder().Use(meter1).Build()
	if err != nil {
		t.Fatal(err)
	}
	tools := []harness.ToolSchema{readToolSchema()}
	prompt := harness.AssembledPrompt{System: "Work."}
	history := []harness.Message{harness.UserMessage{Text: "hello"}}
	assistant := harness.TextAssistantMessage("world")
	_, err = pipeline.RunPostModel(t.Context(), harness.PostModelRequest{
		ThreadID:                 "t-ext",
		Provider:                 "anthropic",
		ModelID:                  "claude-sonnet",
		APIBackend:               "messages",
		Effort:                   "medium",
		ReservedCompletionTokens: 4096,
		Tools:                    tools,
		Prompt:                   prompt,
		History:                  history,
		Assistant:                assistant,
		Usage:                    &harness.Usage{InputTokens: 4000, CachedInputTokens: 5000, OutputTokens: 200},
	})
	if err != nil {
		t.Fatal(err)
	}
	if persisted == nil || persisted.Usage == nil || tokenmeter.UsageTokens(*persisted.Usage) != 9200 {
		t.Fatalf("persisted anchor = %+v, want usage total 9200", persisted)
	}

	meter2 := tokenmeter.New(tokenmeter.Options{})
	meter2.HydrateAnchor("t-ext", persisted)
	nextMsg := harness.UserMessage{Text: "follow up"}
	m, err := meter2.Measure(t.Context(), tokenmeter.MeasureRequest{
		ThreadID: "t-ext",
		Envelope: tokenmeter.RequestEnvelope{
			Provider:        "anthropic",
			Model:           "claude-sonnet",
			APIBackend:      "messages",
			Effort:          "medium",
			MaxOutputTokens: 4096,
			Tools:           tools,
		},
		Prompt:  prompt,
		History: append(append(history, assistant), nextMsg),
	})
	if err != nil {
		t.Fatal(err)
	}
	if m.Baseline.Kind != tokenmeter.BaselineUsage || m.Baseline.Tokens != 9200 {
		t.Fatalf("hydrated baseline = %+v, want usage(9200)", m.Baseline)
	}
	if m.SurfaceDeltaTokens != meter2.EstimateMessage(nextMsg) {
		t.Fatalf("hydrated delta = %d, want %d", m.SurfaceDeltaTokens, meter2.EstimateMessage(nextMsg))
	}
	if m.TotalTokens != 9200+meter2.EstimateMessage(nextMsg) {
		t.Fatalf("hydrated total = %d, want %d", m.TotalTokens, 9200+meter2.EstimateMessage(nextMsg))
	}

	meter2.ResetThread("t-ext")
	if _, ok := meter2.Anchor("t-ext"); ok {
		t.Fatal("expected ResetThread to clear anchor")
	}
}

func TestTokenMeterSingleStepAnchorIsolation(t *testing.T) {
	meter := tokenmeter.New(tokenmeter.Options{})
	env := mockEnvelope("m1")
	ans := harness.TextAssistantMessage("ok")
	if _, err := meter.RecordAnchor(t.Context(), "t1", tokenmeter.RecordAnchorInput{Envelope: env, Assistant: ans}); err != nil {
		t.Fatal(err)
	}
	if _, ok := meter.Anchor("t1"); !ok {
		t.Fatal("expected active thread t1 anchor to be present")
	}
	if _, ok := meter.Anchor("t2"); ok {
		t.Fatal("expected inactive thread t2 anchor to be absent")
	}
	if _, err := meter.RecordAnchor(t.Context(), "t2", tokenmeter.RecordAnchorInput{Envelope: env, Assistant: ans}); err != nil {
		t.Fatal(err)
	}
	if _, ok := meter.Anchor("t2"); !ok {
		t.Fatal("expected newly active thread t2 anchor to be present")
	}
	if _, ok := meter.Anchor("t1"); ok {
		t.Fatal("expected previous thread t1 anchor to be replaced")
	}
	meter.ResetThread("t1")
	if _, ok := meter.Anchor("t2"); !ok {
		t.Fatal("resetting non-active thread t1 must not clear t2")
	}
	meter.ResetThread("t2")
	if _, ok := meter.Anchor("t2"); ok {
		t.Fatal("expected ResetThread(t2) to clear active anchor")
	}
}

func TestTokenMeterPostModelPricingErrorClearsStaleAnchorAndPropagates(t *testing.T) {
	failPricing := false
	meter := tokenmeter.New(tokenmeter.Options{
		ResolvePricing: func(_ context.Context, _ tokenmeter.RouteTarget) tokenmeter.RoutePricing {
			return tokenmeter.RoutePricing{
				Images: tokenmeter.ImageRequestPricingFunc(func(images []tokenmeter.ImageOccurrence) ([]tokenmeter.ImagePrice, error) {
					if failPricing {
						return nil, nil
					}
					prices := make([]tokenmeter.ImagePrice, len(images))
					for i := range images {
						prices[i] = tokenmeter.ImagePrice{VisualTokens: 100, Text: "img"}
					}
					return prices, nil
				}),
			}
		},
	})
	pipeline, err := harness.NewExtensionBuilder().Use(meter).Build()
	if err != nil {
		t.Fatal(err)
	}
	_, err = pipeline.RunPostModel(t.Context(), harness.PostModelRequest{
		ThreadID:  "t-err",
		Provider:  "mock",
		ModelID:   "vision",
		History:   []harness.Message{harness.UserMessage{Text: "first"}},
		Assistant: harness.TextAssistantMessage("ok"),
		Usage:     &harness.Usage{InputTokens: 5000, OutputTokens: 100},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := meter.Anchor("t-err"); !ok {
		t.Fatal("expected initial anchor to be recorded")
	}

	failPricing = true
	_, err = pipeline.RunPostModel(t.Context(), harness.PostModelRequest{
		ThreadID: "t-err",
		Provider: "mock",
		ModelID:  "vision",
		History: []harness.Message{
			harness.UserMessage{
				Blocks: []harness.UserContentBlock{{Type: "image", MediaType: "image/png", FileID: "f1"}},
			},
		},
		Assistant: harness.TextAssistantMessage("ok2"),
		Usage:     &harness.Usage{InputTokens: 9000, OutputTokens: 100},
	})
	if !errors.Is(err, tokenmeter.ErrImagePricingMismatch) {
		t.Fatalf("RunPostModel err = %v, want ErrImagePricingMismatch", err)
	}
	if _, ok := meter.Anchor("t-err"); ok {
		t.Fatal("stale prior anchor must be cleared when PostModel RecordAnchor fails")
	}
}
