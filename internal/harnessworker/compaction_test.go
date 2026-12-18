package harnessworker

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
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
	var capturedReq struct {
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
		_, _ = fmt.Fprintf(w, "event: message_delta\ndata: %s\n\n", `{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":200}}`)
		_, _ = fmt.Fprintf(w, "event: message_stop\ndata: %s\n\n", `{"type":"message_stop"}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	worker, starter := newDirectTestWorker(server.URL)
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn"}},
		CodeSession: db.CodeSession{ExternalID: "test", Model: "test"},
	}
	summaryPrompt, err := codesessions.HarnessSummaryPrompt()
	if err != nil {
		t.Fatal(err)
	}
	cfg := modelConfig{id: "test", prompt: "Preserve values verbatim when summarizing.", maxOutputTokens: 4096, contextWindow: 128_000}
	history := []cloudharness.Message{
		cloudharness.UserMessage{Text: "initial task"},
		cloudharness.AssistantMessage{Text: "working on it"},
		cloudharness.UserMessage{Text: codesessions.HarnessSummaryUserPrompt() + "\n\n" + summaryPrompt},
	}
	if err := worker.runCompactionStream(t.Context(), claim, cfg, history); err != nil {
		t.Fatal(err)
	}
	if leakedPurpose != "" {
		t.Fatalf("internal X-OMA-Model-Purpose leaked to upstream: %q", leakedPurpose)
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
	if final == nil || final.Next != codesessions.HarnessModelCompacted || final.Summary != "## Current State\nCompacted summary" || len(final.Blocks) != 0 {
		t.Fatalf("unexpected compaction finish frame: %+v", final)
	}
}
