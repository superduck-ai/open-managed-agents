package harnessworker

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm"
	llmretry "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm/retry"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
)

func fastWorkerRetryPolicy() llm.RetryPolicy {
	return llm.RetryPolicy{
		Mode:           llm.RetryModeNormal,
		MaxRetries:     4,
		RetryableCodes: llm.DefaultRetryableCodes(),
		InitialDelay:   time.Millisecond,
		MaxDelay:       20 * time.Millisecond,
		JitterRatio:    0,
	}
}

func TestWorkerInlineRetryDenied(t *testing.T) {
	for _, tc := range []struct {
		name   string
		deny   error
		denyAt int32
	}{
		{"budget", db.ErrSessionBudgetReached, 1},
		{"expired", db.ErrWorkerEpochMismatch, 1},
		{"lostAfterRetry", db.ErrWorkerEpochMismatch, 2},
		{"unavailable", errors.New("retry check unavailable"), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts, checks atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				attempts.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"retry"}}`))
			}))
			defer server.Close()
			worker, starter := newDirectTestWorker(server.URL)
			starter.checkRetry = func() error {
				if checks.Add(1) == tc.denyAt {
					return tc.deny
				}
				return nil
			}
			if _, err := worker.WithLLMRetryPolicy(fastWorkerRetryPolicy()); err != nil {
				t.Fatal(err)
			}
			_, committed, err := worker.runModelStep(t.Context(), retryStepRequest())
			if !errors.Is(err, tc.deny) || committed || attempts.Load() != tc.denyAt || checks.Load() != tc.denyAt || len(starter.sessions) != 1 {
				t.Fatalf("committed=%t sends=%d checks=%d sessions=%d err=%v", committed, attempts.Load(), checks.Load(), len(starter.sessions), err)
			}
			frames := starter.latestFrames()
			if errors.Is(tc.deny, db.ErrSessionBudgetReached) {
				if len(frames) != 2 || frames[1].Result == nil || frames[1].Result.TerminalError || frames[1].Result.Facts.ErrorType == "" {
					t.Fatalf("budget close: %+v", frames)
				}
			} else if len(frames) != 1 {
				t.Fatalf("unexpected commit: %+v", frames)
			}
		})
	}
}

func TestWorkerTransientHTTP429And500RecoverInStep(t *testing.T) {
	var attempts atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, _ *http.Request) {
		switch attempts.Add(1) {
		case 1:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After-Ms", "5")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"rate limited"}}`))
		case 2:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"api_error","message":"temporary 500"}}`))
		default:
			writeTestMessagesSSE(w, "recovered ok")
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	worker, starter := newDirectTestWorker(server.URL)
	var checks atomic.Int32
	starter.checkRetry = func() error { checks.Add(1); return nil }
	if _, err := worker.WithLLMRetryPolicy(fastWorkerRetryPolicy()); err != nil {
		t.Fatal(err)
	}
	msg, committed, err := worker.runModelStep(t.Context(), retryStepRequest())
	if err != nil || !committed || msg.TextContent("\n") != "recovered ok" {
		t.Fatalf("runModelStep = (msg=%+v, committed=%t, err=%v), want committed recovered ok", msg, committed, err)
	}
	if checks.Load() != 2 {
		t.Fatalf("retry checks = %d", checks.Load())
	}
	if attempts.Load() != 3 {
		t.Fatalf("upstream attempts = %d, want 3", attempts.Load())
	}
	if len(starter.sessions) != 1 {
		t.Fatalf("turn sessions opened = %d, want 1", len(starter.sessions))
	}
}

func retryStepRequest() modelStepRequest {
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-retry-http"}},
		CodeSession: db.CodeSession{ExternalID: "cs_1", Model: "anthropic/test"},
	}
	cfg := modelConfig{
		id:              "test",
		prompt:          "Work.",
		maxOutputTokens: 1024,
		contextWindow:   128_000,
		selected:        &llmproviders.CatalogModel{Provider: db.LLMProvider{Slug: "anthropic"}},
	}
	userMsg := cloudharness.UserMessage{Text: "hello"}
	return modelStepRequest{
		claim:   claim,
		config:  cfg,
		history: []cloudharness.Message{userMsg},
		inputs:  []cloudharness.StepInput{{Message: cloudharness.InputMessage{GroupID: "thread", Content: userMsg}}},
	}
}

func TestWorkerRetriesInvalidToolArguments(t *testing.T) {
	var attempts atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, _ *http.Request) {
		switch attempts.Add(1) {
		case 1:
			w.Header().Set("Content-Type", "text/event-stream")
			for _, event := range []struct {
				name string
				data string
			}{
				{"message_start", `{"type":"message_start","message":{"id":"msg_2","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":10,"output_tokens":0}}}`},
				{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}}`},
				{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"command\":"}}`},
				{"content_block_stop", `{"type":"content_block_stop","index":0}`},
				{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":3}}`},
				{"message_stop", `{"type":"message_stop"}`},
			} {
				_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.name, event.data)
			}
		default:
			writeTestMessagesSSE(w, "clean second attempt")
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	worker, starter := newDirectTestWorker(server.URL)
	if _, err := worker.WithLLMRetryPolicy(fastWorkerRetryPolicy()); err != nil {
		t.Fatal(err)
	}
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-retry-degenerate"}},
		CodeSession: db.CodeSession{ExternalID: "cs_2", Model: "anthropic/test"},
	}
	cfg := modelConfig{
		id:              "test",
		prompt:          "Work.",
		maxOutputTokens: 1024,
		contextWindow:   128_000,
		selected:        &llmproviders.CatalogModel{Provider: db.LLMProvider{Slug: "anthropic"}},
	}
	userMsg := cloudharness.UserMessage{Text: "hello"}
	step := modelStepRequest{
		claim:   claim,
		config:  cfg,
		tools:   []cloudharness.ToolSchema{{Name: "Bash"}},
		history: []cloudharness.Message{userMsg},
		inputs:  []cloudharness.StepInput{{Message: cloudharness.InputMessage{GroupID: "thread", Content: userMsg}}},
	}
	_, committed, err := worker.runModelStep(t.Context(), step)
	var deferred *llmretry.DeferredRetryError
	if committed || !errors.As(err, &deferred) || attempts.Load() != 1 {
		t.Fatalf("metered failure must settle before retry: committed=%t attempts=%d err=%v", committed, attempts.Load(), err)
	}
	frames := starter.latestFrames()
	last := frames[len(frames)-1].Result
	if last == nil || last.DeferredRetry == nil || int64Value(last.Facts.Usage.InputTokens) != 10 || int64Value(last.Facts.Usage.OutputTokens) != 3 {
		t.Fatalf("missing failed attempt usage: %+v", last)
	}
	step.claim.LLMRetry = last.DeferredRetry
	step.claim.Lease.Epoch++
	msg, committed, err := worker.runModelStep(t.Context(), step)
	if err != nil || !committed || msg.TextContent("\n") != "clean second attempt" {
		t.Fatalf("runModelStep = (msg=%+v, committed=%t, err=%v)", msg, committed, err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}
}

func TestWorkerAcceptsEmptyAndReasoningOnlyStop(t *testing.T) {
	cases := []struct {
		name      string
		events    []struct{ name, data string }
		wantThink bool
	}{
		{
			name: "empty stop",
			events: []struct{ name, data string }{
				{"message_start", `{"type":"message_start","message":{"id":"msg_empty","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":10,"output_tokens":0}}}`},
				{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":0}}`},
				{"message_stop", `{"type":"message_stop"}`},
			},
		},
		{
			name: "reasoning only stop",
			events: []struct{ name, data string }{
				{"message_start", `{"type":"message_start","message":{"id":"msg_think","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":10,"output_tokens":0}}}`},
				{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`},
				{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"quietly done"}}`},
				{"content_block_stop", `{"type":"content_block_stop","index":0}`},
				{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`},
				{"message_stop", `{"type":"message_stop"}`},
			},
			wantThink: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, _ *http.Request) {
				attempts.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				for _, event := range tc.events {
					_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.name, event.data)
				}
			})
			server := httptest.NewServer(mux)
			defer server.Close()

			worker, starter := newDirectTestWorker(server.URL)
			if _, err := worker.WithLLMRetryPolicy(fastWorkerRetryPolicy()); err != nil {
				t.Fatal(err)
			}
			claim := db.HarnessTurnClaim{
				Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-empty-stop"}},
				CodeSession: db.CodeSession{ExternalID: "cs_empty", Model: "anthropic/test"},
			}
			cfg := modelConfig{
				id:              "test",
				prompt:          "Work.",
				maxOutputTokens: 1024,
				contextWindow:   128_000,
				selected:        &llmproviders.CatalogModel{Provider: db.LLMProvider{Slug: "anthropic"}},
			}
			userMsg := cloudharness.UserMessage{Text: "hello"}
			msg, committed, err := worker.runModelStep(t.Context(), modelStepRequest{
				claim:   claim,
				config:  cfg,
				history: []cloudharness.Message{userMsg},
				inputs:  []cloudharness.StepInput{{Message: cloudharness.InputMessage{GroupID: "thread", Content: userMsg}}},
			})
			if err != nil || !committed {
				t.Fatalf("runModelStep = (msg=%+v, committed=%t, err=%v)", msg, committed, err)
			}
			if attempts.Load() != 1 {
				t.Fatalf("attempts = %d, want 1", attempts.Load())
			}
			reasoning := msg.ReasoningBlocks()
			if tc.wantThink && (len(reasoning) != 1 || reasoning[0].Text != "quietly done") {
				t.Fatalf("reasoning = %+v, want quietly done", reasoning)
			}
			if !tc.wantThink && msg.HasContent() {
				t.Fatalf("msg = %+v, want empty assistant message", msg)
			}
			frames := starter.latestFrames()
			if len(frames) == 0 || frames[len(frames)-1].Result == nil || frames[len(frames)-1].Result.Next != codesessions.HarnessModelDone {
				t.Fatalf("final frame = %+v, want HarnessModelDone", frames)
			}
		})
	}
}

func TestWorkerDoesNotRetryAfterVisibleStreamOutput(t *testing.T) {
	var attempts atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []struct {
			name string
			data string
		}{
			{"message_start", `{"type":"message_start","message":{"id":"msg_partial","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":10,"output_tokens":0}}}`},
			{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial preview"}}`},
			{"error", `{"type":"error","error":{"type":"overloaded_error","message":"overloaded mid stream"}}`},
		} {
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.name, event.data)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	worker, starter := newDirectTestWorker(server.URL)
	if _, err := worker.WithLLMRetryPolicy(fastWorkerRetryPolicy()); err != nil {
		t.Fatal(err)
	}
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-no-retry-streamed"}},
		CodeSession: db.CodeSession{ExternalID: "cs_3", Model: "anthropic/test"},
	}
	cfg := modelConfig{
		id:              "test",
		prompt:          "Work.",
		maxOutputTokens: 1024,
		contextWindow:   128_000,
		selected:        &llmproviders.CatalogModel{Provider: db.LLMProvider{Slug: "anthropic"}},
	}
	userMsg := cloudharness.UserMessage{Text: "hello"}
	_, committed, err := worker.runModelStep(t.Context(), modelStepRequest{
		claim:   claim,
		config:  cfg,
		history: []cloudharness.Message{userMsg},
		inputs:  []cloudharness.StepInput{{Message: cloudharness.InputMessage{GroupID: "thread", Content: userMsg}}},
	})
	if err == nil || committed {
		t.Fatalf("expected failure without commit, got committed=%t err=%v", committed, err)
	}
	if attempts.Load() != 1 {
		t.Fatalf("streamed failure must not retry, got attempts=%d", attempts.Load())
	}
	frames := starter.latestFrames()
	sawDelta := false
	for _, frame := range frames {
		if frame.Type == codesessions.HarnessTextDelta && frame.Text == "partial preview" {
			sawDelta = true
		}
	}
	if !sawDelta {
		t.Fatalf("expected partial text delta to have streamed before error: %+v", frames)
	}
}

func TestWorkerStalledStreamTriggersIdleTimeoutAndRetries(t *testing.T) {
	var attempts atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			<-r.Context().Done()
			return
		}
		writeTestMessagesSSE(w, "after timeout")
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	worker, _ := newDirectTestWorker(server.URL)
	worker.WithModelTimeouts(35*time.Millisecond, 35*time.Millisecond, time.Minute)
	if _, err := worker.WithLLMRetryPolicy(fastWorkerRetryPolicy()); err != nil {
		t.Fatal(err)
	}
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-idle-timeout"}},
		CodeSession: db.CodeSession{ExternalID: "cs_4", Model: "anthropic/test"},
	}
	cfg := modelConfig{
		id:              "test",
		prompt:          "Work.",
		maxOutputTokens: 1024,
		contextWindow:   128_000,
		selected:        &llmproviders.CatalogModel{Provider: db.LLMProvider{Slug: "anthropic"}},
	}
	userMsg := cloudharness.UserMessage{Text: "hello"}
	msg, committed, err := worker.runModelStep(t.Context(), modelStepRequest{
		claim:   claim,
		config:  cfg,
		history: []cloudharness.Message{userMsg},
		inputs:  []cloudharness.StepInput{{Message: cloudharness.InputMessage{GroupID: "thread", Content: userMsg}}},
	})
	if err != nil || !committed || msg.TextContent("\n") != "after timeout" {
		t.Fatalf("runModelStep after idle timeout = (msg=%+v, committed=%t, err=%v)", msg, committed, err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}
}

func TestWorkerAnthropicPrefixDigestStripsStaleThinkingAfterHistoryMutation(t *testing.T) {
	type wireBlock struct {
		Type      string `json:"type"`
		Thinking  string `json:"thinking"`
		Signature string `json:"signature"`
	}
	type wireRequest struct {
		Messages []struct {
			Role    string      `json:"role"`
			Content []wireBlock `json:"content"`
		} `json:"messages"`
	}
	var captured []wireRequest
	var step atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		var body wireRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		captured = append(captured, body)
		if step.Add(1) == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, event := range []struct {
				name string
				data string
			}{
				{"message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":10,"output_tokens":0}}}`},
				{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`},
				{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan"}}`},
				{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_live"}}`},
				{"content_block_stop", `{"type":"content_block_stop","index":0}`},
				{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}}`},
				{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{}"}}`},
				{"content_block_stop", `{"type":"content_block_stop","index":1}`},
				{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":8}}`},
				{"message_stop", `{"type":"message_stop"}`},
			} {
				_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.name, event.data)
			}
			return
		}
		writeTestMessagesSSE(w, "ok")
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	worker := Worker{}
	claim := db.HarnessTurnClaim{CodeSession: db.CodeSession{Model: "anthropic/claude-sonnet-4-6", Metadata: json.RawMessage(`{"config":{"system_prompt":"Test."}}`)}}
	catalog := llmproviders.NewCatalog([]db.LLMProvider{{Slug: "anthropic", APIBackend: llmproviders.Messages, Models: db.LLMModels{{ID: "claude-sonnet-4-6"}}}})
	cfg, err := resolveModelConfig(claim, nil, catalog)
	if err != nil {
		t.Fatal(err)
	}
	model, _, err := worker.model(t.Context(), cfg, []cloudharness.ToolSchema{{Name: "Bash"}}, redirectTestClient(server))
	if err != nil {
		t.Fatal(err)
	}
	firstHistory := []cloudharness.Message{cloudharness.UserMessage{Text: "check"}}
	first, err := model.Complete(t.Context(), firstHistory)
	if err != nil {
		t.Fatal(err)
	}
	secondHistory := []cloudharness.Message{
		firstHistory[0],
		first.Message,
		cloudharness.ToolResult{CallID: "toolu_1", Text: "done"},
	}
	if _, err := model.Complete(t.Context(), secondHistory); err != nil {
		t.Fatal(err)
	}
	mutatedHistory := slices.Clone(secondHistory)
	mutatedHistory[0] = cloudharness.UserMessage{Text: "compacted prefix"}
	if _, err := model.Complete(t.Context(), mutatedHistory); err != nil {
		t.Fatal(err)
	}
	if len(captured) != 3 {
		t.Fatalf("captured requests = %d, want 3", len(captured))
	}
	if len(captured[1].Messages[1].Content) != 2 || captured[1].Messages[1].Content[0].Type != "thinking" {
		t.Fatalf("unchanged prefix should preserve thinking replay: %+v", captured[1].Messages[1].Content)
	}
	if len(captured[2].Messages[1].Content) != 1 || captured[2].Messages[1].Content[0].Type != "tool_use" {
		t.Fatalf("mutated prefix should strip stale signed thinking: %+v", captured[2].Messages[1].Content)
	}
}

type stubNakDelayMsg struct {
	jetstream.Msg
	delays []time.Duration
}

func (m *stubNakDelayMsg) NakWithDelay(delay time.Duration) error {
	m.delays = append(m.delays, delay)
	return nil
}

func TestWorkerRetryAfterExceedsMaxDelayAndAuthFailFastWithTerminalError(t *testing.T) {
	tests := []struct {
		name            string
		status          int
		retryAfter      string
		errType         string
		wantPublicError string
	}{
		{
			name:            "retry-after-exceeds-max-delay",
			status:          http.StatusTooManyRequests,
			retryAfter:      "120",
			errType:         "rate_limit_error",
			wantPublicError: "model_rate_limited_error",
		},
		{
			name:            "auth-401-non-retryable",
			status:          http.StatusUnauthorized,
			errType:         "authentication_error",
			wantPublicError: "model_request_failed_error",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, _ *http.Request) {
				attempts.Add(1)
				w.Header().Set("Content-Type", "application/json")
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprintf(w, `{"type":"error","error":{"type":%q,"message":"fast fail"}}`, tc.errType)
			})
			server := httptest.NewServer(mux)
			defer server.Close()

			worker, starter := newDirectTestWorker(server.URL)
			if _, err := worker.WithLLMRetryPolicy(fastWorkerRetryPolicy()); err != nil {
				t.Fatal(err)
			}
			claim := db.HarnessTurnClaim{
				Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-" + tc.name}},
				CodeSession: db.CodeSession{ExternalID: "cs_ff", Model: "anthropic/test"},
			}
			cfg := modelConfig{
				id:              "test",
				prompt:          "Work.",
				maxOutputTokens: 1024,
				contextWindow:   128_000,
				selected:        &llmproviders.CatalogModel{Provider: db.LLMProvider{Slug: "anthropic"}},
			}
			userMsg := cloudharness.UserMessage{Text: "hello"}
			_, committed, err := worker.runModelStep(t.Context(), modelStepRequest{
				claim:   claim,
				config:  cfg,
				history: []cloudharness.Message{userMsg},
				inputs:  []cloudharness.StepInput{{Message: cloudharness.InputMessage{GroupID: "thread", Content: userMsg}}},
			})
			if err == nil || committed {
				t.Fatalf("expected failure without commit, got committed=%t err=%v", committed, err)
			}
			if attempts.Load() != 1 {
				t.Fatalf("attempts = %d, want 1", attempts.Load())
			}
			frames := starter.latestFrames()
			last := frames[len(frames)-1]
			if last.Type != codesessions.HarnessModelFinish || last.Result == nil || !last.Result.TerminalError || last.Result.PublicErrorType != tc.wantPublicError {
				t.Fatalf("finish frame = %+v, want TerminalError=true PublicErrorType=%q", last.Result, tc.wantPublicError)
			}
		})
	}
}

func TestWorkerDeferredRetryAndCrossWorkerHydratedResume(t *testing.T) {
	var attempts atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, _ *http.Request) {
		switch attempts.Add(1) {
		case 1:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After-Ms", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"long retry"}}`))
		case 2:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After-Ms", "5")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"short retry"}}`))
		default:
			writeTestMessagesSSE(w, "resumed across worker")
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	policy := llm.RetryPolicy{
		Mode:           llm.RetryModeNormal,
		MaxRetries:     2,
		RetryableCodes: llm.DefaultRetryableCodes(),
		InitialDelay:   time.Millisecond,
		MaxDelay:       time.Second,
		JitterRatio:    0,
	}
	w1, starter1 := newDirectTestWorker(server.URL)
	if _, err := w1.WithLLMRetryPolicy(policy); err != nil {
		t.Fatal(err)
	}
	if _, err := w1.WithLLMRetryInlineMaxDelay(10 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	claim1 := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-deferred-1"}},
		StepNumber:  1,
		CodeSession: db.CodeSession{ExternalID: "cs_def", Model: "anthropic/test"},
	}
	cfg := modelConfig{
		id:              "test",
		prompt:          "Work.",
		maxOutputTokens: 1024,
		contextWindow:   128_000,
		selected:        &llmproviders.CatalogModel{Provider: db.LLMProvider{Slug: "anthropic"}},
	}
	userMsg := cloudharness.UserMessage{Text: "hello"}
	_, committed, err := w1.runModelStep(t.Context(), modelStepRequest{
		claim:   claim1,
		config:  cfg,
		history: []cloudharness.Message{userMsg},
		inputs:  []cloudharness.StepInput{{Message: cloudharness.InputMessage{GroupID: "thread", Content: userMsg}}},
	})
	var deferred *llmretry.DeferredRetryError
	if committed || !errors.As(err, &deferred) {
		t.Fatalf("expected DeferredRetryError, got committed=%t err=%v", committed, err)
	}
	if deferred.Delay != 30*time.Millisecond || deferred.State.Retry != 1 || deferred.State.RetryID == "" {
		t.Fatalf("unexpected deferred state: %+v", deferred)
	}
	frames1 := starter1.latestFrames()
	last1 := frames1[len(frames1)-1]
	if last1.Result == nil || last1.Result.TerminalError || last1.Result.DeferredRetry == nil || last1.Result.DeferredRetry.RetryID != deferred.State.RetryID {
		t.Fatalf("expected DeferredRetry finish frame, got %+v", last1.Result)
	}

	msg := &stubNakDelayMsg{}
	redelivErr := redeliverWithDelay(msg, deferred.Delay, err)
	if !errors.Is(redelivErr, errNeedsRedelivery) || !slices.Equal(msg.delays, []time.Duration{30 * time.Millisecond}) {
		t.Fatalf("redeliverWithDelay = %v, delays=%v", redelivErr, msg.delays)
	}

	w2, _ := newDirectTestWorker(server.URL)
	if _, err := w2.WithLLMRetryPolicy(policy); err != nil {
		t.Fatal(err)
	}
	if _, err := w2.WithLLMRetryInlineMaxDelay(10 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	claim2 := claim1
	claim2.LLMRetry = last1.Result.DeferredRetry
	resumedMsg, committed2, err2 := w2.runModelStep(t.Context(), modelStepRequest{
		claim:   claim2,
		config:  cfg,
		history: []cloudharness.Message{userMsg},
		inputs:  []cloudharness.StepInput{{Message: cloudharness.InputMessage{GroupID: "thread", Content: userMsg}}},
	})
	if err2 != nil || !committed2 || resumedMsg.TextContent("\n") != "resumed across worker" {
		t.Fatalf("worker 2 runModelStep = (%+v, %t, %v)", resumedMsg, committed2, err2)
	}
	if attempts.Load() != 3 {
		t.Fatalf("attempts = %d, want 3 (1 deferred + 1 inline retry + 1 success)", attempts.Load())
	}
}
