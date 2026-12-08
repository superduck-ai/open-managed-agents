package cloudharness

import (
	"context"
	"errors"
	"testing"
)

func TestPromptAssemblerRejectsInvalidRegistrationsAndConflicts(t *testing.T) {
	assembler := NewPromptAssembler()
	if err := assembler.RegisterSection(PromptSection{Render: staticPrompt("x")}); !errors.Is(err, ErrInvalidPromptRegistration) {
		t.Fatalf("empty section name err = %v, want ErrInvalidPromptRegistration", err)
	}
	if err := assembler.RegisterSection(PromptSection{Name: "base"}); !errors.Is(err, ErrInvalidPromptRegistration) {
		t.Fatalf("nil section render err = %v, want ErrInvalidPromptRegistration", err)
	}
	if err := assembler.RegisterDynamicContext(DynamicContext{Render: staticPrompt("x")}); !errors.Is(err, ErrInvalidPromptRegistration) {
		t.Fatalf("empty context name err = %v, want ErrInvalidPromptRegistration", err)
	}
	if err := assembler.RegisterDynamicContext(DynamicContext{Name: "time"}); !errors.Is(err, ErrInvalidPromptRegistration) {
		t.Fatalf("nil context render err = %v, want ErrInvalidPromptRegistration", err)
	}
	if err := assembler.RegisterDynamicContext(DynamicContext{Name: "time", Render: staticPrompt("t1")}); err != nil {
		t.Fatal(err)
	}
	if err := assembler.RegisterDynamicContext(DynamicContext{Name: "time", Render: staticPrompt("t2")}); !errors.Is(err, ErrInvalidPromptRegistration) {
		t.Fatalf("duplicate dynamic context err = %v, want ErrInvalidPromptRegistration", err)
	}

	conflict := NewPromptAssembler()
	if err := conflict.RegisterSection(PromptSection{Name: "a", Order: 1, Complete: true, Render: staticPrompt("A")}); err != nil {
		t.Fatal(err)
	}
	if err := conflict.RegisterSection(PromptSection{Name: "b", Order: 2, Complete: true, Render: staticPrompt("B")}); err != nil {
		t.Fatal(err)
	}
	if _, err := conflict.Assemble(t.Context(), PromptAssembleInput{}); !errors.Is(err, ErrMultipleCompleteSections) {
		t.Fatalf("multiple complete sections err = %v, want ErrMultipleCompleteSections", err)
	}

	renderErr := errors.New("render boom")
	failing := NewPromptAssembler()
	if err := failing.RegisterSection(PromptSection{Name: "bad", Render: func(context.Context, PromptAssembleInput) (string, error) {
		return "", renderErr
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := failing.Assemble(t.Context(), PromptAssembleInput{}); !errors.Is(err, renderErr) {
		t.Fatalf("section render err = %v, want %v", err, renderErr)
	}
}

func TestPromptAssemblerOrdersOverridesAndSuppressesOptionalContext(t *testing.T) {
	assembler := NewPromptAssembler()
	for _, section := range []PromptSection{
		{Name: "z-section", Order: 200, Render: staticPrompt("second")},
		{Name: "b-section", Order: 100, Render: staticPrompt("first-b")},
		{Name: "a-section", Order: 100, Render: staticPrompt("first-a")},
		{Name: "b-section", Order: 100, Render: staticPrompt("overridden-b")},
		{Name: "empty", Order: 50, Render: staticPrompt("")},
	} {
		if err := assembler.RegisterSection(section); err != nil {
			t.Fatal(err)
		}
	}
	for _, dc := range []DynamicContext{
		{Name: "optional", Order: 100, Required: false, Render: staticPrompt("opt-ctx")},
		{Name: "required", Order: 200, Required: true, Render: staticPrompt("req-ctx")},
		{Name: "blank", Order: 150, Required: true, Render: staticPrompt("")},
	} {
		if err := assembler.RegisterDynamicContext(dc); err != nil {
			t.Fatal(err)
		}
	}

	full, err := assembler.Assemble(t.Context(), PromptAssembleInput{})
	if err != nil {
		t.Fatal(err)
	}
	if full.System != "first-a\n\noverridden-b\n\nsecond" {
		t.Fatalf("assembled system = %q", full.System)
	}
	if full.RuntimeReminder != "opt-ctx\n\nreq-ctx" {
		t.Fatalf("assembled reminder = %q", full.RuntimeReminder)
	}

	suppressed, err := assembler.Assemble(t.Context(), PromptAssembleInput{SuppressOptionalContext: true})
	if err != nil {
		t.Fatal(err)
	}
	if suppressed.RuntimeReminder != "req-ctx" {
		t.Fatalf("suppressed reminder = %q, want req-ctx", suppressed.RuntimeReminder)
	}

	complete := assembler.Clone()
	if err := complete.RegisterSection(PromptSection{Name: "override-all", Order: 500, Complete: true, Render: staticPrompt("sole prompt")}); err != nil {
		t.Fatal(err)
	}
	sole, err := complete.Assemble(t.Context(), PromptAssembleInput{})
	if err != nil {
		t.Fatal(err)
	}
	if sole.System != "sole prompt" || len(sole.Sections) != 1 {
		t.Fatalf("complete section prompt = %+v", sole)
	}
}

func staticPrompt(text string) PromptRenderFunc {
	return func(context.Context, PromptAssembleInput) (string, error) {
		return text, nil
	}
}
