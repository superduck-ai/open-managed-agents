package harnessworker

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
)

func TestHarnessModelReplaysAnthropicThinkingAndRedactedBlocks(t *testing.T) {
	type wireBlock struct {
		Type      string `json:"type"`
		Text      string `json:"text"`
		Thinking  string `json:"thinking"`
		Signature string `json:"signature"`
		Data      string `json:"data"`
		ID        string `json:"id"`
	}
	type wireRequest struct {
		Messages []struct {
			Role    string      `json:"role"`
			Content []wireBlock `json:"content"`
		} `json:"messages"`
	}
	var secondRequest wireRequest
	step := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		step++
		if step == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, event := range []struct {
				name string
				data string
			}{
				{"message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":10,"output_tokens":0}}}`},
				{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`},
				{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan step"}}`},
				{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_abc123"}}`},
				{"content_block_stop", `{"type":"content_block_stop","index":0}`},
				{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"opaque_redacted_blob"}}`},
				{"content_block_stop", `{"type":"content_block_stop","index":1}`},
				{"content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}}`},
				{"content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"command\":\"pwd\"}"}}`},
				{"content_block_stop", `{"type":"content_block_stop","index":2}`},
				{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":12}}`},
				{"message_stop", `{"type":"message_stop"}`},
			} {
				_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.name, event.data)
			}
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&secondRequest); err != nil {
			t.Errorf("decode second request: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []struct {
			name string
			data string
		}{
			{"message_start", `{"type":"message_start","message":{"id":"msg_2","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":20,"output_tokens":0}}}`},
			{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"done"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":0}`},
			{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}`},
			{"message_stop", `{"type":"message_stop"}`},
		} {
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.name, event.data)
		}
	}))
	defer server.Close()

	worker := Worker{apiURL: server.URL}
	claim := db.HarnessTurnClaim{CodeSession: db.CodeSession{Model: "default/test", Metadata: json.RawMessage(`{"config":{"system_prompt":"Test."}}`)}}
	catalog := llmproviders.NewCatalog([]db.LLMProvider{{Slug: "default", Models: db.LLMModels{{ID: "test"}}}})
	config, err := resolveModelConfig(claim, nil, catalog)
	if err != nil {
		t.Fatal(err)
	}
	model, _, err := worker.model(t.Context(), "turn", "token", config, []fantasy.Tool{fantasy.FunctionTool{Name: "Bash"}}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	firstHistory := []cloudharness.Message{cloudharness.UserMessage{Text: "Check directory."}}
	completed, err := model.Complete(t.Context(), firstHistory)
	if err != nil {
		t.Fatal(err)
	}
	secondHistory := append(firstHistory, completed.Message, cloudharness.ToolResult{CallID: "toolu_1", Text: "/workspace"})
	if _, err := model.Complete(t.Context(), secondHistory); err != nil {
		t.Fatal(err)
	}
	if len(secondRequest.Messages) < 2 {
		t.Fatalf("second request messages = %+v", secondRequest.Messages)
	}
	assistantBlocks := secondRequest.Messages[1].Content
	if len(assistantBlocks) != 3 {
		t.Fatalf("assistant replay blocks = %+v, want thinking + redacted_thinking + tool_use", assistantBlocks)
	}
	if assistantBlocks[0].Type != "thinking" || assistantBlocks[0].Thinking != "plan step" || assistantBlocks[0].Signature != "sig_abc123" {
		t.Fatalf("first replay block = %+v, want thinking with signature", assistantBlocks[0])
	}
	if assistantBlocks[1].Type != "redacted_thinking" || assistantBlocks[1].Data != "opaque_redacted_blob" {
		t.Fatalf("second replay block = %+v, want redacted_thinking", assistantBlocks[1])
	}
	if assistantBlocks[2].Type != "tool_use" || assistantBlocks[2].ID != "toolu_1" {
		t.Fatalf("third replay block = %+v, want tool_use", assistantBlocks[2])
	}
}

func TestHarnessModelReplaysChatCompletionsReasoningContent(t *testing.T) {
	type wireMessage struct {
		Role             string          `json:"role"`
		ReasoningContent json.RawMessage `json:"reasoning_content"`
	}
	type wireRequest struct {
		Messages []wireMessage `json:"messages"`
	}
	for _, tc := range []struct {
		name      string
		deltaJSON string
		wantRaw   string
	}{
		{
			name:      "non-empty reasoning",
			deltaJSON: `{"id":"chat_1","choices":[{"index":0,"delta":{"reasoning_content":"need bash"}}]}`,
			wantRaw:   `"need bash"`,
		},
		{
			name:      "present empty reasoning",
			deltaJSON: `{"id":"chat_1","choices":[{"index":0,"delta":{"reasoning_content":""}}]}`,
			wantRaw:   `""`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var secondRequest wireRequest
			step := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				step++
				if step == 1 {
					w.Header().Set("Content-Type", "text/event-stream")
					for _, chunk := range []string{
						`{"id":"chat_1","choices":[{"index":0,"delta":{"role":"assistant"}}]}`,
						tc.deltaJSON,
						`{"id":"chat_1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Bash","arguments":"{\"command\":\"pwd\"}"}}]}}]}`,
						`{"id":"chat_1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`,
						`[DONE]`,
					} {
						_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
					}
					return
				}
				if err := json.NewDecoder(r.Body).Decode(&secondRequest); err != nil {
					t.Errorf("decode second chat request: %v", err)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				for _, chunk := range []string{
					`{"id":"chat_2","choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":3}}`,
					`[DONE]`,
				} {
					_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
				}
			}))
			defer server.Close()

			worker := Worker{apiURL: server.URL}
			claim := db.HarnessTurnClaim{CodeSession: db.CodeSession{Model: "openai/deepseek-reasoner", Metadata: json.RawMessage(`{"config":{"system_prompt":"Test."}}`)}}
			catalog := llmproviders.NewCatalog([]db.LLMProvider{{Slug: "openai", APIBackend: llmproviders.ChatCompletions, Models: db.LLMModels{{ID: "deepseek-reasoner"}}}})
			config, err := resolveModelConfig(claim, nil, catalog)
			if err != nil {
				t.Fatal(err)
			}
			model, _, err := worker.model(t.Context(), "turn", "token", config, []fantasy.Tool{fantasy.FunctionTool{Name: "Bash"}}, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			firstHistory := []cloudharness.Message{cloudharness.UserMessage{Text: "Check directory."}}
			completed, err := model.Complete(t.Context(), firstHistory)
			if err != nil {
				t.Fatal(err)
			}
			secondHistory := append(firstHistory, completed.Message, cloudharness.ToolResult{CallID: "call_1", Text: "/workspace"})
			if _, err := model.Complete(t.Context(), secondHistory); err != nil {
				t.Fatal(err)
			}
			var assistant *wireMessage
			for i := range secondRequest.Messages {
				if secondRequest.Messages[i].Role == "assistant" {
					assistant = &secondRequest.Messages[i]
					break
				}
			}
			if assistant == nil || string(assistant.ReasoningContent) != tc.wantRaw {
				t.Fatalf("assistant replay = %+v, want reasoning_content %s", assistant, tc.wantRaw)
			}
		})
	}
}

func TestHarnessModelPropagatesEffortAndInterleavedThinking(t *testing.T) {
	t.Run("anthropic", func(t *testing.T) {
		var gotBeta string
		var gotBody struct {
			OutputConfig *struct {
				Effort string `json:"effort"`
			} `json:"output_config"`
			Thinking *struct {
				Type string `json:"type"`
			} `json:"thinking"`
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotBeta = strings.Join(r.Header.Values("anthropic-beta"), ",")
			if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
				t.Errorf("decode request: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"captured"}}`))
		}))
		defer server.Close()

		worker := Worker{apiURL: server.URL}
		claim := db.HarnessTurnClaim{CodeSession: db.CodeSession{Model: "anthropic/claude-sonnet-4-6", Metadata: json.RawMessage(`{"config":{"system_prompt":"Test."}}`)}}
		rootSnapshot := json.RawMessage(`{"model":{"id":"anthropic/claude-sonnet-4-6","speed":"standard","effort":{"type":"high"}}}`)
		catalog := llmproviders.NewCatalog([]db.LLMProvider{{Slug: "anthropic", APIBackend: llmproviders.Messages, Models: db.LLMModels{{ID: "claude-sonnet-4-6"}}}})
		config, err := resolveModelConfig(claim, rootSnapshot, catalog)
		if err != nil {
			t.Fatal(err)
		}
		model, _, err := worker.model(t.Context(), "turn", "token", config, nil, server.Client())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = model.Complete(t.Context(), []cloudharness.Message{cloudharness.UserMessage{Text: "Think hard."}})
		if !strings.Contains(gotBeta, "interleaved-thinking-2025-05-14") {
			t.Fatalf("anthropic-beta = %q, want interleaved-thinking-2025-05-14", gotBeta)
		}
		if gotBody.OutputConfig == nil || gotBody.OutputConfig.Effort != "high" {
			t.Fatalf("output_config = %+v, want effort high", gotBody.OutputConfig)
		}
		if gotBody.Thinking == nil || gotBody.Thinking.Type != "adaptive" {
			t.Fatalf("thinking = %+v, want adaptive", gotBody.Thinking)
		}
	})

	t.Run("chat_completions", func(t *testing.T) {
		var gotBody struct {
			ReasoningEffort string `json:"reasoning_effort"`
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
				t.Errorf("decode request: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"captured"}}`))
		}))
		defer server.Close()

		worker := Worker{apiURL: server.URL}
		claim := db.HarnessTurnClaim{CodeSession: db.CodeSession{Model: "openai/deepseek-reasoner", Metadata: json.RawMessage(`{"config":{"system_prompt":"Test."}}`)}}
		rootSnapshot := json.RawMessage(`{"model":{"id":"openai/deepseek-reasoner","speed":"standard","effort":{"type":"medium"}}}`)
		catalog := llmproviders.NewCatalog([]db.LLMProvider{{Slug: "openai", APIBackend: llmproviders.ChatCompletions, Models: db.LLMModels{{ID: "deepseek-reasoner"}}}})
		config, err := resolveModelConfig(claim, rootSnapshot, catalog)
		if err != nil {
			t.Fatal(err)
		}
		model, _, err := worker.model(t.Context(), "turn", "token", config, nil, server.Client())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = model.Complete(t.Context(), []cloudharness.Message{cloudharness.UserMessage{Text: "Think medium."}})
		if gotBody.ReasoningEffort != "medium" {
			t.Fatalf("reasoning_effort = %q, want medium", gotBody.ReasoningEffort)
		}
	})
}
