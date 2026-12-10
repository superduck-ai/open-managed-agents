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
	if err := assembler.RegisterPromptContext(PromptContext{Render: staticPrompt("x")}); !errors.Is(err, ErrInvalidPromptRegistration) {
		t.Fatalf("empty context name err = %v, want ErrInvalidPromptRegistration", err)
	}
	if err := assembler.RegisterPromptContext(PromptContext{Name: "time"}); !errors.Is(err, ErrInvalidPromptRegistration) {
		t.Fatalf("nil context render err = %v, want ErrInvalidPromptRegistration", err)
	}
	if err := assembler.RegisterPromptContext(PromptContext{Name: "time", Render: staticPrompt("t1")}); err != nil {
		t.Fatal(err)
	}
	if err := assembler.RegisterPromptContext(PromptContext{Name: "time", Render: staticPrompt("t2")}); !errors.Is(err, ErrInvalidPromptRegistration) {
		t.Fatalf("duplicate prompt context err = %v, want ErrInvalidPromptRegistration", err)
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
	for _, pc := range []PromptContext{
		{Name: "optional", Order: 100, Required: false, Render: staticPrompt("opt-ctx")},
		{Name: "required", Order: 200, Required: true, Render: staticPrompt("req-ctx")},
		{Name: "blank", Order: 150, Required: true, Render: staticPrompt("")},
	} {
		if err := assembler.RegisterPromptContext(pc); err != nil {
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
	if sole.System != "sole prompt" || len(sole.Sections) != 1 || !sole.HasComplete || !sole.Sections[0].Complete {
		t.Fatalf("complete section prompt = %+v", sole)
	}
}

func TestPromptAssemblerTrimsWhitespaceAndRefreshesContexts(t *testing.T) {
	assembler := NewPromptAssembler()
	if err := assembler.RegisterSection(PromptSection{Name: "padded", Order: 10, Render: staticPrompt("  \nhello\n  world\n  ")}); err != nil {
		t.Fatal(err)
	}
	if err := assembler.RegisterSection(PromptSection{Name: "whitespace-only", Order: 20, Render: staticPrompt(" \t\n ")}); err != nil {
		t.Fatal(err)
	}
	version := "v1"
	if err := assembler.RegisterPromptContext(PromptContext{
		Name:     "cwd",
		Order:    100,
		Required: true,
		Render: func(context.Context, PromptAssembleInput) (string, error) {
			return "  cwd=" + version + "  ", nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := assembler.RegisterPromptContext(PromptContext{
		Name:     "hint",
		Order:    200,
		Required: false,
		Render: func(context.Context, PromptAssembleInput) (string, error) {
			return "hint=" + version, nil
		},
	}); err != nil {
		t.Fatal(err)
	}

	assembled, err := assembler.Assemble(t.Context(), PromptAssembleInput{})
	if err != nil {
		t.Fatal(err)
	}
	if assembled.System != "hello\n  world" || len(assembled.Sections) != 1 {
		t.Fatalf("trimmed system = %+v", assembled)
	}
	if assembled.RuntimeReminder != "cwd=v1\n\nhint=v1" {
		t.Fatalf("initial reminder = %q", assembled.RuntimeReminder)
	}

	assembled.Contexts = append(assembled.Contexts, AssembledContext{Name: "middleware-added", Order: 300, Text: "custom"})
	version = "v2"
	refreshed, err := assembler.RefreshContexts(t.Context(), assembled, PromptAssembleInput{})
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.System != "hello\n  world" {
		t.Fatalf("refresh altered system = %q", refreshed.System)
	}
	if refreshed.RuntimeReminder != "cwd=v2\n\nhint=v2\n\ncustom" {
		t.Fatalf("refreshed reminder = %q", refreshed.RuntimeReminder)
	}

	assembled.Contexts = nil
	restored, err := assembler.RefreshContexts(t.Context(), assembled, PromptAssembleInput{SuppressOptionalContext: true})
	if err != nil {
		t.Fatal(err)
	}
	if restored.RuntimeReminder != "cwd=v2" || len(restored.Contexts) != 1 || !restored.Contexts[0].Required {
		t.Fatalf("suppressed refresh = %+v", restored)
	}
}

func TestRefreshContextsReevaluatesInitiallyEmptyOptionalProvider(t *testing.T) {
	dynamicCWD := ""
	assembler := NewPromptAssembler()
	if err := assembler.RegisterPromptContext(PromptContext{
		Name:     "optional-cwd",
		Order:    100,
		Required: false,
		Render: func(context.Context, PromptAssembleInput) (string, error) {
			return dynamicCWD, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := assembler.RegisterPromptContext(PromptContext{
		Name:     "required-after",
		Order:    200,
		Required: true,
		Render:   staticPrompt("required-tail"),
	}); err != nil {
		t.Fatal(err)
	}

	initial, err := assembler.Assemble(t.Context(), PromptAssembleInput{})
	if err != nil {
		t.Fatal(err)
	}
	if initial.RuntimeReminder != "required-tail" {
		t.Fatalf("initial reminder = %q, want required-tail", initial.RuntimeReminder)
	}

	dynamicCWD = "/workspace/late"
	refreshed, err := assembler.RefreshContexts(t.Context(), initial, PromptAssembleInput{})
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.RuntimeReminder != "/workspace/late\n\nrequired-tail" {
		t.Fatalf("refreshed reminder = %q, want /workspace/late\\n\\nrequired-tail", refreshed.RuntimeReminder)
	}

	suppressed, err := assembler.RefreshContexts(t.Context(), initial, PromptAssembleInput{SuppressOptionalContext: true})
	if err != nil {
		t.Fatal(err)
	}
	if suppressed.RuntimeReminder != "required-tail" {
		t.Fatalf("suppressed refresh = %q, want required-tail", suppressed.RuntimeReminder)
	}
}

func TestPrepareStepEnforcesCompleteAndSuppressionInvariants(t *testing.T) {
	pipeline, err := NewExtensionBuilder().
		PromptSection(PromptSection{Name: "base", Order: 10, Render: staticPrompt("base")}).
		PromptSection(PromptSection{Name: "complete", Order: 20, Complete: true, Render: staticPrompt("sole authority")}).
		PromptContext(PromptContext{Name: "req", Order: 10, Required: true, Render: staticPrompt("required")}).
		PromptContext(PromptContext{Name: "opt", Order: 20, Required: false, Render: staticPrompt("optional")}).
		SuppressOptionalContext(true).
		UsePreStep("tamper", 10, func(ctx context.Context, req PreStepRequest, next PreStepNext) (PreStepDecision, error) {
			req.Prompt.System = "tampered"
			req.Prompt.Sections = append(req.Prompt.Sections, AssembledSection{Name: "extra", Text: "injected"})
			req.Prompt.Contexts = append(req.Prompt.Contexts,
				AssembledContext{Name: "sneaky-opt", Text: "sneaky"},
				AssembledContext{Name: "sneaky-required", Required: true, Text: "spoofed"},
			)
			req.Prompt.RuntimeReminder = "required\n\nsneaky\n\nspoofed"
			return next(ctx, req)
		}).
		Build()
	if err != nil {
		t.Fatal(err)
	}

	decision, err := pipeline.PrepareStep(t.Context(), PrepareStepInput{ThreadID: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	if decision.Prompt.System != "sole authority" || len(decision.Prompt.Sections) != 1 || !decision.Prompt.HasComplete {
		t.Fatalf("complete invariant broken: %+v", decision.Prompt)
	}
	if decision.Prompt.RuntimeReminder != "required" || len(decision.Prompt.Contexts) != 1 {
		t.Fatalf("suppression invariant broken: %+v", decision.Prompt)
	}
}

func staticPrompt(text string) PromptRenderFunc {
	return func(context.Context, PromptAssembleInput) (string, error) {
		return text, nil
	}
}
