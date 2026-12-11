package tools

import (
	"context"
	"encoding/json"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

type PipelineConfig struct {
	Pre              []harness.NamedToolPreMiddleware
	Guards           []harness.NamedToolGuard
	Around           []harness.NamedToolExecuteMiddleware
	Post             []harness.NamedToolPostMiddleware
	Observers        []harness.NamedToolObserver
	ValidateJSONArgs bool
}

type Pipeline struct {
	core             *harness.ToolPipeline
	validateJSONArgs bool
}

func NewPipeline(cfg PipelineConfig) (*Pipeline, error) {
	core, err := harness.NewToolPipeline(harness.ToolPipelineConfig{
		Pre:       cfg.Pre,
		Guards:    cfg.Guards,
		Around:    cfg.Around,
		Post:      cfg.Post,
		Observers: cfg.Observers,
	})
	if err != nil {
		return nil, WrapError(ErrCodeInvalidComposition, err.Error(), err)
	}
	return &Pipeline{
		core:             core,
		validateJSONArgs: cfg.ValidateJSONArgs,
	}, nil
}

func FromCore(core *harness.ToolPipeline, validateJSONArgs bool) *Pipeline {
	if core == nil {
		core = &harness.ToolPipeline{}
	}
	return &Pipeline{
		core:             core,
		validateJSONArgs: validateJSONArgs,
	}
}

func (p *Pipeline) Core() *harness.ToolPipeline {
	if p == nil || p.core == nil {
		return &harness.ToolPipeline{}
	}
	return p.core
}

func (p *Pipeline) ValidateJSONArgsEnabled() bool {
	return p != nil && p.validateJSONArgs
}

func ValidateArguments(raw string) error {
	if raw == "" {
		return nil
	}
	if !json.Valid([]byte(raw)) {
		return NewError(ErrCodeInvalidArguments, "tool arguments must be valid JSON")
	}
	return nil
}

func (p *Pipeline) BeforeDispatch(ctx context.Context, exec harness.ToolExecution) (harness.PreToolDecision, error) {
	return p.Core().BeforeDispatch(ctx, exec)
}

func (p *Pipeline) CheckGuards(ctx context.Context, exec harness.ToolExecution) *harness.ToolGuardDenial {
	return p.Core().CheckGuards(ctx, exec)
}

func (p *Pipeline) RunAround(ctx context.Context, exec harness.ToolExecution, fn harness.ToolExecuteFunc) (harness.ToolResult, error) {
	return p.Core().RunAround(ctx, exec, fn)
}

func (p *Pipeline) AfterResult(ctx context.Context, exec harness.ToolExecution, raw harness.ToolResult) harness.ToolOutcome {
	return p.Core().AfterResult(ctx, exec, raw)
}

func (p *Pipeline) FinalizeWithoutPost(ctx context.Context, exec harness.ToolExecution, result harness.ToolResult) harness.ToolOutcome {
	return p.Core().FinalizeWithoutPost(ctx, exec, result)
}
