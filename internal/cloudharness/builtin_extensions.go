package cloudharness

import (
	"context"
	"fmt"
	"time"
)

const (
	BasePromptExtensionName  = "base-prompt"
	TimeContextExtensionName = "time-reminder"

	BasePromptSectionName   = "system:base"
	TimeContextName         = "context:time"
	BasePromptSectionOrder  = 100
	TimeContextDefaultOrder = 100
)

type PreStepInjector func(ctx context.Context, req PreStepRequest) ([]InjectedMessage, error)

type basePromptExtension struct {
	render PromptRenderFunc
}

func NewBasePromptExtension(render PromptRenderFunc) Extension {
	return basePromptExtension{render: render}
}

func (basePromptExtension) Name() string {
	return BasePromptExtensionName
}

func (e basePromptExtension) Register(b *ExtensionBuilder) error {
	b.PromptSection(PromptSection{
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

func NewTimeContextExtension(now func() time.Time, format func(time.Time) (string, error)) Extension {
	return timeContextExtension{now: now, format: format}
}

func (timeContextExtension) Name() string {
	return TimeContextExtensionName
}

func (e timeContextExtension) Register(b *ExtensionBuilder) error {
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
	b.DynamicContext(DynamicContext{
		Name:     TimeContextName,
		Order:    TimeContextDefaultOrder,
		Required: false,
		Render: func(context.Context, PromptAssembleInput) (string, error) {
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

func NewPreStepInjectorExtension(name string, priority int, inject PreStepInjector) Extension {
	return preStepInjectorExtension{
		name:     name,
		priority: priority,
		inject:   inject,
	}
}

func (e preStepInjectorExtension) Name() string {
	return e.name
}

func (e preStepInjectorExtension) Register(b *ExtensionBuilder) error {
	if e.inject == nil {
		return fmt.Errorf("%w: pre-step injector %q requires a handler", ErrInvalidExtension, e.name)
	}
	b.UsePreStep(e.name, e.priority, func(ctx context.Context, req PreStepRequest, next PreStepNext) (PreStepDecision, error) {
		injected, err := e.inject(ctx, req)
		if err != nil {
			return PreStepDecision{}, err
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
