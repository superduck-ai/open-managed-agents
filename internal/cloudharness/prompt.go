package cloudharness

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

var (
	ErrInvalidPromptRegistration = errors.New("invalid prompt registration")
	ErrMultipleCompleteSections  = errors.New("multiple complete prompt sections active")
)

type PromptAssembleInput struct {
	ThreadID                ThreadID
	ModelID                 string
	SuppressOptionalContext bool
	Tools                   *ToolStep
}

type PromptRenderFunc func(ctx context.Context, input PromptAssembleInput) (string, error)

type PromptSection struct {
	Name     string
	Order    int
	Complete bool
	Render   PromptRenderFunc
}

type PromptContext struct {
	Name     string
	Order    int
	Required bool
	Render   PromptRenderFunc
}

type AssembledSection struct {
	Name     string
	Order    int
	Text     string
	Complete bool
}

type AssembledContext struct {
	Name     string
	Order    int
	Text     string
	Required bool
}

type AssembledPrompt struct {
	System            string
	RuntimeReminder   string
	Sections          []AssembledSection
	Contexts          []AssembledContext
	HasComplete       bool
	emptyContexts     []string
	persistedContexts []string
}

func (p AssembledPrompt) ClearPersistedContexts() AssembledPrompt {
	names := make([]string, 0, len(p.persistedContexts)+len(p.Contexts))
	names = append(names, p.persistedContexts...)
	for _, item := range p.Contexts {
		if !slices.Contains(names, item.Name) {
			names = append(names, item.Name)
		}
	}
	p.Contexts = nil
	p.RuntimeReminder = ""
	p.persistedContexts = names
	return p
}

type PromptAssembler struct {
	sections                []PromptSection
	contexts                []PromptContext
	suppressOptionalContext bool
}

func NewPromptAssembler() *PromptAssembler {
	return &PromptAssembler{}
}

func (a *PromptAssembler) SetSuppressOptionalContext(suppress bool) {
	a.suppressOptionalContext = suppress
}

func (a *PromptAssembler) RegisterSection(section PromptSection) error {
	if section.Name == "" {
		return fmt.Errorf("%w: prompt section name is required", ErrInvalidPromptRegistration)
	}
	if section.Render == nil {
		return fmt.Errorf("%w: prompt section %q requires a render function", ErrInvalidPromptRegistration, section.Name)
	}
	if index := slices.IndexFunc(a.sections, func(existing PromptSection) bool { return existing.Name == section.Name }); index >= 0 {
		a.sections[index] = section
		return nil
	}
	a.sections = append(a.sections, section)
	return nil
}

func (a *PromptAssembler) RegisterPromptContext(pc PromptContext) error {
	if pc.Name == "" {
		return fmt.Errorf("%w: prompt context name is required", ErrInvalidPromptRegistration)
	}
	if pc.Render == nil {
		return fmt.Errorf("%w: prompt context %q requires a render function", ErrInvalidPromptRegistration, pc.Name)
	}
	if slices.ContainsFunc(a.contexts, func(existing PromptContext) bool { return existing.Name == pc.Name }) {
		return fmt.Errorf("%w: duplicate prompt context %q", ErrInvalidPromptRegistration, pc.Name)
	}
	a.contexts = append(a.contexts, pc)
	return nil
}

func (a *PromptAssembler) Clone() *PromptAssembler {
	if a == nil {
		return NewPromptAssembler()
	}
	return &PromptAssembler{
		sections:                slices.Clone(a.sections),
		contexts:                slices.Clone(a.contexts),
		suppressOptionalContext: a.suppressOptionalContext,
	}
}

func (a *PromptAssembler) Assemble(ctx context.Context, input PromptAssembleInput) (AssembledPrompt, error) {
	if a == nil {
		return AssembledPrompt{}, nil
	}
	sections, hasComplete, err := a.assembleSections(ctx, input)
	if err != nil {
		return AssembledPrompt{}, err
	}
	contexts, emptyContexts, err := a.assembleContexts(ctx, input)
	if err != nil {
		return AssembledPrompt{}, err
	}
	return AssembledPrompt{
		System:          joinSectionText(sections),
		RuntimeReminder: joinContextText(contexts),
		Sections:        sections,
		Contexts:        contexts,
		HasComplete:     hasComplete,
		emptyContexts:   emptyContexts,
	}, nil
}

func (a *PromptAssembler) RefreshContexts(ctx context.Context, assembled AssembledPrompt, input PromptAssembleInput) (AssembledPrompt, error) {
	if a == nil {
		return assembled, nil
	}
	suppressed := a.suppressOptionalContext || input.SuppressOptionalContext
	ordered := slices.Clone(a.contexts)
	slices.SortFunc(ordered, comparePromptContexts)
	byName := make(map[string]PromptContext, len(ordered))
	pending := make(map[string]PromptContext)
	emptySet := make(map[string]struct{}, len(assembled.emptyContexts)+len(assembled.persistedContexts))
	for _, name := range assembled.emptyContexts {
		emptySet[name] = struct{}{}
	}
	for _, name := range assembled.persistedContexts {
		emptySet[name] = struct{}{}
	}
	for _, pc := range ordered {
		byName[pc.Name] = pc
		if pc.Required {
			pending[pc.Name] = pc
			continue
		}
		if !suppressed {
			if _, wasEmpty := emptySet[pc.Name]; wasEmpty {
				pending[pc.Name] = pc
			}
		}
	}
	refreshed := make([]AssembledContext, 0, len(assembled.Contexts)+len(pending))
	var nextEmpty []string
	for _, accepted := range assembled.Contexts {
		provider, registered := byName[accepted.Name]
		delete(pending, accepted.Name)
		if suppressed && (!registered || !provider.Required) {
			continue
		}
		if !registered {
			if trimmed := strings.TrimSpace(accepted.Text); trimmed != "" {
				accepted.Text = trimmed
				refreshed = append(refreshed, accepted)
			}
			continue
		}
		text, err := provider.Render(ctx, input)
		if err != nil {
			return AssembledPrompt{}, fmt.Errorf("render prompt context %q: %w", provider.Name, err)
		}
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			nextEmpty = append(nextEmpty, provider.Name)
			continue
		}
		refreshed = append(refreshed, AssembledContext{
			Name:     provider.Name,
			Order:    provider.Order,
			Text:     trimmed,
			Required: provider.Required,
		})
	}
	for _, pc := range ordered {
		if _, missing := pending[pc.Name]; !missing {
			continue
		}
		text, err := pc.Render(ctx, input)
		if err != nil {
			return AssembledPrompt{}, fmt.Errorf("render prompt context %q: %w", pc.Name, err)
		}
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			nextEmpty = append(nextEmpty, pc.Name)
			continue
		}
		item := AssembledContext{
			Name:     pc.Name,
			Order:    pc.Order,
			Text:     trimmed,
			Required: pc.Required,
		}
		insertAt := slices.IndexFunc(refreshed, func(existing AssembledContext) bool {
			next, ok := byName[existing.Name]
			return ok && comparePromptContexts(next, pc) > 0
		})
		if insertAt < 0 {
			refreshed = append(refreshed, item)
		} else {
			refreshed = slices.Insert(refreshed, insertAt, item)
		}
	}
	updated := assembled
	updated.Contexts = refreshed
	updated.RuntimeReminder = joinContextText(refreshed)
	updated.emptyContexts = nextEmpty
	updated.persistedContexts = nil
	return updated, nil
}

func (a *PromptAssembler) EnforceInvariants(assembled AssembledPrompt, baseline AssembledPrompt, suppressOptional bool) AssembledPrompt {
	updated := assembled
	if baseline.HasComplete {
		updated.Sections = slices.Clone(baseline.Sections)
		updated.System = baseline.System
		updated.HasComplete = true
	}
	suppressed := (a != nil && a.suppressOptionalContext) || suppressOptional
	if suppressed {
		requiredNames := make(map[string]struct{})
		if a != nil {
			for _, pc := range a.contexts {
				if pc.Required {
					requiredNames[pc.Name] = struct{}{}
				}
			}
		}
		filtered := make([]AssembledContext, 0, len(updated.Contexts))
		for _, item := range updated.Contexts {
			if _, ok := requiredNames[item.Name]; ok {
				item.Required = true
				filtered = append(filtered, item)
			}
		}
		updated.Contexts = filtered
		updated.RuntimeReminder = joinContextText(filtered)
		if len(updated.emptyContexts) > 0 {
			filteredEmpty := make([]string, 0, len(updated.emptyContexts))
			for _, name := range updated.emptyContexts {
				if _, ok := requiredNames[name]; ok {
					filteredEmpty = append(filteredEmpty, name)
				}
			}
			updated.emptyContexts = filteredEmpty
		}
	}
	return updated
}

func (a *PromptAssembler) assembleSections(ctx context.Context, input PromptAssembleInput) ([]AssembledSection, bool, error) {
	ordered := slices.Clone(a.sections)
	if input.Tools != nil {
		for _, guidance := range input.Tools.GuidanceSections() {
			if !slices.ContainsFunc(ordered, func(existing PromptSection) bool { return existing.Name == guidance.Name }) {
				ordered = append(ordered, guidance)
			}
		}
	}
	slices.SortFunc(ordered, func(left, right PromptSection) int {
		if diff := cmp.Compare(left.Order, right.Order); diff != 0 {
			return diff
		}
		return cmp.Compare(left.Name, right.Name)
	})
	var assembled []AssembledSection
	var complete []AssembledSection
	for _, section := range ordered {
		text, err := section.Render(ctx, input)
		if err != nil {
			return nil, false, fmt.Errorf("render prompt section %q: %w", section.Name, err)
		}
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			continue
		}
		item := AssembledSection{Name: section.Name, Order: section.Order, Text: trimmed, Complete: section.Complete}
		if section.Complete {
			complete = append(complete, item)
		} else {
			assembled = append(assembled, item)
		}
	}
	if len(complete) > 1 {
		return nil, false, fmt.Errorf("%w: %q and %q", ErrMultipleCompleteSections, complete[0].Name, complete[1].Name)
	}
	if len(complete) == 1 {
		return complete, true, nil
	}
	return assembled, false, nil
}

func comparePromptContexts(left, right PromptContext) int {
	if diff := cmp.Compare(left.Order, right.Order); diff != 0 {
		return diff
	}
	return cmp.Compare(left.Name, right.Name)
}

func (a *PromptAssembler) assembleContexts(ctx context.Context, input PromptAssembleInput) ([]AssembledContext, []string, error) {
	ordered := slices.Clone(a.contexts)
	slices.SortFunc(ordered, comparePromptContexts)
	suppressed := a.suppressOptionalContext || input.SuppressOptionalContext
	var assembled []AssembledContext
	var emptyContexts []string
	for _, pc := range ordered {
		if suppressed && !pc.Required {
			continue
		}
		text, err := pc.Render(ctx, input)
		if err != nil {
			return nil, nil, fmt.Errorf("render prompt context %q: %w", pc.Name, err)
		}
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			emptyContexts = append(emptyContexts, pc.Name)
			continue
		}
		assembled = append(assembled, AssembledContext{Name: pc.Name, Order: pc.Order, Text: trimmed, Required: pc.Required})
	}
	return assembled, emptyContexts, nil
}

func joinSectionText(sections []AssembledSection) string {
	parts := make([]string, 0, len(sections))
	for _, section := range sections {
		parts = append(parts, section.Text)
	}
	return strings.Join(parts, "\n\n")
}

func joinContextText(contexts []AssembledContext) string {
	parts := make([]string, 0, len(contexts))
	for _, item := range contexts {
		parts = append(parts, item.Text)
	}
	return strings.Join(parts, "\n\n")
}
