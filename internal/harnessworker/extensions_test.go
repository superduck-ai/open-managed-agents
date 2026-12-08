package harnessworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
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
	if _, err := worker.WithExtensions(testWorkerExtension{name: cloudharness.BasePromptExtensionName}); !errors.Is(err, cloudharness.ErrInvalidExtension) {
		t.Fatalf("duplicate built-in extension err = %v, want ErrInvalidExtension", err)
	}
}

func TestWorkerStepPipelinePropagatesUnrecoveredModelError(t *testing.T) {
	var seenErrorType string
	var seenAttempt int
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"api_error","message":"upstream failed"}}`))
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
			b.DynamicContext(cloudharness.DynamicContext{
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
	if normal.System != "Base instructions.\n\nExtra policy section." {
		t.Fatalf("normal system = %q", normal.System)
	}
	if !strings.Contains(normal.RuntimeReminder, "<system-reminder>") || !strings.Contains(normal.RuntimeReminder, "<required-context/>") {
		t.Fatalf("normal runtime reminder = %q", normal.RuntimeReminder)
	}

	compaction, err := worker.assemblePrompt(t.Context(), "t1", cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	if compaction.System != "Base instructions.\n\nExtra policy section." {
		t.Fatalf("compaction system = %q", compaction.System)
	}
	if strings.Contains(compaction.RuntimeReminder, "<system-reminder>") || compaction.RuntimeReminder != "<required-context/>" {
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
	pipeline, err := worker.stepPipeline()
	if err != nil {
		t.Fatal(err)
	}
	wantNames := []string{
		cloudharness.BasePromptExtensionName,
		cloudharness.TimeContextExtensionName,
		skillsExtensionName,
		mcpInstructionsExtensionName,
		cloudharness.AutoCompactionExtensionName,
		"custom-pre-step",
	}
	if !slices.Equal(pipeline.ExtensionNames(), wantNames) {
		t.Fatalf("extension names = %v, want %v", pipeline.ExtensionNames(), wantNames)
	}
	claim := db.HarnessTurnClaim{Lease: db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-1"}}}
	inputs := []cloudharness.StepInput{{
		Message: cloudharness.InputMessage{GroupID: "t1", Content: cloudharness.UserMessage{Text: "Go"}},
		DedupID: "evt_1",
	}}
	scopeCtx := withStepScope(t.Context(), stepScope{
		claim:           claim,
		model:           modelConfig{id: "test", prompt: "Base."},
		mcpResolved:     true,
		mcpInstructions: []sessioncontract.HarnessMCPServerInstruction{{ServerName: "docs", Instructions: "Cite sections."}},
	})
	prompt, err := pipeline.AssemblePrompt(scopeCtx, cloudharness.PromptAssembleInput{ThreadID: "t1", ModelID: "test"})
	if err != nil {
		t.Fatal(err)
	}
	decision, err := pipeline.RunPreStep(scopeCtx, cloudharness.PreStepRequest{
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
	if len(decision.InjectedMessages) != 2 ||
		decision.InjectedMessages[0].Message.Source == nil ||
		decision.InjectedMessages[0].Message.Source.Kind != cloudharness.MessageSourceMCPInstructions ||
		decision.InjectedMessages[1].ID != "custom:1" {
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
		cloudharness.UserMessage{Text: "old"},
		cloudharness.AssistantMessage{Text: "reply"},
		cloudharness.UserMessage{Text: "latest"},
	}
	input := cloudharness.StepInput{Message: cloudharness.InputMessage{GroupID: "thread", Content: cloudharness.UserMessage{Text: "latest"}}}
	msg, committed, err := worker.runModelStreamWithResult(t.Context(), claim, cfg, nil, history, []cloudharness.StepInput{input}, nil)
	if err != nil || !committed || msg.Text != "recovered" {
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
