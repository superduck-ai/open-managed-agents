package promptctx

import (
	"context"
	"fmt"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

const (
	BasePromptExtensionName  = "base-prompt"
	TimeContextExtensionName = "time-reminder"

	BasePromptSectionName   = "system:base"
	TimeContextName         = "context:time"
	BasePromptSectionOrder  = 100
	TimeContextDefaultOrder = 100
)

type PreStepInjector func(ctx context.Context, req harness.PreStepRequest) ([]harness.InjectedMessage, error)

type basePromptExtension struct {
	render harness.PromptRenderFunc
}

func NewBasePromptExtension(render harness.PromptRenderFunc) harness.Extension {
	return basePromptExtension{render: render}
}

func (basePromptExtension) Name() string {
	return BasePromptExtensionName
}

func (e basePromptExtension) Register(b *harness.ExtensionBuilder) error {
	b.PromptSection(harness.PromptSection{
		Name:   BasePromptSectionName,
		Order:  BasePromptSectionOrder,
		Render: e.render,
	})
	return nil
}

type timeContextExtension struct {
	now    func() time.Time
	format func(time.Time) (string, error)
}

func NewTimeContextExtension(now func() time.Time, format func(time.Time) (string, error)) harness.Extension {
	return timeContextExtension{now: now, format: format}
}

func (timeContextExtension) Name() string {
	return TimeContextExtensionName
}

func (e timeContextExtension) Register(b *harness.ExtensionBuilder) error {
	clock := e.now
	if clock == nil {
		clock = time.Now
	}
	formatter := e.format
	if formatter == nil {
		formatter = func(ts time.Time) (string, error) {
			return ts.UTC().Format(time.RFC3339), nil
		}
	}
	b.PromptContext(harness.PromptContext{
		Name:     TimeContextName,
		Order:    TimeContextDefaultOrder,
		Required: false,
		Render: func(context.Context, harness.PromptAssembleInput) (string, error) {
			return formatter(clock())
		},
	})
	return nil
}

type preStepInjectorExtension struct {
	name     string
	priority int
	inject   PreStepInjector
}

func NewPreStepInjectorExtension(name string, priority int, inject PreStepInjector) harness.Extension {
	return preStepInjectorExtension{
		name:     name,
		priority: priority,
		inject:   inject,
	}
}

func (e preStepInjectorExtension) Name() string {
	return e.name
}

func (e preStepInjectorExtension) Register(b *harness.ExtensionBuilder) error {
	if e.inject == nil {
		return fmt.Errorf("%w: pre-step injector %q requires a handler", harness.ErrInvalidExtension, e.name)
	}
	b.UsePreStep(e.name, e.priority, func(ctx context.Context, req harness.PreStepRequest, next harness.PreStepNext) (harness.PreStepDecision, error) {
		injected, err := e.inject(ctx, req)
		if err != nil {
			return harness.PreStepDecision{}, err
		}
		decision, err := next(ctx, req)
		if err != nil || decision.Reject {
			return decision, err
		}
		if len(injected) > 0 {
			decision.InjectedMessages = append(injected, decision.InjectedMessages...)
		}
		return decision, nil
	})
	return nil
}

type historyProjectorExtension struct {
	name      string
	priority  int
	projector harness.HistoryProjector
}

func NewHistoryProjectorExtension(name string, priority int, projector harness.HistoryProjector) harness.Extension {
	return historyProjectorExtension{
		name:      name,
		priority:  priority,
		projector: projector,
	}
}

func (e historyProjectorExtension) Name() string {
	return e.name
}

func (e historyProjectorExtension) Register(b *harness.ExtensionBuilder) error {
	if e.projector == nil {
		return fmt.Errorf("%w: history projector %q requires a handler", harness.ErrInvalidExtension, e.name)
	}
	b.UseHistoryProjector(e.name, e.priority, e.projector)
	return nil
}
