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

func TestHarnessWorkerProducesModelStream(t *testing.T) {
	facts := codesessions.HarnessModelFacts{EndedAt: time.Date(2026, 11, 25, 2, 0, 0, 0, time.UTC),
		Usage: codesessions.ModelRequestUsage{InputTokens: new(int64(3)), OutputTokens: new(int64(5))}}
	raw, err := json.Marshal(facts)
	if err != nil {
		t.Fatal(err)
	}
	frames := make(chan []codesessions.HarnessModelFrame, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get(sessioncontract.HarnessModelStreamHeader)
		if !strings.HasPrefix(key, "1:") {
			t.Error("model request did not select Worker-owned events")
		}
		var request struct {
			MaxTokens int64 `json:"max_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode model request: %v", err)
		} else if request.MaxTokens != 16384 {
			t.Errorf("model output budget = %d, want 16384", request.MaxTokens)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []struct {
			name string
			data string
		}{
			{"message_start", `{"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":3,"output_tokens":0}}}`},
			{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"private"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":0}`},
			{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"answer"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":1}`},
			{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`},
			{"message_stop", `{"type":"message_stop"}`},
		} {
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.name, event.data)
		}
		_, _ = fmt.Fprintf(w, "\n%s%s %s\n\n", sessioncontract.HarnessModelFactsComment, key, base64.RawURLEncoding.EncodeToString(raw))
	})
	mux.HandleFunc("/v1/code/sessions/test/worker/events", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(sessioncontract.HarnessTurnHeader) != "turn" {
			t.Error("event stream did not carry the claimed turn")
		}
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
	claim := db.HarnessTurnClaim{Lease: db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn"}},
		CodeSession: db.CodeSession{ExternalID: "test", Model: "test", Metadata: json.RawMessage(`{"config":{"system_prompt":"Test."}}`)}}
	catalog := llmproviders.NewCatalog([]db.LLMProvider{{Slug: "default", Models: db.LLMModels{{ID: "test"}}}})
	config, err := resolveModelConfig(claim, nil, catalog)
	if err != nil {
		t.Fatal(err)
	}
	call := cloudharness.ToolCall{ID: "toolu_list", Name: "Bash", Arguments: `{"command":"ls /"}`}
	result := cloudharness.ToolResult{CallID: call.ID, Text: "bin\netc\nusr"}
	history := []cloudharness.Message{
		cloudharness.UserMessage{Text: "List the root directory."},
		cloudharness.AssistantMessage{Calls: []cloudharness.ToolCall{call}},
		result,
	}
	input := cloudharness.StepInput{Message: cloudharness.InputMessage{GroupID: "thread", Content: result}}
	if err := worker.runModelStream(t.Context(), claim, "integration-token", config, nil, history, []cloudharness.StepInput{input}, nil); err != nil {
		t.Fatal(err)
	}
	received := <-frames
	var order []string
	for _, frame := range received {
		order = append(order, frame.Type)
	}
	if !slices.Equal(order, []string{codesessions.HarnessModelOpen, codesessions.HarnessThinkingStart, codesessions.HarnessThinkingEnd, codesessions.HarnessTextDelta, codesessions.HarnessModelFinish}) {
		t.Fatalf("event order = %v", order)
	}
	final := received[4].Result
	previewEncoded, err := json.Marshal(received[:4])
	if err != nil {
		t.Fatal(err)
	}
	blocksEncoded, err := json.Marshal(final.Blocks)
	if err != nil {
		t.Fatal(err)
	}
	if final == nil || final.Next != codesessions.HarnessModelDone || !final.Facts.EndedAt.Equal(facts.EndedAt) ||
		!slices.Equal(final.Blocks, []codesessions.HarnessModelBlock{{Index: 0, Thinking: true}, {Index: 1, Text: "answer"}}) ||
		!slices.Equal(final.Reasoning, []cloudharness.ReasoningBlock{{Text: "private"}}) ||
		strings.Contains(string(previewEncoded), "private") ||
		strings.Contains(string(blocksEncoded), "private") {
		t.Fatalf("unexpected final stream result: %+v", final)
	}
}

func TestHarnessWorkerStreamsMultipleToolCalls(t *testing.T) {
	facts := codesessions.HarnessModelFacts{EndedAt: time.Date(2026, 11, 25, 2, 0, 0, 0, time.UTC)}
	raw, err := json.Marshal(facts)
	if err != nil {
		t.Fatal(err)
	}
	frames := make(chan []codesessions.HarnessModelFrame, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get(sessioncontract.HarnessModelStreamHeader)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []struct {
			name string
			data string
		}{
			{"message_start", `{"type":"message_start","message":{"id":"msg_multi","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":3,"output_tokens":0}}}`},
			{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"Read","input":{}}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"file_path\":\"/tmp/a\"}"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":0}`},
			{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_2","name":"Read","input":{}}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"file_path\":\"/tmp/b\"}"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":1}`},
			{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":8}}`},
			{"message_stop", `{"type":"message_stop"}`},
		} {
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.name, event.data)
		}
		_, _ = fmt.Fprintf(w, "\n%s%s %s\n\n", sessioncontract.HarnessModelFactsComment, key, base64.RawURLEncoding.EncodeToString(raw))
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
	claim := db.HarnessTurnClaim{Lease: db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn"}},
		CodeSession: db.CodeSession{ExternalID: "test", Model: "test", Metadata: json.RawMessage(`{"config":{"system_prompt":"Test."}}`)}}
	catalog := llmproviders.NewCatalog([]db.LLMProvider{{Slug: "default", Models: db.LLMModels{{ID: "test"}}}})
	config, err := resolveModelConfig(claim, nil, catalog)
	if err != nil {
		t.Fatal(err)
	}
	user := cloudharness.UserMessage{Text: "Read both."}
	input := cloudharness.StepInput{Message: cloudharness.InputMessage{GroupID: "thread", Content: user}}
	if err := worker.runModelStream(t.Context(), claim, "integration-token", config, nil, []cloudharness.Message{user}, []cloudharness.StepInput{input}, nil); err != nil {
		t.Fatal(err)
	}
	received := <-frames
	final := received[len(received)-1].Result
	want := []cloudharness.ToolCall{
		{ID: "toolu_1", Name: "Read", Arguments: `{"file_path":"/tmp/a"}`},
		{ID: "toolu_2", Name: "Read", Arguments: `{"file_path":"/tmp/b"}`},
	}
	if final == nil || final.Next != codesessions.HarnessModelTool || !slices.Equal(final.Calls, want) {
		t.Fatalf("multi-tool final = %+v, want calls %+v", final, want)
	}
}

func TestHarnessWorkerStreamsChatCompletionsReasoningTextAndTools(t *testing.T) {
	facts := codesessions.HarnessModelFacts{
		EndedAt: time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC),
		Usage:   codesessions.ModelRequestUsage{InputTokens: new(int64(18)), OutputTokens: new(int64(7))},
	}
	rawFacts, err := json.Marshal(facts)
	if err != nil {
		t.Fatal(err)
	}
	frames := make(chan []codesessions.HarnessModelFrame, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get(sessioncontract.HarnessModelStreamHeader)
		if !strings.HasPrefix(key, "1:") {
			t.Error("chat completions request missing stream key")
		}
		var payload struct {
			Model         string `json:"model"`
			Stream        bool   `json:"stream"`
			StreamOptions struct {
				IncludeUsage bool `json:"include_usage"`
			} `json:"stream_options"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode chat request: %v", err)
		}
		if payload.Model != "openai/deepseek-flash" || !payload.Stream || !payload.StreamOptions.IncludeUsage {
			t.Errorf("unexpected chat payload: %+v", payload)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, chunk := range []string{
			`{"id":"chat_1","choices":[{"index":0,"delta":{"role":"assistant"}}]}`,
			`{"id":"chat_1","choices":[{"index":0,"delta":{"reasoning_content":"secret-thought"}}]}`,
			`{"id":"chat_1","choices":[{"index":0,"delta":{"content":"hello "}}]}`,
			`{"id":"chat_1","choices":[{"index":0,"delta":{"content":"world"},"finish_reason":"stop"}],"usage":{"prompt_tokens":18,"completion_tokens":7}}`,
			`[DONE]`,
		} {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
		}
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
		CodeSession: db.CodeSession{ExternalID: "test", Model: "openai/deepseek-flash", Metadata: json.RawMessage(`{"config":{"system_prompt":"Test."}}`)},
	}
	catalog := llmproviders.NewCatalog([]db.LLMProvider{
		{Slug: "openai", APIBackend: llmproviders.ChatCompletions, Models: db.LLMModels{{ID: "deepseek-flash"}}},
	})
	config, err := resolveModelConfig(claim, nil, catalog)
	if err != nil {
		t.Fatal(err)
	}
	if config.apiBackend != llmproviders.ChatCompletions {
		t.Fatalf("apiBackend = %q, want chat_completions", config.apiBackend)
	}
	user := cloudharness.UserMessage{Text: "Say hello world."}
	input := cloudharness.StepInput{Message: cloudharness.InputMessage{GroupID: "thread", Content: user}}
	if err := worker.runModelStream(t.Context(), claim, "integration-token", config, nil, []cloudharness.Message{user}, []cloudharness.StepInput{input}, nil); err != nil {
		t.Fatal(err)
	}
	received := <-frames
	var order []string
	for _, frame := range received {
		order = append(order, frame.Type)
	}
	wantOrder := []string{
		codesessions.HarnessModelOpen,
		codesessions.HarnessThinkingStart,
		codesessions.HarnessThinkingEnd,
		codesessions.HarnessTextDelta,
		codesessions.HarnessTextDelta,
		codesessions.HarnessModelFinish,
	}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("chat event order = %v, want %v", order, wantOrder)
	}
	final := received[len(received)-1].Result
	wantBlocks := []codesessions.HarnessModelBlock{
		{Index: 0, Thinking: true},
		{Index: 1, Text: "hello world"},
	}
	if final == nil || final.Next != codesessions.HarnessModelDone || !slices.Equal(final.Blocks, wantBlocks) ||
		!slices.Equal(final.Reasoning, []cloudharness.ReasoningBlock{{Text: "secret-thought"}}) {
		t.Fatalf("chat final = %+v, want blocks %+v", final, wantBlocks)
	}
}
