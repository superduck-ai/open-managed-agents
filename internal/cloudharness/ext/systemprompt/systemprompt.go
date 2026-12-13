package systemprompt

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

const defaultSnapshotPriority = 300

type TemplateSectionSpec struct {
	Name        string
	Order       int
	Complete    bool
	Interpolate bool
	Text        string
}

type Config struct {
	Name                  string
	ToolOrder             []string
	IncludeRuntimeContext *bool
	PersistRuntimeContext bool
	SnapshotPriority      int
	PersonaPrefix         string
	PersonaSuffix         string
	Sections              []harness.PromptSection
	TemplateSections      []TemplateSectionSpec
	Contexts              []harness.PromptContext
	Variables             map[string]VariableProvider
}

type extension struct {
	config Config
}

func New(cfg Config) harness.Extension {
	copied := cfg
	copied.ToolOrder = slices.Clone(cfg.ToolOrder)
	copied.Sections = slices.Clone(cfg.Sections)
	copied.TemplateSections = slices.Clone(cfg.TemplateSections)
	copied.Contexts = slices.Clone(cfg.Contexts)
	copied.Variables = maps.Clone(cfg.Variables)
	return extension{config: copied}
}

func (e extension) Name() string {
	if e.config.Name != "" {
		return e.config.Name
	}
	return ExtensionName
}

func (e extension) Register(b *harness.ExtensionBuilder) error {
	for name := range e.config.Variables {
		if !ValidVariableName(name) {
			return fmt.Errorf("%w: invalid prompt variable name %q", ErrInvalidTemplate, name)
		}
	}
	if e.config.ToolOrder != nil {
		b.SetToolOrder(e.config.ToolOrder)
	}
	if e.config.IncludeRuntimeContext != nil && !*e.config.IncludeRuntimeContext {
		b.SuppressOptionalContext(true)
	}
	if strings.TrimSpace(e.config.PersonaPrefix) != "" {
		prefix := e.config.PersonaPrefix
		b.PromptSection(harness.PromptSection{
			Name:  PersonaPrefixSectionName,
			Order: OrderPersonaPrefix,
			Render: func(context.Context, harness.PromptAssembleInput) (string, error) {
				return prefix, nil
			},
		})
	}
	if strings.TrimSpace(e.config.PersonaSuffix) != "" {
		suffix := e.config.PersonaSuffix
		b.PromptSection(harness.PromptSection{
			Name:  PersonaSuffixSectionName,
			Order: OrderPersonaSuffix,
			Render: func(context.Context, harness.PromptAssembleInput) (string, error) {
				return suffix, nil
			},
		})
	}
	for _, section := range e.config.Sections {
		b.PromptSection(section)
	}
	for _, spec := range e.config.TemplateSections {
		b.PromptSection(newTemplateSection(spec, e.config.Variables))
	}
	for _, pc := range e.config.Contexts {
		b.PromptContext(pc)
	}
	if e.config.PersistRuntimeContext {
		priority := e.config.SnapshotPriority
		if priority == 0 {
			priority = defaultSnapshotPriority
		}
		b.UsePreStep(e.Name()+"-runtime-context", priority, persistRuntimeContextMiddleware)
		b.UseRetryContext(e.Name()+"-runtime-context", priority, retryRuntimeContextMiddleware)
	}
	return nil
}

func newTemplateSection(spec TemplateSectionSpec, providers map[string]VariableProvider) harness.PromptSection {
	return harness.PromptSection{
		Name:     spec.Name,
		Order:    spec.Order,
		Complete: spec.Complete,
		Render: func(ctx context.Context, input harness.PromptAssembleInput) (string, error) {
			if !spec.Interpolate {
				return spec.Text, nil
			}
			vars, err := resolveVariables(ctx, input, providers)
			if err != nil {
				return "", err
			}
			return RenderTemplate(spec.Text, true, vars, spec.Name)
		},
	}
}

func persistRuntimeContextMiddleware(ctx context.Context, req harness.PreStepRequest, next harness.PreStepNext) (harness.PreStepDecision, error) {
	decision, err := next(ctx, req)
	if err != nil || decision.Reject || ctx.Err() != nil {
		return decision, err
	}
	prompt, injected, err := projectRuntimeContextSnapshot(ctx, decision.Prompt, req.RefreshContexts, decision.Inputs, decision.History)
	if err != nil {
		return harness.PreStepDecision{}, err
	}
	decision.Prompt = prompt
	if injected != nil {
		decision.InjectedMessages = append(slices.Clone(decision.InjectedMessages), *injected)
	}
	return decision, nil
}

func retryRuntimeContextMiddleware(ctx context.Context, req harness.RetryContextRequest, next harness.RetryContextNext) (harness.RetryContextDecision, error) {
	decision, err := next(ctx, req)
	if err != nil || ctx.Err() != nil {
		return decision, err
	}
	prompt, injected, err := projectRuntimeContextSnapshot(ctx, decision.Prompt, req.RefreshContexts, req.Inputs, req.History)
	if err != nil {
		return harness.RetryContextDecision{}, err
	}
	decision.Prompt = prompt
	if injected != nil {
		decision.InjectedMessages = append(slices.Clone(decision.InjectedMessages), *injected)
	}
	return decision, nil
}

func projectRuntimeContextSnapshot(
	ctx context.Context,
	prompt harness.AssembledPrompt,
	refresh harness.PromptContextRefreshFunc,
	inputs []harness.StepInput,
	history []harness.Message,
) (harness.AssembledPrompt, *harness.InjectedMessage, error) {
	if refresh != nil {
		refreshed, refreshErr := refresh(ctx, prompt)
		if refreshErr != nil {
			return harness.AssembledPrompt{}, nil, refreshErr
		}
		prompt = refreshed
	}
	previous, found, hasEarlier := latestRuntimeContextState(history)
	body, sections := FormatContextSnapshot(prompt.Contexts, hasEarlier)
	prompt = prompt.ClearPersistedContexts()
	update := false
	if len(sections) == 0 {
		if !found || len(previous) == 0 {
			return prompt, nil, nil
		}
		body = SnapshotClearedNotice
		update = true
	} else if found && contextSectionsEqual(previous, sections) {
		return prompt, nil, nil
	}
	injected := harness.InjectedMessage{
		ID: snapshotMessageID(inputs, history, body),
		Message: harness.UserMessage{
			Text: body,
			Source: &harness.UserMessageSource{
				Kind:     harness.MessageSourceRuntimeContext,
				Form:     SnapshotForm,
				Update:   update,
				Sections: sections,
			},
		},
	}
	return prompt, &injected, nil
}
