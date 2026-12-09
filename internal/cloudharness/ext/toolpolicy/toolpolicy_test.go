package toolpolicy_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/toolpolicy"
)

func TestToolPolicyRejectsInvalidConfiguration(t *testing.T) {
	if _, err := harness.NewExtensionBuilder().Use(toolpolicy.NewToolOutputLimitExtension("limit", 10, toolpolicy.ToolOutputLimitConfig{})).Build(); !errors.Is(err, harness.ErrInvalidExtension) {
		t.Fatalf("empty output limit err = %v, want ErrInvalidExtension", err)
	}
}

func TestToolPolicyTimeoutSpillAndUTF8Truncation(t *testing.T) {
	var spilledText string
	pipeline, err := harness.NewExtensionBuilder().
		Tool(harness.ToolDefinition{
			Name:        "Echo",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Pool:        harness.ToolPoolBuiltin,
			Execute: func(_ context.Context, exec harness.ToolExecution) (harness.ToolResult, error) {
				return harness.ToolResult{CallID: exec.Call.ID, Text: strings.Repeat("a", 40)}, nil
			},
		}).
		Tool(harness.ToolDefinition{
			Name:        "Slow",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Pool:        harness.ToolPoolBuiltin,
			Timeout:     15 * time.Millisecond,
			Execute: func(ctx context.Context, exec harness.ToolExecution) (harness.ToolResult, error) {
				<-ctx.Done()
				return harness.ToolResult{CallID: exec.Call.ID, Text: ctx.Err().Error(), Failed: true}, nil
			},
		}).
		Use(
			toolpolicy.NewToolTimeoutExtension(),
			toolpolicy.NewToolOutputLimitExtension("spill", 100, toolpolicy.ToolOutputLimitConfig{
				MaxBytes: 32,
				Spill: func(_ context.Context, _ harness.ToolExecution, text string) (string, error) {
					spilledText = text
					return "spilled-ref", nil
				},
			}),
		).
		Build()
	if err != nil {
		t.Fatal(err)
	}

	step := pipeline.Tools().Snapshot()
	spilled := pipeline.ToolPipeline().Execute(t.Context(), harness.ToolExecution{
		ThreadID: "t1",
		Call:     harness.ToolCall{ID: "c1", Name: "Echo"},
		Step:     step,
	})
	if spilled.Result.Failed || spilled.Result.Text != "spilled-ref" || len(spilledText) != 40 {
		t.Fatalf("spilled outcome = %+v, spilledTextLen=%d", spilled, len(spilledText))
	}

	timedOut := pipeline.ToolPipeline().Execute(t.Context(), harness.ToolExecution{
		ThreadID: "t1",
		Call:     harness.ToolCall{ID: "c2", Name: "Slow"},
		Step:     step,
	})
	if !timedOut.Result.Failed || !strings.Contains(timedOut.Result.Text, context.DeadlineExceeded.Error()) {
		t.Fatalf("timeout outcome = %+v", timedOut)
	}

	text := strings.Repeat("你", 10)
	byteTruncated := toolpolicy.TruncateToolOutput(text, 20, 0, "...")
	if len(byteTruncated) > 20 || !strings.HasSuffix(byteTruncated, "...") {
		t.Fatalf("byte-truncated = %q (len=%d)", byteTruncated, len(byteTruncated))
	}
	runeTruncated := toolpolicy.TruncateToolOutput(text, 0, 6, "...")
	if runeTruncated != "你你你..." {
		t.Fatalf("rune-truncated = %q, want 你你你...", runeTruncated)
	}
}
