package fantasy_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm"
	llmfantasy "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm/fantasy"
)

func TestClientCompletePromptCaching(t *testing.T) {
	t.Run("anthropic_messages_sends_cache_control", func(t *testing.T) {
		var rawBody []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var err error
			rawBody, err = io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read request body: %v", err)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			for _, ev := range []struct {
				name string
				data string
			}{
				{"message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","usage":{"input_tokens":12,"output_tokens":0}}}`},
				{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
				{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`},
				{"content_block_stop", `{"type":"content_block_stop","index":0}`},
				{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`},
				{"message_stop", `{"type":"message_stop"}`},
			} {
				_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.name, ev.data)
			}
		}))
		defer server.Close()

		caller := llmfantasy.NewClient()
		maxTok := int64(1024)
		_, err := caller.Complete(t.Context(), llm.CallRequest{
			BaseURL:         server.URL,
			APIKey:          "test-key",
			APIBackend:      llm.APIBackendMessages,
			Provider:        "anthropic",
			ModelID:         "claude-sonnet-4-6",
			MaxOutputTokens: &maxTok,
			Prompt:          harness.AssembledPrompt{System: "You are a helpful coding assistant."},
			History: []harness.Message{
				harness.UserMessage{Text: "first turn"},
				harness.AssistantMessage{Text: "first reply"},
				harness.UserMessage{Text: "second turn"},
			},
			Tools: []harness.ToolSchema{
				{Name: "Bash", Description: "run command", InputSchema: json.RawMessage(`{"type":"object"}`)},
			},
			HTTPClient: server.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("anthropic raw request body: %s", string(rawBody))
		if !strings.Contains(string(rawBody), `"cache_control"`) {
			t.Fatalf("anthropic messages request contains no cache_control breakpoint: %s", string(rawBody))
		}
	})

	t.Run("openai_chat_completions_sends_prompt_cache_policy", func(t *testing.T) {
		var rawBody []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var err error
			rawBody, err = io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read request body: %v", err)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			for _, chunk := range []string{
				`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2}}`,
				`[DONE]`,
			} {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
			}
		}))
		defer server.Close()

		caller := llmfantasy.NewClient()
		maxTok := int64(1024)
		_, err := caller.Complete(t.Context(), llm.CallRequest{
			BaseURL:         server.URL,
			APIKey:          "test-key",
			APIBackend:      llm.APIBackendChatCompletions,
			Provider:        "openai",
			ModelID:         "gpt-5",
			MaxOutputTokens: &maxTok,
			Prompt:          harness.AssembledPrompt{System: "You are a helpful coding assistant."},
			History: []harness.Message{
				harness.UserMessage{Text: "first turn"},
			},
			Tools: []harness.ToolSchema{
				{Name: "Bash", Description: "run command", InputSchema: json.RawMessage(`{"type":"object"}`)},
			},
			HTTPClient: server.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("chat_completions raw request body: %s", string(rawBody))
		bodyText := string(rawBody)
		if !strings.Contains(bodyText, `"prompt_cache_key"`) &&
			!strings.Contains(bodyText, `"prompt_cache_retention"`) &&
			!strings.Contains(bodyText, `"cache_control"`) {
			t.Fatalf("chat_completions request contains no prompt caching fields: %s", bodyText)
		}
	})
}
