package fantasy_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm"
	llmfantasy "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm/fantasy"
)

func TestClientCompleteAnthropicAndOpenAICompat(t *testing.T) {
	t.Run("anthropic", func(t *testing.T) {
		var gotBeta string
		var gotUserAgent string
		var gotBody struct {
			Model        string `json:"model"`
			OutputConfig *struct {
				Effort string `json:"effort"`
			} `json:"output_config"`
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotBeta = strings.Join(r.Header.Values("anthropic-beta"), ",")
			gotUserAgent = r.Header.Get("User-Agent")
			if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
				t.Errorf("decode anthropic body: %v", err)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			for _, ev := range []struct {
				name string
				data string
			}{
				{"message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","usage":{"input_tokens":12,"output_tokens":0}}}`},
				{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`},
				{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"step"}}`},
				{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_a"}}`},
				{"content_block_stop", `{"type":"content_block_stop","index":0}`},
				{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`},
				{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"hello"}}`},
				{"content_block_stop", `{"type":"content_block_stop","index":1}`},
				{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`},
				{"message_stop", `{"type":"message_stop"}`},
			} {
				_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.name, ev.data)
			}
		}))
		defer server.Close()

		var caller llm.Caller = llmfantasy.NewClient(llmfantasy.ClientOptions{
			UserAgent: "oma-test/1.0",
		})
		var events []string
		maxTok := int64(2048)
		completed, err := caller.Complete(t.Context(), llm.CallRequest{
			BaseURL:         server.URL,
			APIKey:          "test-key",
			APIBackend:      llm.APIBackendMessages,
			Provider:        "anthropic",
			ModelID:         "claude-sonnet-4-6",
			Effort:          "high",
			MaxOutputTokens: &maxTok,
			Prompt:          harness.AssembledPrompt{System: "Sys."},
			History:         []harness.Message{harness.UserMessage{Text: "hi"}},
			Tools:           []harness.ToolSchema{{Name: "Bash", Description: "run", InputSchema: json.RawMessage(`{"type":"object"}`)}},
			HTTPClient:      server.Client(),
			Callbacks: llm.StreamCallbacks{
				OnReasoningStart: func(_, text string) error {
					events = append(events, "r_start:"+text)
					return nil
				},
				OnReasoningEnd: func(_, text string) error {
					events = append(events, "r_end:"+text)
					return nil
				},
				OnTextDelta: func(_, delta string) error {
					events = append(events, "t:"+delta)
					return nil
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(gotBeta, "interleaved-thinking-2025-05-14") || gotUserAgent != "oma-test/1.0" {
			t.Fatalf("headers beta=%q ua=%q", gotBeta, gotUserAgent)
		}
		if gotBody.OutputConfig == nil || gotBody.OutputConfig.Effort != "high" || len(gotBody.Tools) != 1 || gotBody.Tools[0].Name != "Bash" {
			t.Fatalf("unexpected request body: %+v", gotBody)
		}
		if completed.Message.TextContent("") != "hello" || len(completed.Message.ReasoningBlocks()) != 1 || completed.Message.ReasoningBlocks()[0].PrefixDigest == "" {
			t.Fatalf("unexpected completed message: %+v", completed)
		}
		if !slices.Equal(events, []string{"r_start:", "r_end:step", "t:hello"}) {
			t.Fatalf("events = %v", events)
		}
	})

	t.Run("chat_completions", func(t *testing.T) {
		var gotPath string
		var gotBody struct {
			ReasoningEffort string `json:"reasoning_effort"`
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
				t.Errorf("decode chat body: %v", err)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			for _, chunk := range []string{
				`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"think"}}]}`,
				`{"id":"c1","choices":[{"index":0,"delta":{"content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":3}}`,
				`[DONE]`,
			} {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
			}
		}))
		defer server.Close()

		caller := llmfantasy.NewClient()
		if caller.Name() != llmfantasy.PluginName {
			t.Fatalf("Name() = %q, want %q", caller.Name(), llmfantasy.PluginName)
		}
		maxTok := int64(1024)
		completed, err := caller.Complete(t.Context(), llm.CallRequest{
			BaseURL:         server.URL,
			APIKey:          "test-key",
			APIBackend:      llm.APIBackendChatCompletions,
			Provider:        "openai",
			ModelID:         "deepseek-reasoner",
			Effort:          "medium",
			MaxOutputTokens: &maxTok,
			Prompt:          harness.AssembledPrompt{System: "Sys."},
			History:         []harness.Message{harness.UserMessage{Text: "hi"}},
			HTTPClient:      server.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if gotPath != "/v1/chat/completions" || gotBody.ReasoningEffort != "medium" {
			t.Fatalf("path=%q effort=%q", gotPath, gotBody.ReasoningEffort)
		}
		if completed.Message.TextContent("") != "done" || len(completed.Message.ReasoningBlocks()) != 1 || completed.Message.ReasoningBlocks()[0].Provider != "openai" {
			t.Fatalf("unexpected completed message: %+v", completed)
		}
	})

	t.Run("responses_non_openai_and_openai_models", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			modelID string
			effort  string
		}{
			{name: "non-openai model preserves reasoning.effort via transport", modelID: "glm-5.3-flash", effort: "low"},
			{name: "openai reasoning model sends reasoning.effort", modelID: "gpt-5.4", effort: "high"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var gotPath string
				var gotBody struct {
					Model     string `json:"model"`
					Reasoning *struct {
						Effort string `json:"effort"`
					} `json:"reasoning"`
				}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					gotPath = r.URL.Path
					if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
						t.Errorf("decode responses body: %v", err)
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"message":"captured"}}`))
				}))
				defer server.Close()

				caller := llmfantasy.NewClient()
				maxTok := int64(1024)
				_, _ = caller.Complete(t.Context(), llm.CallRequest{
					BaseURL:         server.URL,
					APIKey:          "test-key",
					APIBackend:      llm.APIBackendResponses,
					Provider:        "responses",
					ModelID:         tc.modelID,
					Effort:          tc.effort,
					MaxOutputTokens: &maxTok,
					Prompt:          harness.AssembledPrompt{System: "Sys."},
					History:         []harness.Message{harness.UserMessage{Text: "hi"}},
					HTTPClient:      server.Client(),
				})
				if gotPath != "/v1/responses" || gotBody.Model != tc.modelID {
					t.Fatalf("path=%q model=%q", gotPath, gotBody.Model)
				}
				if gotBody.Reasoning == nil || gotBody.Reasoning.Effort != tc.effort {
					t.Fatalf("reasoning = %+v, want effort %q", gotBody.Reasoning, tc.effort)
				}
			})
		}
	})

	t.Run("idle_timeout_and_purpose_header", func(t *testing.T) {
		var gotPurpose string
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPurpose = r.Header.Get("X-OMA-Model-Purpose")
			calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			<-r.Context().Done()
		}))
		defer server.Close()

		caller := llmfantasy.NewClient(llmfantasy.ClientOptions{
			StreamIdleTimeout: 30 * time.Millisecond,
		})
		_, err := caller.Complete(t.Context(), llm.CallRequest{
			BaseURL:        server.URL,
			APIKey:         "test-key",
			APIBackend:     llm.APIBackendMessages,
			Provider:       "anthropic",
			ModelID:        "claude",
			Purpose:        "compaction",
			AllowMaxTokens: true,
			History:        []harness.Message{harness.UserMessage{Text: "summarize"}},
			HTTPClient:     server.Client(),
		})
		if llm.CodeOf(err) != llm.CodeTimeout || gotPurpose != "compaction" || calls.Load() != 1 {
			t.Fatalf("err=%v code=%q purpose=%q calls=%d", err, llm.CodeOf(err), gotPurpose, calls.Load())
		}
	})
}
