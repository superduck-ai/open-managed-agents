package cloudharness

import (
	"context"
	"fmt"
	"slices"
)

type ToolExecution struct {
	ThreadID   ThreadID
	Call       ToolCall
	Pool       ToolPool
	Definition *ToolDefinition
	Step       *ToolStep
}

type PreToolDecisionKind uint8

const (
	PreToolAllow PreToolDecisionKind = iota
	PreToolDeny
	PreToolAsk
	PreToolCancel
)

type PreToolDecision struct {
	Kind   PreToolDecisionKind
	Reason string
	Code   string
}

type ToolGuardDenial struct {
	Reason string
	Code   string
}

type ToolGuard func(ctx context.Context, exec ToolExecution) *ToolGuardDenial

type PreToolNext func(ctx context.Context, exec ToolExecution) (PreToolDecision, error)

type PreToolMiddleware func(ctx context.Context, exec ToolExecution, next PreToolNext) (PreToolDecision, error)

type ToolExecuteNext func(ctx context.Context, exec ToolExecution) (ToolResult, error)

type ToolExecuteMiddleware func(ctx context.Context, exec ToolExecution, next ToolExecuteNext) (ToolResult, error)

type PostToolDecisionKind uint8

const (
	PostToolAccept PostToolDecisionKind = iota
	PostToolBlock
)

type PostToolDecision struct {
	Kind               PostToolDecisionKind
	Result             ToolResult
	AdditionalContexts []UserMessage
}

type PostToolNext func(ctx context.Context, exec ToolExecution, result ToolResult) (PostToolDecision, error)

type PostToolMiddleware func(ctx context.Context, exec ToolExecution, result ToolResult, next PostToolNext) (PostToolDecision, error)

type ToolResultObserver func(ctx context.Context, exec ToolExecution, result ToolResult)

type ToolOutcome struct {
	Result             ToolResult
	AdditionalContexts []UserMessage
}

type namedToolGuard struct {
	name  string
	guard ToolGuard
}

type namedToolObserver struct {
	name     string
	observer ToolResultObserver
}

type NamedToolPreMiddleware struct {
	Name       string
	Priority   int
	Middleware PreToolMiddleware
}

type NamedToolGuard struct {
	Name  string
	Guard ToolGuard
}

type NamedToolExecuteMiddleware struct {
	Name       string
	Priority   int
	Middleware ToolExecuteMiddleware
}

type NamedToolPostMiddleware struct {
	Name       string
	Priority   int
	Middleware PostToolMiddleware
}

type NamedToolObserver struct {
	Name     string
	Observer ToolResultObserver
}

type ToolPipelineConfig struct {
	Pre       []NamedToolPreMiddleware
	Guards    []NamedToolGuard
	Around    []NamedToolExecuteMiddleware
	Post      []NamedToolPostMiddleware
	Observers []NamedToolObserver
}

type ToolPipeline struct {
	pre       []middlewareEntry[PreToolMiddleware]
	guards    []namedToolGuard
	around    []middlewareEntry[ToolExecuteMiddleware]
	post      []middlewareEntry[PostToolMiddleware]
	observers []namedToolObserver
}

func NewToolPipeline(cfg ToolPipelineConfig) (*ToolPipeline, error) {
	pre := make([]middlewareEntry[PreToolMiddleware], 0, len(cfg.Pre))
	for i, item := range cfg.Pre {
		if item.Name == "" || item.Middleware == nil {
			return nil, fmt.Errorf("%w: tool pre-execute middleware %q requires a name and handler", ErrInvalidExtension, item.Name)
		}
		pre = append(pre, middlewareEntry[PreToolMiddleware]{name: item.Name, priority: item.Priority, seq: i, fn: item.Middleware})
	}
	guards := make([]namedToolGuard, 0, len(cfg.Guards))
	for _, item := range cfg.Guards {
		if item.Name == "" || item.Guard == nil {
			return nil, fmt.Errorf("%w: tool guard %q requires a name and handler", ErrInvalidExtension, item.Name)
		}
		guards = append(guards, namedToolGuard{name: item.Name, guard: item.Guard})
	}
	around := make([]middlewareEntry[ToolExecuteMiddleware], 0, len(cfg.Around))
	for i, item := range cfg.Around {
		if item.Name == "" || item.Middleware == nil {
			return nil, fmt.Errorf("%w: tool execute middleware %q requires a name and handler", ErrInvalidExtension, item.Name)
		}
		around = append(around, middlewareEntry[ToolExecuteMiddleware]{name: item.Name, priority: item.Priority, seq: i, fn: item.Middleware})
	}
	post := make([]middlewareEntry[PostToolMiddleware], 0, len(cfg.Post))
	for i, item := range cfg.Post {
		if item.Name == "" || item.Middleware == nil {
			return nil, fmt.Errorf("%w: tool post-execute middleware %q requires a name and handler", ErrInvalidExtension, item.Name)
		}
		post = append(post, middlewareEntry[PostToolMiddleware]{name: item.Name, priority: item.Priority, seq: i, fn: item.Middleware})
	}
	observers := make([]namedToolObserver, 0, len(cfg.Observers))
	for _, item := range cfg.Observers {
		if item.Name == "" || item.Observer == nil {
			return nil, fmt.Errorf("%w: tool result observer %q requires a name and handler", ErrInvalidExtension, item.Name)
		}
		observers = append(observers, namedToolObserver{name: item.Name, observer: item.Observer})
	}
	return &ToolPipeline{
		pre:       sortMiddlewareEntries(pre),
		guards:    guards,
		around:    sortMiddlewareEntries(around),
		post:      sortMiddlewareEntries(post),
		observers: observers,
	}, nil
}

func (p *ToolPipeline) resolveExecution(exec ToolExecution) (ToolExecution, bool) {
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

func (p *ToolPipeline) CheckGuards(ctx context.Context, exec ToolExecution) *ToolGuardDenial {
	if p == nil {
		return nil
	}
	for _, entry := range p.guards {
		if denial := entry.guard(ctx, exec); denial != nil {
			out := *denial
			if out.Reason == "" {
				out.Reason = fmt.Sprintf("tool %q denied by guard %q", exec.Call.Name, entry.name)
			}
			if out.Code == "" {
				out.Code = "GUARD_DENIED"
			}
			return &out
		}
	}
	return nil
}

func (p *ToolPipeline) BeforeDispatch(ctx context.Context, exec ToolExecution) (PreToolDecision, error) {
	resolved, ok := p.resolveExecution(exec)
	if !ok {
		return PreToolDecision{
			Kind:   PreToolDeny,
			Code:   "UNKNOWN_TOOL",
			Reason: fmt.Sprintf("%s %q", ErrUnknownTool, exec.Call.Name),
		}, nil
	}
	next := func(_ context.Context, _ ToolExecution) (PreToolDecision, error) {
		return PreToolDecision{Kind: PreToolAllow}, nil
	}
	if p != nil {
		for i := len(p.pre) - 1; i >= 0; i-- {
			entry := p.pre[i]
			downstream := next
			next = func(stepCtx context.Context, current ToolExecution) (PreToolDecision, error) {
				return entry.fn(stepCtx, current, downstream)
			}
		}
	}
	decision, err := next(ctx, resolved)
	if err != nil {
		return PreToolDecision{}, err
	}
	if decision.Kind == PreToolAllow {
		if denial := p.CheckGuards(ctx, resolved); denial != nil {
			return PreToolDecision{
				Kind:   PreToolDeny,
				Code:   denial.Code,
				Reason: denial.Reason,
			}, nil
		}
	}
	return decision, nil
}

func (p *ToolPipeline) AfterResult(ctx context.Context, exec ToolExecution, raw ToolResult) ToolOutcome {
	resolved, _ := p.resolveExecution(exec)
	result := normalizeToolResult(resolved, raw)
	if resolved.Definition != nil && resolved.Definition.ProjectContent != nil {
		result = normalizeToolResult(resolved, resolved.Definition.ProjectContent(resolved, result))
	}
	var additionalContexts []UserMessage
	postDecision, postErr := p.runPost(ctx, resolved, result)
	if postErr != nil {
		result = ToolResult{
			CallID: resolved.Call.ID,
			Text:   postErr.Error(),
			Failed: true,
		}
	} else {
		result = normalizeToolResult(resolved, postDecision.Result)
		if postDecision.Kind == PostToolBlock {
			result.Failed = true
		}
		additionalContexts = slices.Clone(postDecision.AdditionalContexts)
	}
	if resolved.Definition != nil && resolved.Definition.FinalizeContent != nil {
		result = normalizeToolResult(resolved, resolved.Definition.FinalizeContent(resolved, result))
	}
	p.notifyObservers(ctx, resolved, result)
	return ToolOutcome{
		Result:             result,
		AdditionalContexts: additionalContexts,
	}
}

func (p *ToolPipeline) Execute(ctx context.Context, exec ToolExecution) ToolOutcome {
	resolved, ok := p.resolveExecution(exec)
	if !ok {
		return p.finalizeWithoutPost(ctx, resolved, ToolResult{
			CallID: resolved.Call.ID,
			Text:   fmt.Sprintf("%s %q", ErrUnknownTool, resolved.Call.Name),
			Failed: true,
		})
	}
	decision, err := p.BeforeDispatch(ctx, resolved)
	if err != nil {
		return p.finalizeWithoutPost(ctx, resolved, ToolResult{
			CallID: resolved.Call.ID,
			Text:   err.Error(),
			Failed: true,
		})
	}
	switch decision.Kind {
	case PreToolDeny:
		reason := decision.Reason
		if reason == "" {
			reason = "Tool call denied by policy."
		}
		return p.AfterResult(ctx, resolved, ToolResult{CallID: resolved.Call.ID, Text: reason, Failed: true})
	case PreToolCancel:
		reason := decision.Reason
		if reason == "" {
			reason = "Tool call cancelled."
		}
		return p.finalizeWithoutPost(ctx, resolved, ToolResult{CallID: resolved.Call.ID, Text: reason, Failed: true})
	case PreToolAsk:
		reason := decision.Reason
		if reason == "" {
			reason = "Tool call requires approval."
		}
		return p.AfterResult(ctx, resolved, ToolResult{CallID: resolved.Call.ID, Text: reason, Failed: true})
	}
	if resolved.Definition == nil || resolved.Definition.Execute == nil {
		return p.finalizeWithoutPost(ctx, resolved, ToolResult{
			CallID: resolved.Call.ID,
			Text:   fmt.Sprintf("tool %q has no inline executor", resolved.Call.Name),
			Failed: true,
		})
	}
	raw, execErr := p.runAround(ctx, resolved)
	if execErr != nil {
		raw = ToolResult{
			CallID: resolved.Call.ID,
			Text:   execErr.Error(),
			Failed: true,
		}
	}
	return p.AfterResult(ctx, resolved, raw)
}

func (p *ToolPipeline) RunAround(ctx context.Context, exec ToolExecution, fn ToolExecuteFunc) (ToolResult, error) {
	resolved, ok := p.resolveExecution(exec)
	if !ok {
		return ToolResult{
			CallID: resolved.Call.ID,
			Text:   fmt.Sprintf("%s %q", ErrUnknownTool, resolved.Call.Name),
			Failed: true,
		}, nil
	}
	next := func(runCtx context.Context, current ToolExecution) (ToolResult, error) {
		return executeToolSafely(runCtx, current, fn)
	}
	if p != nil {
		for i := len(p.around) - 1; i >= 0; i-- {
			entry := p.around[i]
			downstream := next
			next = func(stepCtx context.Context, current ToolExecution) (ToolResult, error) {
				return entry.fn(stepCtx, current, downstream)
			}
		}
	}
	return next(ctx, resolved)
}

func (p *ToolPipeline) runAround(ctx context.Context, exec ToolExecution) (ToolResult, error) {
	return p.RunAround(ctx, exec, nil)
}

func executeToolSafely(ctx context.Context, exec ToolExecution, fn ToolExecuteFunc) (result ToolResult, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			result = ToolResult{
				CallID: exec.Call.ID,
				Text:   fmt.Sprintf("tool %q panicked: %v", exec.Call.Name, recovered),
				Failed: true,
			}
			err = nil
		}
	}()
	if fn == nil {
		if exec.Definition == nil || exec.Definition.Execute == nil {
			return ToolResult{
				CallID: exec.Call.ID,
				Text:   fmt.Sprintf("tool %q has no inline executor", exec.Call.Name),
				Failed: true,
			}, nil
		}
		fn = exec.Definition.Execute
	}
	return fn(ctx, exec)
}

func (p *ToolPipeline) runPost(ctx context.Context, exec ToolExecution, result ToolResult) (PostToolDecision, error) {
	next := func(_ context.Context, _ ToolExecution, current ToolResult) (PostToolDecision, error) {
		return PostToolDecision{
			Kind:   PostToolAccept,
			Result: current,
		}, nil
	}
	if p != nil {
		for i := len(p.post) - 1; i >= 0; i-- {
			entry := p.post[i]
			downstream := next
			next = func(stepCtx context.Context, currentExec ToolExecution, currentResult ToolResult) (PostToolDecision, error) {
				return entry.fn(stepCtx, currentExec, currentResult, downstream)
			}
		}
	}
	return next(ctx, exec, result)
}

func (p *ToolPipeline) FinalizeWithoutPost(ctx context.Context, exec ToolExecution, result ToolResult) ToolOutcome {
	resolved, _ := p.resolveExecution(exec)
	return p.finalizeWithoutPost(ctx, resolved, result)
}

func (p *ToolPipeline) finalizeWithoutPost(ctx context.Context, exec ToolExecution, result ToolResult) ToolOutcome {
	result = normalizeToolResult(exec, result)
	if exec.Definition != nil && exec.Definition.FinalizeContent != nil {
		result = normalizeToolResult(exec, exec.Definition.FinalizeContent(exec, result))
	}
	p.notifyObservers(ctx, exec, result)
	return ToolOutcome{Result: result}
}

func (p *ToolPipeline) notifyObservers(ctx context.Context, exec ToolExecution, result ToolResult) {
	if p == nil {
		return
	}
	for _, entry := range p.observers {
		entry.observer(ctx, exec, result)
	}
}

func normalizeToolResult(exec ToolExecution, result ToolResult) ToolResult {
	if result.CallID == "" {
		result.CallID = exec.Call.ID
	}
	return result
}
