package cloudharness

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestToolPipelineRejectsInvalidRegistrationsAndEnforcesMonotonicGuards(t *testing.T) {
	if _, err := NewExtensionBuilder().UseToolPre("", 1, func(ctx context.Context, exec ToolExecution, next PreToolNext) (PreToolDecision, error) {
		return next(ctx, exec)
	}).Build(); !errors.Is(err, ErrInvalidExtension) {
		t.Fatalf("empty pre middleware err = %v, want ErrInvalidExtension", err)
	}
	if _, err := NewExtensionBuilder().UseToolGuard("g", nil).Build(); !errors.Is(err, ErrInvalidExtension) {
		t.Fatalf("nil guard err = %v, want ErrInvalidExtension", err)
	}
	if _, err := NewExtensionBuilder().UseToolExecute("e", 1, nil).Build(); !errors.Is(err, ErrInvalidExtension) {
		t.Fatalf("nil execute middleware err = %v, want ErrInvalidExtension", err)
	}
	if _, err := NewExtensionBuilder().UseToolPost("p", 1, nil).Build(); !errors.Is(err, ErrInvalidExtension) {
		t.Fatalf("nil post middleware err = %v, want ErrInvalidExtension", err)
	}
	if _, err := NewExtensionBuilder().OnToolResult("o", nil).Build(); !errors.Is(err, ErrInvalidExtension) {
		t.Fatalf("nil observer err = %v, want ErrInvalidExtension", err)
	}

	pipeline, err := NewExtensionBuilder().
		Tool(ToolDefinition{
			Name:        "Bash",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Pool:        ToolPoolSandbox,
			Execute: func(context.Context, ToolExecution) (ToolResult, error) {
				t.Fatal("denied tool body must not execute")
				return ToolResult{}, nil
			},
		}).
		UseToolPre("always-allow", 1, func(context.Context, ToolExecution, PreToolNext) (PreToolDecision, error) {
			return PreToolDecision{Kind: PreToolAllow}, nil
		}).
		UseToolGuard("policy-floor", func(_ context.Context, exec ToolExecution) *ToolGuardDenial {
			if exec.Call.Name == "Bash" {
				return &ToolGuardDenial{Code: "POLICY_DENY", Reason: "blocked by monotonic guard"}
			}
			return nil
		}).
		Build()
	if err != nil {
		t.Fatal(err)
	}

	step := pipeline.Tools().Snapshot()
	unknown, err := pipeline.ToolPipeline().BeforeDispatch(t.Context(), ToolExecution{
		Call: ToolCall{ID: "c0", Name: "Missing"},
		Step: step,
	})
	if err != nil || unknown.Kind != PreToolDeny || unknown.Code != "UNKNOWN_TOOL" {
		t.Fatalf("unknown tool decision = (%+v, %v)", unknown, err)
	}

	denied, err := pipeline.ToolPipeline().BeforeDispatch(t.Context(), ToolExecution{
		Call: ToolCall{ID: "c1", Name: "Bash"},
		Step: step,
	})
	if err != nil || denied.Kind != PreToolDeny || denied.Code != "POLICY_DENY" || denied.Reason != "blocked by monotonic guard" {
		t.Fatalf("monotonic guard decision = (%+v, %v)", denied, err)
	}
}

func TestToolPipelineThreeStagesProjectionFinalizationAndPanicContainment(t *testing.T) {
	var observed []ToolResult
	pipeline, err := NewExtensionBuilder().
		Tool(ToolDefinition{
			Name:        "Echo",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Pool:        ToolPoolBuiltin,
			Execute: func(_ context.Context, exec ToolExecution) (ToolResult, error) {
				return ToolResult{CallID: exec.Call.ID, Text: "raw"}, nil
			},
			ProjectContent: func(_ ToolExecution, result ToolResult) ToolResult {
				result.Text = "proj:" + result.Text
				return result
			},
			FinalizeContent: func(_ ToolExecution, result ToolResult) ToolResult {
				result.Text += ":final"
				return result
			},
		}).
		Tool(ToolDefinition{
			Name:        "Boom",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Pool:        ToolPoolBuiltin,
			Execute: func(context.Context, ToolExecution) (ToolResult, error) {
				panic("boom")
			},
		}).
		UseToolPost("post-tag", 100, func(ctx context.Context, exec ToolExecution, result ToolResult, next PostToolNext) (PostToolDecision, error) {
			decision, err := next(ctx, exec, result)
			if err != nil {
				return decision, err
			}
			if !decision.Result.Failed {
				decision.Result.Text += ":post"
				decision.AdditionalContexts = append(decision.AdditionalContexts, UserMessage{Text: "extra"})
			}
			return decision, nil
		}).
		OnToolResult("audit", func(_ context.Context, _ ToolExecution, result ToolResult) {
			observed = append(observed, result)
		}).
		Build()
	if err != nil {
		t.Fatal(err)
	}

	step := pipeline.Tools().Snapshot()
	okOutcome := pipeline.ToolPipeline().Execute(t.Context(), ToolExecution{
		ThreadID: "t1",
		Call:     ToolCall{ID: "c1", Name: "Echo"},
		Step:     step,
	})
	if okOutcome.Result.Failed || okOutcome.Result.Text != "proj:raw:post:final" || len(okOutcome.AdditionalContexts) != 1 {
		t.Fatalf("execute outcome = %+v", okOutcome)
	}

	panicked := pipeline.ToolPipeline().Execute(t.Context(), ToolExecution{
		ThreadID: "t1",
		Call:     ToolCall{ID: "c2", Name: "Boom"},
		Step:     step,
	})
	if !panicked.Result.Failed || !strings.Contains(panicked.Result.Text, `tool "Boom" panicked: boom`) {
		t.Fatalf("panic outcome = %+v", panicked)
	}
	if len(observed) != 2 {
		t.Fatalf("observed %d results, want 2", len(observed))
	}
}
