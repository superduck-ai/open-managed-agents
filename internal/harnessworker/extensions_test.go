package harnessworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	compactionbasic "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/basic"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/imageoffload"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/pruner"
	llmfantasy "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm/fantasy"
	llmretry "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm/retry"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/repeatguard"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/skill/toolskill"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/systemprompt"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/timecontext"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/tokenmeter"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

type testWorkerExtension struct {
	name     string
	register func(b *cloudharness.ExtensionBuilder) error
}

func (e testWorkerExtension) Name() string {
	return e.name
}

func (e testWorkerExtension) Register(b *cloudharness.ExtensionBuilder) error {
	if e.register == nil {
		return nil
	}
	return e.register(b)
}

func TestWorkerWithExtensionsRejectsInvalidExtension(t *testing.T) {
	worker := &Worker{}
	if _, err := worker.WithExtensions(nil); !errors.Is(err, cloudharness.ErrInvalidExtension) {
		t.Fatalf("WithExtensions(nil) err = %v, want ErrInvalidExtension", err)
	}
	if _, err := worker.WithExtensions(testWorkerExtension{name: systemprompt.ExtensionName}); !errors.Is(err, cloudharness.ErrInvalidExtension) {
		t.Fatalf("duplicate built-in extension err = %v, want ErrInvalidExtension", err)
	}
}

func TestWorkerStepPipelinePropagatesUnrecoveredModelError(t *testing.T) {
	var seenErrorType string
	var seenAttempt int
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"upstream rejected"}}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	worker, starter := newDirectTestWorker(server.URL)
	if _, err := worker.WithExtensions(testWorkerExtension{
		name: "observe-error",
		register: func(b *cloudharness.ExtensionBuilder) error {
			b.UseModelError("observe-error", 100, func(ctx context.Context, req cloudharness.ModelErrorRequest, next cloudharness.ModelErrorNext) (cloudharness.ModelErrorDecision, error) {
				seenErrorType = req.ErrorType
				seenAttempt = req.Attempt
				return next(ctx, req)
			})
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-err"}},
		CodeSession: db.CodeSession{ExternalID: "test", Model: "test"},
	}
	cfg := modelConfig{id: "test", prompt: "Work.", maxOutputTokens: 1024, contextWindow: 128_000}
	msg := cloudharness.UserMessage{Text: "hello"}
	input := cloudharness.StepInput{Message: cloudharness.InputMessage{GroupID: "thread", Content: msg}}
	if err := worker.runModelStream(t.Context(), claim, cfg, nil, []cloudharness.Message{msg}, []cloudharness.StepInput{input}, nil); err == nil {
		t.Fatal("expected unrecovered model error to fail")
	}
	if seenAttempt != 0 || seenErrorType != "http_error" {
		t.Fatalf("observed attempt=%d errorType=%q, want 0 and http_error", seenAttempt, seenErrorType)
	}
	frames := starter.latestFrames()
	if len(frames) == 0 || frames[len(frames)-1].Result == nil || frames[len(frames)-1].Result.Facts.ErrorType != "http_error" {
		t.Fatalf("unexpected error settlement frames: %+v", frames)
	}
}

func TestWorkerPromptExtensionsAssembleAndSuppressOptionalOnCompaction(t *testing.T) {
	worker := &Worker{}
	if _, err := worker.WithExtensions(testWorkerExtension{
		name: "custom-prompt",
		register: func(b *cloudharness.ExtensionBuilder) error {
			b.PromptSection(cloudharness.PromptSection{
				Name:  "system:extra",
				Order: 200,
				Render: func(context.Context, cloudharness.PromptAssembleInput) (string, error) {
					return "Extra policy section.", nil
				},
			})
			b.PromptContext(cloudharness.PromptContext{
				Name:     "context:optional-tag",
				Order:    100,
				Required: false,
				Render: func(context.Context, cloudharness.PromptAssembleInput) (string, error) {
					return "<optional-context/>", nil
				},
			})
			b.PromptContext(cloudharness.PromptContext{
				Name:     "context:required-tag",
				Order:    200,
				Required: true,
				Render: func(context.Context, cloudharness.PromptAssembleInput) (string, error) {
					return "<required-context/>", nil
				},
			})
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	cfg := modelConfig{id: "test", prompt: "Base instructions."}
	normal, err := worker.assemblePrompt(t.Context(), "t1", cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	if normal.System != "Base instructions.\n\nExtra policy section." ||
		strings.Contains(normal.System, "<system-reminder>") ||
		strings.Contains(normal.System, "Runtime time context") {
		t.Fatalf("normal system = %q", normal.System)
	}
	if !strings.Contains(normal.RuntimeReminder, "<optional-context/>") || !strings.Contains(normal.RuntimeReminder, "<required-context/>") {
		t.Fatalf("normal runtime reminder = %q", normal.RuntimeReminder)
	}

	compaction, err := worker.assemblePrompt(t.Context(), "t1", cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	if compaction.System != "Base instructions.\n\nExtra policy section." {
		t.Fatalf("compaction system = %q", compaction.System)
	}
	if strings.Contains(compaction.RuntimeReminder, "<optional-context/>") || compaction.RuntimeReminder != "<required-context/>" {
		t.Fatalf("compaction runtime reminder = %q, want only <required-context/>", compaction.RuntimeReminder)
	}
}

func TestWorkerPreStepPipelineRunsBuiltInAndCustomExtensions(t *testing.T) {
	worker := &Worker{}
	if _, err := worker.WithExtensions(testWorkerExtension{
		name: "custom-pre-step",
		register: func(b *cloudharness.ExtensionBuilder) error {
			b.UsePreStep("custom-pre-step", 300, func(ctx context.Context, req cloudharness.PreStepRequest, next cloudharness.PreStepNext) (cloudharness.PreStepDecision, error) {
				req.Prompt.System += "\nCustom pre-step note."
				decision, err := next(ctx, req)
				if err != nil {
					return decision, err
				}
				decision.InjectedMessages = append(decision.InjectedMessages, cloudharness.InjectedMessage{
					ID:      "custom:1",
					Message: cloudharness.UserMessage{Text: "custom note"},
				})
				return decision, nil
			})
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	claim := db.HarnessTurnClaim{Lease: db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-1"}}}
	inputs := []cloudharness.StepInput{{
		Message: cloudharness.InputMessage{GroupID: "t1", Content: cloudharness.UserMessage{Text: "Go"}},
		DedupID: "evt_1",
	}}
	step, err := worker.newStepExecution(t.Context(), stepParams{
		claim:           claim,
		model:           modelConfig{id: "test", prompt: "Base."},
		mcpResolved:     true,
		mcpInstructions: []sessioncontract.HarnessMCPServerInstruction{{ServerName: "docs", Instructions: "Cite sections."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	pipeline := step.pipeline
	wantNames := []string{
		systemprompt.ExtensionName,
		timecontext.OMAExtensionName,
		toolskill.ExtensionName,
		repeatguard.ExtensionName,
		mcpInstructionsExtensionName,
		tokenmeter.ExtensionName,
		imageoffload.ExtensionName,
		pruner.ProjectionExtensionName,
		compactionbasic.ExtensionName,
		llmretry.ExtensionName,
		"custom-pre-step",
	}
	if !slices.Equal(pipeline.ExtensionNames(), wantNames) {
		t.Fatalf("extension names = %v, want %v", pipeline.ExtensionNames(), wantNames)
	}
	prompt, err := pipeline.AssemblePrompt(t.Context(), cloudharness.PromptAssembleInput{ThreadID: "t1", ModelID: "test"})
	if err != nil {
		t.Fatal(err)
	}
	decision, err := pipeline.RunPreStep(t.Context(), cloudharness.PreStepRequest{
		ThreadID: "t1",
		Inputs:   inputs,
		History:  []cloudharness.Message{cloudharness.UserMessage{Text: "Go"}},
		Prompt:   prompt,
	})
	if err != nil {
		t.Fatal(err)
	}
	if decision.Reject || !strings.HasSuffix(decision.Prompt.System, "\nCustom pre-step note.") {
		t.Fatalf("unexpected pre-step prompt decision: %+v", decision)
	}
	if len(decision.InjectedMessages) != 3 ||
		decision.InjectedMessages[0].Message.Source == nil ||
		decision.InjectedMessages[0].Message.Source.Kind != cloudharness.MessageSourceMCPInstructions ||
		decision.InjectedMessages[1].ID != "custom:1" ||
		decision.InjectedMessages[2].Message.Source == nil ||
		decision.InjectedMessages[2].Message.Source.Kind != cloudharness.MessageSourceTimeContext ||
		!strings.HasPrefix(decision.InjectedMessages[2].Message.Text, "\n\n<system-reminder>\n") {
		t.Fatalf("unexpected injected messages order: %+v", decision.InjectedMessages)
	}
}

func TestWorkerModelErrorMiddlewareRecoversAndRetriesInStep(t *testing.T) {
	var attempts atomic.Int32
	var secondRequestMsgs int
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Messages []json.RawMessage `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if attempts.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long"}}`))
			return
		}
		secondRequestMsgs = len(payload.Messages)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []struct {
			name string
			data string
		}{
			{"message_start", `{"type":"message_start","message":{"id":"msg_retry","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":5,"output_tokens":0}}}`},
			{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"recovered"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":0}`},
			{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}`},
			{"message_stop", `{"type":"message_stop"}`},
		} {
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.name, event.data)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	worker, starter := newDirectTestWorker(server.URL)
	if _, err := worker.WithExtensions(testWorkerExtension{
		name: "trim-on-overflow",
		register: func(b *cloudharness.ExtensionBuilder) error {
			b.UseModelError("trim-on-overflow", 100, func(ctx context.Context, req cloudharness.ModelErrorRequest, next cloudharness.ModelErrorNext) (cloudharness.ModelErrorDecision, error) {
				if req.Attempt == 0 && req.ErrorType == "http_error" && !req.Streamed && len(req.History) > 1 {
					return cloudharness.ModelErrorDecision{
						Action:  cloudharness.ModelErrorRetry,
						History: req.History[len(req.History)-1:],
						Prompt:  req.Prompt,
					}, nil
				}
				return next(ctx, req)
			})
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-retry"}},
		CodeSession: db.CodeSession{ExternalID: "test", Model: "test"},
	}
	cfg := modelConfig{id: "test", prompt: "Work.", maxOutputTokens: 1024, contextWindow: 128_000}
	history := []cloudharness.Message{
		cloudharness.UserMessage{Text: "old"}, cloudharness.TextAssistantMessage("reply"), cloudharness.UserMessage{Text: "latest"},
	}
	input := cloudharness.StepInput{Message: cloudharness.InputMessage{GroupID: "thread", Content: cloudharness.UserMessage{Text: "latest"}}}
	msg, committed, err := worker.runModelStreamWithResult(t.Context(), claim, cfg, nil, history, []cloudharness.StepInput{input}, nil)
	if err != nil || !committed || msg.TextContent("\n") != "recovered" {
		t.Fatalf("retry result = (%+v, committed=%t, err=%v)", msg, committed, err)
	}
	if attempts.Load() != 2 || secondRequestMsgs != 1 {
		t.Fatalf("attempts=%d secondRequestMsgs=%d, want 2 and 1", attempts.Load(), secondRequestMsgs)
	}
	if len(starter.sessions) != 1 {
		t.Fatalf("started %d turn sessions across retry, want 1", len(starter.sessions))
	}
	final := starter.latestFrames()[len(starter.latestFrames())-1].Result
	if final == nil || final.Next != codesessions.HarnessModelDone || final.Facts.ErrorType != "" {
		t.Fatalf("unexpected final after retry: %+v", final)
	}
}

func TestWorkerPostModelMiddlewareOverridesCompaction(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "event: message_start\ndata: %s\n\n", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":10,"output_tokens":0}}}`)
		_, _ = fmt.Fprintf(w, "event: content_block_start\ndata: %s\n\n", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
		_, _ = fmt.Fprintf(w, "event: content_block_delta\ndata: %s\n\n", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`)
		_, _ = fmt.Fprintf(w, "event: content_block_stop\ndata: %s\n\n", `{"type":"content_block_stop","index":0}`)
		_, _ = fmt.Fprintf(w, "event: message_delta\ndata: %s\n\n", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`)
		_, _ = fmt.Fprintf(w, "event: message_stop\ndata: %s\n\n", `{"type":"message_stop"}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	worker, starter := newDirectTestWorker(server.URL)
	if _, err := worker.WithExtensions(testWorkerExtension{
		name: "force-compact",
		register: func(b *cloudharness.ExtensionBuilder) error {
			b.UsePostModel("force-compact", 50, func(ctx context.Context, req cloudharness.PostModelRequest, next cloudharness.PostModelNext) (cloudharness.PostModelDecision, error) {
				decision, err := next(ctx, req)
				if err != nil {
					return decision, err
				}
				decision.RequestCompaction = true
				decision.PreCompactionTokens = 42
				return decision, nil
			})
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-post"}},
		CodeSession: db.CodeSession{ExternalID: "test", Model: "test"},
	}
	cfg := modelConfig{id: "test", prompt: "Work.", maxOutputTokens: 1024, contextWindow: 128_000}
	msg := cloudharness.UserMessage{Text: "hi"}
	input := cloudharness.StepInput{Message: cloudharness.InputMessage{GroupID: "thread", Content: msg}}
	if err := worker.runModelStream(t.Context(), claim, cfg, nil, []cloudharness.Message{msg}, []cloudharness.StepInput{input}, nil); err != nil {
		t.Fatal(err)
	}
	final := starter.latestFrames()[len(starter.latestFrames())-1].Result
	if final == nil || !final.Compact || final.PreCompactionTokens != 42 {
		t.Fatalf("post-model override final = %+v, want compact=true preCompactionTokens=42", final)
	}
}

func TestWorkerBuildToolStepProjectsToolsAndGuidance(t *testing.T) {
	worker := &Worker{}
	if _, err := worker.WithExtensions(testWorkerExtension{
		name: "custom-tool",
		register: func(b *cloudharness.ExtensionBuilder) error {
			b.Tool(cloudharness.ToolDefinition{
				Name:        "CustomInspect",
				Description: "Inspect runtime state",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"target":{"type":"string"}}}`),
				Pool:        cloudharness.ToolPoolBuiltin,
				Guidance: &cloudharness.ToolGuidance{
					Section: "tool:custom-inspect",
					Order:   250,
					Text:    "Use CustomInspect for diagnostics.",
				},
			})
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	session := db.Session{
		AgentSnapshot: json.RawMessage(`{"tools":[{"type":"agent_toolset_20260401"}]}`),
	}
	claim := db.HarnessTurnClaim{
		CodeSession: db.CodeSession{Metadata: json.RawMessage(`{"config":{}}`)},
	}
	step, _, err := worker.buildToolStep(t.Context(), session, claim)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := step.Lookup("CustomInspect"); !ok {
		t.Fatal("extension-registered tool missing from ToolStep")
	}
	if bashDef, ok := step.Lookup("Bash"); !ok || bashDef.Pool != cloudharness.ToolPoolSandbox {
		t.Fatalf("Bash tool definition = (%+v, %t), want sandbox pool", bashDef, ok)
	}
	projected, err := llmfantasy.ProjectToolStep(step)
	if err != nil || len(projected) != len(step.Schemas()) {
		t.Fatalf("ProjectToolStep = (%d tools, %v), want %d", len(projected), err, len(step.Schemas()))
	}
	assembled, err := worker.assemblePromptWithTools(t.Context(), "t1", modelConfig{id: "test", prompt: "Base."}, step, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(assembled.System, "Use CustomInspect for diagnostics.") {
		t.Fatalf("assembled prompt missing tool guidance: %q", assembled.System)
	}
}

func TestWorkerLayeredSystemPromptAndDeterministicToolOrder(t *testing.T) {
	worker := &Worker{
		directRuntime: fakeDirectRuntime{
			mcpTools: func(_ context.Context, _ db.HarnessTurnClaim) (sessioncontract.HarnessMCPToolsResponse, error) {
				return sessioncontract.HarnessMCPToolsResponse{
					Tools: []sessioncontract.HarnessMCPToolDefinition{
						{Name: "mcp__zeta__query", Description: "z", InputSchema: json.RawMessage(`{"type":"object"}`)},
						{Name: "mcp__alpha__get", Description: "a", InputSchema: json.RawMessage(`{"type":"object"}`)},
					},
				}, nil
			},
		},
	}
	coreTools, err := worker.baseToolRegistry()
	if err != nil {
		t.Fatal(err)
	}
	_ = coreTools

	session := db.Session{
		AgentSnapshot: json.RawMessage(`{
			"tools":[{"type":"agent_toolset_20260401","configs":[{"name":"ask_user_question","enabled":true,"permission_policy":{"type":"always_allow"}}]}],
			"skills":[{"type":"custom","skill_id":"skill_pdf"}],
			"mcp_servers":[{"type":"url","name":"docs","url":"https://example.com/mcp"}]
		}`),
	}
	claim := db.HarnessTurnClaim{
		Lease: db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-order"}},
		CodeSession: db.CodeSession{
			ExternalID: "cs_order",
			Model:      "main-model",
			WorkDir:    "/workspace",
			Metadata: json.RawMessage(`{
				"config":{
					"system_prompt":"  Keep {{agent}} literal.",
					"append_system_prompt":"# Managed-agent environment\n\nLimited.",
					"memory_catalog_prompt":"<attached_memory_stores/>",
					"subagents":{"inlineAgents":true}
				}
			}`),
		},
	}

	step, _, err := worker.buildToolStep(t.Context(), session, claim)
	if err != nil {
		t.Fatal(err)
	}
	gotNames := make([]string, 0, len(step.Schemas()))
	for _, schema := range step.Schemas() {
		gotNames = append(gotNames, schema.Name)
	}
	wantNames := []string{
		"Bash", "Read", "Write", "Edit", "Grep", "Glob",
		"AskUserQuestion",
		"web_fetch", "web_search",
		"interrupt_agent", "list_agents", "send_message", "skill", "subagent",
		"mcp__alpha__get", "mcp__zeta__query",
	}
	if !slices.Equal(gotNames, wantNames) {
		t.Fatalf("buildToolStep schemas = %v, want %v", gotNames, wantNames)
	}

	_, legacyPrompt, err := codesessions.HarnessModelConfiguration(claim, session.AgentSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	_, layers, err := codesessions.HarnessModelPromptConfiguration(claim, session.AgentSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	assembled, err := worker.assemblePrompt(t.Context(), "t1", modelConfig{
		id:           "main-model",
		prompt:       layers.Render(),
		promptLayers: layers,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if assembled.System != legacyPrompt {
		t.Fatalf("layered prompt mismatch:\ngot:\n%s\nwant:\n%s", assembled.System, legacyPrompt)
	}
	sectionNames := make([]string, 0, len(assembled.Sections))
	for _, sec := range assembled.Sections {
		sectionNames = append(sectionNames, sec.Name)
	}
	wantSections := []string{
		omaPlatformSectionName,
		omaEnvironmentSectionName,
		omaInstructionsSectionName,
		omaSessionSectionName,
	}
	if !slices.Equal(sectionNames, wantSections) {
		t.Fatalf("section order without tools = %v, want %v", sectionNames, wantSections)
	}

	assembledWithTools, err := worker.assemblePromptWithTools(t.Context(), "t1", modelConfig{
		id:           "main-model",
		prompt:       layers.Render(),
		promptLayers: layers,
	}, step, false)
	if err != nil {
		t.Fatal(err)
	}
	toolSectionNames := make([]string, 0, len(assembledWithTools.Sections))
	for _, sec := range assembledWithTools.Sections {
		toolSectionNames = append(toolSectionNames, sec.Name)
	}
	wantToolSections := []string{
		omaPlatformSectionName,
		omaEnvironmentSectionName,
		"tool:subagent",
		omaInstructionsSectionName,
		omaSessionSectionName,
	}
	if !slices.Equal(toolSectionNames, wantToolSections) {
		t.Fatalf("section order with tools = %v, want %v", toolSectionNames, wantToolSections)
	}
	if !strings.Contains(assembledWithTools.System, "## Delegating to subagents") ||
		!strings.Contains(assembledWithTools.System, "interrupt_agent") ||
		!strings.Contains(assembledWithTools.System, "send_message with agent") {
		t.Fatalf("assembled prompt with tools missing migrated delegation guidance:\n%s", assembledWithTools.System)
	}
}

func TestWorkerHistoryProjectorComposesBuiltInMediaAndImageOffload(t *testing.T) {
	worker := &Worker{}
	if _, err := worker.WithExtensions(imageoffload.NewRecentLimitExtension("image-offload", 200, 1, "[omitted]")); err != nil {
		t.Fatal(err)
	}
	stepExec, err := worker.newStepExecution(t.Context(), stepParams{})
	if err != nil {
		t.Fatal(err)
	}
	history := []cloudharness.Message{
		cloudharness.UserMessage{
			Text: "old",
			Blocks: []cloudharness.UserContentBlock{
				{Type: "image", MediaType: "image/png", Data: "aW1nMQ=="},
			},
		},
		cloudharness.UserMessage{
			Text: "new",
			Blocks: []cloudharness.UserContentBlock{
				{Type: "image", MediaType: "image/png", Data: "aW1nMg=="},
			},
		},
	}
	projected, err := stepExec.pipeline.ProjectHistory(t.Context(), cloudharness.HistoryProjectionInput{ThreadID: "t1", ModelID: "test"}, history)
	if err != nil {
		t.Fatal(err)
	}
	if projected[0].(cloudharness.UserMessage).Blocks[0].Type != "text" || projected[0].(cloudharness.UserMessage).Blocks[0].Text != "[omitted]" {
		t.Fatalf("expected older image to be offloaded: %+v", projected[0])
	}
	if projected[1].(cloudharness.UserMessage).Blocks[0].Type != "image" {
		t.Fatalf("expected latest image to remain: %+v", projected[1])
	}
}

func TestWorkerTurnStoppingRunsOnNaturalStopAndSkipsToolCalls(t *testing.T) {
	var dispatched []cloudharness.InjectedMessage
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "event: message_start\ndata: %s\n\n", `{"type":"message_start","message":{"id":"msg_stop","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":5,"output_tokens":0}}}`)
		_, _ = fmt.Fprintf(w, "event: content_block_start\ndata: %s\n\n", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
		_, _ = fmt.Fprintf(w, "event: content_block_delta\ndata: %s\n\n", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"draft"}}`)
		_, _ = fmt.Fprintf(w, "event: content_block_stop\ndata: %s\n\n", `{"type":"content_block_stop","index":0}`)
		_, _ = fmt.Fprintf(w, "event: message_delta\ndata: %s\n\n", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}`)
		_, _ = fmt.Fprintf(w, "event: message_stop\ndata: %s\n\n", `{"type":"message_stop"}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	worker, starter := newDirectTestWorker(server.URL)
	if _, err := worker.WithExtensions(testWorkerExtension{
		name: "verify-goal",
		register: func(b *cloudharness.ExtensionBuilder) error {
			b.UseTurnStopping("verify-goal", 100, func(_ context.Context, input cloudharness.TurnStoppingInput) (cloudharness.TurnStoppingDecision, error) {
				if input.Assistant.TextContent("\n") == "draft" {
					return cloudharness.TurnStoppingDecision{
						ContinueMessages: []cloudharness.InjectedMessage{{
							ID:      "goal:1",
							Message: cloudharness.UserMessage{Text: "check deliverables"},
						}},
					}, nil
				}
				return cloudharness.TurnStoppingDecision{}, nil
			})
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	worker.WithTurnContinuationHandler(func(_ context.Context, _ db.HarnessTurnClaim, messages []cloudharness.InjectedMessage) error {
		dispatched = append(dispatched, messages...)
		return nil
	})
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-stop"}},
		CodeSession: db.CodeSession{ExternalID: "test", Model: "test"},
	}
	cfg := modelConfig{id: "test", prompt: "Work.", maxOutputTokens: 1024, contextWindow: 128_000}
	msg := cloudharness.UserMessage{Text: "go"}
	input := cloudharness.StepInput{Message: cloudharness.InputMessage{GroupID: "thread", Content: msg}}
	if err := worker.runModelStream(t.Context(), claim, cfg, nil, []cloudharness.Message{msg}, []cloudharness.StepInput{input}, nil); err != nil {
		t.Fatal(err)
	}
	if len(dispatched) != 1 || dispatched[0].ID != "goal:1" || dispatched[0].Message.Text != "check deliverables" {
		t.Fatalf("dispatched continuations = %+v, want goal:1", dispatched)
	}
	frames := starter.latestFrames()
	if len(frames) == 0 || frames[len(frames)-1].Result == nil || len(frames[len(frames)-1].Result.ContinueMessages) != 1 || frames[len(frames)-1].Result.ContinueMessages[0].ID != "goal:1" {
		t.Fatalf("committed final ContinueMessages = %+v, want [goal:1]", frames)
	}

	claim.TurnContinuations = db.HarnessMaxTurnContinuations
	if err := worker.runModelStream(t.Context(), claim, cfg, nil, []cloudharness.Message{msg}, []cloudharness.StepInput{input}, nil); err != nil {
		t.Fatal(err)
	}
	cappedFrames := starter.latestFrames()
	if len(cappedFrames) == 0 || cappedFrames[len(cappedFrames)-1].Result == nil || len(cappedFrames[len(cappedFrames)-1].Result.ContinueMessages) != 0 {
		t.Fatalf("at continuation cap, final ContinueMessages = %+v, want empty", cappedFrames)
	}
}

func TestWorkerBasicCompactionAndPrunerRecoverHTTPContextOverflow(t *testing.T) {
	var attempts atomic.Int32
	var secondRequestMsgs int
	var secondRequestBody string
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Messages []json.RawMessage `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if attempts.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long"}}`))
			return
		}
		secondRequestMsgs = len(payload.Messages)
		rawMsgs, _ := json.Marshal(payload.Messages)
		secondRequestBody = string(rawMsgs)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []struct {
			name string
			data string
		}{
			{"message_start", `{"type":"message_start","message":{"id":"msg_compact","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":5,"output_tokens":0}}}`},
			{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"compacted ok"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":0}`},
			{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}`},
			{"message_stop", `{"type":"message_stop"}`},
		} {
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.name, event.data)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	threshold, head, tail := 50, 4, 3
	toolPruner, err := pruner.New(pruner.Config{
		ThresholdChars: &threshold,
		HeadChars:      &head,
		TailChars:      &tail,
	})
	if err != nil {
		t.Fatal(err)
	}
	headroom, maxTok := 0, 1024
	basicEngine, err := compactionbasic.NewEngine(compactionbasic.Options{
		Name:     "custom-compaction-basic",
		Priority: 150,
		Config: compactionbasic.Config{
			PolicyConfig: compactionbasic.PolicyConfig{
				HeadroomTokens: &headroom,
				MaxTokens:      &maxTok,
			},
		},
		Pruner: toolPruner,
		Summarizer: compactionbasic.SummarizerFunc(func(_ context.Context, _ compactionbasic.SummarizationInput) (compactionbasic.SummaryResult, error) {
			return compactionbasic.SummaryResult{Summary: "handoff"}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	worker, starter := newDirectTestWorker(server.URL)
	if _, err := worker.WithExtensions(basicEngine); err != nil {
		t.Fatal(err)
	}
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-basic-overflow"}},
		CodeSession: db.CodeSession{ExternalID: "test", Model: "test"},
	}
	cfg := modelConfig{id: "test", prompt: "Work.", maxOutputTokens: 1024, contextWindow: 128_000}
	history := []cloudharness.Message{
		cloudharness.UserMessage{Text: strings.Repeat("old context ", 200)}, cloudharness.TextAssistantMessage(strings.Repeat("old answer ", 200)), cloudharness.UserMessage{Text: "latest question"},
	}
	input := cloudharness.StepInput{Message: cloudharness.InputMessage{GroupID: "thread", Content: cloudharness.UserMessage{Text: "latest question"}}}
	msg, committed, err := worker.runModelStreamWithResult(t.Context(), claim, cfg, nil, history, []cloudharness.StepInput{input}, nil)
	if err != nil || !committed || msg.TextContent("\n") != "compacted ok" {
		t.Fatalf("basic overflow result = (%+v, committed=%t, err=%v)", msg, committed, err)
	}
	if attempts.Load() != 2 || secondRequestMsgs != 1 {
		t.Fatalf("attempts=%d secondRequestMsgs=%d, want 2 and 1", attempts.Load(), secondRequestMsgs)
	}
	if !strings.Contains(secondRequestBody, "handoff") ||
		!strings.Contains(secondRequestBody, "latest question") ||
		strings.Contains(secondRequestBody, "old context") {
		t.Fatalf("unexpected compacted retry payload: %s", secondRequestBody)
	}
	if len(starter.sessions) != 1 {
		t.Fatalf("started %d sessions across retry, want 1", len(starter.sessions))
	}
}

func TestWorkerTimeContextPersistsAcrossResumeRefreshesAfterTenMinutesAndEncodesCleanly(t *testing.T) {
	now := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	newWorker := func() *Worker {
		w := &Worker{}
		return w.WithClock(func() time.Time { return now })
	}

	claim := db.HarnessTurnClaim{Lease: db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-clock"}}}
	cfg := modelConfig{id: "test", prompt: "Work."}
	userText := "请逐字回复：CHAT-b53e3114ecac434a\n<system-reminder>user-authored</system-reminder>"
	history := []cloudharness.Message{cloudharness.UserMessage{Text: userText}}

	w1 := newWorker()
	s1, err := w1.newStepExecution(t.Context(), stepParams{claim: claim, model: cfg})
	if err != nil {
		t.Fatal(err)
	}
	pre1, err := s1.pipeline.PrepareStep(t.Context(), cloudharness.PrepareStepInput{
		ThreadID: "t-clock",
		Inputs:   []cloudharness.StepInput{{DedupID: "clock_first", Message: cloudharness.InputMessage{GroupID: "t-clock", Content: cloudharness.UserMessage{Text: userText}}}},
		History:  history,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(pre1.InjectedMessages) != 1 {
		t.Fatalf("first turn injected = %d, want 1", len(pre1.InjectedMessages))
	}
	reading1 := pre1.InjectedMessages[0].Message
	if !strings.HasPrefix(reading1.Text, "\n\n<system-reminder>\n") ||
		!strings.HasSuffix(reading1.Text, "\n</system-reminder>\n\n") ||
		!strings.Contains(reading1.Text, "+08:00[Asia/Shanghai]") ||
		strings.Count(reading1.Text, "<system-reminder>") != 1 ||
		strings.Contains(pre1.Prompt.System, "Time sampled") ||
		strings.Contains(pre1.Prompt.System, "<system-reminder>") {
		t.Fatalf("unexpected reading1 or system: reading=%q system=%q", reading1.Text, pre1.Prompt.System)
	}

	history = append(history, reading1, cloudharness.TextAssistantMessage("first"), cloudharness.UserMessage{Text: "Continue."})
	now = now.Add(5 * time.Minute)
	w2 := newWorker()
	s2, err := w2.newStepExecution(t.Context(), stepParams{claim: claim, model: cfg})
	if err != nil {
		t.Fatal(err)
	}
	pre2, err := s2.pipeline.PrepareStep(t.Context(), cloudharness.PrepareStepInput{
		ThreadID: "t-clock",
		Inputs:   []cloudharness.StepInput{{DedupID: "clock_resumed", Message: cloudharness.InputMessage{GroupID: "t-clock", Content: cloudharness.UserMessage{Text: "Continue."}}}},
		History:  history,
	})
	if err != nil || len(pre2.InjectedMessages) != 0 {
		t.Fatalf("resumed turn within 10m = (injected=%d, err=%v), want 0", len(pre2.InjectedMessages), err)
	}

	now = now.Add(6 * time.Minute)
	lastMsgAt := now.Add(-5 * time.Second)
	serverNow3 := now
	claim3 := claim
	claim3.TurnNumber = 7
	claim3.StepNumber = 1
	claim3.Watermark = db.HarnessThreadWatermark{Exists: true, TailSeq: 4, LatestMessageAt: &lastMsgAt, ServerNow: &serverNow3}
	compactedHistory := []cloudharness.Message{
		db.HarnessSummaryMessage("Earlier turns compacted."),
		cloudharness.UserMessage{Text: "What time is it now?"},
	}
	s3, err := w2.newStepExecution(t.Context(), stepParams{claim: claim3, model: cfg})
	if err != nil {
		t.Fatal(err)
	}
	pre3, err := s3.pipeline.PrepareStep(t.Context(), cloudharness.PrepareStepInput{
		ThreadID: "t-clock",
		Inputs:   []cloudharness.StepInput{{DedupID: "clock_refresh", Message: cloudharness.InputMessage{GroupID: "t-clock", Content: cloudharness.UserMessage{Text: "What time is it now?"}}}},
		History:  compactedHistory,
	})
	if err != nil || len(pre3.InjectedMessages) != 1 ||
		!strings.Contains(pre3.InjectedMessages[0].Message.Text, "Time sampled while preparing turn 7, step 1:") ||
		!strings.Contains(pre3.InjectedMessages[0].Message.Text, "Elapsed since the preceding model-visible message: 5s.") {
		t.Fatalf("refreshed turn after compaction with 5s-old preceding message = (%+v, %v)", pre3.InjectedMessages, err)
	}
	if pre3.Prompt.System != pre1.Prompt.System {
		t.Fatalf("system prompt drifted across turns: %q != %q", pre3.Prompt.System, pre1.Prompt.System)
	}

	skewedWorker := (&Worker{}).WithClock(func() time.Time { return now.Add(45 * time.Minute) })
	step2ServerNow := now.Add(12 * time.Minute)
	step2PrevAt := step2ServerNow.Add(-9 * time.Second)
	claim4 := claim3
	claim4.StepNumber = 2
	claim4.Watermark = db.HarnessThreadWatermark{Exists: true, TailSeq: 6, LatestMessageAt: &step2PrevAt, ServerNow: &step2ServerNow}
	sSkew, err := skewedWorker.newStepExecution(t.Context(), stepParams{claim: claim4, model: cfg})
	if err != nil {
		t.Fatal(err)
	}
	pre4, err := sSkew.pipeline.PrepareStep(t.Context(), cloudharness.PrepareStepInput{
		ThreadID: "t-clock",
		Inputs:   []cloudharness.StepInput{{DedupID: "clock_compaction_continue", Message: cloudharness.InputMessage{GroupID: "t-clock", Content: cloudharness.UserMessage{Text: "Continue after compaction."}}}},
		History:  []cloudharness.Message{db.HarnessSummaryMessage("Mid-turn compaction.")},
	})
	if err != nil || len(pre4.InjectedMessages) != 1 ||
		!strings.Contains(pre4.InjectedMessages[0].Message.Text, "Time sampled while preparing turn 7, step 2: 2026-12-09T14:23:00+08:00[Asia/Shanghai]") ||
		!strings.Contains(pre4.InjectedMessages[0].Message.Text, "Elapsed since the preceding step context: 9s.") {
		t.Fatalf("compaction continue with persisted step_number and PG server_now = (%+v, %v)", pre4.InjectedMessages, err)
	}

	for _, backend := range []string{llmproviders.Messages, llmproviders.ChatCompletions} {
		t.Run(backend, func(t *testing.T) {
			var captured struct {
				Messages []struct {
					Role    string          `json:"role"`
					Content json.RawMessage `json:"content"`
				} `json:"messages"`
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
					t.Errorf("decode %s body: %v", backend, err)
				}
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"captured"}}`))
			}))
			defer server.Close()
			w := &Worker{}
			modelCfg := modelConfig{id: "test", apiBackend: backend, prompt: "Work.", maxOutputTokens: 1024}
			adapter, err := w.modelWithPrompt(t.Context(), modelCfg, pre1.Prompt, nil, redirectTestClient(server))
			if err != nil {
				t.Fatal(err)
			}
			_, _ = adapter.Complete(t.Context(), []cloudharness.Message{cloudharness.UserMessage{Text: "hello"}, reading1})
			var userTexts []string
			userCount := 0
			for _, msg := range captured.Messages {
				if msg.Role != "user" {
					continue
				}
				userCount++
				var plain string
				if json.Unmarshal(msg.Content, &plain) == nil {
					userTexts = append(userTexts, plain)
					continue
				}
				var blocks []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				}
				if err := json.Unmarshal(msg.Content, &blocks); err != nil {
					t.Fatalf("decode %s user blocks: %v", backend, err)
				}
				for _, b := range blocks {
					if b.Type == "text" {
						userTexts = append(userTexts, b.Text)
					}
				}
			}
			wantUsers := 1
			if backend == llmproviders.ChatCompletions {
				wantUsers = 2
			}
			if userCount != wantUsers || !slices.Equal(userTexts, []string{"hello", reading1.Text}) {
				t.Fatalf("%s wire user messages = (count=%d, texts=%q), want (count=%d, [hello, reading1])", backend, userCount, userTexts, wantUsers)
			}
		})
	}
}

func TestWorkerRunModelStepPreStepRejectSkipsDirectCall(t *testing.T) {
	var upstreamCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	worker, starter := newDirectTestWorker(server.URL)
	if _, err := worker.WithExtensions(testWorkerExtension{
		name: "reject-step",
		register: func(b *cloudharness.ExtensionBuilder) error {
			b.UsePreStep("reject-step", 10, func(context.Context, cloudharness.PreStepRequest, cloudharness.PreStepNext) (cloudharness.PreStepDecision, error) {
				return cloudharness.PreStepDecision{Reject: true, RejectReason: "policy blocked"}, nil
			})
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-reject"}},
		CodeSession: db.CodeSession{ExternalID: "test", Model: "test"},
	}
	cfg := modelConfig{id: "test", prompt: "Work.", maxOutputTokens: 1024, contextWindow: 128_000}
	userMsg := cloudharness.UserMessage{Text: "hello"}
	_, committed, err := worker.runModelStep(t.Context(), modelStepRequest{
		claim:   claim,
		config:  cfg,
		history: []cloudharness.Message{userMsg},
		inputs:  []cloudharness.StepInput{{Message: cloudharness.InputMessage{GroupID: "thread", Content: userMsg}}},
	})
	if !errors.Is(err, cloudharness.ErrStepRejected) || committed {
		t.Fatalf("rejected runModelStep = (committed=%t, err=%v), want ErrStepRejected", committed, err)
	}
	if reason := stepRejectReason(err); reason != "policy blocked" {
		t.Fatalf("stepRejectReason = %q, want %q", reason, "policy blocked")
	}
	if upstreamCalls.Load() != 0 || len(starter.sessions) != 0 {
		t.Fatalf("upstreamCalls=%d sessions=%d, want 0 and 0", upstreamCalls.Load(), len(starter.sessions))
	}
}

type stubRejectTurnStarter struct {
	modelTurnStarter
	rejectedReasons []string
	rejectErr       error
}

func (s *stubRejectTurnStarter) RejectHarnessStep(_ context.Context, _ db.HarnessTurnClaim, reason string) error {
	s.rejectedReasons = append(s.rejectedReasons, reason)
	return s.rejectErr
}

type stubSettleMsg struct {
	stubNakDelayMsg
	acked int
}

func (m *stubSettleMsg) DoubleAck(context.Context) error {
	m.acked++
	return nil
}

func TestWorkerRejectedStepSettlementErrors(t *testing.T) {
	for _, tt := range []struct {
		name    string
		err     error
		handled bool
	}{
		{"lost lease", fmt.Errorf("rejected: %w", db.ErrWorkerEpochMismatch), true},
		{"transient", errors.New("temporary db error"), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			worker := &Worker{turnStarter: &stubRejectTurnStarter{rejectErr: tt.err}, logger: slog.Default()}
			msg := &stubSettleMsg{}
			handled, err := worker.settleRejectedRunning(t.Context(), db.HarnessTurnClaim{}, msg, cloudharness.ErrStepRejected)
			if handled != tt.handled || !errors.Is(err, tt.err) || errors.Is(err, errNeedsRedelivery) != tt.handled {
				t.Fatalf("handled=%t err=%v", handled, err)
			}
			if msg.acked != 0 || len(msg.delays) != 0 {
				t.Fatalf("unexpected delivery mutation: acked=%d delays=%v", msg.acked, msg.delays)
			}
		})
	}
}

func TestWorkerStaleRejectionPreservesRedelivery(t *testing.T) {
	ctx := t.Context()
	queue := harnessTestQueue(t)
	ref := testDeliveryRef()
	info, err := queue.turns.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg := info.Config
	cfg.AckWait = 100 * time.Millisecond
	consumer, err := queue.js.UpdateConsumer(ctx, TurnsStreamName, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := queue.js.Publish(ctx, turnSubject(ref.SessionUUID, ref.ThreadUUID), []byte("turn")); err != nil {
		t.Fatal(err)
	}
	first, err := consumer.Next(jetstream.FetchMaxWait(3 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := consumer.Next(jetstream.FetchMaxWait(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	worker := &Worker{turnStarter: &stubRejectTurnStarter{rejectErr: db.ErrWorkerEpochMismatch}, logger: slog.Default()}
	claim := db.HarnessTurnClaim{Lease: db.HarnessTurnLease{Ref: ref, Epoch: 1}}
	handled, err := worker.settleRejectedRunning(ctx, claim, first, cloudharness.ErrStepRejected)
	if !handled || !errors.Is(err, errNeedsRedelivery) {
		t.Fatalf("stale settlement handled=%t err=%v", handled, err)
	}
	recovered, err := consumer.Next(jetstream.FetchMaxWait(3 * time.Second))
	if err != nil {
		t.Fatalf("unsettled turn lost after takeover: %v", err)
	}
	if err := recovered.DoubleAck(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerBudgetParkEndsDelivery(t *testing.T) {
	if !terminal(db.HarnessWaitingBudget) || terminal("running") || terminal("pending") {
		t.Fatal("only the parked claim should end delivery")
	}
}

func TestWorkerToolResumeWakeDistinctIDSurvivesPriorWakeAck(t *testing.T) {
	ctx := t.Context()
	queue := harnessTestQueue(t)
	ref := testDeliveryRef()
	session := db.Session{UUID: ref.SessionUUID, OrganizationUUID: ref.OrganizationUUID, WorkspaceUUID: ref.WorkspaceUUID}
	sender := queue.InputSender(session)
	consumer := queue.continuations
	message := cloudharness.InputMessage{GroupID: cloudharness.ThreadID(ref.ThreadUUID), Content: cloudharness.ToolResultReady{}}

	toolID := uuid.NewString()
	if err := sender.SendToInputQueue(ctx, message, toolID); err != nil {
		t.Fatal(err)
	}
	first, err := consumer.Next(jetstream.FetchMaxWait(3 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if err := first.DoubleAck(ctx); err != nil {
		t.Fatal(err)
	}

	if err := sender.SendToInputQueue(ctx, message, toolID); err != nil {
		t.Fatal(err)
	}
	if dup, err := consumer.Next(jetstream.FetchMaxWait(150 * time.Millisecond)); err == nil {
		t.Fatalf("expected JetStream to deduplicate reused tool wake ID, got delivery %s", string(dup.Data()))
	}

	wakeID := uuid.NewString()
	if err := sender.SendToInputQueue(ctx, message, wakeID); err != nil {
		t.Fatal(err)
	}
	resumed, err := consumer.Next(jetstream.FetchMaxWait(3 * time.Second))
	if err != nil {
		t.Fatalf("distinct tool resume wake lost: %v", err)
	}
	envelope, err := decodeDelivery(resumed.Data())
	if err != nil || envelope.Kind != toolResultKind || envelope.Turn.UUID != wakeID {
		t.Fatalf("resumed delivery = (%+v, %v), want kind=%q uuid=%q", envelope, err, toolResultKind, wakeID)
	}
	if err := resumed.DoubleAck(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerSettleRejectedStepAcknowledgesWithoutRedelivery(t *testing.T) {
	starter := &stubRejectTurnStarter{}
	worker := &Worker{turnStarter: starter, logger: slog.Default()}
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-reject"}, Epoch: 1},
		CodeSession: db.CodeSession{ExternalID: "cs-1"},
	}
	msg := &stubSettleMsg{}
	handled, err := worker.settleRejectedRunning(t.Context(), claim, msg, fmt.Errorf("wrap: %w", &cloudharness.StepRejectedError{Reason: "policy blocked"}))
	if !handled || err != nil {
		t.Fatalf("settleRejectedRunning = (handled=%t, err=%v), want (true, nil)", handled, err)
	}
	if msg.acked != 1 || len(msg.delays) != 0 {
		t.Fatalf("message acked=%d delays=%v, want acked=1 delays=[]", msg.acked, msg.delays)
	}
	if len(starter.rejectedReasons) != 1 || starter.rejectedReasons[0] != "policy blocked" {
		t.Fatalf("rejectedReasons = %q, want [policy blocked]", starter.rejectedReasons)
	}
}
