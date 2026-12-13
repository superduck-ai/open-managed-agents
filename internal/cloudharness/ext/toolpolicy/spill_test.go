package toolpolicy_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/toolpolicy"
)

type stubSpillStore struct {
	saves []toolpolicy.SaveTextSpill
	err   error
}

func (s *stubSpillStore) SaveText(_ context.Context, input toolpolicy.SaveTextSpill) (toolpolicy.SpillRef, error) {
	if s.err != nil {
		return toolpolicy.SpillRef{}, s.err
	}
	s.saves = append(s.saves, input)
	return toolpolicy.SpillRef{
		Locator:       "/mnt/user-data/tool_results/" + input.SuggestedName,
		Bytes:         len(input.Content),
		RetrievalHint: "Use Read with start_line/end_line, or Grep this path to search within it.",
	}, nil
}

func TestSpillNoticeFormatAndRecognition(t *testing.T) {
	ref := toolpolicy.SpillRef{
		Locator:       "/spill/output.txt",
		RetrievalHint: "Read the file.",
	}
	historical := "(Omitted 50000 bytes. Full formatted result stored at: /spill/output.txt. Read the file.)"
	if got := toolpolicy.FormatSpillNotice(toolpolicy.SpillOmission{Kind: toolpolicy.SpillOmissionExact, Count: 50000}, ref); got != historical {
		t.Fatalf("FormatSpillNotice = %q, want %q", got, historical)
	}
	if !toolpolicy.HasSpillNotice(historical) {
		t.Fatal("expected historical notice to be recognized")
	}
	if !toolpolicy.HasSpillNotice("failed\n[exit code: 7]\n\n" + historical) {
		t.Fatal("expected trailing notice after preview to be recognized")
	}

	for _, omitted := range []toolpolicy.SpillOmission{
		{Kind: toolpolicy.SpillOmissionNone},
		{Kind: toolpolicy.SpillOmissionUnknown},
		{Kind: toolpolicy.SpillOmissionExact, Count: 0},
	} {
		notice := toolpolicy.FormatSpillNotice(omitted, ref)
		if !toolpolicy.HasSpillNotice(notice) || !toolpolicy.HasSpillNotice("preview\n\n"+notice) {
			t.Fatalf("notice %q was not recognized", notice)
		}
	}

	opaqueNotice := toolpolicy.FormatSpillNotice(toolpolicy.SpillOmission{Kind: toolpolicy.SpillOmissionExact, Count: 42}, toolpolicy.SpillRef{
		Locator:       "/spill/报告 (1).txt",
		RetrievalHint: "Read it.\n\n(additional guidance)",
	})
	if !toolpolicy.HasSpillNotice(opaqueNotice) || !toolpolicy.HasSpillNotice("preview\n\n"+opaqueNotice) {
		t.Fatalf("opaque notice %q was not recognized", opaqueNotice)
	}

	prefix := strings.Repeat("\n\n(ordinary output", 2000)
	if toolpolicy.HasSpillNotice(prefix + ")") {
		t.Fatal("expected repeated non-notice prefix to be rejected")
	}
	validNotice := toolpolicy.FormatSpillNotice(toolpolicy.SpillOmission{Kind: toolpolicy.SpillOmissionExact, Count: 42}, ref)
	if !toolpolicy.HasSpillNotice(prefix + "\n\n" + validNotice) {
		t.Fatal("expected trailing notice after repeated non-notice prefix to be recognized")
	}

	for _, bad := range []string{
		"",
		"ordinary output)",
		"(ordinary output)",
		"(Omitted bytes. Full formatted result stored at: /tmp/a. Read it.)",
		"\n\n(ordinary output)",
		"prefix" + validNotice,
		validNotice[:len(validNotice)-1],
		validNotice + "\nother output",
		strings.Replace(validNotice, "42", "-1", 1),
		strings.Replace(validNotice, "42", "1.5", 1),
		strings.Replace(validNotice, "42", "0042", 1),
		strings.Replace(validNotice, "Omitted", "Ignored", 1),
		strings.Replace(validNotice, ". Read the file.", "", 1),
	} {
		if toolpolicy.HasSpillNotice(bad) {
			t.Fatalf("expected invalid notice %q to be rejected", bad)
		}
	}
}

func TestRetainTextPreservesHeadTailAndUTF8Boundaries(t *testing.T) {
	full := "AA" + "B1B2B3B4B5" + "CC"
	retained := toolpolicy.RetainText(full, 8)
	if retained.Head != "AAB1" || retained.Tail != "B5CC" || retained.OmittedBytes != len(full)-8 {
		t.Fatalf("retained = %+v", retained)
	}

	unchanged := toolpolicy.RetainText("ABCD", 100)
	if unchanged.Head != "ABCD" || unchanged.Tail != "" || unchanged.OmittedBytes != 0 {
		t.Fatalf("unchanged = %+v", unchanged)
	}

	zero := toolpolicy.RetainText("雪", 0)
	if zero.Head != "" || zero.Tail != "" || zero.OmittedBytes != 3 {
		t.Fatalf("zero = %+v", zero)
	}

	emoji := "A😀middle😀Z"
	emojiRetained := toolpolicy.RetainText(emoji, 6)
	if !utf8.ValidString(emojiRetained.Head) || !utf8.ValidString(emojiRetained.Tail) {
		t.Fatalf("invalid utf8 in retained = %+v", emojiRetained)
	}
	if emojiRetained.Head != "A" || emojiRetained.Tail != "Z" {
		t.Fatalf("emoji retained = %+v, want head=A tail=Z", emojiRetained)
	}
	if emojiRetained.OmittedBytes != len(emoji)-len(emojiRetained.Head)-len(emojiRetained.Tail) {
		t.Fatalf("omitted bytes mismatch: %+v", emojiRetained)
	}
}

func TestToolPolicySpillStorePreviewSkipAndFallback(t *testing.T) {
	store := &stubSpillStore{}
	body := strings.Repeat("HEAD", 120) + "MIDDLE_SECRET" + strings.Repeat("TAIL", 120)

	pipeline, err := harness.NewExtensionBuilder().
		Tool(harness.ToolDefinition{
			Name:        "Bash",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Pool:        harness.ToolPoolSandbox,
			Execute: func(_ context.Context, exec harness.ToolExecution) (harness.ToolResult, error) {
				return harness.ToolResult{CallID: exec.Call.ID, Text: body}, nil
			},
		}).
		Tool(harness.ToolDefinition{
			Name:        "Read",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Pool:        harness.ToolPoolSandbox,
			Execute: func(_ context.Context, exec harness.ToolExecution) (harness.ToolResult, error) {
				return harness.ToolResult{CallID: exec.Call.ID, Text: body}, nil
			},
		}).
		Tool(harness.ToolDefinition{
			Name:        "Small",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Pool:        harness.ToolPoolSandbox,
			Execute: func(_ context.Context, exec harness.ToolExecution) (harness.ToolResult, error) {
				return harness.ToolResult{CallID: exec.Call.ID, Text: "tiny"}, nil
			},
		}).
		Use(toolpolicy.NewToolOutputLimitExtension("spill-policy", 100, toolpolicy.ToolOutputLimitConfig{
			MaxBytes:          512,
			SpillStore:        store,
			SpillPreviewBytes: 320,
			SkipSpillTools:    []string{"Read"},
		})).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	step := pipeline.Tools().Snapshot()

	small := pipeline.ToolPipeline().Execute(t.Context(), harness.ToolExecution{
		ThreadID: "sess_1",
		Call:     harness.ToolCall{ID: "c0", Name: "Small"},
		Step:     step,
	})
	if small.Result.Text != "tiny" || len(store.saves) != 0 {
		t.Fatalf("small outcome = %+v, saves=%d", small, len(store.saves))
	}

	spilled := pipeline.ToolPipeline().Execute(t.Context(), harness.ToolExecution{
		ThreadID: "sess_1",
		Call:     harness.ToolCall{ID: "c1", Name: "Bash"},
		Step:     step,
	})
	if spilled.Result.Failed || len(store.saves) != 1 || store.saves[0].Content != body {
		t.Fatalf("spilled outcome = %+v, saves=%+v", spilled, store.saves)
	}
	if len(spilled.Result.Text) > 320 || !strings.HasPrefix(spilled.Result.Text, "HEAD") ||
		!strings.Contains(spilled.Result.Text, "\n\n[...]\n\n") ||
		strings.Contains(spilled.Result.Text, "MIDDLE_SECRET") ||
		!strings.Contains(spilled.Result.Text, "TAIL") ||
		!toolpolicy.HasSpillNotice(spilled.Result.Text) {
		t.Fatalf("unexpected spilled preview: %q (len=%d)", spilled.Result.Text, len(spilled.Result.Text))
	}

	readSkipped := pipeline.ToolPipeline().Execute(t.Context(), harness.ToolExecution{
		ThreadID: "sess_1",
		Call:     harness.ToolCall{ID: "c2", Name: "Read"},
		Step:     step,
	})
	if len(store.saves) != 1 || len(readSkipped.Result.Text) > 512 || !strings.HasSuffix(readSkipped.Result.Text, "\n[Tool result truncated]") {
		t.Fatalf("read skipped outcome = %+v, saves=%d", readSkipped, len(store.saves))
	}

	store.err = errors.New("storage full")
	fallback := pipeline.ToolPipeline().Execute(t.Context(), harness.ToolExecution{
		ThreadID: "sess_1",
		Call:     harness.ToolCall{ID: "c3", Name: "Bash"},
		Step:     step,
	})
	if fallback.Result.Failed || len(fallback.Result.Text) > 512 || !strings.HasSuffix(fallback.Result.Text, "\n[Tool result truncated]") {
		t.Fatalf("fallback outcome = %+v", fallback)
	}
}

func TestToolPolicySpillRespectsMaxBytesAndMaxRunes(t *testing.T) {
	store := &stubSpillStore{}
	body := strings.Repeat("你", 200) + "MIDDLE" + strings.Repeat("好", 200)

	byteClamped, err := harness.NewExtensionBuilder().
		Tool(harness.ToolDefinition{
			Name:        "Bash",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Pool:        harness.ToolPoolSandbox,
			Execute: func(_ context.Context, exec harness.ToolExecution) (harness.ToolResult, error) {
				return harness.ToolResult{CallID: exec.Call.ID, Text: body}, nil
			},
		}).
		Use(toolpolicy.NewToolOutputLimitExtension("spill-clamp", 100, toolpolicy.ToolOutputLimitConfig{
			MaxBytes:          512,
			SpillPreviewBytes: 4096,
			SpillStore:        store,
		})).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	clamped := byteClamped.ToolPipeline().Execute(t.Context(), harness.ToolExecution{
		ThreadID: "sess_1",
		Call:     harness.ToolCall{ID: "c1", Name: "Bash"},
		Step:     byteClamped.Tools().Snapshot(),
	})
	if len(clamped.Result.Text) > 512 || !toolpolicy.HasSpillNotice(clamped.Result.Text) {
		t.Fatalf("clamped preview exceeded MaxBytes=512: len=%d text=%q", len(clamped.Result.Text), clamped.Result.Text)
	}

	runeOnly, err := harness.NewExtensionBuilder().
		Tool(harness.ToolDefinition{
			Name:        "Bash",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Pool:        harness.ToolPoolSandbox,
			Execute: func(_ context.Context, exec harness.ToolExecution) (harness.ToolResult, error) {
				return harness.ToolResult{CallID: exec.Call.ID, Text: body}, nil
			},
		}).
		Use(toolpolicy.NewToolOutputLimitExtension("spill-runes", 100, toolpolicy.ToolOutputLimitConfig{
			MaxRunes:   220,
			SpillStore: store,
		})).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	runeRes := runeOnly.ToolPipeline().Execute(t.Context(), harness.ToolExecution{
		ThreadID: "sess_1",
		Call:     harness.ToolCall{ID: "c2", Name: "Bash"},
		Step:     runeOnly.Tools().Snapshot(),
	})
	if utf8.RuneCountInString(runeRes.Result.Text) > 220 || !toolpolicy.HasSpillNotice(runeRes.Result.Text) {
		t.Fatalf("rune-limited preview exceeded MaxRunes=220: runes=%d text=%q", utf8.RuneCountInString(runeRes.Result.Text), runeRes.Result.Text)
	}
}
