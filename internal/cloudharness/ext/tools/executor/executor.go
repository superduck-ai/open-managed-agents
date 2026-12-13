package executor

import (
	"context"
	"fmt"
	"maps"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/tools"
)

const DefaultMaxParallelCalls = 10

type Config struct {
	Pipeline         *tools.Pipeline
	Runners          []tools.PoolRunner
	FallbackInline   bool
	MaxParallelCalls int
	ValidateJSONArgs bool
}

type Executor struct {
	pipeline         *tools.Pipeline
	runners          map[harness.ToolPool]tools.PoolRunner
	fallbackInline   bool
	maxParallelCalls int
	validateJSONArgs bool
}

func New(cfg Config) (*Executor, error) {
	pipeline := cfg.Pipeline
	if pipeline == nil {
		pipeline = tools.FromCore(nil, cfg.ValidateJSONArgs)
	}
	runners := make(map[harness.ToolPool]tools.PoolRunner, len(cfg.Runners))
	for _, runner := range cfg.Runners {
		if runner == nil {
			return nil, tools.NewError(tools.ErrCodeInvalidComposition, "pool runner must not be nil")
		}
		pool := runner.Pool()
		if !validExecutorPool(pool) {
			return nil, tools.Errorf(tools.ErrCodeInvalidComposition, "unsupported pool runner %q", pool)
		}
		if _, dup := runners[pool]; dup {
			return nil, tools.Errorf(tools.ErrCodeInvalidComposition, "duplicate runner for pool %q", pool)
		}
		runners[pool] = runner
	}
	maxParallel := cfg.MaxParallelCalls
	if maxParallel <= 0 {
		maxParallel = DefaultMaxParallelCalls
	}
	return &Executor{
		pipeline:         pipeline,
		runners:          runners,
		fallbackInline:   cfg.FallbackInline,
		maxParallelCalls: maxParallel,
		validateJSONArgs: cfg.ValidateJSONArgs || pipeline.ValidateJSONArgsEnabled(),
	}, nil
}

func validExecutorPool(pool harness.ToolPool) bool {
	switch pool {
	case harness.ToolPoolBuiltin, harness.ToolPoolSandbox, harness.ToolPoolMCP, harness.ToolPoolControl, harness.ToolPoolHost:
		return true
	default:
		return false
	}
}

func (e *Executor) Runners() map[harness.ToolPool]tools.PoolRunner {
	if e == nil {
		return nil
	}
	return maps.Clone(e.runners)
}

func (e *Executor) Evaluate(ctx context.Context, exec harness.ToolExecution) (harness.PreToolDecision, error) {
	resolved, ok := resolveExecution(exec)
	if !ok {
		return harness.PreToolDecision{
			Kind:   harness.PreToolDeny,
			Code:   string(tools.ErrCodeUnknownTool),
			Reason: fmt.Sprintf("%s %q", harness.ErrUnknownTool, exec.Call.Name),
		}, nil
	}
	return e.pipeline.BeforeDispatch(ctx, resolved)
}

func (e *Executor) CheckGuards(ctx context.Context, exec harness.ToolExecution) *harness.ToolGuardDenial {
	resolved, _ := resolveExecution(exec)
	return e.pipeline.CheckGuards(ctx, resolved)
}

func (e *Executor) Settle(ctx context.Context, exec harness.ToolExecution, raw harness.ToolResult) harness.ToolOutcome {
	resolved, _ := resolveExecution(exec)
	return e.pipeline.AfterResult(ctx, resolved, raw)
}

func (e *Executor) Execute(ctx context.Context, exec harness.ToolExecution) (tools.ExecutionOutcome, error) {
	prepared := e.prepareCall(ctx, exec)
	if prepared.settled {
		return prepared.outcome, nil
	}
	dispatched, err := e.dispatchCall(ctx, prepared.exec)
	if err != nil {
		return tools.ExecutionOutcome{}, err
	}
	return e.completeDispatched(ctx, prepared.exec, dispatched), nil
}

type preparedCall struct {
	exec    harness.ToolExecution
	settled bool
	outcome tools.ExecutionOutcome
}

func (e *Executor) prepareCall(ctx context.Context, exec harness.ToolExecution) preparedCall {
	resolved, ok := resolveExecution(exec)
	if !ok {
		return preparedCall{
			exec:    resolved,
			settled: true,
			outcome: e.finalizeFailure(ctx, resolved, fmt.Sprintf("%s %q", harness.ErrUnknownTool, resolved.Call.Name), false),
		}
	}
	if ctx != nil && ctx.Err() != nil {
		return preparedCall{
			exec:    resolved,
			settled: true,
			outcome: e.finalizeFailure(context.WithoutCancel(ctx), resolved, harness.ToolAbortedBeforeDispatchText, false),
		}
	}
	if e.validateJSONArgs {
		if argErr := tools.ValidateArguments(resolved.Call.Arguments); argErr != nil {
			return preparedCall{
				exec:    resolved,
				settled: true,
				outcome: e.finalizeFailure(ctx, resolved, argErr.Error(), true),
			}
		}
	}
	decision, err := e.pipeline.BeforeDispatch(ctx, resolved)
	if err != nil {
		return preparedCall{
			exec:    resolved,
			settled: true,
			outcome: e.finalizeFailure(ctx, resolved, err.Error(), false),
		}
	}
	switch decision.Kind {
	case harness.PreToolAsk:
		return preparedCall{
			exec:    resolved,
			settled: true,
			outcome: tools.ExecutionOutcome{
				Kind:   tools.DispatchParked,
				Pool:   resolved.Pool,
				Reason: tools.PendingApproval,
			},
		}
	case harness.PreToolDeny:
		reason := decision.Reason
		if reason == "" {
			reason = "Tool call denied by policy."
		}
		return preparedCall{
			exec:    resolved,
			settled: true,
			outcome: e.finalizeFailure(ctx, resolved, reason, true),
		}
	case harness.PreToolCancel:
		reason := decision.Reason
		if reason == "" {
			reason = "Tool call cancelled."
		}
		return preparedCall{
			exec:    resolved,
			settled: true,
			outcome: e.finalizeFailure(ctx, resolved, reason, false),
		}
	default:
		return preparedCall{exec: resolved}
	}
}

func (e *Executor) dispatchCall(ctx context.Context, exec harness.ToolExecution) (tools.DispatchResult, error) {
	runner, hasRunner := e.runners[exec.Pool]
	if !hasRunner && (!e.fallbackInline || exec.Definition == nil || exec.Definition.Execute == nil) {
		noRunnerErr := tools.Errorf(tools.ErrCodeNoRunner, "no runner registered for tool %q in pool %q", exec.Call.Name, exec.Pool)
		return tools.ImmediateResultSkipPost(harness.ToolResult{
			CallID: exec.Call.ID,
			Text:   noRunnerErr.Error(),
			Failed: true,
		}), nil
	}
	var dispatched tools.DispatchResult
	raw, err := e.pipeline.RunAround(ctx, exec, func(runCtx context.Context, current harness.ToolExecution) (harness.ToolResult, error) {
		if hasRunner {
			d, runErr := runner.Run(runCtx, current)
			if runErr != nil {
				return harness.ToolResult{}, runErr
			}
			dispatched = d
			if d.Kind == tools.DispatchParked {
				return harness.ToolResult{}, nil
			}
			return d.Result, nil
		}
		res, execErr := current.Definition.Execute(runCtx, current)
		if execErr != nil {
			res = harness.ToolResult{
				CallID: current.Call.ID,
				Text:   execErr.Error(),
				Failed: true,
			}
		}
		dispatched = tools.ImmediateResult(res)
		return res, nil
	})
	if err != nil {
		if hasRunner {
			return tools.DispatchResult{}, err
		}
		return tools.ImmediateResult(harness.ToolResult{
			CallID: exec.Call.ID,
			Text:   err.Error(),
			Failed: true,
		}), nil
	}
	if dispatched.Kind == tools.DispatchParked {
		return dispatched, nil
	}
	if dispatched.Kind == "" {
		dispatched = tools.ImmediateResult(raw)
	} else {
		dispatched.Result = raw
	}
	return dispatched, nil
}

func (e *Executor) completeDispatched(ctx context.Context, exec harness.ToolExecution, dispatched tools.DispatchResult) tools.ExecutionOutcome {
	if dispatched.Kind == tools.DispatchParked {
		return tools.ExecutionOutcome{
			Kind:        tools.DispatchParked,
			Pool:        exec.Pool,
			Reason:      dispatched.Reason,
			ExternalRef: dispatched.ExternalRef,
		}
	}
	var outcome harness.ToolOutcome
	if dispatched.SkipPost {
		outcome = e.pipeline.FinalizeWithoutPost(ctx, exec, dispatched.Result)
	} else {
		outcome = e.pipeline.AfterResult(ctx, exec, dispatched.Result)
	}
	return tools.ExecutionOutcome{
		Kind:    tools.DispatchImmediate,
		Outcome: outcome,
		Pool:    exec.Pool,
	}
}

func (e *Executor) finalizeFailure(ctx context.Context, exec harness.ToolExecution, text string, runPost bool) tools.ExecutionOutcome {
	raw := harness.ToolResult{
		CallID: exec.Call.ID,
		Text:   text,
		Failed: true,
	}
	var outcome harness.ToolOutcome
	if runPost {
		outcome = e.pipeline.AfterResult(ctx, exec, raw)
	} else {
		outcome = e.pipeline.FinalizeWithoutPost(ctx, exec, raw)
	}
	return tools.ExecutionOutcome{
		Kind:    tools.DispatchImmediate,
		Outcome: outcome,
		Pool:    exec.Pool,
	}
}

func resolveExecution(exec harness.ToolExecution) (harness.ToolExecution, bool) {
	if exec.Definition == nil && exec.Step != nil {
		if def, ok := exec.Step.Lookup(exec.Call.Name); ok {
			copyDef := def
			exec.Definition = &copyDef
		}
	}
	if exec.Definition != nil && exec.Pool == "" {
		exec.Pool = exec.Definition.Pool
	}
	if exec.Step != nil && exec.Definition == nil {
		return exec, false
	}
	return exec, true
}

type coreToolExecutor struct {
	executor *Executor
	step     *harness.ToolStep
	threadID harness.ThreadID
}

func (e *Executor) AsCoreToolExecutor(step *harness.ToolStep, threadID harness.ThreadID) harness.ToolExecutor {
	return coreToolExecutor{executor: e, step: step, threadID: threadID}
}

func (c coreToolExecutor) Execute(ctx context.Context, call harness.ToolCall) harness.ToolResult {
	outcome, err := c.executor.Execute(ctx, harness.ToolExecution{
		ThreadID: c.threadID,
		Call:     call,
		Step:     c.step,
	})
	if err != nil {
		return harness.ToolResult{CallID: call.ID, Text: err.Error(), Failed: true}
	}
	if outcome.Kind == tools.DispatchParked {
		return harness.ToolResult{CallID: call.ID, Text: "Tool call is parked pending external completion.", Failed: true}
	}
	return outcome.Outcome.Result
}
