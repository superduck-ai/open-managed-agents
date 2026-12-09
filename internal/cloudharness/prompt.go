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
	Name  string
	Order int
	Text  string
}

type AssembledContext struct {
	Name  string
	Order int
	Text  string
}

type AssembledPrompt struct {
	System          string
	RuntimeReminder string
	Sections        []AssembledSection
	Contexts        []AssembledContext
}

type PromptAssembler struct {
	sections []PromptSection
	contexts []PromptContext
}

func NewPromptAssembler() *PromptAssembler {
	return &PromptAssembler{}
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
		sections: slices.Clone(a.sections),
		contexts: slices.Clone(a.contexts),
	}
}

func (a *PromptAssembler) Assemble(ctx context.Context, input PromptAssembleInput) (AssembledPrompt, error) {
	if a == nil {
		return AssembledPrompt{}, nil
	}
	sections, err := a.assembleSections(ctx, input)
	if err != nil {
		return AssembledPrompt{}, err
	}
	contexts, err := a.assembleContexts(ctx, input)
	if err != nil {
		return AssembledPrompt{}, err
	}
	return AssembledPrompt{
		System:          joinSectionText(sections),
		RuntimeReminder: joinContextText(contexts),
		Sections:        sections,
		Contexts:        contexts,
	}, nil
}

func (a *PromptAssembler) assembleSections(ctx context.Context, input PromptAssembleInput) ([]AssembledSection, error) {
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
			return nil, fmt.Errorf("render prompt section %q: %w", section.Name, err)
		}
		if text == "" {
			continue
		}
		item := AssembledSection{Name: section.Name, Order: section.Order, Text: text}
		if section.Complete {
			complete = append(complete, item)
		} else {
			assembled = append(assembled, item)
		}
	}
	if len(complete) > 1 {
		return nil, fmt.Errorf("%w: %q and %q", ErrMultipleCompleteSections, complete[0].Name, complete[1].Name)
	}
	if len(complete) == 1 {
		return complete, nil
	}
	return assembled, nil
}

func (a *PromptAssembler) assembleContexts(ctx context.Context, input PromptAssembleInput) ([]AssembledContext, error) {
	ordered := slices.Clone(a.contexts)
	slices.SortFunc(ordered, func(left, right PromptContext) int {
		if diff := cmp.Compare(left.Order, right.Order); diff != 0 {
			return diff
		}
		return cmp.Compare(left.Name, right.Name)
	})
	var assembled []AssembledContext
	for _, pc := range ordered {
		if input.SuppressOptionalContext && !pc.Required {
			continue
		}
		text, err := pc.Render(ctx, input)
		if err != nil {
			return nil, fmt.Errorf("render prompt context %q: %w", pc.Name, err)
		}
		if text == "" {
			continue
		}
		assembled = append(assembled, AssembledContext{Name: pc.Name, Order: pc.Order, Text: text})
	}
	return assembled, nil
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
