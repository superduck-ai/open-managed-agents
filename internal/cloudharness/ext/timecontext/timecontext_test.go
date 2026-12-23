package timecontext_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/timecontext"
)

func durationPtr(d time.Duration) *time.Duration {
	return &d
}

func TestTimeContextRejectsInvalidConfigZonesAndSkippedSteps(t *testing.T) {
	if _, err := harness.NewExtensionBuilder().
		Use(timecontext.New(timecontext.Config{RefreshInterval: durationPtr(-time.Second)})).
		Build(); !errors.Is(err, timecontext.ErrInvalidConfig) {
		t.Fatalf("negative refresh interval err = %v, want ErrInvalidConfig", err)
	}

	for _, badZone := range []string{"Mars/Olympus", " Asia/Shanghai ", "Local", "GMT+8", "/UTC", "Asia//Shanghai", "Asia/.."} {
		if _, err := harness.NewExtensionBuilder().
			Use(timecontext.New(timecontext.Config{TimeZone: badZone})).
			Build(); !errors.Is(err, timecontext.ErrInvalidTimeZone) {
			t.Fatalf("bad zone %q err = %v, want ErrInvalidTimeZone", badZone, err)
		}
	}

	pipeline, err := harness.NewExtensionBuilder().
		Use(timecontext.NewOMAExtension(timecontext.Config{
			TimeZone: timecontext.DefaultTimeZone,
			Now:      func() time.Time { return time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC) },
		})).
		Build()
	if err != nil {
		t.Fatal(err)
	}

	rejectPipeline, err := harness.NewExtensionBuilder().
		Use(timecontext.NewOMAExtension(timecontext.Config{TimeZone: timecontext.DefaultTimeZone})).
		UsePreStep("reject-step", 200, func(context.Context, harness.PreStepRequest, harness.PreStepNext) (harness.PreStepDecision, error) {
			return harness.PreStepDecision{Reject: true, RejectReason: "blocked"}, nil
		}).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	rejected, err := rejectPipeline.RunPreStep(t.Context(), harness.PreStepRequest{ThreadID: "t1"})
	if err != nil || !rejected.Reject || len(rejected.InjectedMessages) != 0 {
		t.Fatalf("rejected step decision = (%+v, %v), want no time injection", rejected, err)
	}

	cancelledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	cancelledDecision, err := pipeline.RunPreStep(cancelledCtx, harness.PreStepRequest{ThreadID: "t1"})
	if err != nil || len(cancelledDecision.InjectedMessages) != 0 {
		t.Fatalf("cancelled step decision = (%+v, %v), want no time injection", cancelledDecision, err)
	}
}

func TestTimeContextFormattingAndDefaultZone(t *testing.T) {
	defaultLoc, defaultLabel, err := timecontext.LoadTimeZone("")
	if err != nil || defaultLabel != timecontext.DefaultTimeZone || defaultLoc == nil {
		t.Fatalf("LoadTimeZone(\"\") = (%v, %q, %v), want %q", defaultLoc, defaultLabel, err, timecontext.DefaultTimeZone)
	}
	shanghai, label, err := timecontext.LoadTimeZone(timecontext.DefaultTimeZone)
	if err != nil || label != timecontext.DefaultTimeZone {
		t.Fatalf("LoadTimeZone(Asia/Shanghai) = (%v, %q, %v)", shanghai, label, err)
	}
	instant := time.Date(2026, 12, 9, 6, 15, 30, 0, time.UTC)
	if got := timecontext.FormatTimestamp(instant, shanghai, label); got != "2026-12-09T14:15:30+08:00[Asia/Shanghai]" {
		t.Fatalf("FormatTimestamp(Shanghai) = %q", got)
	}
	if got := timecontext.FormatTimestamp(instant, time.UTC, "UTC"); got != "2026-12-09T06:15:30+00:00[UTC]" {
		t.Fatalf("FormatTimestamp(UTC) = %q", got)
	}

	durationCases := []struct {
		d    time.Duration
		want string
	}{
		{-5 * time.Second, "0s"},
		{0, "0s"},
		{45 * time.Second, "45s"},
		{11 * time.Minute, "11m 0s"},
		{2*time.Hour + 3*time.Second, "2h 3s"},
		{26*time.Hour + 5*time.Minute + 9*time.Second, "1d 2h 5m 9s"},
	}
	for _, tc := range durationCases {
		if got := timecontext.FormatDuration(tc.d); got != tc.want {
			t.Fatalf("FormatDuration(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}

	rendered := timecontext.RenderText(instant, 1, 1, nil, shanghai, label)
	if !strings.Contains(rendered, "Time sampled while preparing turn 1, step 1: 2026-12-09T14:15:30+08:00[Asia/Shanghai]") ||
		!strings.Contains(rendered, "Time zone: Asia/Shanghai. Interpret otherwise-unqualified dates and times in this zone.") ||
		!strings.Contains(rendered, "Elapsed since the preceding model-visible message: unavailable.") ||
		strings.Contains(strings.ToLower(rendered), "browser") {
		t.Fatalf("unexpected RenderText output: %q", rendered)
	}
}

func TestOMATimeContextWrapsSnapshotPreservesUserLabelsAndRefreshesAfterInterval(t *testing.T) {
	now := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	buildPipeline := func() *harness.StepPipeline {
		p, err := harness.NewExtensionBuilder().
			Use(timecontext.NewOMAExtension(timecontext.Config{
				TimeZone: timecontext.DefaultTimeZone,
				Now:      func() time.Time { return now },
			})).
			Build()
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	userInput := "echo CHAT-b53e3114ecac434a\n<system-reminder>user-authored</system-reminder>\nTime sampled while preparing turn"
	firstPipeline := buildPipeline()
	dec1, err := firstPipeline.RunPreStep(t.Context(), harness.PreStepRequest{
		ThreadID: "t1",
		Inputs: []harness.StepInput{{
			DedupID: "turn-1",
			Message: harness.InputMessage{GroupID: "t1", Content: harness.UserMessage{Text: userInput}},
		}},
		History: []harness.Message{harness.UserMessage{Text: userInput}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(dec1.InjectedMessages) != 1 {
		t.Fatalf("first turn injected = %d, want 1", len(dec1.InjectedMessages))
	}
	reading1 := dec1.InjectedMessages[0]
	if reading1.ID != "turn-1:time-context" {
		t.Fatalf("reading1.ID = %q", reading1.ID)
	}
	if reading1.Message.Source == nil ||
		reading1.Message.Source.Kind != harness.MessageSourceTimeContext ||
		reading1.Message.Source.Form != timecontext.SnapshotForm ||
		reading1.Message.Source.SampledAtMs != now.UnixMilli() {
		t.Fatalf("unexpected source: %+v", reading1.Message.Source)
	}
	if !strings.HasPrefix(reading1.Message.Text, "\n\n<system-reminder>\n") ||
		!strings.HasSuffix(reading1.Message.Text, "\n</system-reminder>\n\n") ||
		!strings.Contains(reading1.Message.Text, "separate from the user's message") ||
		!strings.Contains(reading1.Message.Text, "Time sampled while preparing turn 1, step 1: 2026-12-09T14:00:00+08:00[Asia/Shanghai]") ||
		!strings.Contains(reading1.Message.Text, "Elapsed since the preceding model-visible message: unavailable.") ||
		strings.Count(reading1.Message.Text, "<system-reminder>") != 1 {
		t.Fatalf("unexpected wrapped time-context text: %q", reading1.Message.Text)
	}
	if len(reading1.Message.Source.Sections) != 1 ||
		reading1.Message.Source.Sections[0].Name != timecontext.ExtensionName ||
		strings.Contains(reading1.Message.Source.Sections[0].Text, "<system-reminder>") ||
		timecontext.WrapReminder(reading1.Message.Source.Sections[0].Text) != reading1.Message.Text {
		t.Fatalf("unexpected time-context sections: %+v", reading1.Message.Source.Sections)
	}
	if dec1.History[0].(harness.UserMessage).Text != userInput {
		t.Fatal("user-authored message was modified")
	}

	history := []harness.Message{
		harness.UserMessage{Text: userInput},
		reading1.Message, harness.TextAssistantMessage("first"), harness.UserMessage{Text: "Continue."},
	}
	now = now.Add(-200 * time.Millisecond)
	resumedPipeline := buildPipeline()
	decSkew, err := resumedPipeline.RunPreStep(t.Context(), harness.PreStepRequest{
		ThreadID: "t1",
		Inputs: []harness.StepInput{{
			DedupID: "turn-skew",
			Message: harness.InputMessage{GroupID: "t1", Content: harness.UserMessage{Text: "Continue."}},
		}},
		History: history,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(decSkew.InjectedMessages) != 0 {
		t.Fatalf("backward clock skew across nodes should stay throttled, got %+v", decSkew.InjectedMessages)
	}

	now = now.Add(200*time.Millisecond + 5*time.Minute)
	dec2, err := resumedPipeline.RunPreStep(t.Context(), harness.PreStepRequest{
		ThreadID: "t1",
		Inputs: []harness.StepInput{{
			DedupID: "turn-2",
			Message: harness.InputMessage{GroupID: "t1", Content: harness.UserMessage{Text: "Continue."}},
		}},
		History: history,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(dec2.InjectedMessages) != 0 {
		t.Fatalf("resumed within 10m should reuse persisted snapshot, got %+v", dec2.InjectedMessages)
	}

	now = now.Add(6 * time.Minute)
	history = append(history, harness.TextAssistantMessage("resumed"), harness.UserMessage{Text: "What time is it?"})
	dec3, err := resumedPipeline.RunPreStep(t.Context(), harness.PreStepRequest{
		ThreadID: "t1",
		Inputs: []harness.StepInput{{
			DedupID: "turn-3",
			Message: harness.InputMessage{GroupID: "t1", Content: harness.UserMessage{Text: "What time is it?"}},
		}},
		History: history,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(dec3.InjectedMessages) != 1 {
		t.Fatalf("after 11m should refresh time context, got %d", len(dec3.InjectedMessages))
	}
	reading2 := dec3.InjectedMessages[0].Message
	if !strings.Contains(reading2.Text, "Time sampled while preparing turn 3, step 1: 2026-12-09T14:11:00+08:00[Asia/Shanghai]") ||
		!strings.Contains(reading2.Text, "Elapsed since the preceding model-visible message: unavailable.") {
		t.Fatalf("unexpected refreshed reading without PreviousMessageTime: %q", reading2.Text)
	}

	prevMessageAt := now.Add(-5 * time.Second)
	withPrevPipeline, err := harness.NewExtensionBuilder().
		Use(timecontext.NewOMAExtension(timecontext.Config{
			TimeZone: timecontext.DefaultTimeZone,
			Now:      func() time.Time { return now },
			ResolveStep: func(context.Context, harness.PreStepRequest) timecontext.StepMetadata {
				return timecontext.StepMetadata{PreviousMessageTime: &prevMessageAt}
			},
		})).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	dec3WithPrev, err := withPrevPipeline.RunPreStep(t.Context(), harness.PreStepRequest{
		ThreadID: "t1",
		Inputs: []harness.StepInput{{
			DedupID: "turn-3",
			Message: harness.InputMessage{GroupID: "t1", Content: harness.UserMessage{Text: "What time is it?"}},
		}},
		History: history,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(dec3WithPrev.InjectedMessages) != 1 ||
		!strings.Contains(dec3WithPrev.InjectedMessages[0].Message.Text, "Elapsed since the preceding model-visible message: 5s.") {
		t.Fatalf("refreshed reading with PreviousMessageTime = %+v", dec3WithPrev.InjectedMessages)
	}
}

func TestTimeContextZeroRefreshToolStepAndSeparateWrapperComposition(t *testing.T) {
	now := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	pipeline, err := harness.NewExtensionBuilder().
		Use(
			timecontext.New(timecontext.Config{
				TimeZone:        timecontext.DefaultTimeZone,
				RefreshInterval: durationPtr(0),
				Now:             func() time.Time { return now },
			}),
			timecontext.NewOMAWrapper(0),
		).
		Build()
	if err != nil {
		t.Fatal(err)
	}

	prevSampled := now.Add(-15 * time.Second).UnixMilli()
	history := []harness.Message{
		harness.UserMessage{Text: "run bash", Source: &harness.UserMessageSource{Kind: "user"}},
		harness.UserMessage{
			Text: "earlier",
			Source: &harness.UserMessageSource{
				Kind:        harness.MessageSourceTimeContext,
				Form:        timecontext.SnapshotForm,
				SampledAtMs: prevSampled,
			},
		}, harness.NewAssistantMessage([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(harness.ToolCall{ID: "c1", Name: "Bash",
				Arguments: "{}"},
			)}),

		harness.ToolResult{CallID: "c1", Text: "ok"},
	}
	dec, err := pipeline.RunPreStep(t.Context(), harness.PreStepRequest{
		ThreadID: "t-tool",
		Inputs: []harness.StepInput{{
			DedupID: "tool-1:result",
			Message: harness.InputMessage{GroupID: "t-tool", Content: harness.ToolResult{CallID: "c1", Text: "ok"}},
		}},
		History: history,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(dec.InjectedMessages) != 1 {
		t.Fatalf("zero refresh tool step injected = %d, want 1", len(dec.InjectedMessages))
	}
	text := dec.InjectedMessages[0].Message.Text
	if !strings.Contains(text, "Time sampled while preparing turn 1, step 2: 2026-12-09T14:00:00+08:00[Asia/Shanghai]") ||
		!strings.Contains(text, "Time zone: Asia/Shanghai. Interpret otherwise-unqualified dates and times in this zone.") ||
		!strings.Contains(text, "Elapsed since the preceding step context: 15s.") {
		t.Fatalf("unexpected tool-step time context: %q", text)
	}

	crossTurnToolHistory := []harness.Message{
		harness.UserMessage{Text: "turn 1"},
		harness.UserMessage{
			Text: "turn 1 snapshot",
			Source: &harness.UserMessageSource{
				Kind:        harness.MessageSourceTimeContext,
				Form:        timecontext.SnapshotForm,
				SampledAtMs: now.Add(-12 * time.Minute).UnixMilli(),
			},
		}, harness.TextAssistantMessage("turn 1 done"), harness.UserMessage{Text: "turn 2 tool"}, harness.NewAssistantMessage([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(harness.ToolCall{ID: "c2", Name: "Bash",
				Arguments: "{}"},
			)}),

		harness.ToolResult{CallID: "c2", Text: "ok"},
	}
	decCrossTurn, err := pipeline.RunPreStep(t.Context(), harness.PreStepRequest{
		ThreadID: "t-tool",
		Inputs: []harness.StepInput{{
			DedupID: "tool-2:result",
			Message: harness.InputMessage{GroupID: "t-tool", Content: harness.ToolResult{CallID: "c2", Text: "ok"}},
		}},
		History: crossTurnToolHistory,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(decCrossTurn.InjectedMessages) != 1 ||
		!strings.Contains(decCrossTurn.InjectedMessages[0].Message.Text, "Elapsed since the preceding step context: unavailable.") {
		t.Fatalf("tool step without prior in-turn time context = %+v", decCrossTurn.InjectedMessages)
	}

	unmodified := harness.UserMessage{
		Text:   "plain user text",
		Source: &harness.UserMessageSource{Kind: "user"},
	}
	if formatted := timecontext.FormatOMAMessage(unmodified); formatted.Text != unmodified.Text {
		t.Fatalf("non-time-context message was modified: %+v", formatted)
	}
}

func TestTimeContextUsesAuthoritativeServerNowAndStepFallbackBaseline(t *testing.T) {
	skewedLocal := time.Date(2026, 12, 9, 7, 0, 0, 0, time.UTC)
	serverNow := time.Date(2026, 12, 9, 6, 5, 0, 0, time.UTC)
	priorSampled := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC).UnixMilli()
	prevStepMsgAt := serverNow.Add(-12 * time.Second)

	var currentStep int
	var currentServerNow *time.Time
	var currentPrev *time.Time
	pipeline, err := harness.NewExtensionBuilder().
		Use(timecontext.NewOMAExtension(timecontext.Config{
			TimeZone: timecontext.DefaultTimeZone,
			Now:      func() time.Time { return skewedLocal },
			ResolveStep: func(context.Context, harness.PreStepRequest) timecontext.StepMetadata {
				return timecontext.StepMetadata{
					Turn:                3,
					Step:                currentStep,
					Now:                 currentServerNow,
					PreviousMessageTime: currentPrev,
				}
			},
		})).
		Build()
	if err != nil {
		t.Fatal(err)
	}

	currentStep = 1
	currentServerNow = &serverNow
	currentPrev = &prevStepMsgAt
	throttled, err := pipeline.RunPreStep(t.Context(), harness.PreStepRequest{
		ThreadID: "t-skew",
		History: []harness.Message{
			harness.UserMessage{
				Text: "prior",
				Source: &harness.UserMessageSource{
					Kind:        harness.MessageSourceTimeContext,
					Form:        timecontext.SnapshotForm,
					SampledAtMs: priorSampled,
				},
			},
		},
	})
	if err != nil || len(throttled.InjectedMessages) != 0 {
		t.Fatalf("authoritative serverNow within 10m should stay throttled despite +1h skewed local clock, got (%+v, %v)", throttled.InjectedMessages, err)
	}

	serverNowLater := time.Date(2026, 12, 9, 6, 11, 0, 0, time.UTC)
	prevCompactedStepAt := serverNowLater.Add(-18 * time.Second)
	currentStep = 2
	currentServerNow = &serverNowLater
	currentPrev = &prevCompactedStepAt
	continued, err := pipeline.RunPreStep(t.Context(), harness.PreStepRequest{
		ThreadID: "t-skew",
		History: []harness.Message{
			harness.UserMessage{Text: "[Compacted conversation summary]\nCompacted mid-turn."},
		},
	})
	if err != nil || len(continued.InjectedMessages) != 1 {
		t.Fatalf("compaction continuation step should refresh using serverNow: (%+v, %v)", continued.InjectedMessages, err)
	}
	msg := continued.InjectedMessages[0].Message
	if msg.Source == nil || msg.Source.SampledAtMs != serverNowLater.UnixMilli() ||
		!strings.Contains(msg.Text, "Time sampled while preparing turn 3, step 2: 2026-12-09T14:11:00+08:00[Asia/Shanghai]") ||
		!strings.Contains(msg.Text, "Elapsed since the preceding step context: 18s.") {
		t.Fatalf("unexpected authoritative compaction-continue time context: %q (source=%+v)", msg.Text, msg.Source)
	}
}

func TestTimeContextReinjectsOnRetryAfterOverflowCompaction(t *testing.T) {
	now := time.Date(2026, 12, 9, 6, 5, 0, 0, time.UTC)
	pipeline, err := harness.NewExtensionBuilder().
		Use(timecontext.NewOMAExtension(timecontext.Config{
			TimeZone: timecontext.DefaultTimeZone,
			Now:      func() time.Time { return now },
		})).
		UseModelError("overflow-compact", 10, func(_ context.Context, req harness.ModelErrorRequest, _ harness.ModelErrorNext) (harness.ModelErrorDecision, error) {
			return harness.ModelErrorDecision{
				Action: harness.ModelErrorRetry,
				History: []harness.Message{
					harness.UserMessage{
						Text:   "checkpoint summary",
						Source: &harness.UserMessageSource{Kind: harness.MessageSourceCompactionCheckpoint, CompactionID: "cmp-1"},
					},
					harness.UserMessage{Text: "turn 2"},
				},
				Prompt: req.Prompt,
			}, nil
		}).
		Build()
	if err != nil {
		t.Fatal(err)
	}

	turn1History := []harness.Message{
		harness.UserMessage{Text: "turn 1"},
		harness.UserMessage{
			Text: "earlier snapshot",
			Source: &harness.UserMessageSource{
				Kind:        harness.MessageSourceTimeContext,
				Form:        timecontext.SnapshotForm,
				SampledAtMs: now.Add(-1 * time.Minute).UnixMilli(),
			},
		}, harness.TextAssistantMessage("ack"), harness.UserMessage{Text: "turn 2"},
	}

	var attempts []harness.ModelRequest
	var committed harness.ModelStepCommit
	_, err = pipeline.RunModelStep(t.Context(), harness.ModelStepInput{
		ThreadID: "t-time-retry",
		ModelID:  "model-a",
		Inputs: []harness.StepInput{{
			DedupID: "u2",
			Message: harness.InputMessage{GroupID: "t-time-retry", Content: harness.UserMessage{Text: "turn 2"}},
		}},
		History: turn1History,
	}, harness.ModelStepHooks{
		Attempt: func(_ context.Context, req harness.ModelRequest) (harness.ModelAttemptResult, error) {
			attempts = append(attempts, req)
			if len(attempts) == 1 {
				return harness.ModelAttemptResult{}, context.DeadlineExceeded
			}
			return harness.ModelAttemptResult{Completed: harness.ModelCompleted{Message: harness.TextAssistantMessage("ok")}}, nil
		},
		Commit: func(_ context.Context, commit harness.ModelStepCommit) error {
			committed = commit
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 2 {
		t.Fatalf("attempts = %d, want 2", len(attempts))
	}
	if len(attempts[0].History) != 4 {
		t.Fatalf("attempt 1 history len = %d, want 4 (throttled within 10m)", len(attempts[0].History))
	}
	if len(attempts[1].History) != 3 {
		t.Fatalf("attempt 2 history len = %d, want 3 (checkpoint + turn 2 + refreshed time-context)", len(attempts[1].History))
	}
	refreshed, ok := attempts[1].History[2].(harness.UserMessage)
	if !ok || refreshed.Source == nil || refreshed.Source.Kind != harness.MessageSourceTimeContext ||
		!strings.Contains(refreshed.Text, "<system-reminder>") ||
		!strings.Contains(refreshed.Text, "Runtime time context") {
		t.Fatalf("attempt 2 refreshed time-context = %#v", attempts[1].History[2])
	}
	if len(committed.Injected) != 1 || committed.Injected[0].Message.Source == nil || committed.Injected[0].Message.Source.Kind != harness.MessageSourceTimeContext {
		t.Fatalf("committed injected = %+v, want 1 refreshed time-context", committed.Injected)
	}
}
