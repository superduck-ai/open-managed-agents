package harnessworker

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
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
}

func TestRunModelStreamFlagsAutoCompactionFromUsageAndFallback(t *testing.T) {
	for _, tc := range []struct {
		name          string
		contextWindow int64
		usage         codesessions.ModelRequestUsage
		historyText   string
		wantCompact   bool
		wantMinTokens int64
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
			historyText:   "hello",
			wantCompact:   true,
			wantMinTokens: 80_000,
		},
		{
			name:          "usage below threshold",
			contextWindow: 100_000,
			usage: codesessions.ModelRequestUsage{
				InputTokens:  new(int64(50_000)),
				OutputTokens: new(int64(1_000)),
			},
			historyText: "hello",
			wantCompact: false,
		},
		{
			name:          "zero usage falls back to token estimate",
			contextWindow: 100,
			usage:         codesessions.ModelRequestUsage{},
			historyText:   strings.Repeat("abcd", 90),
			wantCompact:   true,
			wantMinTokens: 80,
		},
		{
			name:          "unknown context window skips compaction",
			contextWindow: 0,
			usage: codesessions.ModelRequestUsage{
				InputTokens:  new(int64(900_000)),
				OutputTokens: new(int64(50_000)),
			},
			historyText: "hello",
			wantCompact: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			facts := codesessions.HarnessModelFacts{EndedAt: time.Date(2026, 11, 30, 1, 0, 0, 0, time.UTC), Usage: tc.usage}
			rawFacts, err := json.Marshal(facts)
			if err != nil {
				t.Fatal(err)
			}
			frames := make(chan []codesessions.HarnessModelFrame, 1)
			mux := http.NewServeMux()
			mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
				key := r.Header.Get(sessioncontract.HarnessModelStreamHeader)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "event: message_start\ndata: %s\n\n", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":0,"output_tokens":0}}}`)
				_, _ = fmt.Fprintf(w, "event: content_block_start\ndata: %s\n\n", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
				_, _ = fmt.Fprintf(w, "event: content_block_delta\ndata: %s\n\n", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"done"}}`)
				_, _ = fmt.Fprintf(w, "event: content_block_stop\ndata: %s\n\n", `{"type":"content_block_stop","index":0}`)
				_, _ = fmt.Fprintf(w, "event: message_delta\ndata: %s\n\n", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":0}}`)
				_, _ = fmt.Fprintf(w, "event: message_stop\ndata: %s\n\n", `{"type":"message_stop"}`)
				_, _ = fmt.Fprintf(w, "\n%s%s %s\n\n", sessioncontract.HarnessModelFactsComment, key, base64.RawURLEncoding.EncodeToString(rawFacts))
			})
			mux.HandleFunc("/v1/code/sessions/test/worker/events", func(w http.ResponseWriter, r *http.Request) {
				decoder := json.NewDecoder(r.Body)
				var received []codesessions.HarnessModelFrame
				for {
					var frame codesessions.HarnessModelFrame
					if err := decoder.Decode(&frame); err != nil {
						if err != io.EOF {
							t.Error(err)
						}
						break
					}
					received = append(received, frame)
				}
				frames <- received
				w.WriteHeader(http.StatusNoContent)
			})
			server := httptest.NewServer(mux)
			defer server.Close()
			worker := Worker{apiURL: server.URL}
			claim := db.HarnessTurnClaim{
				Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn"}},
				CodeSession: db.CodeSession{ExternalID: "test", Model: "test"},
			}
			cfg := modelConfig{id: "test", prompt: "Work.", maxOutputTokens: 1024, contextWindow: tc.contextWindow}
			msg := cloudharness.UserMessage{Text: tc.historyText}
			input := cloudharness.StepInput{Message: cloudharness.InputMessage{GroupID: "thread", Content: msg}}
			if err := worker.runModelStream(t.Context(), claim, "tok", cfg, nil, []cloudharness.Message{msg}, []cloudharness.StepInput{input}, nil); err != nil {
				t.Fatal(err)
			}
			received := <-frames
			final := received[len(received)-1].Result
			if final == nil || final.Compact != tc.wantCompact {
				t.Fatalf("final = %+v, want compact=%t", final, tc.wantCompact)
			}
			if tc.wantCompact && final.PreCompactionTokens < tc.wantMinTokens {
				t.Fatalf("pre_compaction_tokens = %d, want >= %d", final.PreCompactionTokens, tc.wantMinTokens)
			}
			if !tc.wantCompact && final.PreCompactionTokens != 0 {
				t.Fatalf("unexpected pre_compaction_tokens = %d", final.PreCompactionTokens)
			}
		})
	}
}

func TestRunCompactionStreamSendsPurposeHeaderAndSuppressesPreviews(t *testing.T) {
	facts := codesessions.HarnessModelFacts{
		EndedAt: time.Date(2026, 11, 30, 1, 5, 0, 0, time.UTC),
		Usage:   codesessions.ModelRequestUsage{InputTokens: new(int64(1000)), OutputTokens: new(int64(200))},
	}
	rawFacts, err := json.Marshal(facts)
	if err != nil {
		t.Fatal(err)
	}
	frames := make(chan []codesessions.HarnessModelFrame, 1)
	var purpose string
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
		purpose = r.Header.Get("X-OMA-Model-Purpose")
		if err := json.NewDecoder(r.Body).Decode(&capturedReq); err != nil {
			t.Errorf("decode compaction request: %v", err)
		}
		key := r.Header.Get(sessioncontract.HarnessModelStreamHeader)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "event: message_start\ndata: %s\n\n", `{"type":"message_start","message":{"id":"msg_cmp","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":1000,"output_tokens":0}}}`)
		_, _ = fmt.Fprintf(w, "event: content_block_start\ndata: %s\n\n", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
		_, _ = fmt.Fprintf(w, "event: content_block_delta\ndata: %s\n\n", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"## Current State\nCompacted summary"}}`)
		_, _ = fmt.Fprintf(w, "event: content_block_stop\ndata: %s\n\n", `{"type":"content_block_stop","index":0}`)
		_, _ = fmt.Fprintf(w, "event: message_delta\ndata: %s\n\n", `{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":200}}`)
		_, _ = fmt.Fprintf(w, "event: message_stop\ndata: %s\n\n", `{"type":"message_stop"}`)
		_, _ = fmt.Fprintf(w, "\n%s%s %s\n\n", sessioncontract.HarnessModelFactsComment, key, base64.RawURLEncoding.EncodeToString(rawFacts))
	})
	mux.HandleFunc("/v1/code/sessions/test/worker/events", func(w http.ResponseWriter, r *http.Request) {
		decoder := json.NewDecoder(r.Body)
		var received []codesessions.HarnessModelFrame
		for {
			var frame codesessions.HarnessModelFrame
			if err := decoder.Decode(&frame); err != nil {
				if err != io.EOF {
					t.Error(err)
				}
				break
			}
			received = append(received, frame)
		}
		frames <- received
		w.WriteHeader(http.StatusNoContent)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	worker := Worker{apiURL: server.URL}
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
	if err := worker.runCompactionStream(t.Context(), claim, "tok", cfg, history); err != nil {
		t.Fatal(err)
	}
	if purpose != "compaction" {
		t.Fatalf("X-OMA-Model-Purpose = %q, want compaction", purpose)
	}
	lastMsg := capturedReq.Messages[len(capturedReq.Messages)-1]
	if len(capturedReq.Tools) != 0 || len(capturedReq.System) == 0 || capturedReq.System[0].Text != cfg.prompt ||
		len(lastMsg.Content) == 0 || !strings.Contains(lastMsg.Content[0].Text, "## Current State") {
		t.Fatalf("unexpected compaction request payload: %+v", capturedReq)
	}
	received := <-frames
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
