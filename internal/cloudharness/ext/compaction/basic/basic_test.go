package basic_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/basic"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/pruner"
)

func intPtr(v int) *int {
	return &v
}

func floatPtr(v float64) *float64 {
	return &v
}

func strPtr(v string) *string {
	return &v
}

func boolPtr(v bool) *bool {
	return &v
}

func smallPruner(t *testing.T) *pruner.Pruner {
	t.Helper()
	p, err := pruner.New(pruner.Config{
		ThresholdChars: intPtr(50),
		HeadChars:      intPtr(4),
		TailChars:      intPtr(3),
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func testImageBlock(name string) harness.UserContentBlock {
	return harness.UserContentBlock{
		Type:      "image",
		MediaType: "image/png",
		Data:      "img-" + name,
		FileID:    name,
	}
}

func testConversationHistory(turns int, body string) []harness.Message {
	if body == "" {
		body = strings.Repeat("fixture ", 40)
	}
	history := make([]harness.Message, 0, turns*2)
	for turn := 1; turn <= turns; turn++ {
		history = append(history,
			harness.UserMessage{Text: fmt.Sprintf("%s user %d", body, turn)}, harness.TextAssistantMessage(fmt.Sprintf("%s assistant %d", body, turn)),
		)
	}
	return history
}

func testToolConversationHistory(turns int) []harness.Message {
	history := make([]harness.Message, 0, turns*3)
	for turn := 1; turn <= turns; turn++ {
		callID := harness.ToolCallID(fmt.Sprintf("call-%d", turn))
		history = append(history,
			harness.UserMessage{Text: strings.Repeat(fmt.Sprintf("request %d ", turn), 300)}, harness.NewAssistantMessage([]harness.
				AssistantBlock{harness.
				TextAssistantBlock(strings.Repeat(fmt.Sprintf("calling %d ",
					turn), 300)), harness.
				ToolCallAssistantBlock(harness.ToolCall{ID: callID, Name: "read",
					Arguments: "{}"})}),

			harness.ToolResult{CallID: callID, Text: strings.Repeat(fmt.Sprintf("result %d ", turn), 300)},
		)
	}
	return history
}

func stubSummarizer(summary string, err error) (basic.Summarizer, *[]basic.SummarizationInput) {
	var calls []basic.SummarizationInput
	return basic.SummarizerFunc(func(_ context.Context, input basic.SummarizationInput) (basic.SummaryResult, error) {
		calls = append(calls, input)
		if err != nil {
			return basic.SummaryResult{}, err
		}
		return basic.SummaryResult{
			Summary:  summary,
			Provider: input.Provider,
			Model:    input.Model,
		}, nil
	}), &calls
}

type routeVisualTokenMeter struct {
	tokensPerImage int64
}

func (m routeVisualTokenMeter) MeasureHistory(prompt harness.AssembledPrompt, history []harness.Message) compaction.HistoryMeasurement {
	msgTokens := make([]int64, len(history))
	total := harness.EstimatePromptTokens(prompt.System, nil, prompt.RuntimeReminder)
	for i, msg := range history {
		tokens := m.EstimateMessage(msg)
		msgTokens[i] = tokens
		total += tokens
	}
	return compaction.HistoryMeasurement{TotalTokens: total, MessageTokens: msgTokens}
}

func (m routeVisualTokenMeter) EstimateMessage(msg harness.Message) int64 {
	tokens := harness.EstimateMessageTokens(msg)
	switch value := msg.(type) {
	case harness.UserMessage:
		for _, block := range value.Blocks {
			if block.Type == "image" && !block.Offloaded {
				tokens += m.tokensPerImage
			}
		}
	case harness.ToolResult:
		for _, item := range value.Media {
			if !item.Offloaded {
				tokens += m.tokensPerImage
			}
		}
	}
	return tokens
}

func TestBasicConfigRejectsInvalidPoliciesAndSpecs(t *testing.T) {
	model := "test-model"
	badConfigs := []struct {
		name string
		cfg  basic.Config
		want string
	}{
		{
			name: "zero summary cap inherited from headroom",
			cfg:  basic.Config{PolicyConfig: basic.PolicyConfig{HeadroomTokens: intPtr(0)}},
			want: "maxTokens",
		},
		{
			name: "model policy zero summary cap inherited from headroom",
			cfg: basic.Config{
				ModelPolicies: []basic.ModelPolicyConfig{{
					Provider:     model,
					Model:        model,
					PolicyConfig: basic.PolicyConfig{HeadroomTokens: intPtr(0)},
				}},
			},
			want: "modelPolicies[0].maxTokens",
		},
		{
			name: "maxTokens zero",
			cfg:  basic.Config{PolicyConfig: basic.PolicyConfig{MaxTokens: intPtr(0)}},
			want: "maxTokens",
		},
		{
			name: "negative headroom",
			cfg:  basic.Config{PolicyConfig: basic.PolicyConfig{HeadroomTokens: intPtr(-1)}},
			want: "headroomTokens",
		},
		{
			name: "negative compactionRetries",
			cfg:  basic.Config{PolicyConfig: basic.PolicyConfig{CompactionRetries: intPtr(-1)}},
			want: "compactionRetries",
		},
		{
			name: "negative maxOverflowRetries",
			cfg:  basic.Config{PolicyConfig: basic.PolicyConfig{MaxOverflowRetries: intPtr(-1)}},
			want: "maxOverflowRetries",
		},
		{
			name: "only summarizationProvider set",
			cfg:  basic.Config{PolicyConfig: basic.PolicyConfig{SummarizationProvider: strPtr(model)}},
			want: "must be set together",
		},
		{
			name: "only summarizationModel set",
			cfg:  basic.Config{PolicyConfig: basic.PolicyConfig{SummarizationModel: strPtr(model)}},
			want: "must be set together",
		},
		{
			name: "empty provider with non-empty model",
			cfg: basic.Config{PolicyConfig: basic.PolicyConfig{
				SummarizationProvider: strPtr(""),
				SummarizationModel:    strPtr(model),
			}},
			want: "must be set together",
		},
		{
			name: "thresholdRatio zero",
			cfg:  basic.Config{PolicyConfig: basic.PolicyConfig{ThresholdRatio: floatPtr(0)}},
			want: "(0, 1]",
		},
		{
			name: "thresholdRatio above one",
			cfg:  basic.Config{PolicyConfig: basic.PolicyConfig{ThresholdRatio: floatPtr(1.1)}},
			want: "(0, 1]",
		},
		{
			name: "thresholdRatio NaN",
			cfg:  basic.Config{PolicyConfig: basic.PolicyConfig{ThresholdRatio: floatPtr(math.NaN())}},
			want: "(0, 1]",
		},
		{
			name: "retainRatio >= default thresholdRatio",
			cfg:  basic.Config{PolicyConfig: basic.PolicyConfig{RetainRatio: floatPtr(0.9)}},
			want: "must be less than",
		},
		{
			name: "default retainRatio >= thresholdRatio",
			cfg:  basic.Config{PolicyConfig: basic.PolicyConfig{ThresholdRatio: floatPtr(0.1)}},
			want: "must be less than",
		},
		{
			name: "negative retainTokens",
			cfg:  basic.Config{PolicyConfig: basic.PolicyConfig{RetainTokens: intPtr(-1)}},
			want: "retainTokens",
		},
		{
			name: "retainRatio and retainTokens mutually exclusive",
			cfg: basic.Config{PolicyConfig: basic.PolicyConfig{
				RetainRatio:  floatPtr(0.2),
				RetainTokens: intPtr(100),
			}},
			want: "mutually exclusive",
		},
		{
			name: "empty provider in modelPolicies",
			cfg:  basic.Config{ModelPolicies: []basic.ModelPolicyConfig{{Provider: "", Model: model}}},
			want: "provider must be a non-empty string",
		},
		{
			name: "empty model in modelPolicies",
			cfg:  basic.Config{ModelPolicies: []basic.ModelPolicyConfig{{Provider: model, Model: ""}}},
			want: "model must be a non-empty string",
		},
		{
			name: "duplicate modelPolicies target",
			cfg: basic.Config{
				ModelPolicies: []basic.ModelPolicyConfig{
					{Provider: model, Model: model},
					{Provider: model, Model: model},
				},
			},
			want: "duplicate model policy",
		},
		{
			name: "modelPolicy retainRatio conflict with inherited thresholdRatio",
			cfg: basic.Config{
				ModelPolicies: []basic.ModelPolicyConfig{{
					Provider:     model,
					Model:        model,
					PolicyConfig: basic.PolicyConfig{RetainRatio: floatPtr(0.9)},
				}},
			},
			want: "modelPolicies[0]",
		},
	}
	for _, tc := range badConfigs {
		t.Run(tc.name, func(t *testing.T) {
			_, err := basic.ResolveConfig(tc.cfg)
			if !errors.Is(err, basic.ErrInvalidConfig) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ResolveConfig err = %v, want %q", err, tc.want)
			}
		})
	}

	resolved, err := basic.ResolveConfig(basic.Config{})
	if err != nil {
		t.Fatal(err)
	}
	policy := basic.ResolveTargetPolicy(resolved, basic.ModelTarget{Provider: model, Model: model})
	for _, tc := range []struct {
		name     string
		window   int
		reserved int
		want     string
	}{
		{name: "zero context window", window: 0, reserved: 0, want: "positive integer"},
		{name: "negative reserved", window: 1_000, reserved: -1, want: "non-negative integer"},
		{name: "reserve equals window", window: 1_000, reserved: 1_000, want: "leaving no message budget"},
		{name: "reserve exceeds window", window: 1_000, reserved: 1_500, want: "leaving no message budget"},
	} {
		if _, err := basic.ResolveCompactSpec(policy, tc.window, tc.reserved); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: ResolveCompactSpec err = %v, want %q", tc.name, err, tc.want)
		}
	}

	for _, headroom := range []int{500, 501} {
		cfg, err := basic.ResolveConfig(basic.Config{
			PolicyConfig: basic.PolicyConfig{HeadroomTokens: intPtr(headroom)},
		})
		if err != nil {
			t.Fatal(err)
		}
		p := basic.ResolveTargetPolicy(cfg, basic.ModelTarget{Provider: model, Model: model})
		if _, err := basic.ResolveCompactSpec(p, 1_000, 500); err == nil || !strings.Contains(err.Error(), "leaving no pressure budget") {
			t.Fatalf("headroom %d err = %v, want leaving no pressure budget", headroom, err)
		}
	}

	ratioConflictCfg, err := basic.ResolveConfig(basic.Config{
		PolicyConfig: basic.PolicyConfig{HeadroomTokens: intPtr(420)},
	})
	if err != nil {
		t.Fatal(err)
	}
	ratioConflictPolicy := basic.ResolveTargetPolicy(ratioConflictCfg, basic.ModelTarget{Provider: model, Model: model})
	if _, err := basic.ResolveCompactSpec(ratioConflictPolicy, 1_000, 500); err == nil || !strings.Contains(err.Error(), "retainTokens (80) must be less than threshold tokens 80") {
		t.Fatalf("ratio retention conflict err = %v", err)
	}
}

func TestBasicConfigDefaultsOverridesAndScaling(t *testing.T) {
	resolved, err := basic.ResolveConfig(basic.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if resolved.ThresholdRatio != 0.8 ||
		resolved.HeadroomTokens != 65_536 ||
		resolved.HasRetainTokens ||
		resolved.RetainRatio != 0.16 ||
		resolved.MaxTokens != 65_536 ||
		resolved.CompactionRetries != 1 ||
		resolved.MaxOverflowRetries != 1 ||
		!resolved.Auto {
		t.Fatalf("unexpected defaults: %+v", resolved)
	}

	defaultPolicy := basic.ResolveTargetPolicy(resolved, basic.ModelTarget{Provider: "mock", Model: "mock"})
	scalingCases := []struct {
		window    int
		output    int
		threshold int
		retained  int
	}{
		{1_048_576, 256_000, 727_040, 126_812},
		{1_000_000, 0, 800_000, 160_000},
		{1_000_000, 100_000, 800_000, 144_000},
		{1_000_000, 134_464, 800_000, 138_485},
		{1_000_000, 256_000, 678_464, 119_040},
	}
	for _, tc := range scalingCases {
		spec, err := basic.ResolveCompactSpec(defaultPolicy, tc.window, tc.output)
		if err != nil {
			t.Fatal(err)
		}
		if spec.ThresholdTokens != tc.threshold || spec.RetainTokens != tc.retained {
			t.Fatalf("window=%d output=%d -> (threshold=%d, retain=%d), want (%d, %d)",
				tc.window, tc.output, spec.ThresholdTokens, spec.RetainTokens, tc.threshold, tc.retained)
		}
	}

	overrideCfg, err := basic.ResolveConfig(basic.Config{
		PolicyConfig: basic.PolicyConfig{
			HeadroomTokens:        intPtr(0),
			MaxTokens:             intPtr(8192),
			ThresholdRatio:        floatPtr(0.8),
			RetainRatio:           floatPtr(0.1),
			SummarizationProvider: strPtr("default-provider"),
			SummarizationModel:    strPtr("default-model"),
		},
		ModelPolicies: []basic.ModelPolicyConfig{
			{
				Provider: "small-provider",
				Model:    "shared-id",
				PolicyConfig: basic.PolicyConfig{
					ThresholdRatio:        floatPtr(0.5),
					HeadroomTokens:        intPtr(600),
					RetainTokens:          intPtr(120),
					SummarizationProvider: strPtr(""),
					SummarizationModel:    strPtr(""),
				},
			},
			{
				Provider: "replace-provider",
				Model:    "shared-id",
				PolicyConfig: basic.PolicyConfig{
					SummarizationProvider: strPtr("replacement-provider"),
					SummarizationModel:    strPtr("replacement-model"),
					MaxTokens:             intPtr(512),
					CompactionRetries:     intPtr(2),
					MaxOverflowRetries:    intPtr(3),
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	smallPolicy := basic.ResolveTargetPolicy(overrideCfg, basic.ModelTarget{Provider: "small-provider", Model: "shared-id"})
	smallSpec, err := basic.ResolveCompactSpec(smallPolicy, 1_000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if smallSpec.ThresholdTokens != 400 || smallSpec.RetainTokens != 120 || smallSpec.SummarizationProvider != "" || smallSpec.SummarizationModel != "" {
		t.Fatalf("smallSpec = %+v", smallSpec)
	}
	replacePolicy := basic.ResolveTargetPolicy(overrideCfg, basic.ModelTarget{Provider: "replace-provider", Model: "shared-id"})
	if replacePolicy.SummarizationProvider != "replacement-provider" || replacePolicy.SummarizationModel != "replacement-model" || replacePolicy.MaxTokens != 512 || replacePolicy.CompactionRetries != 2 || replacePolicy.MaxOverflowRetries != 3 {
		t.Fatalf("replacePolicy = %+v", replacePolicy)
	}
	otherPolicy := basic.ResolveTargetPolicy(overrideCfg, basic.ModelTarget{Provider: "other-provider", Model: "shared-id"})
	if otherPolicy.SummarizationProvider != "default-provider" || otherPolicy.SummarizationModel != "default-model" {
		t.Fatalf("otherPolicy = %+v", otherPolicy)
	}
}

func TestBasicRegionValidationAndCancellation(t *testing.T) {
	toolHistory := testToolConversationHistory(2)
	if err := basic.ValidateRegion(nil, 0, 0); !errors.Is(err, basic.ErrInvalidRegion) {
		t.Fatalf("empty history err = %v", err)
	}
	if err := basic.ValidateRegion(toolHistory, 3, 1); !errors.Is(err, basic.ErrInvalidRegion) {
		t.Fatalf("reversed range err = %v", err)
	}
	if err := basic.ValidateRegion(toolHistory, 2, 2); !errors.Is(err, basic.ErrInvalidRegion) {
		t.Fatalf("unbalanced start err = %v", err)
	}
	if err := basic.ValidateRegion(toolHistory, 0, 1); !errors.Is(err, basic.ErrInvalidRegion) {
		t.Fatalf("unbalanced end err = %v", err)
	}

	if _, err := basic.SelectCompactableRange(toolHistory, compaction.HistoryMeasurement{MessageTokens: []int64{1}}, 10); !errors.Is(err, basic.ErrInvalidRegion) {
		t.Fatalf("mismatched meter surface err = %v", err)
	}

	emptySummarizer, _ := stubSummarizer("   \n\t ", nil)
	engine, err := basic.NewEngine(basic.Options{
		Config:     basic.Config{Auto: boolPtr(false)},
		Summarizer: emptySummarizer,
	})
	if err != nil {
		t.Fatal(err)
	}
	history := testConversationHistory(4, "")
	if _, err := engine.CompactRegion(t.Context(), basic.CompactRequest{
		ThreadID: "t-empty-sum",
		Target:   basic.ModelTarget{Provider: "mock", Model: "mock"},
		History:  history,
	}, 0, 3); !errors.Is(err, basic.ErrEmptySummary) {
		t.Fatalf("empty summary err = %v, want ErrEmptySummary", err)
	}

	hugeSummarizer, _ := stubSummarizer(strings.Repeat("expanded summary ", 500), nil)
	nonShrinkEngine, err := basic.NewEngine(basic.Options{
		Config:     basic.Config{Auto: boolPtr(false)},
		Summarizer: hugeSummarizer,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := nonShrinkEngine.CompactRegion(t.Context(), basic.CompactRequest{
		ThreadID: "t-non-shrink",
		Target:   basic.ModelTarget{Provider: "mock", Model: "mock"},
		History:  history,
	}, 0, 3); !errors.Is(err, basic.ErrSummaryNotSmaller) {
		t.Fatalf("non-shrinking summary err = %v, want ErrSummaryNotSmaller", err)
	}

	cancelledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	sum, calls := stubSummarizer("checkpoint", nil)
	cancelEngine, err := basic.NewEngine(basic.Options{
		Config:     basic.Config{Auto: boolPtr(false)},
		Summarizer: sum,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cancelEngine.CompactNow(cancelledCtx, basic.CompactRequest{
		ThreadID: "t-cancel",
		Target:   basic.ModelTarget{Provider: "mock", Model: "mock"},
		History:  history,
	}, "cmd-1"); !errors.Is(err, context.Canceled) || len(*calls) != 0 {
		t.Fatalf("pre-cancelled CompactNow = err:%v calls:%d", err, len(*calls))
	}

	started := make(chan struct{})
	release := make(chan struct{})
	gateEngine, err := basic.NewEngine(basic.Options{
		Config: basic.Config{Auto: boolPtr(false)},
		Summarizer: basic.SummarizerFunc(func(_ context.Context, _ basic.SummarizationInput) (basic.SummaryResult, error) {
			close(started)
			<-release
			return basic.SummaryResult{Summary: "ok"}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, runErr := gateEngine.CompactNow(t.Context(), basic.CompactRequest{
			ThreadID: "t-lock",
			Target:   basic.ModelTarget{Provider: "mock", Model: "mock"},
			History:  history,
		}, "")
		done <- runErr
	}()
	<-started
	_, busyErr := gateEngine.CompactNow(t.Context(), basic.CompactRequest{
		ThreadID: "t-lock",
		Target:   basic.ModelTarget{Provider: "mock", Model: "mock"},
		History:  history,
	}, "")
	close(release)
	if !errors.Is(busyErr, basic.ErrCompactionInactive) {
		t.Fatalf("concurrent compaction err = %v, want ErrCompactionInactive", busyErr)
	}
	if firstErr := <-done; firstErr != nil {
		t.Fatalf("first compaction err = %v", firstErr)
	}
}

func TestBasicPressureRetentionPrunerAndToolPairing(t *testing.T) {
	sum, calls := stubSummarizer("small checkpoint", nil)
	engine, err := basic.NewEngine(basic.Options{
		Config: basic.Config{
			Auto: boolPtr(false),
			PolicyConfig: basic.PolicyConfig{
				HeadroomTokens: intPtr(0),
				MaxTokens:      intPtr(8192),
				ThresholdRatio: floatPtr(0.5),
				RetainTokens:   intPtr(180),
			},
		},
		Summarizer: sum,
	})
	if err != nil {
		t.Fatal(err)
	}

	if res, _, err := engine.CompactIfNeeded(t.Context(), basic.CompactRequest{
		ThreadID:      "t-short",
		Target:        basic.ModelTarget{Provider: "mock", Model: "mock"},
		ContextWindow: 1_000,
		History:       testConversationHistory(2, ""),
	}, compaction.TriggerPressure); err != nil || res != nil {
		t.Fatalf("below threshold = (%+v, %v), want nil", res, err)
	}

	res, updated, err := engine.CompactIfNeeded(t.Context(), basic.CompactRequest{
		ThreadID:      "t-pressure",
		Target:        basic.ModelTarget{Provider: "mock", Model: "mock"},
		ContextWindow: 1_000,
		History:       testConversationHistory(4, ""),
	}, compaction.TriggerPressure)
	if err != nil || res == nil || len(updated) >= 8 || res.Start != 0 || res.ShadowedCount <= 2 {
		t.Fatalf("above threshold compaction = (%+v, len=%d, err=%v)", res, len(updated), err)
	}
	checkpoint, ok := updated[0].(harness.UserMessage)
	if !ok || !compaction.IsCompactCheckpointSource(checkpoint.Source) || !strings.Contains(checkpoint.Text, compaction.SummaryOpenTag) {
		t.Fatalf("unexpected head checkpoint: %+v", updated[0])
	}

	toolHist := testToolConversationHistory(3)
	toolMeasurement := compaction.DefaultTokenMeter{}.MeasureHistory(harness.AssembledPrompt{}, toolHist)
	rng, err := basic.SelectCompactableRange(toolHist, toolMeasurement, 50)
	if err != nil || rng == nil {
		t.Fatalf("SelectCompactableRange tool history = (%+v, %v)", rng, err)
	}
	if balanced, err := compaction.ToolPairingBalancedAfter(toolHist, rng.End); err != nil || !balanced {
		t.Fatalf("selected range end %d is not tool-pairing balanced: (%t, %v)", rng.End, balanced, err)
	}

	runtimeSnapshotHistory := []harness.Message{
		harness.UserMessage{Text: "older user message"}, harness.TextAssistantMessage("older assistant reply"), harness.UserMessage{Text: "latest user request"},
		harness.UserMessage{
			Text: "Current runtime context. This snapshot supersedes earlier runtime-context snapshots.\n\n" + strings.Repeat("x", 4000),
			Source: &harness.UserMessageSource{
				Kind:     harness.MessageSourceRuntimeContext,
				Form:     "snapshot",
				Sections: []harness.ContextSection{{Name: "working-directory", Text: strings.Repeat("x", 4000)}},
			},
		},
	}
	runtimeMeasurement := compaction.HistoryMeasurement{
		MessageTokens: []int64{20, 20, 20, 1_500},
	}
	runtimeRange, err := basic.SelectCompactableRange(runtimeSnapshotHistory, runtimeMeasurement, 500)
	if err != nil || runtimeRange == nil {
		t.Fatalf("SelectCompactableRange with trailing runtime-context = (%+v, %v), want compactable prefix", runtimeRange, err)
	}
	if runtimeRange.Start != 0 || runtimeRange.End != 1 {
		t.Fatalf("SelectCompactableRange compacted latest user request: got [%d..%d], want [0..1]", runtimeRange.Start, runtimeRange.End)
	}

	indivisible := []harness.Message{harness.NewAssistantMessage([]harness.
		AssistantBlock{harness.
		ToolCallAssistantBlock(harness.ToolCall{ID: "single", Name: "read", Arguments: "{}"})}),

		harness.ToolResult{CallID: "single", Text: "result"},
	}
	if res, _, err := engine.CompactIfNeeded(t.Context(), basic.CompactRequest{
		ThreadID: "t-indivisible",
		Target:   basic.ModelTarget{Provider: "mock", Model: "mock"},
		History:  indivisible,
	}, compaction.TriggerContextOverflow); err != nil || res != nil {
		t.Fatalf("forced overflow on indivisible pair = (%+v, %v), want nil", res, err)
	}

	noWindowEngine, err := basic.NewEngine(basic.Options{
		Config: basic.Config{
			Auto: boolPtr(false),
			PolicyConfig: basic.PolicyConfig{
				HeadroomTokens: intPtr(0),
				MaxTokens:      intPtr(8192),
			},
		},
		Summarizer: sum,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := noWindowEngine.CompactIfNeeded(t.Context(), basic.CompactRequest{
		ThreadID: "t-no-window",
		Target:   basic.ModelTarget{Provider: "unknown", Model: "model"},
		History:  testConversationHistory(4, ""),
	}, compaction.TriggerPressure); err == nil || !strings.Contains(err.Error(), "no context capacity") {
		t.Fatalf("proactive pressure without window err = %v, want no context capacity", err)
	}
	if res, _, err := noWindowEngine.CompactIfNeeded(t.Context(), basic.CompactRequest{
		ThreadID: "t-no-window",
		Target:   basic.ModelTarget{Provider: "unknown", Model: "model"},
		History:  testConversationHistory(4, ""),
	}, compaction.TriggerContextOverflow); err != nil || res == nil {
		t.Fatalf("overflow without window should still compact: (%+v, %v)", res, err)
	}

	*calls = nil
	prunerEngine, err := basic.NewEngine(basic.Options{
		Config: basic.Config{
			Auto: boolPtr(false),
			PolicyConfig: basic.PolicyConfig{
				HeadroomTokens: intPtr(0),
				MaxTokens:      intPtr(8192),
				ThresholdRatio: floatPtr(0.5),
				RetainTokens:   intPtr(100),
			},
		},
		Pruner:     smallPruner(t),
		Summarizer: sum,
	})
	if err != nil {
		t.Fatal(err)
	}
	oversized := []harness.Message{
		harness.UserMessage{Text: "older"}, harness.NewAssistantMessage([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(harness.ToolCall{ID: "big", Name: "bash",
				Arguments: "{}",
			})}),

		harness.ToolResult{CallID: "big", Text: strings.Repeat("X", 3_000)},
	}
	if res, updated, err := prunerEngine.CompactIfNeeded(t.Context(), basic.CompactRequest{
		ThreadID:      "t-prune-below",
		Target:        basic.ModelTarget{Provider: "mock", Model: "mock"},
		ContextWindow: 100_000,
		History:       oversized,
	}, compaction.TriggerPressure); err != nil || res != nil || updated != nil {
		t.Fatalf("below pressure should not prune opportunistically: (%+v, %+v, %v)", res, updated, err)
	}
	res, prunedOnly, err := prunerEngine.CompactIfNeeded(t.Context(), basic.CompactRequest{
		ThreadID:      "t-prune-clears",
		Target:        basic.ModelTarget{Provider: "mock", Model: "mock"},
		ContextWindow: 1_000,
		History:       oversized,
	}, compaction.TriggerPressure)
	if err != nil || res != nil || prunedOnly == nil || len(*calls) != 0 {
		t.Fatalf("pruner clearing pressure should skip summary: res=%+v updated=%v calls=%d err=%v", res, prunedOnly != nil, len(*calls), err)
	}
	if !strings.Contains(prunedOnly[2].(harness.ToolResult).Text, pruner.Marker) {
		t.Fatalf("expected pruned marker in tool result: %+v", prunedOnly[2])
	}
}

func TestBasicAutomaticListenersOverflowRecoveryAndModelSwitch(t *testing.T) {
	var warns []string
	summaryCalls := 0
	var summaryTargets []basic.ModelTarget
	var summaryErr error
	summaryText := "RECOVERY CHECKPOINT"

	engine, err := basic.NewEngine(basic.Options{
		Config: basic.Config{
			PolicyConfig: basic.PolicyConfig{
				HeadroomTokens:     intPtr(0),
				MaxTokens:          intPtr(8192),
				ThresholdRatio:     floatPtr(0.5),
				RetainTokens:       intPtr(100),
				CompactionRetries:  intPtr(1),
				MaxOverflowRetries: intPtr(1),
			},
			ModelPolicies: []basic.ModelPolicyConfig{{
				Provider:     "extra",
				Model:        "two-retries",
				PolicyConfig: basic.PolicyConfig{MaxOverflowRetries: intPtr(2)},
			}},
		},
		Pruner: smallPruner(t),
		Summarizer: basic.SummarizerFunc(func(_ context.Context, input basic.SummarizationInput) (basic.SummaryResult, error) {
			summaryCalls++
			summaryTargets = append(summaryTargets, basic.ModelTarget{Provider: input.Provider, Model: input.Model})
			if summaryErr != nil {
				return basic.SummaryResult{}, summaryErr
			}
			return basic.SummaryResult{Summary: summaryText, Provider: input.Provider, Model: input.Model}, nil
		}),
		OnWarn: func(_ context.Context, targetKey, msg string, _ error) {
			warns = append(warns, targetKey+":"+msg)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pipeline, err := harness.NewExtensionBuilder().Use(engine).Build()
	if err != nil {
		t.Fatal(err)
	}

	preDecision, err := pipeline.PrepareStep(t.Context(), harness.PrepareStepInput{
		ThreadID:      "t-pre",
		Provider:      "mock",
		ModelID:       "mock",
		ContextWindow: 1_000,
		History:       testConversationHistory(4, ""),
	})
	if err != nil || len(preDecision.History) >= 8 || summaryCalls != 1 {
		t.Fatalf("pre-step pressure = (len=%d, calls=%d, err=%v)", len(preDecision.History), summaryCalls, err)
	}

	for range 2 {
		if _, err := pipeline.PrepareStep(t.Context(), harness.PrepareStepInput{
			ThreadID:                 "t-bad-cfg",
			Provider:                 "bad",
			ModelID:                  "model",
			ContextWindow:            500,
			ReservedCompletionTokens: 500,
			History:                  testConversationHistory(2, ""),
		}); err != nil {
			t.Fatalf("pre-step config warning should continue turn, got %v", err)
		}
	}
	if len(warns) != 1 {
		t.Fatalf("expected TargetPressureConfigError to warn once per target, got %v", warns)
	}

	summaryCalls = 0
	summaryTargets = nil
	attempts := 0
	outcome, err := pipeline.ExecuteModel(t.Context(), harness.ModelExecutionInput{
		ThreadID:      "t-overflow",
		Provider:      "small",
		ModelID:       "small",
		ContextWindow: 100_000,
		History:       testConversationHistory(4, ""),
	}, func(_ context.Context, req harness.ModelRequest) (harness.ModelAttemptResult, error) {
		attempts++
		if attempts == 1 {
			return harness.ModelAttemptResult{ErrorType: basic.ContextWindowExceededCode}, &basic.ContextWindowExceededError{}
		}
		if !strings.Contains(req.History[0].(harness.UserMessage).Text, "RECOVERY CHECKPOINT") {
			t.Errorf("retried request missing recovery checkpoint: %+v", req.History[0])
		}
		return harness.ModelAttemptResult{Completed: harness.ModelCompleted{Message: harness.TextAssistantMessage("recovered")}}, nil
	})
	if err != nil || outcome.Attempts != 2 || summaryCalls != 1 {
		t.Fatalf("overflow recovery = (attempts=%d, summaryCalls=%d, err=%v)", outcome.Attempts, summaryCalls, err)
	}
	if len(summaryTargets) != 1 || summaryTargets[0] != (basic.ModelTarget{Provider: "small", Model: "small"}) {
		t.Fatalf("expected summary to use current route small/small, got %+v", summaryTargets)
	}

	summaryErr = errors.New("summarizer down")
	pruneFallbackAttempts := 0
	_, err = pipeline.ExecuteModel(t.Context(), harness.ModelExecutionInput{
		ThreadID:      "t-prune-fallback",
		Provider:      "mock",
		ModelID:       "mock",
		ContextWindow: 100_000,
		History: []harness.Message{
			harness.UserMessage{Text: strings.Repeat("old ", 200)}, harness.NewAssistantMessage([]harness.
				AssistantBlock{harness.
				ToolCallAssistantBlock(harness.ToolCall{ID: "c1", Name: "bash",
					Arguments: "{}"},
				)}),

			harness.ToolResult{CallID: "c1", Text: strings.Repeat("Z", 300)},
		},
	}, func(_ context.Context, req harness.ModelRequest) (harness.ModelAttemptResult, error) {
		pruneFallbackAttempts++
		if pruneFallbackAttempts == 1 {
			return harness.ModelAttemptResult{}, &basic.ContextWindowExceededError{}
		}
		if !strings.Contains(req.History[2].(harness.ToolResult).Text, pruner.Marker) {
			t.Errorf("expected pruned tool result on retry after summary failure")
		}
		return harness.ModelAttemptResult{Completed: harness.ModelCompleted{Message: harness.TextAssistantMessage("ok")}}, nil
	})
	summaryErr = nil
	if err != nil || pruneFallbackAttempts != 2 {
		t.Fatalf("durable prune fallback on summary error = (attempts=%d, err=%v)", pruneFallbackAttempts, err)
	}

	capAttempts := 0
	summaryText = strings.Repeat("first recovery summary ", 40)
	_, err = pipeline.ExecuteModel(t.Context(), harness.ModelExecutionInput{
		ThreadID:      "t-cap",
		Provider:      "extra",
		ModelID:       "two-retries",
		ContextWindow: 100_000,
		History:       testConversationHistory(6, ""),
	}, func(context.Context, harness.ModelRequest) (harness.ModelAttemptResult, error) {
		capAttempts++
		if capAttempts == 2 {
			summaryText = "tiny"
		}
		return harness.ModelAttemptResult{}, &basic.ContextWindowExceededError{}
	})
	summaryText = "RECOVERY CHECKPOINT"
	var overflowErr *basic.ContextWindowExceededError
	if !errors.As(err, &overflowErr) || capAttempts != 3 {
		t.Fatalf("model override maxOverflowRetries=2: attempts=%d err=%v, want 3 and overflow error", capAttempts, err)
	}

	visualMeter := routeVisualTokenMeter{tokensPerImage: 500}
	visualSum, _ := stubSummarizer("short visual summary", nil)
	visualEngine, err := basic.NewEngine(basic.Options{
		Config: basic.Config{
			Auto: boolPtr(false),
			PolicyConfig: basic.PolicyConfig{
				HeadroomTokens: intPtr(0),
				MaxTokens:      intPtr(8192),
				ThresholdRatio: floatPtr(0.5),
				RetainTokens:   intPtr(10),
			},
		},
		Meter:      visualMeter,
		Summarizer: visualSum,
	})
	if err != nil {
		t.Fatal(err)
	}
	visualHistory := []harness.Message{
		harness.UserMessage{Blocks: []harness.UserContentBlock{testImageBlock("v1"), testImageBlock("v2")}}, harness.TextAssistantMessage("ok"), harness.UserMessage{Text: strings.Repeat("recent tail ", 10)},
	}
	visualRes, _, err := visualEngine.CompactIfNeeded(t.Context(), basic.CompactRequest{
		ThreadID:      "t-visual",
		Target:        basic.ModelTarget{Provider: "mock", Model: "mock"},
		ContextWindow: 1_000,
		History:       visualHistory,
	}, compaction.TriggerPressure)
	if err != nil || visualRes == nil {
		t.Fatalf("route-priced visual compaction = (%+v, %v), want compacted", visualRes, err)
	}

	recompactSum, _ := stubSummarizer("RECOMPACT CHECKPOINT", nil)
	recompactEngine, err := basic.NewEngine(basic.Options{
		Config: basic.Config{
			Auto: boolPtr(false),
			PolicyConfig: basic.PolicyConfig{
				HeadroomTokens: intPtr(0),
				MaxTokens:      intPtr(8192),
				ThresholdRatio: floatPtr(0.5),
				RetainTokens:   intPtr(50),
			},
		},
		Summarizer: recompactSum,
	})
	if err != nil {
		t.Fatal(err)
	}
	initialCompacted, initialHistory, err := recompactEngine.CompactIfNeeded(t.Context(), basic.CompactRequest{
		ThreadID:      "t-recompact",
		Target:        basic.ModelTarget{Provider: "small", Model: "small"},
		ContextWindow: 1_000,
		History:       testConversationHistory(4, ""),
	}, compaction.TriggerPressure)
	if err != nil || initialCompacted == nil || initialCompacted.Provider != "small" || len(initialHistory) >= 8 {
		t.Fatalf("initial compaction = (%+v, len=%d, err=%v)", initialCompacted, len(initialHistory), err)
	}

	recompact, err := recompactEngine.CompactNow(t.Context(), basic.CompactRequest{
		ThreadID: "t-recompact",
		Target:   basic.ModelTarget{Provider: "small", Model: "small"},
		History:  append(initialHistory, harness.UserMessage{Text: strings.Repeat("more ", 200)}, harness.TextAssistantMessage("done")),
	}, "cmd-recompact")
	if err != nil || recompact == nil || recompact.SourceCommandID != "cmd-recompact" {
		t.Fatalf("re-compacting checkpoint head = (%+v, %v)", recompact, err)
	}
}

func TestOverflowRetriesScopedPerExecutionAndIndependentOfOtherRetries(t *testing.T) {
	summaryCalls := 0
	engine, err := basic.NewEngine(basic.Options{
		Config: basic.Config{
			Auto: boolPtr(true),
			PolicyConfig: basic.PolicyConfig{
				HeadroomTokens:     intPtr(0),
				MaxTokens:          intPtr(8192),
				ThresholdRatio:     floatPtr(0.5),
				RetainTokens:       intPtr(100),
				CompactionRetries:  intPtr(1),
				MaxOverflowRetries: intPtr(1),
			},
		},
		Summarizer: basic.SummarizerFunc(func(_ context.Context, input basic.SummarizationInput) (basic.SummaryResult, error) {
			summaryCalls++
			return basic.SummaryResult{Summary: "RECOVERY CHECKPOINT", Provider: input.Provider, Model: input.Model}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	errTransient := errors.New("transient 503")
	pipeline, err := harness.NewExtensionBuilder().
		Use(engine).
		UseModelError("transient-retry", 300, func(ctx context.Context, req harness.ModelErrorRequest, next harness.ModelErrorNext) (harness.ModelErrorDecision, error) {
			if errors.Is(req.Error, errTransient) {
				return harness.ModelErrorDecision{
					Action:  harness.ModelErrorRetry,
					History: req.History,
					Prompt:  req.Prompt,
				}, nil
			}
			return next(ctx, req)
		}).
		Build()
	if err != nil {
		t.Fatal(err)
	}

	firstAttempts := 0
	_, err = pipeline.ExecuteModel(t.Context(), harness.ModelExecutionInput{
		ThreadID:      "t-step-scoped",
		Provider:      "mock",
		ModelID:       "mock",
		ContextWindow: 100_000,
		History:       testConversationHistory(4, ""),
	}, func(context.Context, harness.ModelRequest) (harness.ModelAttemptResult, error) {
		firstAttempts++
		return harness.ModelAttemptResult{}, &basic.ContextWindowExceededError{}
	})
	var overflowErr *basic.ContextWindowExceededError
	if !errors.As(err, &overflowErr) || firstAttempts != 2 || summaryCalls != 1 {
		t.Fatalf("first capped execution = (attempts=%d, summaryCalls=%d, err=%v), want 2 attempts, 1 summary, overflow error", firstAttempts, summaryCalls, err)
	}

	secondAttempts := 0
	outcome, err := pipeline.ExecuteModel(t.Context(), harness.ModelExecutionInput{
		ThreadID:      "t-step-scoped",
		Provider:      "mock",
		ModelID:       "mock",
		ContextWindow: 100_000,
		History:       testConversationHistory(4, ""),
	}, func(context.Context, harness.ModelRequest) (harness.ModelAttemptResult, error) {
		secondAttempts++
		switch secondAttempts {
		case 1, 2:
			return harness.ModelAttemptResult{}, errTransient
		case 3:
			return harness.ModelAttemptResult{}, &basic.ContextWindowExceededError{}
		default:
			return harness.ModelAttemptResult{Completed: harness.ModelCompleted{Message: harness.TextAssistantMessage("recovered")}}, nil
		}
	})
	if err != nil || outcome.Attempts != 4 || summaryCalls != 2 {
		t.Fatalf("second execution after failed cap + transient retries = (attempts=%d, summaryCalls=%d, err=%v), want 4 attempts, 2 summaries, nil error", outcome.Attempts, summaryCalls, err)
	}
}

type fakePromptModel struct {
	lastReq harness.ModelRequest
	reply   string
}

func (m *fakePromptModel) Complete(_ context.Context, history []harness.Message) (harness.ModelCompleted, error) {
	m.lastReq = harness.ModelRequest{History: history}
	return harness.ModelCompleted{Message: harness.TextAssistantMessage(m.reply)}, nil
}

func (m *fakePromptModel) CompletePrompt(_ context.Context, req harness.ModelRequest) (harness.ModelCompleted, error) {
	m.lastReq = req
	return harness.ModelCompleted{
		Message: harness.TextAssistantMessage(m.reply),
		Usage:   &harness.Usage{InputTokens: 20, OutputTokens: 5},
	}, nil
}

func TestSummaryTextRejectsUnusableOutput(t *testing.T) {
	text := harness.TextAssistantMessage("partial")
	mixed := harness.NewAssistantMessage([]harness.AssistantBlock{
		harness.TextAssistantBlock("partial"),
		harness.ToolCallAssistantBlock(harness.ToolCall{ID: "call", Name: "Read", Arguments: "{}"}),
	})
	for _, tc := range []struct {
		response harness.ModelCompleted
		want     error
	}{
		{harness.ModelCompleted{Message: text, FinishReason: harness.FinishReasonMaxTokens}, basic.ErrTruncatedSummary},
		{harness.ModelCompleted{Message: text, FinishReason: harness.FinishReasonToolCalls}, basic.ErrSummaryToolCall},
		{harness.ModelCompleted{Message: mixed}, basic.ErrSummaryToolCall},
		{harness.ModelCompleted{Message: harness.TextAssistantMessage(" \n ")}, basic.ErrEmptySummary},
	} {
		if _, err := basic.SummaryText(tc.response); !errors.Is(err, tc.want) {
			t.Fatalf("expected %v, got %v", tc.want, err)
		}
	}
}

func TestBasicModelSummarizerAutoFalseZeroOverflowAndAdapterDefaultReserve(t *testing.T) {
	pm := &fakePromptModel{reply: "handoff summary"}
	summarizer := basic.NewModelSummarizer(pm)
	res, err := summarizer.Summarize(t.Context(), basic.SummarizationInput{
		ThreadID:     "t-ms",
		SystemPrompt: "SYSTEM PREFIX",
		Messages:     []harness.Message{harness.UserMessage{Text: "earlier"}},
		Provider:     "mock",
		Model:        "mock",
		MaxTokens:    256,
	})
	if err != nil || res.Summary != "handoff summary" || res.Usage == nil || res.Usage.OutputTokens != 5 {
		t.Fatalf("ModelSummarizer result = (%+v, %v)", res, err)
	}
	if pm.lastReq.Prompt.System != "SYSTEM PREFIX" || len(pm.lastReq.History) != 2 {
		t.Fatalf("unexpected ModelSummarizer request: %+v", pm.lastReq)
	}
	if !strings.Contains(pm.lastReq.History[1].(harness.UserMessage).Text, "CONTEXT CHECKPOINT COMPACTION") {
		t.Fatalf("trailing instruction missing: %+v", pm.lastReq.History[1])
	}

	autoOffCalls := 0
	autoOffEngine, err := basic.NewEngine(basic.Options{
		Config: basic.Config{
			Auto: boolPtr(false),
			PolicyConfig: basic.PolicyConfig{
				HeadroomTokens: intPtr(0),
				MaxTokens:      intPtr(8192),
				ThresholdRatio: floatPtr(0.5),
				RetainTokens:   intPtr(50),
			},
		},
		Summarizer: basic.SummarizerFunc(func(context.Context, basic.SummarizationInput) (basic.SummaryResult, error) {
			autoOffCalls++
			return basic.SummaryResult{Summary: "short"}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	autoOffPipeline, err := harness.NewExtensionBuilder().Use(autoOffEngine).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := autoOffPipeline.PrepareStep(t.Context(), harness.PrepareStepInput{
		ThreadID:      "t-auto-off",
		Provider:      "mock",
		ModelID:       "mock",
		ContextWindow: 1_000,
		History:       testConversationHistory(4, ""),
	}); err != nil {
		t.Fatal(err)
	}
	_, err = autoOffPipeline.ExecuteModel(t.Context(), harness.ModelExecutionInput{
		ThreadID:      "t-auto-off",
		Provider:      "mock",
		ModelID:       "mock",
		ContextWindow: 1_000,
		History:       testConversationHistory(4, ""),
	}, func(context.Context, harness.ModelRequest) (harness.ModelAttemptResult, error) {
		return harness.ModelAttemptResult{}, &basic.ContextWindowExceededError{}
	})
	if err == nil || autoOffCalls != 0 {
		t.Fatalf("auto:false should install neither listener: err=%v calls=%d", err, autoOffCalls)
	}

	zeroOverflowCalls := 0
	zeroOverflowEngine, err := basic.NewEngine(basic.Options{
		Config: basic.Config{
			PolicyConfig: basic.PolicyConfig{
				HeadroomTokens:     intPtr(0),
				MaxTokens:          intPtr(8192),
				ThresholdRatio:     floatPtr(0.8),
				RetainRatio:        floatPtr(0.1),
				MaxOverflowRetries: intPtr(0),
			},
		},
		ResolveModelInfo: func(_ context.Context, _ basic.ModelTarget) (basic.ModelContextInfo, error) {
			return basic.ModelContextInfo{ContextWindow: 1_000, DefaultMaxTokens: 500}, nil
		},
		Summarizer: basic.SummarizerFunc(func(context.Context, basic.SummarizationInput) (basic.SummaryResult, error) {
			zeroOverflowCalls++
			return basic.SummaryResult{Summary: "short"}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	zeroOverflowPipeline, err := harness.NewExtensionBuilder().Use(zeroOverflowEngine).Build()
	if err != nil {
		t.Fatal(err)
	}
	preDecision, err := zeroOverflowPipeline.PrepareStep(t.Context(), harness.PrepareStepInput{
		ThreadID: "t-zero-ovf",
		Provider: "mock",
		ModelID:  "mock",
		History:  testConversationHistory(4, ""),
	})
	if err != nil || len(preDecision.History) >= 8 || zeroOverflowCalls != 1 {
		t.Fatalf("maxOverflowRetries:0 should keep pre-step pressure with adapter DefaultMaxTokens: len=%d calls=%d err=%v", len(preDecision.History), zeroOverflowCalls, err)
	}
	_, err = zeroOverflowPipeline.ExecuteModel(t.Context(), harness.ModelExecutionInput{
		ThreadID:      "t-zero-ovf",
		Provider:      "mock",
		ModelID:       "mock",
		ContextWindow: 1_000,
		History:       testConversationHistory(4, ""),
	}, func(context.Context, harness.ModelRequest) (harness.ModelAttemptResult, error) {
		return harness.ModelAttemptResult{}, &basic.ContextWindowExceededError{}
	})
	if err == nil || zeroOverflowCalls != 1 {
		t.Fatalf("maxOverflowRetries:0 should disable overflow recovery: err=%v calls=%d", err, zeroOverflowCalls)
	}

	cancelCtx, cancel := context.WithCancel(t.Context())
	cancelAfterPruneEngine, err := basic.NewEngine(basic.Options{
		Config: basic.Config{
			PolicyConfig: basic.PolicyConfig{
				HeadroomTokens:     intPtr(0),
				MaxTokens:          intPtr(8192),
				MaxOverflowRetries: intPtr(1),
			},
		},
		Pruner: smallPruner(t),
		Summarizer: basic.SummarizerFunc(func(context.Context, basic.SummarizationInput) (basic.SummaryResult, error) {
			cancel()
			return basic.SummaryResult{}, errors.New("aborted summary")
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	cancelPipeline, err := harness.NewExtensionBuilder().Use(cancelAfterPruneEngine).Build()
	if err != nil {
		t.Fatal(err)
	}
	cancelAttempts := 0
	_, err = cancelPipeline.ExecuteModel(cancelCtx, harness.ModelExecutionInput{
		ThreadID:      "t-cancel-prune",
		Provider:      "mock",
		ModelID:       "mock",
		ContextWindow: 100_000,
		History: []harness.Message{
			harness.UserMessage{Text: strings.Repeat("old ", 200)}, harness.NewAssistantMessage([]harness.
				AssistantBlock{harness.
				ToolCallAssistantBlock(harness.ToolCall{ID: "c1", Name: "bash",
					Arguments: "{}"},
				)}),

			harness.ToolResult{CallID: "c1", Text: strings.Repeat("Z", 300)},
		},
	}, func(context.Context, harness.ModelRequest) (harness.ModelAttemptResult, error) {
		cancelAttempts++
		return harness.ModelAttemptResult{}, &basic.ContextWindowExceededError{}
	})
	if err == nil || cancelAttempts != 1 {
		t.Fatalf("cancellation after durable prune must prevent retry: err=%v attempts=%d", err, cancelAttempts)
	}
}

func TestBasicPreStepPriorityOnCompactedAndStreamedOverflowGuard(t *testing.T) {
	for _, sample := range []string{
		"prompt is too long: 210000 tokens > 200000 maximum",
		"This model's maximum context length is 128000 tokens",
		"code: context_length_exceeded",
		"request is too large for this model's context window",
		"<400> InternalError.Algo.InvalidParameter: Range of input length should be [1, 131072]",
	} {
		if !basic.DefaultIsContextOverflow(errors.New(sample), "http_error") {
			t.Fatalf("DefaultIsContextOverflow(%q) = false, want true", sample)
		}
	}
	if basic.DefaultIsContextOverflow(errors.New("upstream 500 internal error"), "http_error") {
		t.Fatal("DefaultIsContextOverflow matched generic 500 error")
	}

	var events []basic.CompactionEvent
	var downstreamSeenLen int
	confirmed := false
	sum, _ := stubSummarizer("PRE_STEP_HANDOFF", nil)
	engine, err := basic.NewEngine(basic.Options{
		Priority:        200,
		PreStepPriority: 10,
		Config: basic.Config{
			PolicyConfig: basic.PolicyConfig{
				HeadroomTokens: intPtr(0),
				MaxTokens:      intPtr(1024),
			},
		},
		Summarizer: sum,
		OnCompacted: func(_ context.Context, event basic.CompactionEvent) bool {
			events = append(events, event)
			return confirmed
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pipeline, err := harness.NewExtensionBuilder().
		Use(engine).
		UsePreStep("observer", 50, func(ctx context.Context, req harness.PreStepRequest, next harness.PreStepNext) (harness.PreStepDecision, error) {
			downstreamSeenLen = len(req.History)
			return next(ctx, req)
		}).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	input := harness.PrepareStepInput{
		ThreadID:      "t-pre-order",
		Provider:      "mock",
		ModelID:       "mock",
		ContextWindow: 1_000,
		History:       testConversationHistory(6, ""),
	}
	if _, err := pipeline.PrepareStep(t.Context(), input); err == nil || downstreamSeenLen != 0 || len(events) != 1 {
		t.Fatalf("unconfirmed summary reached next step: err=%v downstream=%d events=%d", err, downstreamSeenLen, len(events))
	}
	events = nil
	confirmed = true
	decision, err := pipeline.PrepareStep(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	if downstreamSeenLen != len(decision.History) || downstreamSeenLen >= 12 {
		t.Fatalf("downstream pre-step saw len=%d (final=%d), want compacted < 12", downstreamSeenLen, len(decision.History))
	}
	if len(events) != 1 || events[0].Result == nil || events[0].OriginalStart != 0 || events[0].OriginalEnd < 1 || events[0].TokensBefore <= 0 {
		t.Fatalf("OnCompacted events = %+v, want 1 summary event with valid bounds", events)
	}

	streamedAttempts := 0
	_, err = pipeline.ExecuteModel(t.Context(), harness.ModelExecutionInput{
		ThreadID:      "t-streamed",
		Provider:      "mock",
		ModelID:       "mock",
		ContextWindow: 1_000,
		History:       testConversationHistory(4, ""),
	}, func(context.Context, harness.ModelRequest) (harness.ModelAttemptResult, error) {
		streamedAttempts++
		return harness.ModelAttemptResult{Streamed: true}, &basic.ContextWindowExceededError{}
	})
	if err == nil || streamedAttempts != 1 {
		t.Fatalf("streamed overflow must not retry: err=%v attempts=%d", err, streamedAttempts)
	}
}

type contextualTestMeter struct {
	measureFn func(ctx context.Context, input compaction.MeasureInput) (compaction.HistoryMeasurement, error)
}

func (m contextualTestMeter) MeasureHistory(prompt harness.AssembledPrompt, history []harness.Message) compaction.HistoryMeasurement {
	return compaction.DefaultTokenMeter{}.MeasureHistory(prompt, history)
}

func (m contextualTestMeter) EstimateMessage(msg harness.Message) int64 {
	return compaction.DefaultTokenMeter{}.EstimateMessage(msg)
}

func (m contextualTestMeter) MeasureRequest(ctx context.Context, input compaction.MeasureInput) (compaction.HistoryMeasurement, error) {
	return m.measureFn(ctx, input)
}

func TestContextualTokenMeterUsesRoutedShrinkAndHeuristicShadowedTokens(t *testing.T) {
	sum, _ := stubSummarizer(strings.Repeat("summary detail ", 6), nil)
	var seenTools int
	meter := contextualTestMeter{
		measureFn: func(_ context.Context, input compaction.MeasureInput) (compaction.HistoryMeasurement, error) {
			seenTools = len(input.Tools)
			routed := make([]int64, len(input.History))
			heuristic := make([]int64, len(input.History))
			var total int64
			for i := range input.History {
				if i == 0 {
					routed[i] = 1000
					heuristic[i] = 20
				} else {
					routed[i] = 10
					heuristic[i] = 10
				}
				total += routed[i]
			}
			return compaction.HistoryMeasurement{
				TotalTokens:            total,
				MessageTokens:          routed,
				MessageHeuristicTokens: heuristic,
			}, nil
		},
	}
	engine, err := basic.NewEngine(basic.Options{
		Config: basic.Config{
			PolicyConfig: basic.PolicyConfig{
				HeadroomTokens: intPtr(0),
				MaxTokens:      intPtr(1024),
			},
		},
		Summarizer: sum,
		Meter:      meter,
	})
	if err != nil {
		t.Fatal(err)
	}
	history := []harness.Message{
		harness.UserMessage{Text: "img", Blocks: []harness.UserContentBlock{testImageBlock("big")}},
		harness.UserMessage{Text: "tail"},
	}
	res, err := engine.CompactRegion(t.Context(), basic.CompactRequest{
		ThreadID:      "t-ctx-meter",
		Target:        basic.ModelTarget{Provider: "mock", Model: "vision"},
		ContextWindow: 2000,
		Tools:         []harness.ToolSchema{{Name: "read"}},
		History:       history,
	}, 0, 0)
	if err != nil {
		t.Fatalf("CompactRegion should succeed using routed tokens for shrink validation: %v", err)
	}
	if seenTools != 1 {
		t.Fatalf("seenTools = %d, want 1", seenTools)
	}
	if res.ShadowedTokens != 20 {
		t.Fatalf("ShadowedTokens = %d, want heuristic 20 (not routed 1000)", res.ShadowedTokens)
	}

	failMeter := contextualTestMeter{
		measureFn: func(context.Context, compaction.MeasureInput) (compaction.HistoryMeasurement, error) {
			return compaction.HistoryMeasurement{}, errors.New("pricing mismatch")
		},
	}
	failEngine, err := basic.NewEngine(basic.Options{
		Config: basic.Config{
			PolicyConfig: basic.PolicyConfig{
				HeadroomTokens: intPtr(0),
				MaxTokens:      intPtr(1024),
			},
		},
		Summarizer: sum,
		Meter:      failMeter,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := failEngine.CompactIfNeeded(t.Context(), basic.CompactRequest{
		ThreadID:      "t-fail",
		Target:        basic.ModelTarget{Provider: "mock", Model: "vision"},
		ContextWindow: 2000,
		History:       history,
	}, compaction.TriggerPressure); err == nil || !strings.Contains(err.Error(), "pricing mismatch") {
		t.Fatalf("expected contextual meter error to surface, got %v", err)
	}
}

type resettableTestMeter struct {
	compaction.DefaultTokenMeter
	anchored  bool
	resetCall int
}

func (m *resettableTestMeter) MeasureRequest(_ context.Context, input compaction.MeasureInput) (compaction.HistoryMeasurement, error) {
	base := m.DefaultTokenMeter.MeasureHistory(input.Prompt, input.History)
	if m.anchored {
		base.TotalTokens += 50_000
	}
	return base, nil
}

func (m *resettableTestMeter) ResetThread(_ harness.ThreadID) {
	m.anchored = false
	m.resetCall++
}

func TestCompactPressureResetsMeterThreadAfterSummary(t *testing.T) {
	meter := &resettableTestMeter{anchored: true}
	summaryCalls := 0
	engine, err := basic.NewEngine(basic.Options{
		Config: basic.Config{
			PolicyConfig: basic.PolicyConfig{
				HeadroomTokens: intPtr(0),
				RetainTokens:   intPtr(100),
				MaxTokens:      intPtr(1024),
			},
		},
		Summarizer: basic.SummarizerFunc(func(_ context.Context, _ basic.SummarizationInput) (basic.SummaryResult, error) {
			summaryCalls++
			return basic.SummaryResult{Summary: "short summary"}, nil
		}),
		Meter: meter,
	})
	if err != nil {
		t.Fatal(err)
	}
	history := []harness.Message{
		harness.UserMessage{Text: strings.Repeat("turn1 ", 200)}, harness.TextAssistantMessage(strings.Repeat("reply1 ", 200)), harness.UserMessage{Text: strings.Repeat("turn2 ", 200)},
	}
	res, updated, err := engine.CompactIfNeeded(t.Context(), basic.CompactRequest{
		ThreadID:      "t-reset",
		Target:        basic.ModelTarget{Provider: "mock", Model: "m1"},
		ContextWindow: 20_000,
		History:       history,
	}, compaction.TriggerPressure)
	if err != nil {
		t.Fatalf("CompactIfNeeded failed: %v", err)
	}
	if res == nil || len(updated) != 2 {
		t.Fatalf("expected single compaction replacing first two messages, got res=%v len=%d", res, len(updated))
	}
	if summaryCalls != 1 || meter.resetCall != 1 {
		t.Fatalf("expected 1 summary call and 1 meter reset, got summaryCalls=%d resetCall=%d", summaryCalls, meter.resetCall)
	}
}

func TestPressureSkipsOnlyStandaloneCheckpoint(t *testing.T) {
	sum, calls := stubSummarizer("new summary", nil)
	engine, err := basic.NewEngine(basic.Options{Config: basic.Config{PolicyConfig: basic.PolicyConfig{HeadroomTokens: intPtr(0), RetainTokens: intPtr(100), ThresholdRatio: floatPtr(0.5), MaxTokens: intPtr(1024)}}, Summarizer: sum})
	if err != nil {
		t.Fatal(err)
	}
	checkpoint := compaction.CheckpointMessage(strings.Repeat("history ", 400), "prev", "")
	tail := harness.NewUserMessage(strings.Repeat("recent ", 100), nil)
	req := basic.CompactRequest{ThreadID: "single", Target: basic.ModelTarget{Provider: "mock", Model: "mock"}, ContextWindow: 1000, History: []harness.Message{checkpoint, tail}}
	res, _, err := engine.CompactIfNeeded(t.Context(), req, compaction.TriggerPressure)
	if err != nil || res != nil || len(*calls) != 0 {
		t.Fatalf("checkpoint alone: %v %v calls=%d", err, res, len(*calls))
	}
	req.History = []harness.Message{checkpoint, harness.TextAssistantMessage("additional information"), tail}
	res, _, err = engine.CompactIfNeeded(t.Context(), req, compaction.TriggerPressure)
	if err != nil || res == nil || len(*calls) != 1 {
		t.Fatalf("checkpoint with new history: %v %v calls=%d", err, res, len(*calls))
	}
}
