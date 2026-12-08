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

type Extension interface {
	Name() string
	Register(b *ExtensionBuilder) error
}

type InjectedMessage struct {
	ID      string
	Message UserMessage
}

type PreStepRequest struct {
	ThreadID ThreadID
	Inputs   []StepInput
	History  []Message
	Prompt   AssembledPrompt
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
	ThreadID        ThreadID
	ContextWindow   int64
	EstimatedInput  int64
	EstimatedOutput int64
	Usage           *Usage
	Assistant       AssistantMessage
	History         []Message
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
	ThreadID      ThreadID
	Attempt       int
	Streamed      bool
	Error         error
	ErrorType     string
	ContextWindow int64
	History       []Message
	Prompt        AssembledPrompt
}

type ModelErrorDecision struct {
	Action  ModelErrorAction
	History []Message
	Prompt  AssembledPrompt
	Err     error
}

type ModelErrorNext func(ctx context.Context, req ModelErrorRequest) (ModelErrorDecision, error)

type ModelErrorMiddleware func(ctx context.Context, req ModelErrorRequest, next ModelErrorNext) (ModelErrorDecision, error)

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
	extensions  []string
	prompt      *PromptAssembler
	preSteps    []middlewareEntry[PreStepMiddleware]
	postModels  []middlewareEntry[PostModelMiddleware]
	modelErrors []middlewareEntry[ModelErrorMiddleware]
	errs        []error
}

func NewExtensionBuilder() *ExtensionBuilder {
	return &ExtensionBuilder{
		prompt: NewPromptAssembler(),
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

func (b *ExtensionBuilder) DynamicContext(dc DynamicContext) *ExtensionBuilder {
	if err := b.prompt.RegisterDynamicContext(dc); err != nil {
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

type StepPipeline struct {
	extensions  []string
	prompt      *PromptAssembler
	preSteps    []middlewareEntry[PreStepMiddleware]
	postModels  []middlewareEntry[PostModelMiddleware]
	modelErrors []middlewareEntry[ModelErrorMiddleware]
}

func (b *ExtensionBuilder) Build() (*StepPipeline, error) {
	if len(b.errs) > 0 {
		return nil, errors.Join(b.errs...)
	}
	return &StepPipeline{
		extensions:  slices.Clone(b.extensions),
		prompt:      b.prompt.Clone(),
		preSteps:    sortMiddlewareEntries(b.preSteps),
		postModels:  sortMiddlewareEntries(b.postModels),
		modelErrors: sortMiddlewareEntries(b.modelErrors),
	}, nil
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
