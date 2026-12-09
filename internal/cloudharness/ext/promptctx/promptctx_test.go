package promptctx_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/promptctx"
)

func TestPromptCtxExtensionsRejectInvalidRegistrations(t *testing.T) {
	if _, err := harness.NewExtensionBuilder().Use(promptctx.NewBasePromptExtension(nil)).Build(); !errors.Is(err, harness.ErrInvalidPromptRegistration) {
		t.Fatalf("nil base prompt err = %v, want ErrInvalidPromptRegistration", err)
	}
	if _, err := harness.NewExtensionBuilder().Use(promptctx.NewPreStepInjectorExtension("skills", 10, nil)).Build(); !errors.Is(err, harness.ErrInvalidExtension) {
		t.Fatalf("nil injector err = %v, want ErrInvalidExtension", err)
	}
	if _, err := harness.NewExtensionBuilder().Use(promptctx.NewHistoryProjectorExtension("p", 10, nil)).Build(); !errors.Is(err, harness.ErrInvalidExtension) {
		t.Fatalf("nil projector err = %v, want ErrInvalidExtension", err)
	}
}

func TestPromptCtxExtensionsAssembleInjectAndProject(t *testing.T) {
	fixedTime := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	pipeline, err := harness.NewExtensionBuilder().
		Use(
			promptctx.NewBasePromptExtension(func(context.Context, harness.PromptAssembleInput) (string, error) {
				return "Base prompt.", nil
			}),
			promptctx.NewTimeContextExtension(func() time.Time { return fixedTime }, nil),
			promptctx.NewPreStepInjectorExtension("catalog", 100, func(context.Context, harness.PreStepRequest) ([]harness.InjectedMessage, error) {
				return []harness.InjectedMessage{{
					ID:      "cat-1",
					Message: harness.UserMessage{Text: "catalog text"},
				}}, nil
			}),
			promptctx.NewHistoryProjectorExtension("tag", 100, func(_ context.Context, _ harness.HistoryProjectionInput, history []harness.Message) ([]harness.Message, error) {
				out := slices.Clone(history)
				for i, msg := range out {
					if user, ok := msg.(harness.UserMessage); ok {
						user.Text = "[tagged] " + user.Text
						out[i] = user
					}
				}
				return out, nil
			}),
		).
		Build()
	if err != nil {
		t.Fatal(err)
	}

	decision, err := pipeline.PrepareStep(t.Context(), harness.PrepareStepInput{
		ThreadID: "t1",
		History:  []harness.Message{harness.UserMessage{Text: "hello"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if decision.Prompt.System != "Base prompt." || decision.Prompt.RuntimeReminder != "2026-12-08T12:00:00Z" {
		t.Fatalf("unexpected assembled prompt: %+v", decision.Prompt)
	}
	if len(decision.InjectedMessages) != 1 || decision.InjectedMessages[0].ID != "cat-1" {
		t.Fatalf("unexpected injected messages: %+v", decision.InjectedMessages)
	}
	projected, err := pipeline.ProjectHistory(t.Context(), harness.HistoryProjectionInput{ThreadID: "t1"}, decision.History)
	if err != nil {
		t.Fatal(err)
	}
	if projected[0].(harness.UserMessage).Text != "[tagged] hello" {
		t.Fatalf("unexpected projected history: %+v", projected)
	}
}
