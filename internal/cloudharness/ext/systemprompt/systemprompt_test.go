package systemprompt

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

func TestSystemPromptToolOrderAndSections(t *testing.T) {
	pipeline, err := harness.NewExtensionBuilder().
		Use(New(Config{
			ToolOrder:     DefaultSandboxToolOrder(),
			PersonaPrefix: "  Prefix persona.  ",
			PersonaSuffix: "Suffix persona.",
			Sections: []harness.PromptSection{
				{
					Name:  "oma:session",
					Order: OrderSessionContext,
					Render: func(context.Context, harness.PromptAssembleInput) (string, error) {
						return "Session layer.", nil
					},
				},
				{
					Name:  "oma:platform",
					Order: OrderPlatform,
					Render: func(context.Context, harness.PromptAssembleInput) (string, error) {
						return "Platform layer.", nil
					},
				},
			},
		})).
		Tool(harness.ToolDefinition{Name: "mcp__zeta__run", Pool: harness.ToolPoolMCP}).
		Tool(harness.ToolDefinition{Name: "subagent", Pool: harness.ToolPoolControl}).
		Tool(harness.ToolDefinition{Name: "Glob", Pool: harness.ToolPoolSandbox}).
		Tool(harness.ToolDefinition{Name: "AskUserQuestion", Pool: harness.ToolPoolBuiltin}).
		Tool(harness.ToolDefinition{Name: "mcp__alpha__find", Pool: harness.ToolPoolMCP}).
		Tool(harness.ToolDefinition{Name: "Read", Pool: harness.ToolPoolSandbox}).
		Tool(harness.ToolDefinition{Name: "skill", Pool: harness.ToolPoolControl}).
		Tool(harness.ToolDefinition{Name: "Bash", Pool: harness.ToolPoolSandbox}).
		Tool(harness.ToolDefinition{Name: "Write", Pool: harness.ToolPoolSandbox}).
		Tool(harness.ToolDefinition{Name: "Edit", Pool: harness.ToolPoolSandbox}).
		Tool(harness.ToolDefinition{Name: "Grep", Pool: harness.ToolPoolSandbox}).
		Tool(harness.ToolDefinition{Name: "SandboxExtra", Pool: harness.ToolPoolSandbox}).
		Build()
	if err != nil {
		t.Fatal(err)
	}

	step := pipeline.Tools().Snapshot()
	names := make([]string, 0, len(step.Schemas()))
	for _, schema := range step.Schemas() {
		names = append(names, schema.Name)
	}
	wantTools := []string{
		"Bash", "Read", "Write", "Edit", "Grep", "Glob",
		"SandboxExtra",
		"AskUserQuestion",
		"skill", "subagent",
		"mcp__alpha__find", "mcp__zeta__run",
	}
	if !slices.Equal(names, wantTools) {
		t.Fatalf("tool order = %v, want %v", names, wantTools)
	}

	assembled, err := pipeline.AssemblePrompt(t.Context(), harness.PromptAssembleInput{Tools: step})
	if err != nil {
		t.Fatal(err)
	}
	wantSystem := "Platform layer.\n\nPrefix persona.\n\nSession layer.\n\nSuffix persona."
	if assembled.System != wantSystem {
		t.Fatalf("assembled system = %q, want %q", assembled.System, wantSystem)
	}
}

func TestSystemPromptPersistRuntimeContextDeduplicatesRefreshesAndResetsOnCompaction(t *testing.T) {
	cwd := "/workspace/a"
	pipeline, err := harness.NewExtensionBuilder().
		Use(New(Config{
			PersistRuntimeContext: true,
			Contexts: []harness.PromptContext{
				{
					Name:     "working-directory",
					Order:    ContextOrderWorkingDirectory,
					Required: true,
					Render: func(context.Context, harness.PromptAssembleInput) (string, error) {
						return "Working directory: " + cwd, nil
					},
				},
				{
					Name:     "sandbox-policy",
					Order:    ContextOrderSandboxPolicy,
					Required: false,
					Render: func(context.Context, harness.PromptAssembleInput) (string, error) {
						return "Network: limited", nil
					},
				},
			},
		})).
		UsePreStep("mutate-cwd", 100, func(ctx context.Context, req harness.PreStepRequest, next harness.PreStepNext) (harness.PreStepDecision, error) {
			cwd = "/workspace/b"
			return next(ctx, req)
		}).
		Build()
	if err != nil {
		t.Fatal(err)
	}

	first, err := pipeline.PrepareStep(t.Context(), harness.PrepareStepInput{
		ThreadID: "t1",
		Inputs:   []harness.StepInput{{DedupID: "evt-1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if first.Prompt.RuntimeReminder != "" || len(first.Prompt.Contexts) != 0 {
		t.Fatalf("expected ephemeral reminder cleared after snapshot persistence, got %+v", first.Prompt)
	}
	if len(first.InjectedMessages) != 1 {
		t.Fatalf("injected len = %d, want 1", len(first.InjectedMessages))
	}
	snap := first.InjectedMessages[0]
	if snap.Message.Source == nil || snap.Message.Source.Kind != harness.MessageSourceRuntimeContext || snap.Message.Source.Form != SnapshotForm {
		t.Fatalf("unexpected snapshot source: %+v", snap.Message.Source)
	}
	if !strings.HasPrefix(snap.Message.Text, "<system-reminder>\n"+SnapshotInitialHeader+"\n\n") ||
		!strings.HasSuffix(snap.Message.Text, "\n</system-reminder>") ||
		!strings.Contains(snap.Message.Text, "Working directory: /workspace/b") {
		t.Fatalf("snapshot did not reflect post-pre-step refresh: %q", snap.Message.Text)
	}

	second, err := pipeline.PrepareStep(t.Context(), harness.PrepareStepInput{
		ThreadID: "t1",
		Inputs:   []harness.StepInput{{DedupID: "evt-2"}},
		History:  []harness.Message{snap.Message},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(second.InjectedMessages) != 0 {
		t.Fatalf("expected unchanged runtime context to deduplicate, got %+v", second.InjectedMessages)
	}

	compacted, err := pipeline.PrepareStep(t.Context(), harness.PrepareStepInput{
		ThreadID: "t1",
		Inputs:   []harness.StepInput{{DedupID: "evt-3"}},
		History: []harness.Message{
			snap.Message,
			harness.UserMessage{
				Text:   "summary",
				Source: &harness.UserMessageSource{Kind: harness.MessageSourceCompactionCheckpoint},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(compacted.InjectedMessages) != 1 {
		t.Fatalf("expected snapshot re-emission after compaction checkpoint, got %+v", compacted.InjectedMessages)
	}
	if !strings.HasPrefix(compacted.InjectedMessages[0].Message.Text, "<system-reminder>\n"+SnapshotHeader+"\n\n") {
		t.Fatalf("post-compaction snapshot should use supersession header, got %q", compacted.InjectedMessages[0].Message.Text)
	}
}

func TestSystemPromptClearsPreviousSnapshotWhenAllContextsBecomeEmpty(t *testing.T) {
	cwd := "/workspace/a"
	pipeline, err := harness.NewExtensionBuilder().
		Use(New(Config{
			PersistRuntimeContext: true,
			Contexts: []harness.PromptContext{
				{
					Name:     "working-directory",
					Order:    ContextOrderWorkingDirectory,
					Required: true,
					Render: func(context.Context, harness.PromptAssembleInput) (string, error) {
						return cwd, nil
					},
				},
			},
		})).
		Build()
	if err != nil {
		t.Fatal(err)
	}

	first, err := pipeline.PrepareStep(t.Context(), harness.PrepareStepInput{
		ThreadID: "t1",
		Inputs:   []harness.StepInput{{DedupID: "evt-1"}},
	})
	if err != nil || len(first.InjectedMessages) != 1 {
		t.Fatalf("first prepare = (%+v, %v), want 1 snapshot", first.InjectedMessages, err)
	}

	cwd = ""
	cleared, err := pipeline.PrepareStep(t.Context(), harness.PrepareStepInput{
		ThreadID: "t1",
		Inputs:   []harness.StepInput{{DedupID: "evt-2"}},
		History:  []harness.Message{first.InjectedMessages[0].Message},
	})
	if err != nil || len(cleared.InjectedMessages) != 1 {
		t.Fatalf("cleared prepare = (%+v, %v), want 1 clearing message", cleared.InjectedMessages, err)
	}
	clearMsg := cleared.InjectedMessages[0].Message
	if clearMsg.Text != SnapshotClearedNotice || clearMsg.Source == nil || !clearMsg.Source.Update || len(clearMsg.Source.Sections) != 0 {
		t.Fatalf("unexpected clearing message: %+v", clearMsg)
	}

	stillEmpty, err := pipeline.PrepareStep(t.Context(), harness.PrepareStepInput{
		ThreadID: "t1",
		Inputs:   []harness.StepInput{{DedupID: "evt-3"}},
		History:  []harness.Message{first.InjectedMessages[0].Message, clearMsg},
	})
	if err != nil || len(stillEmpty.InjectedMessages) != 0 {
		t.Fatalf("consecutive empty prepare = (%+v, %v), want 0 injected", stillEmpty.InjectedMessages, err)
	}

	cwd = "/workspace/b"
	restored, err := pipeline.PrepareStep(t.Context(), harness.PrepareStepInput{
		ThreadID: "t1",
		Inputs:   []harness.StepInput{{DedupID: "evt-4"}},
		History:  []harness.Message{first.InjectedMessages[0].Message, clearMsg},
	})
	if err != nil || len(restored.InjectedMessages) != 1 || restored.InjectedMessages[0].Message.Source.Update {
		t.Fatalf("restored prepare = (%+v, %v), want 1 non-update snapshot", restored.InjectedMessages, err)
	}
	if !strings.HasPrefix(restored.InjectedMessages[0].Message.Text, "<system-reminder>\n"+SnapshotHeader+"\n\n") {
		t.Fatalf("restored snapshot should use supersession header, got %q", restored.InjectedMessages[0].Message.Text)
	}
}

func TestFormatContextSnapshotEscapesClosingSystemReminderTag(t *testing.T) {
	body, sections := FormatContextSnapshot([]harness.AssembledContext{
		{Name: "custom", Text: "before </system-reminder> middle </SYSTEM-REMINDER > after"},
	}, false)
	if len(sections) != 1 {
		t.Fatalf("sections len = %d, want 1", len(sections))
	}
	want := "<system-reminder>\n" + SnapshotInitialHeader + "\n\nbefore <\\/system-reminder> middle <\\/SYSTEM-REMINDER > after\n</system-reminder>"
	if body != want {
		t.Fatalf("body = %q, want %q", body, want)
	}
}

func TestSystemPromptRevertedSnapshotWithoutDedupIDIsNotSwallowedAndRetryIsIdempotent(t *testing.T) {
	cwd := "/workspace/a"
	pipeline, err := harness.NewExtensionBuilder().
		Use(New(Config{
			PersistRuntimeContext: true,
			Contexts: []harness.PromptContext{
				{
					Name:     "working-directory",
					Order:    ContextOrderWorkingDirectory,
					Required: true,
					Render: func(context.Context, harness.PromptAssembleInput) (string, error) {
						return "cwd=" + cwd, nil
					},
				},
			},
		})).
		Build()
	if err != nil {
		t.Fatal(err)
	}

	committedIDs := make(map[string]bool)
	var history []harness.Message
	runStep := func(userText string) ([]harness.Message, []harness.InjectedMessage) {
		t.Helper()
		stepHistory := append(slices.Clone(history), harness.UserMessage{Text: userText})
		var seenHistory []harness.Message
		outcome, runErr := pipeline.RunModelStep(t.Context(), harness.ModelStepInput{
			ThreadID: "t1",
			Inputs:   []harness.StepInput{{Message: harness.InputMessage{GroupID: "t1", Content: harness.UserMessage{Text: userText}}}},
			History:  stepHistory,
		}, harness.ModelStepHooks{
			HasMessageID: func(_ context.Context, id string) (bool, error) {
				return committedIDs[id], nil
			},
			Attempt: func(_ context.Context, req harness.ModelRequest) (harness.ModelAttemptResult, error) {
				seenHistory = slices.Clone(req.History)
				return harness.ModelAttemptResult{Completed: harness.ModelCompleted{Message: harness.AssistantMessage{Text: "ok"}}}, nil
			},
		})
		if runErr != nil {
			t.Fatal(runErr)
		}
		for _, item := range outcome.Injected {
			committedIDs[item.ID] = true
		}
		history = append(outcome.FinalHistory, outcome.Completed.Message)
		return seenHistory, outcome.Injected
	}

	retryProbe1, err := pipeline.PrepareStep(t.Context(), harness.PrepareStepInput{
		ThreadID: "t1",
		Inputs:   []harness.StepInput{{Message: harness.InputMessage{GroupID: "t1", Content: harness.UserMessage{Text: "step 1"}}}},
		History:  []harness.Message{harness.UserMessage{Text: "step 1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	retryProbe2, err := pipeline.PrepareStep(t.Context(), harness.PrepareStepInput{
		ThreadID: "t1",
		Inputs:   []harness.StepInput{{Message: harness.InputMessage{GroupID: "t1", Content: harness.UserMessage{Text: "step 1"}}}},
		History:  []harness.Message{harness.UserMessage{Text: "step 1"}},
	})
	if err != nil || len(retryProbe1.InjectedMessages) != 1 || len(retryProbe2.InjectedMessages) != 1 ||
		retryProbe1.InjectedMessages[0].ID != retryProbe2.InjectedMessages[0].ID {
		t.Fatalf("same-step retry IDs diverged: %+v vs %+v", retryProbe1.InjectedMessages, retryProbe2.InjectedMessages)
	}

	_, inj1 := runStep("step 1")
	if len(inj1) != 1 {
		t.Fatalf("step 1 injected = %+v, want 1", inj1)
	}
	cwd = "/workspace/b"
	_, inj2 := runStep("step 2")
	if len(inj2) != 1 {
		t.Fatalf("step 2 injected = %+v, want 1", inj2)
	}
	cwd = "/workspace/a"
	seen3, inj3 := runStep("step 3")
	if len(inj3) != 1 {
		t.Fatalf("step 3 reverted snapshot was swallowed: injected=%+v", inj3)
	}
	if inj3[0].ID == inj1[0].ID {
		t.Fatalf("reverted snapshot reused step 1 ID %q", inj3[0].ID)
	}
	lastMsg, ok := seen3[len(seen3)-1].(harness.UserMessage)
	if !ok || !strings.Contains(lastMsg.Text, "cwd=/workspace/a") {
		t.Fatalf("model did not receive reverted cwd=/workspace/a, last message = %+v", seen3[len(seen3)-1])
	}
}

func TestSystemPromptSuppressRuntimeContextAndOptInInterpolation(t *testing.T) {
	includeOptional := false
	pipeline, err := harness.NewExtensionBuilder().
		Use(New(Config{
			IncludeRuntimeContext: &includeOptional,
			TemplateSections: []TemplateSectionSpec{
				{
					Name:        "literal-agent",
					Order:       OrderAgentInstructions,
					Interpolate: false,
					Text:        "Keep {{literal}} braces.",
				},
				{
					Name:        "templated-platform",
					Order:       OrderPlatform,
					Interpolate: true,
					Text:        "Model={{model}} and lone {{ brace.",
				},
			},
			Contexts: []harness.PromptContext{
				{
					Name:     "required-fact",
					Order:    ContextOrderWorkingDirectory,
					Required: true,
					Render: func(context.Context, harness.PromptAssembleInput) (string, error) {
						return "cwd=/work", nil
					},
				},
				{
					Name:     "optional-fact",
					Order:    ContextOrderSandboxPolicy,
					Required: false,
					Render: func(context.Context, harness.PromptAssembleInput) (string, error) {
						return "optional", nil
					},
				},
			},
			Variables: map[string]VariableProvider{
				"model": func(_ context.Context, input harness.PromptAssembleInput) (string, bool, error) {
					return input.ModelID, true, nil
				},
			},
		})).
		Build()
	if err != nil {
		t.Fatal(err)
	}

	assembled, err := pipeline.AssemblePrompt(t.Context(), harness.PromptAssembleInput{ModelID: "claude-sonnet"})
	if err != nil {
		t.Fatal(err)
	}
	if assembled.System != "Model=claude-sonnet and lone {{ brace.\n\nKeep {{literal}} braces." {
		t.Fatalf("assembled system = %q", assembled.System)
	}
	if assembled.RuntimeReminder != "cwd=/work" {
		t.Fatalf("suppressed runtime reminder = %q, want cwd=/work", assembled.RuntimeReminder)
	}
}

func TestInterpolateRejectsMalformedAndUnknownReferences(t *testing.T) {
	vars := map[string]string{"a": "{{b}}", "b": "expanded"}
	out, err := Interpolate("value={{a}}", vars, "sec")
	if err != nil || out != "value={{b}}" {
		t.Fatalf("substituted value must not rescan: out=%q err=%v", out, err)
	}
	for _, bad := range []string{"{{}}", "{{BadName}}", "{{unknown}}", "{{nested {{x}}}}"} {
		if _, err := Interpolate(bad, vars, "sec"); !errors.Is(err, ErrInvalidTemplate) {
			t.Fatalf("Interpolate(%q) err = %v, want ErrInvalidTemplate", bad, err)
		}
	}
	if _, err := harness.NewExtensionBuilder().Use(New(Config{
		Variables: map[string]VariableProvider{"Bad": nil},
	})).Build(); !errors.Is(err, ErrInvalidTemplate) {
		t.Fatalf("invalid variable registration err = %v, want ErrInvalidTemplate", err)
	}
}

func TestPersistRuntimeContextReinjectsAfterOverflowCompactionRetry(t *testing.T) {
	cwd := "/workspace/v1"
	pipeline, err := harness.NewExtensionBuilder().
		Use(New(Config{
			PersistRuntimeContext: true,
			Contexts: []harness.PromptContext{
				{
					Name:     "cwd",
					Order:    10,
					Required: false,
					Render:   func(context.Context, harness.PromptAssembleInput) (string, error) { return "cwd=" + cwd, nil },
				},
			},
		})).
		UseModelError("overflow-compact", 10, func(_ context.Context, req harness.ModelErrorRequest, _ harness.ModelErrorNext) (harness.ModelErrorDecision, error) {
			cwd = "/workspace/v2"
			return harness.ModelErrorDecision{
				Action: harness.ModelErrorRetry,
				History: []harness.Message{
					harness.UserMessage{
						Text:   "summary",
						Source: &harness.UserMessageSource{Kind: harness.MessageSourceCompactionCheckpoint, CompactionID: "cmp-1"},
					},
					harness.UserMessage{Text: "turn 2"},
				},
				Prompt: req.Prompt,
			}, nil
		}).
		Build()
	if err != nil {
		t.Fatal(err)
	}

	initialHistory := []harness.Message{
		harness.UserMessage{Text: "turn 1"},
		harness.UserMessage{
			Text: SnapshotHeader + "\n\ncwd=/workspace/v1",
			Source: &harness.UserMessageSource{
				Kind:     harness.MessageSourceRuntimeContext,
				Form:     SnapshotForm,
				Sections: []harness.ContextSection{{Name: "cwd", Text: "cwd=/workspace/v1"}},
			},
		},
		harness.AssistantMessage{Text: "ack"},
		harness.UserMessage{Text: "turn 2"},
	}

	var attempts []harness.ModelRequest
	var committed harness.ModelStepCommit
	_, err = pipeline.RunModelStep(t.Context(), harness.ModelStepInput{
		ThreadID: "t-sys-retry",
		ModelID:  "model-a",
		History:  initialHistory,
	}, harness.ModelStepHooks{
		Attempt: func(_ context.Context, req harness.ModelRequest) (harness.ModelAttemptResult, error) {
			attempts = append(attempts, req)
			if len(attempts) == 1 {
				return harness.ModelAttemptResult{}, errors.New("prompt is too long")
			}
			return harness.ModelAttemptResult{Completed: harness.ModelCompleted{Message: harness.AssistantMessage{Text: "done"}}}, nil
		},
		Commit: func(_ context.Context, commit harness.ModelStepCommit) error {
			committed = commit
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 2 {
		t.Fatalf("attempts = %d, want 2", len(attempts))
	}
	if attempts[1].Prompt.RuntimeReminder != "" || len(attempts[1].Prompt.Contexts) != 0 {
		t.Fatalf("retry prompt should keep persisted reminder cleared: %+v", attempts[1].Prompt)
	}
	if len(attempts[1].History) != 3 {
		t.Fatalf("retry history len = %d, want 3 (checkpoint + turn 2 + refreshed runtime context)", len(attempts[1].History))
	}
	refreshed, ok := attempts[1].History[2].(harness.UserMessage)
	if !ok || refreshed.Source == nil || refreshed.Source.Kind != harness.MessageSourceRuntimeContext || !strings.Contains(refreshed.Text, "cwd=/workspace/v2") {
		t.Fatalf("retry refreshed context = %#v, want runtime-context with cwd=/workspace/v2", attempts[1].History[2])
	}
	if len(committed.Injected) != 1 || !strings.Contains(committed.Injected[0].Message.Text, "cwd=/workspace/v2") {
		t.Fatalf("committed injected = %+v, want 1 refreshed runtime-context", committed.Injected)
	}
}
