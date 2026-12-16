package cloudharness

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
)

var (
	ErrInvalidExtension = errors.New("invalid harness extension")
	ErrStepRejected     = errors.New("harness step rejected")
)

type StepRejectedError struct {
	Reason string
}

func (e *StepRejectedError) Error() string {
	if e == nil || e.Reason == "" {
		return ErrStepRejected.Error()
	}
	return fmt.Sprintf("%s: %s", ErrStepRejected, e.Reason)
}

func (e *StepRejectedError) Unwrap() error {
	return ErrStepRejected
}

type Extension interface {
	Name() string
	Register(b *ExtensionBuilder) error
}

type InjectedMessage struct {
	ID      string
	Message UserMessage
}

type PromptContextRefreshFunc func(ctx context.Context, current AssembledPrompt) (AssembledPrompt, error)

type PreStepRequest struct {
	ThreadID                 ThreadID
	Provider                 string
	ModelID                  string
	APIBackend               string
	Effort                   string
	ContextWindow            int64
	ReservedCompletionTokens int64
	Tools                    []ToolSchema
	Inputs                   []StepInput
	History                  []Message
	Prompt                   AssembledPrompt
	RefreshContexts          PromptContextRefreshFunc
}

type PreStepDecision struct {
	Reject           bool
	RejectReason     string
	Inputs           []StepInput
	History          []Message
	Prompt           AssembledPrompt
	InjectedMessages []InjectedMessage
}

type PreStepNext func(ctx context.Context, req PreStepRequest) (PreStepDecision, error)

type PreStepMiddleware func(ctx context.Context, req PreStepRequest, next PreStepNext) (PreStepDecision, error)

type PostModelRequest struct {
	ThreadID                 ThreadID
	Provider                 string
	ModelID                  string
	APIBackend               string
	Effort                   string
	ContextWindow            int64
	ReservedCompletionTokens int64
	Tools                    []ToolSchema
	Prompt                   AssembledPrompt
	EstimatedInput           int64
	EstimatedOutput          int64
	Usage                    *Usage
	Assistant                AssistantMessage
	History                  []Message
}

type PostModelDecision struct {
	RequestCompaction   bool
	PreCompactionTokens int64
}

type PostModelNext func(ctx context.Context, req PostModelRequest) (PostModelDecision, error)

type PostModelMiddleware func(ctx context.Context, req PostModelRequest, next PostModelNext) (PostModelDecision, error)

type ModelErrorAction int

const (
	ModelErrorPropagate ModelErrorAction = iota
	ModelErrorRetry
)

type ModelErrorRequest struct {
	RequiresSettlement       bool
	ThreadID                 ThreadID
	Provider                 string
	ModelID                  string
	APIBackend               string
	Effort                   string
	Attempt                  int
	Streamed                 bool
	Error                    error
	ErrorType                string
	ContextWindow            int64
	ReservedCompletionTokens int64
	Tools                    []ToolSchema
	History                  []Message
	Prompt                   AssembledPrompt
}

type ModelErrorDecision struct {
	Action  ModelErrorAction
	History []Message
	Prompt  AssembledPrompt
	Err     error
}

type ModelErrorNext func(ctx context.Context, req ModelErrorRequest) (ModelErrorDecision, error)

type ModelErrorMiddleware func(ctx context.Context, req ModelErrorRequest, next ModelErrorNext) (ModelErrorDecision, error)

type RetryContextRequest struct {
	ThreadID                 ThreadID
	Provider                 string
	ModelID                  string
	APIBackend               string
	Effort                   string
	Attempt                  int
	ContextWindow            int64
	ReservedCompletionTokens int64
	Tools                    []ToolSchema
	Inputs                   []StepInput
	History                  []Message
	Prompt                   AssembledPrompt
	RefreshContexts          PromptContextRefreshFunc
}

type RetryContextDecision struct {
	Prompt           AssembledPrompt
	InjectedMessages []InjectedMessage
}

type RetryContextNext func(ctx context.Context, req RetryContextRequest) (RetryContextDecision, error)

type RetryContextMiddleware func(ctx context.Context, req RetryContextRequest, next RetryContextNext) (RetryContextDecision, error)

type HistoryProjectionInput struct {
	ThreadID   ThreadID
	ModelID    string
	Compaction bool
}

type HistoryProjector func(ctx context.Context, input HistoryProjectionInput, history []Message) ([]Message, error)

type TurnStoppingInput struct {
	ThreadID     ThreadID
	Assistant    AssistantMessage
	FinishReason FinishReason
	History      []Message
	Usage        *Usage
}

type TurnStoppingDecision struct {
	ContinueMessages []InjectedMessage
}

type TurnStoppingHook func(ctx context.Context, input TurnStoppingInput) (TurnStoppingDecision, error)

type middlewareEntry[T any] struct {
	name     string
	priority int
	seq      int
	fn       T
}

func sortMiddlewareEntries[T any](entries []middlewareEntry[T]) []middlewareEntry[T] {
	sorted := slices.Clone(entries)
	slices.SortFunc(sorted, func(left, right middlewareEntry[T]) int {
		if diff := cmp.Compare(left.priority, right.priority); diff != 0 {
			return diff
		}
		return cmp.Compare(left.seq, right.seq)
	})
	return sorted
}

type ExtensionBuilder struct {
	extensions        []string
	prompt            *PromptAssembler
	tools             *ToolRegistry
	preSteps          []middlewareEntry[PreStepMiddleware]
	retryContexts     []middlewareEntry[RetryContextMiddleware]
	historyProjectors []middlewareEntry[HistoryProjector]
	postModels        []middlewareEntry[PostModelMiddleware]
	modelErrors       []middlewareEntry[ModelErrorMiddleware]
	turnStopping      []middlewareEntry[TurnStoppingHook]
	toolPre           []middlewareEntry[PreToolMiddleware]
	toolGuards        []namedToolGuard
	toolAround        []middlewareEntry[ToolExecuteMiddleware]
	toolPost          []middlewareEntry[PostToolMiddleware]
	toolObservers     []namedToolObserver
	errs              []error
}

func NewExtensionBuilder() *ExtensionBuilder {
	return &ExtensionBuilder{
		prompt: NewPromptAssembler(),
		tools:  NewToolRegistry(),
	}
}

func (b *ExtensionBuilder) Use(extensions ...Extension) *ExtensionBuilder {
	for _, ext := range extensions {
		if ext == nil {
			b.errs = append(b.errs, fmt.Errorf("%w: extension is nil", ErrInvalidExtension))
			continue
		}
		name := ext.Name()
		if name == "" {
			b.errs = append(b.errs, fmt.Errorf("%w: extension name is required", ErrInvalidExtension))
			continue
		}
		if slices.Contains(b.extensions, name) {
			b.errs = append(b.errs, fmt.Errorf("%w: duplicate extension %q", ErrInvalidExtension, name))
			continue
		}
		b.extensions = append(b.extensions, name)
		if err := ext.Register(b); err != nil {
			b.errs = append(b.errs, fmt.Errorf("register extension %q: %w", name, err))
		}
	}
	return b
}

func (b *ExtensionBuilder) PromptSection(section PromptSection) *ExtensionBuilder {
	if err := b.prompt.RegisterSection(section); err != nil {
		b.errs = append(b.errs, err)
	}
	return b
}

func (b *ExtensionBuilder) PromptContext(pc PromptContext) *ExtensionBuilder {
	if err := b.prompt.RegisterPromptContext(pc); err != nil {
		b.errs = append(b.errs, err)
	}
	return b
}

func (b *ExtensionBuilder) SuppressOptionalContext(suppress bool) *ExtensionBuilder {
	b.prompt.SetSuppressOptionalContext(suppress)
	return b
}

func (b *ExtensionBuilder) SetToolOrder(order []string) *ExtensionBuilder {
	if err := b.tools.SetToolOrder(order); err != nil {
		b.errs = append(b.errs, err)
	}
	return b
}

func (b *ExtensionBuilder) UsePreStep(name string, priority int, mw PreStepMiddleware) *ExtensionBuilder {
	if name == "" || mw == nil {
		b.errs = append(b.errs, fmt.Errorf("%w: pre-step middleware %q requires a name and handler", ErrInvalidExtension, name))
		return b
	}
	b.preSteps = append(b.preSteps, middlewareEntry[PreStepMiddleware]{name: name, priority: priority, seq: len(b.preSteps), fn: mw})
	return b
}

func (b *ExtensionBuilder) UseRetryContext(name string, priority int, mw RetryContextMiddleware) *ExtensionBuilder {
	if name == "" || mw == nil {
		b.errs = append(b.errs, fmt.Errorf("%w: retry-context middleware %q requires a name and handler", ErrInvalidExtension, name))
		return b
	}
	b.retryContexts = append(b.retryContexts, middlewareEntry[RetryContextMiddleware]{name: name, priority: priority, seq: len(b.retryContexts), fn: mw})
	return b
}

func (b *ExtensionBuilder) UseHistoryProjector(name string, priority int, projector HistoryProjector) *ExtensionBuilder {
	if name == "" || projector == nil {
		b.errs = append(b.errs, fmt.Errorf("%w: history projector %q requires a name and handler", ErrInvalidExtension, name))
		return b
	}
	b.historyProjectors = append(b.historyProjectors, middlewareEntry[HistoryProjector]{name: name, priority: priority, seq: len(b.historyProjectors), fn: projector})
	return b
}

func (b *ExtensionBuilder) UseTurnStopping(name string, priority int, hook TurnStoppingHook) *ExtensionBuilder {
	if name == "" || hook == nil {
		b.errs = append(b.errs, fmt.Errorf("%w: turn-stopping hook %q requires a name and handler", ErrInvalidExtension, name))
		return b
	}
	b.turnStopping = append(b.turnStopping, middlewareEntry[TurnStoppingHook]{name: name, priority: priority, seq: len(b.turnStopping), fn: hook})
	return b
}

func (b *ExtensionBuilder) UsePostModel(name string, priority int, mw PostModelMiddleware) *ExtensionBuilder {
	if name == "" || mw == nil {
		b.errs = append(b.errs, fmt.Errorf("%w: post-model middleware %q requires a name and handler", ErrInvalidExtension, name))
		return b
	}
	b.postModels = append(b.postModels, middlewareEntry[PostModelMiddleware]{name: name, priority: priority, seq: len(b.postModels), fn: mw})
	return b
}

func (b *ExtensionBuilder) UseModelError(name string, priority int, mw ModelErrorMiddleware) *ExtensionBuilder {
	if name == "" || mw == nil {
		b.errs = append(b.errs, fmt.Errorf("%w: model-error middleware %q requires a name and handler", ErrInvalidExtension, name))
		return b
	}
	b.modelErrors = append(b.modelErrors, middlewareEntry[ModelErrorMiddleware]{name: name, priority: priority, seq: len(b.modelErrors), fn: mw})
	return b
}

func (b *ExtensionBuilder) Tool(def ToolDefinition) *ExtensionBuilder {
	if err := b.tools.Register(def); err != nil {
		b.errs = append(b.errs, err)
	}
	return b
}

func (b *ExtensionBuilder) UseToolPre(name string, priority int, mw PreToolMiddleware) *ExtensionBuilder {
	if name == "" || mw == nil {
		b.errs = append(b.errs, fmt.Errorf("%w: tool pre-execute middleware %q requires a name and handler", ErrInvalidExtension, name))
		return b
	}
	b.toolPre = append(b.toolPre, middlewareEntry[PreToolMiddleware]{name: name, priority: priority, seq: len(b.toolPre), fn: mw})
	return b
}

func (b *ExtensionBuilder) UseToolGuard(name string, guard ToolGuard) *ExtensionBuilder {
	if name == "" || guard == nil {
		b.errs = append(b.errs, fmt.Errorf("%w: tool guard %q requires a name and handler", ErrInvalidExtension, name))
		return b
	}
	b.toolGuards = append(b.toolGuards, namedToolGuard{name: name, guard: guard})
	return b
}

func (b *ExtensionBuilder) UseToolExecute(name string, priority int, mw ToolExecuteMiddleware) *ExtensionBuilder {
	if name == "" || mw == nil {
		b.errs = append(b.errs, fmt.Errorf("%w: tool execute middleware %q requires a name and handler", ErrInvalidExtension, name))
		return b
	}
	b.toolAround = append(b.toolAround, middlewareEntry[ToolExecuteMiddleware]{name: name, priority: priority, seq: len(b.toolAround), fn: mw})
	return b
}

func (b *ExtensionBuilder) UseToolPost(name string, priority int, mw PostToolMiddleware) *ExtensionBuilder {
	if name == "" || mw == nil {
		b.errs = append(b.errs, fmt.Errorf("%w: tool post-execute middleware %q requires a name and handler", ErrInvalidExtension, name))
		return b
	}
	b.toolPost = append(b.toolPost, middlewareEntry[PostToolMiddleware]{name: name, priority: priority, seq: len(b.toolPost), fn: mw})
	return b
}

func (b *ExtensionBuilder) OnToolResult(name string, observer ToolResultObserver) *ExtensionBuilder {
	if name == "" || observer == nil {
		b.errs = append(b.errs, fmt.Errorf("%w: tool result observer %q requires a name and handler", ErrInvalidExtension, name))
		return b
	}
	b.toolObservers = append(b.toolObservers, namedToolObserver{name: name, observer: observer})
	return b
}

type StepPipeline struct {
	extensions        []string
	prompt            *PromptAssembler
	tools             *ToolRegistry
	toolPipeline      *ToolPipeline
	preSteps          []middlewareEntry[PreStepMiddleware]
	retryContexts     []middlewareEntry[RetryContextMiddleware]
	historyProjectors []middlewareEntry[HistoryProjector]
	postModels        []middlewareEntry[PostModelMiddleware]
	modelErrors       []middlewareEntry[ModelErrorMiddleware]
	turnStopping      []middlewareEntry[TurnStoppingHook]
}

func (b *ExtensionBuilder) Build() (*StepPipeline, error) {
	if len(b.errs) > 0 {
		return nil, errors.Join(b.errs...)
	}
	return &StepPipeline{
		extensions: slices.Clone(b.extensions),
		prompt:     b.prompt.Clone(),
		tools:      b.tools.Derive(),
		toolPipeline: &ToolPipeline{
			pre:       sortMiddlewareEntries(b.toolPre),
			guards:    slices.Clone(b.toolGuards),
			around:    sortMiddlewareEntries(b.toolAround),
			post:      sortMiddlewareEntries(b.toolPost),
			observers: slices.Clone(b.toolObservers),
		},
		preSteps:          sortMiddlewareEntries(b.preSteps),
		retryContexts:     sortMiddlewareEntries(b.retryContexts),
		historyProjectors: sortMiddlewareEntries(b.historyProjectors),
		postModels:        sortMiddlewareEntries(b.postModels),
		modelErrors:       sortMiddlewareEntries(b.modelErrors),
		turnStopping:      sortMiddlewareEntries(b.turnStopping),
	}, nil
}

func (p *StepPipeline) Tools() *ToolRegistry {
	if p == nil || p.tools == nil {
		return NewToolRegistry()
	}
	return p.tools.Derive()
}

func (p *StepPipeline) ToolPipeline() *ToolPipeline {
	if p == nil || p.toolPipeline == nil {
		return &ToolPipeline{}
	}
	return p.toolPipeline
}

func (p *StepPipeline) ExtensionNames() []string {
	if p == nil {
		return nil
	}
	return slices.Clone(p.extensions)
}

func (p *StepPipeline) AssemblePrompt(ctx context.Context, input PromptAssembleInput) (AssembledPrompt, error) {
	if p == nil || p.prompt == nil {
		return AssembledPrompt{}, nil
	}
	return p.prompt.Assemble(ctx, input)
}

func (p *StepPipeline) RefreshPromptContexts(ctx context.Context, current AssembledPrompt, input PromptAssembleInput) (AssembledPrompt, error) {
	if p == nil || p.prompt == nil {
		return current, nil
	}
	return p.prompt.RefreshContexts(ctx, current, input)
}

func (p *StepPipeline) enforcePromptInvariants(assembled AssembledPrompt, baseline AssembledPrompt, suppressOptional bool) AssembledPrompt {
	if p == nil || p.prompt == nil {
		return (&PromptAssembler{}).EnforceInvariants(assembled, baseline, suppressOptional)
	}
	return p.prompt.EnforceInvariants(assembled, baseline, suppressOptional)
}

func (p *StepPipeline) RunPreStep(ctx context.Context, req PreStepRequest) (PreStepDecision, error) {
	next := func(_ context.Context, current PreStepRequest) (PreStepDecision, error) {
		return PreStepDecision{
			Inputs:  current.Inputs,
			History: current.History,
			Prompt:  current.Prompt,
		}, nil
	}
	if p == nil {
		return next(ctx, req)
	}
	for i := len(p.preSteps) - 1; i >= 0; i-- {
		entry := p.preSteps[i]
		downstream := next
		next = func(stepCtx context.Context, current PreStepRequest) (PreStepDecision, error) {
			return entry.fn(stepCtx, current, downstream)
		}
	}
	return next(ctx, req)
}

func (p *StepPipeline) RunRetryContext(ctx context.Context, req RetryContextRequest) (RetryContextDecision, error) {
	next := func(_ context.Context, current RetryContextRequest) (RetryContextDecision, error) {
		return RetryContextDecision{
			Prompt: current.Prompt,
		}, nil
	}
	if p == nil {
		return next(ctx, req)
	}
	for i := len(p.retryContexts) - 1; i >= 0; i-- {
		entry := p.retryContexts[i]
		downstream := next
		next = func(stepCtx context.Context, current RetryContextRequest) (RetryContextDecision, error) {
			return entry.fn(stepCtx, current, downstream)
		}
	}
	return next(ctx, req)
}

func (p *StepPipeline) RunPostModel(ctx context.Context, req PostModelRequest) (PostModelDecision, error) {
	next := func(_ context.Context, _ PostModelRequest) (PostModelDecision, error) {
		return PostModelDecision{}, nil
	}
	if p == nil {
		return next(ctx, req)
	}
	for i := len(p.postModels) - 1; i >= 0; i-- {
		entry := p.postModels[i]
		downstream := next
		next = func(stepCtx context.Context, current PostModelRequest) (PostModelDecision, error) {
			return entry.fn(stepCtx, current, downstream)
		}
	}
	return next(ctx, req)
}

func (p *StepPipeline) ProjectHistory(ctx context.Context, input HistoryProjectionInput, history []Message) ([]Message, error) {
	projected := slices.Clone(history)
	if p == nil || len(p.historyProjectors) == 0 {
		return projected, nil
	}
	var err error
	for _, entry := range p.historyProjectors {
		projected, err = entry.fn(ctx, input, projected)
		if err != nil {
			return nil, fmt.Errorf("project history %q: %w", entry.name, err)
		}
	}
	return projected, nil
}

func (p *StepPipeline) CheckTurnStopping(ctx context.Context, input TurnStoppingInput) (TurnStoppingDecision, error) {
	if p == nil || len(p.turnStopping) == 0 {
		return TurnStoppingDecision{}, nil
	}
	var merged TurnStoppingDecision
	for _, entry := range p.turnStopping {
		decision, err := entry.fn(ctx, input)
		if err != nil {
			return TurnStoppingDecision{}, fmt.Errorf("turn-stopping hook %q: %w", entry.name, err)
		}
		if len(decision.ContinueMessages) > 0 {
			merged.ContinueMessages = append(merged.ContinueMessages, decision.ContinueMessages...)
		}
	}
	return merged, nil
}

func (p *StepPipeline) RunModelError(ctx context.Context, req ModelErrorRequest) (ModelErrorDecision, error) {
	next := func(_ context.Context, current ModelErrorRequest) (ModelErrorDecision, error) {
		return ModelErrorDecision{
			Action:  ModelErrorPropagate,
			History: current.History,
			Prompt:  current.Prompt,
			Err:     current.Error,
		}, nil
	}
	if p == nil {
		return next(ctx, req)
	}
	for i := len(p.modelErrors) - 1; i >= 0; i-- {
		entry := p.modelErrors[i]
		downstream := next
		next = func(stepCtx context.Context, current ModelErrorRequest) (ModelErrorDecision, error) {
			return entry.fn(stepCtx, current, downstream)
		}
	}
	return next(ctx, req)
}
