package executor_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/tools"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/tools/executor"
)

func TestExecutorConfigValidation(t *testing.T) {
	if _, err := executor.New(executor.Config{
		Runners: []tools.PoolRunner{nil},
	}); tools.CodeOf(err) != tools.ErrCodeInvalidComposition {
		t.Fatalf("nil runner code = %q, err = %v", tools.CodeOf(err), err)
	}
	if _, err := executor.New(executor.Config{
		Runners: []tools.PoolRunner{
			tools.NewPoolRunner(harness.ToolPool("invalid"), func(context.Context, harness.ToolExecution) (tools.DispatchResult, error) {
				return tools.DispatchResult{}, nil
			}),
		},
	}); tools.CodeOf(err) != tools.ErrCodeInvalidComposition {
		t.Fatalf("invalid pool code = %q, err = %v", tools.CodeOf(err), err)
	}
	r1 := tools.NewPoolRunner(harness.ToolPoolSandbox, func(context.Context, harness.ToolExecution) (tools.DispatchResult, error) {
		return tools.DispatchResult{}, nil
	})
	r2 := tools.NewPoolRunner(harness.ToolPoolSandbox, func(context.Context, harness.ToolExecution) (tools.DispatchResult, error) {
		return tools.DispatchResult{}, nil
	})
	if _, err := executor.New(executor.Config{Runners: []tools.PoolRunner{r1, r2}}); tools.CodeOf(err) != tools.ErrCodeInvalidComposition {
		t.Fatalf("duplicate runner code = %q, err = %v", tools.CodeOf(err), err)
	}
}

func TestExecutorEvaluateExecuteSettleAndParkedFlows(t *testing.T) {
	reg := tools.NewRegistry()
	for _, def := range []harness.ToolDefinition{
		{
			Name:        "AskTool",
			Pool:        harness.ToolPoolSandbox,
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		{
			Name:        "DenyTool",
			Pool:        harness.ToolPoolSandbox,
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		{
			Name:        "CancelTool",
			Pool:        harness.ToolPoolSandbox,
			InputSchema: json.RawMessage(`{"type":"object"}`),
			FinalizeContent: func(_ harness.ToolExecution, res harness.ToolResult) harness.ToolResult {
				res.Text += ":final"
				return res
			},
		},
		{
			Name:        "ParkedAsync",
			Pool:        harness.ToolPoolMCP,
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		{
			Name:        "InlinePanic",
			Pool:        harness.ToolPoolBuiltin,
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Execute: func(context.Context, harness.ToolExecution) (harness.ToolResult, error) {
				panic("boom")
			},
		},
		{
			Name:        "InlineSlow",
			Pool:        harness.ToolPoolBuiltin,
			Timeout:     15 * time.Millisecond,
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Execute: func(ctx context.Context, exec harness.ToolExecution) (harness.ToolResult, error) {
				<-ctx.Done()
				return harness.ToolResult{}, ctx.Err()
			},
		},
		{
			Name:        "HostNoRunner",
			Pool:        harness.ToolPoolHost,
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
	} {
		if err := reg.Register(def); err != nil {
			t.Fatal(err)
		}
	}
	step, err := reg.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	var postSaw []string
	var observed []string
	pipeline, err := tools.NewPipeline(tools.PipelineConfig{
		ValidateJSONArgs: true,
		Pre: []harness.NamedToolPreMiddleware{{
			Name:     "policy",
			Priority: 10,
			Middleware: func(ctx context.Context, exec harness.ToolExecution, next harness.PreToolNext) (harness.PreToolDecision, error) {
				switch exec.Call.Name {
				case "AskTool":
					return harness.PreToolDecision{Kind: harness.PreToolAsk, Reason: "confirm"}, nil
				case "DenyTool":
					return harness.PreToolDecision{Kind: harness.PreToolDeny, Code: "DENY", Reason: "denied by pre"}, nil
				case "CancelTool":
					return harness.PreToolDecision{Kind: harness.PreToolCancel, Reason: "cancelled by pre"}, nil
				default:
					return next(ctx, exec)
				}
			},
		}},
		Guards: []harness.NamedToolGuard{{
			Name: "guard-floor",
			Guard: func(_ context.Context, exec harness.ToolExecution) *harness.ToolGuardDenial {
				if exec.Call.Name == "Guarded" {
					return &harness.ToolGuardDenial{Code: "GUARD", Reason: "guard blocked"}
				}
				return nil
			},
		}},
		Around: []harness.NamedToolExecuteMiddleware{{
			Name:     "timeout",
			Priority: 10,
			Middleware: func(ctx context.Context, exec harness.ToolExecution, next harness.ToolExecuteNext) (harness.ToolResult, error) {
				if exec.Definition != nil && exec.Definition.Timeout > 0 {
					tctx, cancel := context.WithTimeout(ctx, exec.Definition.Timeout)
					defer cancel()
					return next(tctx, exec)
				}
				return next(ctx, exec)
			},
		}},
		Post: []harness.NamedToolPostMiddleware{{
			Name:     "post-tag",
			Priority: 10,
			Middleware: func(_ context.Context, exec harness.ToolExecution, res harness.ToolResult, _ harness.PostToolNext) (harness.PostToolDecision, error) {
				postSaw = append(postSaw, exec.Call.Name)
				res.Text += ":post"
				return harness.PostToolDecision{Kind: harness.PostToolAccept, Result: res}, nil
			},
		}},
		Observers: []harness.NamedToolObserver{{
			Name: "obs",
			Observer: func(_ context.Context, exec harness.ToolExecution, res harness.ToolResult) {
				observed = append(observed, exec.Call.Name+"="+res.Text)
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	exec, err := executor.New(executor.Config{
		Pipeline:       pipeline,
		FallbackInline: true,
		Runners: []tools.PoolRunner{
			tools.NewPoolRunner(harness.ToolPoolMCP, func(_ context.Context, callExec harness.ToolExecution) (tools.DispatchResult, error) {
				if callExec.Call.Arguments == `{"fail":true}` {
					return tools.DispatchResult{}, errors.New("mcp transport down")
				}
				return tools.ParkedResult(tools.PendingAsyncPool, "mcp-job-1"), nil
			}),
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if dec, evalErr := exec.Evaluate(t.Context(), harness.ToolExecution{Call: harness.ToolCall{ID: "u", Name: "Missing"}, Step: step}); evalErr != nil || dec.Kind != harness.PreToolDeny || dec.Code != "UNKNOWN_TOOL" {
		t.Fatalf("evaluate unknown = (%+v, %v)", dec, evalErr)
	}
	if denial := exec.CheckGuards(t.Context(), harness.ToolExecution{Call: harness.ToolCall{Name: "Guarded"}}); denial == nil || denial.Code != "GUARD" {
		t.Fatalf("check guards = %+v", denial)
	}

	unknownOut, err := exec.Execute(t.Context(), harness.ToolExecution{Call: harness.ToolCall{ID: "c0", Name: "Missing"}, Step: step})
	if err != nil || unknownOut.Kind != tools.DispatchImmediate || !unknownOut.Outcome.Result.Failed {
		t.Fatalf("unknown execute = (%+v, %v)", unknownOut, err)
	}

	badJSONOut, err := exec.Execute(t.Context(), harness.ToolExecution{Call: harness.ToolCall{ID: "c1", Name: "AskTool", Arguments: "{bad"}, Step: step})
	if err != nil || badJSONOut.Kind != tools.DispatchImmediate || !badJSONOut.Outcome.Result.Failed || !strings.Contains(badJSONOut.Outcome.Result.Text, ":post") {
		t.Fatalf("bad json execute = (%+v, %v)", badJSONOut, err)
	}

	askOut, err := exec.Execute(t.Context(), harness.ToolExecution{Call: harness.ToolCall{ID: "c2", Name: "AskTool", Arguments: "{}"}, Step: step})
	if err != nil || askOut.Kind != tools.DispatchParked || askOut.Reason != tools.PendingApproval {
		t.Fatalf("ask execute = (%+v, %v)", askOut, err)
	}

	denyOut, err := exec.Execute(t.Context(), harness.ToolExecution{Call: harness.ToolCall{ID: "c3", Name: "DenyTool", Arguments: "{}"}, Step: step})
	if err != nil || denyOut.Kind != tools.DispatchImmediate || !denyOut.Outcome.Result.Failed || denyOut.Outcome.Result.Text != "denied by pre:post" {
		t.Fatalf("deny execute = (%+v, %v)", denyOut, err)
	}

	cancelOut, err := exec.Execute(t.Context(), harness.ToolExecution{Call: harness.ToolCall{ID: "c4", Name: "CancelTool", Arguments: "{}"}, Step: step})
	if err != nil || cancelOut.Kind != tools.DispatchImmediate || !cancelOut.Outcome.Result.Failed || cancelOut.Outcome.Result.Text != "cancelled by pre:final" {
		t.Fatalf("cancel execute = (%+v, %v)", cancelOut, err)
	}

	parkedOut, err := exec.Execute(t.Context(), harness.ToolExecution{Call: harness.ToolCall{ID: "c5", Name: "ParkedAsync", Arguments: "{}"}, Step: step})
	if err != nil || parkedOut.Kind != tools.DispatchParked || parkedOut.Reason != tools.PendingAsyncPool || parkedOut.ExternalRef != "mcp-job-1" {
		t.Fatalf("parked execute = (%+v, %v)", parkedOut, err)
	}

	if _, err := exec.Execute(t.Context(), harness.ToolExecution{Call: harness.ToolCall{ID: "c5b", Name: "ParkedAsync", Arguments: `{"fail":true}`}, Step: step}); err == nil {
		t.Fatal("expected runner error to propagate")
	}

	settled := exec.Settle(t.Context(), harness.ToolExecution{Call: harness.ToolCall{ID: "c5", Name: "ParkedAsync"}, Step: step}, harness.ToolResult{Text: "mcp ok"})
	if settled.Result.Text != "mcp ok:post" {
		t.Fatalf("settled parked result = %+v", settled)
	}

	panicOut, err := exec.Execute(t.Context(), harness.ToolExecution{Call: harness.ToolCall{ID: "c6", Name: "InlinePanic", Arguments: "{}"}, Step: step})
	if err != nil || !panicOut.Outcome.Result.Failed || !strings.Contains(panicOut.Outcome.Result.Text, "panicked: boom") {
		t.Fatalf("panic execute = (%+v, %v)", panicOut, err)
	}

	slowOut, err := exec.Execute(t.Context(), harness.ToolExecution{Call: harness.ToolCall{ID: "c7", Name: "InlineSlow", Arguments: "{}"}, Step: step})
	if err != nil || !slowOut.Outcome.Result.Failed || !strings.Contains(slowOut.Outcome.Result.Text, context.DeadlineExceeded.Error()) {
		t.Fatalf("slow execute = (%+v, %v)", slowOut, err)
	}

	noRunnerOut, err := exec.Execute(t.Context(), harness.ToolExecution{Call: harness.ToolCall{ID: "c8", Name: "HostNoRunner", Arguments: "{}"}, Step: step})
	if err != nil || !noRunnerOut.Outcome.Result.Failed || !strings.Contains(noRunnerOut.Outcome.Result.Text, "no runner registered") {
		t.Fatalf("no runner execute = (%+v, %v)", noRunnerOut, err)
	}

	if slices.Contains(postSaw, "CancelTool") || slices.Contains(postSaw, "ParkedAsync") && len(observed) == 0 {
		t.Fatalf("unexpected post/observer invocations: postSaw=%v observed=%v", postSaw, observed)
	}
}

func TestExecutorBatchParallelismBarriersOrderingAndCancellation(t *testing.T) {
	reg := tools.NewRegistry()
	var active atomic.Int32
	var maxObserved atomic.Int32
	var postOrderMu sync.Mutex
	var postOrder []string
	barrierReady := make(chan struct{})
	var barrierOnce sync.Once

	for _, def := range []harness.ToolDefinition{
		{
			Name: "ReadParallel",
			Pool: harness.ToolPoolBuiltin,
			IsConcurrencySafe: func(string) bool {
				return true
			},
			Execute: func(_ context.Context, exec harness.ToolExecution) (harness.ToolResult, error) {
				cur := active.Add(1)
				for {
					prev := maxObserved.Load()
					if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
						break
					}
				}
				if cur >= 2 {
					barrierOnce.Do(func() { close(barrierReady) })
				}
				select {
				case <-barrierReady:
				case <-time.After(2 * time.Second):
				}
				active.Add(-1)
				return harness.ToolResult{CallID: exec.Call.ID, Text: "par:" + string(exec.Call.ID)}, nil
			},
		},
		{
			Name: "WriteExclusive",
			Pool: harness.ToolPoolBuiltin,
			Execute: func(_ context.Context, exec harness.ToolExecution) (harness.ToolResult, error) {
				if active.Load() != 0 {
					return harness.ToolResult{}, errors.New("exclusive tool overlapped with parallel calls")
				}
				return harness.ToolResult{CallID: exec.Call.ID, Text: "exc:" + string(exec.Call.ID)}, nil
			},
		},
		{
			Name: "SlowCancelable",
			Pool: harness.ToolPoolBuiltin,
			IsConcurrencySafe: func(string) bool {
				return true
			},
			Execute: func(ctx context.Context, exec harness.ToolExecution) (harness.ToolResult, error) {
				<-ctx.Done()
				return harness.ToolResult{CallID: exec.Call.ID, Text: "cancelled", Failed: true}, nil
			},
		},
	} {
		if err := reg.Register(def); err != nil {
			t.Fatal(err)
		}
	}
	step, err := reg.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	pipeline, err := tools.NewPipeline(tools.PipelineConfig{
		Post: []harness.NamedToolPostMiddleware{{
			Name:     "record-order",
			Priority: 10,
			Middleware: func(_ context.Context, exec harness.ToolExecution, res harness.ToolResult, _ harness.PostToolNext) (harness.PostToolDecision, error) {
				postOrderMu.Lock()
				postOrder = append(postOrder, string(exec.Call.ID))
				postOrderMu.Unlock()
				return harness.PostToolDecision{Kind: harness.PostToolAccept, Result: res}, nil
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	exec, err := executor.New(executor.Config{
		Pipeline:         pipeline,
		FallbackInline:   true,
		MaxParallelCalls: 2,
	})
	if err != nil {
		t.Fatal(err)
	}

	calls := []harness.ToolCall{
		{ID: "p1", Name: "ReadParallel", Arguments: "{}"},
		{ID: "p2", Name: "ReadParallel", Arguments: "{}"},
		{ID: "p3", Name: "ReadParallel", Arguments: "{}"},
		{ID: "e1", Name: "WriteExclusive", Arguments: "{}"},
	}
	outcomes, err := exec.ExecuteBatch(t.Context(), step, "t1", calls)
	if err != nil {
		t.Fatalf("ExecuteBatch err = %v", err)
	}
	if len(outcomes) != 4 {
		t.Fatalf("outcomes len = %d, want 4", len(outcomes))
	}
	if maxObserved.Load() < 2 || maxObserved.Load() > 2 {
		t.Fatalf("max concurrent observed = %d, want 2", maxObserved.Load())
	}
	if !slices.Equal(postOrder, []string{"p1", "p2", "p3", "e1"}) {
		t.Fatalf("post order = %v, want [p1 p2 p3 e1]", postOrder)
	}
	if outcomes[3].Outcome.Result.Failed || outcomes[3].Outcome.Result.Text != "exc:e1" {
		t.Fatalf("exclusive outcome = %+v", outcomes[3])
	}

	cancelCtx, cancel := context.WithCancel(t.Context())
	cancel()
	aborted, err := exec.ExecuteBatch(cancelCtx, step, "t1", []harness.ToolCall{
		{ID: "s1", Name: "SlowCancelable", Arguments: "{}"},
		{ID: "s2", Name: "WriteExclusive", Arguments: "{}"},
	})
	if err != nil {
		t.Fatalf("aborted ExecuteBatch err = %v", err)
	}
	if len(aborted) != 2 || !aborted[0].Outcome.Result.Failed || !aborted[1].Outcome.Result.Failed ||
		!strings.Contains(aborted[0].Outcome.Result.Text, "ABORTED_BEFORE_DISPATCH") ||
		!strings.Contains(aborted[1].Outcome.Result.Text, "ABORTED_BEFORE_DISPATCH") {
		t.Fatalf("expected synthesized ABORTED_BEFORE_DISPATCH outcomes, got %+v", aborted)
	}

	coreExec := exec.AsCoreToolExecutor(step, "t1")
	coreRes := coreExec.Execute(t.Context(), harness.ToolCall{ID: "c-core", Name: "WriteExclusive", Arguments: "{}"})
	if coreRes.Failed || coreRes.Text != "exc:c-core" {
		t.Fatalf("core adapter result = %+v", coreRes)
	}
}
