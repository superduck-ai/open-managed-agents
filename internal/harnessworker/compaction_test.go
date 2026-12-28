package harnessworker

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	compactionbasic "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/basic"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm"
	llmretry "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm/retry"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
)

func TestResolveModelConfigReadsContextWindow(t *testing.T) {
	claim := db.HarnessTurnClaim{CodeSession: db.CodeSession{Model: "selected/test", Metadata: json.RawMessage(`{"config":{"system_prompt":"Work."}}`)}}
	catalog := llmproviders.NewCatalog([]db.LLMProvider{
		{Slug: "selected", Models: db.LLMModels{{ID: "test", ContextWindow: new(128_000), MaxOutputTokens: new(8192)}}},
	})
	cfg, err := resolveModelConfig(claim, nil, catalog)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.contextWindow != 128_000 || cfg.maxOutputTokens != 8192 {
		t.Fatalf("resolved config = %+v", cfg)
	}
	defaultCatalog := llmproviders.NewCatalog([]db.LLMProvider{
		{Slug: "selected", Models: db.LLMModels{{ID: "test"}}},
	})
	defaultCfg, err := resolveModelConfig(claim, nil, defaultCatalog)
	if err != nil {
		t.Fatal(err)
	}
	if defaultCfg.contextWindow != defaultContextWindow || defaultCfg.maxOutputTokens != defaultMaxOutputTokens {
		t.Fatalf("default resolved config = %+v", defaultCfg)
	}
	capsPath := filepath.Join(t.TempDir(), "caps.json")
	if err := os.WriteFile(capsPath, []byte(`{"version":1,"models":[{"id":"deepseek/deepseek-flash","context_window":1000000,"max_output_tokens":384000}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	caps, err := modelcaps.NewStore(capsPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	capsClaim := db.HarnessTurnClaim{CodeSession: db.CodeSession{Model: "default/deepseek/deepseek-flash", Metadata: json.RawMessage(`{"config":{"system_prompt":"Work."}}`)}}
	capsCatalog := llmproviders.NewCatalog([]db.LLMProvider{
		{Slug: "default", Models: db.LLMModels{{ID: "deepseek/deepseek-flash"}}},
	})
	capsCfg, err := resolveModelConfigWithCapabilities(capsClaim, nil, capsCatalog, caps)
	if err != nil {
		t.Fatal(err)
	}
	if capsCfg.contextWindow != 1_000_000 || capsCfg.maxOutputTokens != 384_000 {
		t.Fatalf("capabilities resolved config = %+v, want 1000000/384000", capsCfg)
	}
	savedCatalog := llmproviders.NewCatalog([]db.LLMProvider{
		{Slug: "default", Models: db.LLMModels{{ID: "deepseek/deepseek-flash", ContextWindow: new(200_000), MaxOutputTokens: new(16_384)}}},
	})
	savedCfg, err := resolveModelConfigWithCapabilities(capsClaim, nil, savedCatalog, caps)
	if err != nil {
		t.Fatal(err)
	}
	if savedCfg.contextWindow != 200_000 || savedCfg.maxOutputTokens != 16_384 {
		t.Fatalf("saved override config = %+v, want 200000/16384", savedCfg)
	}
}

func TestRunModelStreamFlagsAutoCompactionFromUsageAndFallback(t *testing.T) {
	for _, tc := range []struct {
		name          string
		contextWindow int64
		usage         codesessions.ModelRequestUsage
		historyText   string
	}{
		{
			name:          "usage hits small window threshold",
			contextWindow: 100_000,
			usage: codesessions.ModelRequestUsage{
				InputTokens:              new(int64(10_000)),
				CacheReadInputTokens:     new(int64(50_000)),
				CacheCreationInputTokens: new(int64(18_000)),
				OutputTokens:             new(int64(2_000)),
			},
			historyText: "hello",
		},
		{
			name:          "usage below threshold",
			contextWindow: 100_000,
			usage: codesessions.ModelRequestUsage{
				InputTokens:  new(int64(50_000)),
				OutputTokens: new(int64(1_000)),
			},
			historyText: "hello",
		},
		{
			name:          "zero usage falls back to token estimate",
			contextWindow: 100,
			usage:         codesessions.ModelRequestUsage{},
			historyText:   strings.Repeat("abcd", 90),
		},
		{
			name:          "unknown context window skips compaction",
			contextWindow: 0,
			usage: codesessions.ModelRequestUsage{
				InputTokens:  new(int64(900_000)),
				OutputTokens: new(int64(50_000)),
			},
			historyText: "hello",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rawUsage, err := json.Marshal(tc.usage)
			if err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"test\",\"usage\":%s}}\n\n", rawUsage)
				_, _ = fmt.Fprintf(w, "event: content_block_start\ndata: %s\n\n", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
				_, _ = fmt.Fprintf(w, "event: content_block_delta\ndata: %s\n\n", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"done"}}`)
				_, _ = fmt.Fprintf(w, "event: content_block_stop\ndata: %s\n\n", `{"type":"content_block_stop","index":0}`)
				_, _ = fmt.Fprintf(w, "event: message_delta\ndata: %s\n\n", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{}}`)
				_, _ = fmt.Fprintf(w, "event: message_stop\ndata: %s\n\n", `{"type":"message_stop"}`)
			})
			server := httptest.NewServer(mux)
			defer server.Close()
			worker, starter := newDirectTestWorker(server.URL)
			claim := db.HarnessTurnClaim{
				Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn"}},
				CodeSession: db.CodeSession{ExternalID: "test", Model: "test"},
			}
			cfg := modelConfig{id: "test", prompt: "Work.", maxOutputTokens: 1024, contextWindow: tc.contextWindow}
			msg := cloudharness.UserMessage{Text: tc.historyText}
			input := cloudharness.StepInput{Message: cloudharness.InputMessage{GroupID: "thread", Content: msg}}
			if err := worker.runModelStream(t.Context(), claim, cfg, nil, []cloudharness.Message{msg}, []cloudharness.StepInput{input}, nil); err != nil {
				t.Fatal(err)
			}
			received := starter.latestFrames()
			final := received[len(received)-1].Result
			if final == nil || final.Compact {
				t.Fatalf("final = %+v, want compact=false", final)
			}
			if final.PreCompactionTokens != 0 {
				t.Fatalf("unexpected pre_compaction_tokens = %d", final.PreCompactionTokens)
			}
		})
	}
}

func TestRunCompactionStreamMarksCompactionAndSuppressesPreviews(t *testing.T) {
	var leakedPurpose string
	stop := "max_tokens"
	var capturedReq struct {
		Thinking struct {
			Type string `json:"type"`
		} `json:"thinking"`
		System []struct {
			Text string `json:"text"`
		} `json:"system"`
		Tools    []any `json:"tools"`
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"messages"`
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		leakedPurpose = r.Header.Get("X-OMA-Model-Purpose")
		if err := json.NewDecoder(r.Body).Decode(&capturedReq); err != nil {
			t.Errorf("decode compaction request: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "event: message_start\ndata: %s\n\n", `{"type":"message_start","message":{"id":"msg_cmp","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":1000,"output_tokens":0}}}`)
		_, _ = fmt.Fprintf(w, "event: content_block_start\ndata: %s\n\n", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
		_, _ = fmt.Fprintf(w, "event: content_block_delta\ndata: %s\n\n", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"## Current State\nCompacted summary"}}`)
		_, _ = fmt.Fprintf(w, "event: content_block_stop\ndata: %s\n\n", `{"type":"content_block_stop","index":0}`)
		_, _ = fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":%q},\"usage\":{\"output_tokens\":200}}\n\n", stop)
		_, _ = fmt.Fprintf(w, "event: message_stop\ndata: %s\n\n", `{"type":"message_stop"}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	worker, starter := newDirectTestWorker(server.URL)
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn"}},
		Task:        db.HarnessTask{UUID: "task", Kind: db.HarnessCompactionTask},
		StepNumber:  2,
		CodeSession: db.CodeSession{ExternalID: "test", Model: "test"},
	}
	summaryPrompt, err := codesessions.HarnessSummaryPrompt()
	if err != nil {
		t.Fatal(err)
	}
	cfg := modelConfig{id: "test", prompt: "Preserve values verbatim when summarizing.", maxOutputTokens: 4096, contextWindow: 128_000}
	history := []cloudharness.Message{
		cloudharness.UserMessage{Text: "initial task"}, cloudharness.TextAssistantMessage("working on it"), cloudharness.UserMessage{Text: codesessions.HarnessSummaryUserPrompt() + "\n\n" + summaryPrompt},
	}
	if err := worker.runCompactionStream(t.Context(), nil, claim, claim.Session, cfg, history, 7); err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("expected truncation failure, got %v", err)
	}
	if frames := starter.latestFrames(); len(frames) != 2 || frames[1].Result.Summary != "" || frames[1].Result.Facts.ErrorType != "compaction_truncated" {
		t.Fatalf("truncated frames: %+v", frames)
	}
	if capturedReq.Thinking.Type != "" {
		t.Fatalf("thinking = %q", capturedReq.Thinking.Type)
	}
	claim.LLMRetry = starter.latestFrames()[1].Result.DeferredRetry
	if retry := claim.LLMRetry; retry == nil || retry.TaskUUID != claim.Task.UUID || retry.TurnUUID != claim.Lease.Ref.UUID || retry.StepNumber != claim.StepNumber || retry.PolicyKey != compactionFallbackPolicy || retry.Retry != 1 {
		t.Fatal("truncated standalone summary did not schedule a separate fallback")
	}
	if err := worker.runCompactionStream(t.Context(), nil, claim, claim.Session, cfg, history, 7); !errors.Is(err, compactionbasic.ErrTruncatedSummary) {
		t.Fatalf("expected fallback truncation, got %v", err)
	}
	if failed := starter.latestFrames()[1].Result; failed.DeferredRetry != nil || !failed.TerminalError || failed.Summary != "" {
		t.Fatalf("fallback must end on a second truncation: %+v", failed)
	}
	stop = "end_turn"
	capturedReq.Messages = nil
	capturedReq.Thinking.Type = ""
	if err := worker.runCompactionStream(t.Context(), nil, claim, claim.Session, cfg, history, 7); err != nil {
		t.Fatal(err)
	}
	if leakedPurpose != "" {
		t.Fatalf("internal X-OMA-Model-Purpose leaked to upstream: %q", leakedPurpose)
	}
	if capturedReq.Thinking.Type != "disabled" {
		t.Fatalf("fallback thinking = %q", capturedReq.Thinking.Type)
	}
	session := starter.latestSession()
	if session == nil || !session.request.SuppressPublicOutput {
		t.Fatalf("compaction session did not suppress public output: %+v", session)
	}
	lastMsg := capturedReq.Messages[len(capturedReq.Messages)-1]
	if len(capturedReq.Tools) != 0 || len(capturedReq.System) == 0 || capturedReq.System[0].Text != cfg.prompt ||
		len(lastMsg.Content) == 0 || !strings.Contains(lastMsg.Content[0].Text, "## Current State") {
		t.Fatalf("unexpected compaction request payload: %+v", capturedReq)
	}
	received := starter.latestFrames()
	var types []string
	for _, frame := range received {
		types = append(types, frame.Type)
	}
	if !slices.Equal(types, []string{codesessions.HarnessModelOpen, codesessions.HarnessModelFinish}) {
		t.Fatalf("compaction emitted preview frames: %v", types)
	}
	final := received[1].Result
	if final == nil || final.Next != codesessions.HarnessModelCompacted || final.CompactedThroughSeq != 7 || final.Summary != "## Current State\nCompacted summary" || len(final.Blocks) != 0 {
		t.Fatalf("unexpected compaction finish frame: %+v", final)
	}
}

func writeCompactionSummarySSE(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = fmt.Fprintf(w, "event: message_start\ndata: %s\n\n", `{"type":"message_start","message":{"id":"msg_cmp","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":100,"output_tokens":0}}}`)
	_, _ = fmt.Fprintf(w, "event: content_block_start\ndata: %s\n\n", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
	encodedText, _ := json.Marshal(text)
	_, _ = fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%s}}\n\n", encodedText)
	_, _ = fmt.Fprintf(w, "event: content_block_stop\ndata: %s\n\n", `{"type":"content_block_stop","index":0}`)
	_, _ = fmt.Fprintf(w, "event: message_delta\ndata: %s\n\n", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":20}}`)
	_, _ = fmt.Fprintf(w, "event: message_stop\ndata: %s\n\n", `{"type":"message_stop"}`)
}

func newCompactionRetryTestPolicy(initialDelay, maxDelay time.Duration, maxRetries int) llm.RetryPolicy {
	return llm.RetryPolicy{
		Mode:           llm.RetryModeNormal,
		MaxRetries:     maxRetries,
		RetryableCodes: llm.DefaultRetryableCodes(),
		InitialDelay:   initialDelay,
		MaxDelay:       maxDelay,
		JitterRatio:    0,
	}
}

func TestRunCompactionStreamRetriesTransientErrorInline(t *testing.T) {
	var attempts atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, `{"type":"error","error":{"type":"overloaded_error","message":"temporarily unavailable"}}`)
			return
		}
		writeCompactionSummarySSE(w, "## Current State\nRecovered summary")
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	worker, starter := newDirectTestWorker(server.URL)
	var checkCalls atomic.Int32
	starter.checkRetry = func() error {
		checkCalls.Add(1)
		return nil
	}
	if _, err := worker.WithLLMRetryPolicy(newCompactionRetryTestPolicy(time.Millisecond, 10*time.Millisecond, 2)); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.WithLLMRetryInlineMaxDelay(50 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-retry"}},
		CodeSession: db.CodeSession{ExternalID: "test", Model: "test"},
	}
	cfg := modelConfig{id: "test", prompt: "Summarize.", maxOutputTokens: 1024, contextWindow: 128_000}
	history := []cloudharness.Message{cloudharness.UserMessage{Text: "initial"}}
	if err := worker.runCompactionStream(t.Context(), nil, claim, claim.Session, cfg, history, 7); err != nil {
		t.Fatalf("runCompactionStream failed: %v", err)
	}
	if attempts.Load() != 2 || checkCalls.Load() != 1 {
		t.Fatalf("attempts=%d checkCalls=%d, want 2/1", attempts.Load(), checkCalls.Load())
	}
	frames := starter.latestFrames()
	if len(frames) == 0 || frames[len(frames)-1].Result == nil {
		t.Fatalf("missing finish frame: %+v", frames)
	}
	final := frames[len(frames)-1].Result
	if final.Next != codesessions.HarnessModelCompacted || final.CompactedThroughSeq != 7 || final.Summary != "## Current State\nRecovered summary" {
		t.Fatalf("unexpected finish frame: %+v", final)
	}
}

func TestRunCompactionStreamDoesNotRetryInlineWhenUsageObserved(t *testing.T) {
	var attempts atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "event: message_start\ndata: %s\n\n", `{"type":"message_start","message":{"id":"msg_u","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":500,"output_tokens":0}}}`)
		_, _ = fmt.Fprintf(w, "event: error\ndata: %s\n\n", `{"type":"error","error":{"type":"overloaded_error","message":"overloaded mid stream"}}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	worker, starter := newDirectTestWorker(server.URL)
	if _, err := worker.WithLLMRetryPolicy(newCompactionRetryTestPolicy(time.Millisecond, 10*time.Millisecond, 2)); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.WithLLMRetryInlineMaxDelay(50 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-usage"}},
		CodeSession: db.CodeSession{ExternalID: "test", Model: "test"},
	}
	cfg := modelConfig{id: "test", prompt: "Summarize.", maxOutputTokens: 1024, contextWindow: 128_000}
	err := worker.runCompactionStream(t.Context(), nil, claim, claim.Session, cfg, []cloudharness.Message{cloudharness.UserMessage{Text: "initial"}}, 7)
	var deferred *llmretry.DeferredRetryError
	if !errors.As(err, &deferred) {
		t.Fatalf("err = %v, want DeferredRetryError", err)
	}
	if attempts.Load() != 1 {
		t.Fatalf("attempts = %d, want 1", attempts.Load())
	}
	frames := starter.latestFrames()
	if len(frames) == 0 || frames[len(frames)-1].Type != codesessions.HarnessModelFinish {
		t.Fatalf("expected attempt to be settled with finish frame, got %+v", frames)
	}
}

func TestRunCompactionStreamAbortsInlineRetryWhenCheckRetryFails(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "budget reached", err: db.ErrSessionBudgetReached},
		{name: "epoch mismatch", err: db.ErrWorkerEpochMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, _ *http.Request) {
				attempts.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = fmt.Fprint(w, `{"type":"error","error":{"type":"overloaded_error","message":"temporarily unavailable"}}`)
			})
			server := httptest.NewServer(mux)
			defer server.Close()

			worker, starter := newDirectTestWorker(server.URL)
			starter.checkRetry = func() error { return tc.err }
			if _, err := worker.WithLLMRetryPolicy(newCompactionRetryTestPolicy(time.Millisecond, 10*time.Millisecond, 2)); err != nil {
				t.Fatal(err)
			}
			if _, err := worker.WithLLMRetryInlineMaxDelay(50 * time.Millisecond); err != nil {
				t.Fatal(err)
			}
			claim := db.HarnessTurnClaim{
				Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-check"}},
				CodeSession: db.CodeSession{ExternalID: "test", Model: "test"},
			}
			cfg := modelConfig{id: "test", prompt: "Summarize.", maxOutputTokens: 1024, contextWindow: 128_000}
			err := worker.runCompactionStream(t.Context(), nil, claim, claim.Session, cfg, []cloudharness.Message{cloudharness.UserMessage{Text: "initial"}}, 7)
			if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if attempts.Load() != 1 {
				t.Fatalf("attempts = %d, want 1", attempts.Load())
			}
		})
	}
}

func TestSummarizeCompactionRegionRetriesInlineAndUnwrapsDeferredRetry(t *testing.T) {
	t.Run("inline retry succeeds", func(t *testing.T) {
		var attempts atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, _ *http.Request) {
			if attempts.Add(1) == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = fmt.Fprint(w, `{"type":"error","error":{"type":"overloaded_error","message":"temporarily unavailable"}}`)
				return
			}
			writeCompactionSummarySSE(w, "## Current State\nInline recovered")
		})
		server := httptest.NewServer(mux)
		defer server.Close()

		worker, _ := newDirectTestWorker(server.URL)
		if _, err := worker.WithLLMRetryPolicy(newCompactionRetryTestPolicy(time.Millisecond, 10*time.Millisecond, 2)); err != nil {
			t.Fatal(err)
		}
		if _, err := worker.WithLLMRetryInlineMaxDelay(50 * time.Millisecond); err != nil {
			t.Fatal(err)
		}
		claim := db.HarnessTurnClaim{
			Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-inline"}},
			CodeSession: db.CodeSession{ExternalID: "test", Model: "test"},
		}
		step := &stepExecution{
			worker: &worker,
			params: stepParams{
				claim:   claim,
				session: claim.Session,
				model:   modelConfig{id: "test", prompt: "Summarize.", maxOutputTokens: 1024, contextWindow: 128_000},
			},
		}
		res, err := worker.summarizeCompactionRegion(t.Context(), step, compactionbasic.SummarizationInput{
			Messages: []cloudharness.Message{cloudharness.UserMessage{Text: "hello"}},
		})
		if err != nil {
			t.Fatalf("summarizeCompactionRegion failed: %v", err)
		}
		if attempts.Load() != 2 || res.Summary != "## Current State\nInline recovered" {
			t.Fatalf("attempts=%d summary=%q", attempts.Load(), res.Summary)
		}
	})

	t.Run("deferred retry is unwrapped", func(t *testing.T) {
		var attempts atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, `{"type":"error","error":{"type":"overloaded_error","message":"temporarily unavailable"}}`)
		})
		server := httptest.NewServer(mux)
		defer server.Close()

		worker, _ := newDirectTestWorker(server.URL)
		if _, err := worker.WithLLMRetryPolicy(newCompactionRetryTestPolicy(50*time.Millisecond, 100*time.Millisecond, 2)); err != nil {
			t.Fatal(err)
		}
		if _, err := worker.WithLLMRetryInlineMaxDelay(time.Millisecond); err != nil {
			t.Fatal(err)
		}
		claim := db.HarnessTurnClaim{
			Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-defer"}},
			CodeSession: db.CodeSession{ExternalID: "test", Model: "test"},
		}
		step := &stepExecution{
			worker: &worker,
			params: stepParams{
				claim:   claim,
				session: claim.Session,
				model:   modelConfig{id: "test", prompt: "Summarize.", maxOutputTokens: 1024, contextWindow: 128_000},
			},
		}
		_, err := worker.summarizeCompactionRegion(t.Context(), step, compactionbasic.SummarizationInput{
			Messages: []cloudharness.Message{cloudharness.UserMessage{Text: "hello"}},
		})
		if err == nil {
			t.Fatal("expected error when retry delay exceeds inline limit")
		}
		var deferred *llmretry.DeferredRetryError
		if errors.As(err, &deferred) {
			t.Fatalf("expected DeferredRetryError to be unwrapped for in-step compaction, got %v", err)
		}
		if attempts.Load() != 1 {
			t.Fatalf("attempts = %d, want 1", attempts.Load())
		}
	})
}
