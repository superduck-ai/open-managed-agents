package tools

import (
	"context"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

type ToolSource interface {
	Get(ctx context.Context, name string) (harness.ToolDefinition, bool, error)
	List(ctx context.Context) ([]harness.ToolDefinition, error)
}

type RootRegistry interface {
	Register(def harness.ToolDefinition) error
	Include(source ToolSource) error
	Resolve(ctx context.Context, name string) (harness.ToolDefinition, bool, error)
	ResolveAll(ctx context.Context) ([]harness.ToolDefinition, error)
}

type DispatchKind string

const (
	DispatchImmediate DispatchKind = "immediate"
	DispatchParked    DispatchKind = "parked"
)

type PendingReason string

const (
	PendingApproval   PendingReason = "approval"
	PendingUserChoice PendingReason = "user_choice"
	PendingAsyncPool  PendingReason = "async_pool"
	PendingSubagent   PendingReason = "subagent"
)

type DispatchResult struct {
	Kind        DispatchKind
	Result      harness.ToolResult
	Reason      PendingReason
	ExternalRef string
	SkipPost    bool
}

func ImmediateResult(result harness.ToolResult) DispatchResult {
	return DispatchResult{
		Kind:   DispatchImmediate,
		Result: result,
	}
}

func ImmediateResultSkipPost(result harness.ToolResult) DispatchResult {
	return DispatchResult{
		Kind:     DispatchImmediate,
		Result:   result,
		SkipPost: true,
	}
}

func ParkedResult(reason PendingReason, externalRef string) DispatchResult {
	return DispatchResult{
		Kind:        DispatchParked,
		Reason:      reason,
		ExternalRef: externalRef,
	}
}

type ExecutionOutcome struct {
	Kind        DispatchKind
	Outcome     harness.ToolOutcome
	Pool        harness.ToolPool
	Reason      PendingReason
	ExternalRef string
}

type PoolRunner interface {
	Pool() harness.ToolPool
	Run(ctx context.Context, exec harness.ToolExecution) (DispatchResult, error)
}

type poolRunnerFunc struct {
	pool harness.ToolPool
	run  func(ctx context.Context, exec harness.ToolExecution) (DispatchResult, error)
}

func NewPoolRunner(pool harness.ToolPool, run func(ctx context.Context, exec harness.ToolExecution) (DispatchResult, error)) PoolRunner {
	return poolRunnerFunc{pool: pool, run: run}
}

func (r poolRunnerFunc) Pool() harness.ToolPool {
	return r.pool
}

func (r poolRunnerFunc) Run(ctx context.Context, exec harness.ToolExecution) (DispatchResult, error) {
	return r.run(ctx, exec)
}
