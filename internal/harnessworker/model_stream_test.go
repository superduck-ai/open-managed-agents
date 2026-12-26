package harnessworker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/messages"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

type recordingTurnSession struct {
	mu         sync.Mutex
	request    *codesessions.ModelRequest
	frames     []codesessions.HarnessModelFrame
	aborted    bool
	checkRetry func() error
}

func (s *recordingTurnSession) CheckRetry(context.Context) error {
	if s.checkRetry != nil {
		return s.checkRetry()
	}
	return nil
}

func (s *recordingTurnSession) Request() *codesessions.ModelRequest {
	return s.request
}

func (s *recordingTurnSession) ApplyFrame(_ context.Context, frame codesessions.HarnessModelFrame) error {
	s.mu.Lock()
	s.frames = append(s.frames, frame)
	s.mu.Unlock()
	return nil
}

func (s *recordingTurnSession) Abort(context.Context, codesessions.HarnessModelFacts) {
	s.mu.Lock()
	s.aborted = true
	s.mu.Unlock()
}

func (s *recordingTurnSession) snapshot() []codesessions.HarnessModelFrame {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.frames)
}

type recordingTurnStarter struct {
	mu         sync.Mutex
	sessions   []*recordingTurnSession
	checkRetry func() error
}

func (s *recordingTurnStarter) StartModelTurn(_ context.Context, claim db.HarnessTurnClaim, qualifiedModelID string, compaction bool) (modelTurnSession, error) {
	rec := &recordingTurnSession{
		checkRetry: s.checkRetry,
		request: &codesessions.ModelRequest{
			CodeSessionID:        claim.CodeSession.ExternalID,
			StartID:              "sevt_test_start",
			Model:                qualifiedModelID,
			SuppressPublicOutput: compaction,
		},
		frames: []codesessions.HarnessModelFrame{{Type: codesessions.HarnessModelOpen}},
	}
	s.mu.Lock()
	s.sessions = append(s.sessions, rec)
	s.mu.Unlock()
	return rec, nil
}

func (s *recordingTurnStarter) latestSession() *recordingTurnSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.sessions) == 0 {
		return nil
	}
	return s.sessions[len(s.sessions)-1]
}

func (s *recordingTurnStarter) latestFrames() []codesessions.HarnessModelFrame {
	latest := s.latestSession()
	if latest == nil {
		return nil
	}
	return latest.snapshot()
}

func newDirectTestWorker(upstreamURL string) (Worker, *recordingTurnStarter) {
	starter := &recordingTurnStarter{}
	direct := messages.NewDirectExecutor(nil, nil, nil).WithUpstreamResolver(func(_ context.Context, scope messages.DirectScope, modelID string) (llmproviders.Upstream, error) {
		backend := llmproviders.Messages
		upstreamModel := modelID
		if scope.SelectedModel != nil {
			if scope.SelectedModel.Provider.APIBackend != "" {
				backend = scope.SelectedModel.Provider.APIBackend
			}
			if scope.SelectedModel.UpstreamModelID != "" {
				upstreamModel = scope.SelectedModel.UpstreamModelID
			}
		} else if strings.HasPrefix(modelID, "openai/") {
			backend = llmproviders.ChatCompletions
		}
		return llmproviders.Upstream{
			APIBackend:       backend,
			BaseURL:          upstreamURL,
			APIKey:           "sk-test-upstream",
			ModelID:          upstreamModel,
			QualifiedModelID: modelID,
		}, nil
	})
	return Worker{
		threadPrefixes: newThreadPrefixCache(defaultThreadPrefixCacheEntries),
		directModels:   direct,
		turnStarter:    starter,
	}, starter
}

type fakeDirectRuntime struct {
	skillDocs    func(ctx context.Context, claim db.HarnessTurnClaim, directory string) ([]codesessions.HarnessSkillDocument, error)
	mcpTools     func(ctx context.Context, claim db.HarnessTurnClaim) (sessioncontract.HarnessMCPToolsResponse, error)
	waitBatch    func(ctx context.Context, lease db.HarnessTurnLease, taskUUID, fallbackMessageID string, wait time.Duration) (bool, error)
	completeTool func(ctx context.Context, claim db.HarnessTurnClaim) error
}

func (f fakeDirectRuntime) HarnessSkillDocuments(ctx context.Context, claim db.HarnessTurnClaim, directory string) ([]codesessions.HarnessSkillDocument, error) {
	if f.skillDocs == nil {
		return nil, nil
	}
	return f.skillDocs(ctx, claim, directory)
}

func (f fakeDirectRuntime) ResolveHarnessMCPTools(ctx context.Context, claim db.HarnessTurnClaim) (sessioncontract.HarnessMCPToolsResponse, error) {
	if f.mcpTools == nil {
		return sessioncontract.HarnessMCPToolsResponse{}, nil
	}
	return f.mcpTools(ctx, claim)
}

func (f fakeDirectRuntime) WaitHarnessToolBatch(ctx context.Context, lease db.HarnessTurnLease, taskUUID, fallbackMessageID string, wait time.Duration) (bool, error) {
	if f.waitBatch == nil {
		return true, nil
	}
	return f.waitBatch(ctx, lease, taskUUID, fallbackMessageID, wait)
}

func (f fakeDirectRuntime) CompleteHarnessTool(ctx context.Context, claim db.HarnessTurnClaim) error {
	if f.completeTool == nil {
		return nil
	}
	return f.completeTool(ctx, claim)
}

type redirectRoundTripper struct {
	target *url.URL
	base   http.RoundTripper
}

func (r redirectRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	u := *req.URL
	u.Scheme = r.target.Scheme
	u.Host = r.target.Host
	clone.URL = &u
	clone.Host = r.target.Host
	return r.base.RoundTrip(clone)
}

func redirectTestClient(server *httptest.Server) *http.Client {
	target, err := url.Parse(server.URL)
	if err != nil {
		panic(err)
	}
	base := server.Client().Transport
	if base == nil {
		base = http.DefaultTransport
	}
	return &http.Client{Transport: redirectRoundTripper{target: target, base: base}}
}

func TestHarnessWorkerProducesModelStream(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "sk-test-upstream" {
			t.Errorf("upstream X-Api-Key = %q, want sk-test-upstream", r.Header.Get("X-Api-Key"))
		}
		var request struct {
			MaxTokens int64 `json:"max_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode model request: %v", err)
		} else if request.MaxTokens != 256_000 {
			t.Errorf("model output budget = %d, want 256000", request.MaxTokens)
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
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	worker, starter := newDirectTestWorker(server.URL)
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn"}},
		CodeSession: db.CodeSession{ExternalID: "test", Model: "test", Metadata: json.RawMessage(`{"config":{"system_prompt":"Test."}}`)},
	}
	catalog := llmproviders.NewCatalog([]db.LLMProvider{{Slug: "default", Models: db.LLMModels{{ID: "test"}}}})
	config, err := resolveModelConfig(claim, nil, catalog)
	if err != nil {
		t.Fatal(err)
	}
	call := cloudharness.ToolCall{ID: "toolu_list", Name: "Bash", Arguments: `{"command":"ls /"}`}
	result := cloudharness.ToolResult{CallID: call.ID, Text: "bin\netc\nusr"}
	history := []cloudharness.Message{
		cloudharness.UserMessage{Text: "List the root directory."}, cloudharness.NewAssistantMessage([]cloudharness.
			AssistantBlock{cloudharness.ToolCallAssistantBlock(call)}),

		result,
	}
	input := cloudharness.StepInput{Message: cloudharness.InputMessage{GroupID: "thread", Content: result}}
	if err := worker.runModelStream(t.Context(), claim, config, nil, history, []cloudharness.StepInput{input}, nil); err != nil {
		t.Fatal(err)
	}
	received := starter.latestFrames()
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
	wantAssistantBlocks := []cloudharness.AssistantBlock{
		cloudharness.ReasoningAssistantBlock(cloudharness.ReasoningBlock{Text: "private", Provider: "default", Model: "default/test"}),
		cloudharness.TextAssistantBlock("answer"),
	}
	if final == nil || final.Next != codesessions.HarnessModelDone || final.Facts.EndedAt.IsZero() ||
		final.Facts.Usage.InputTokens == nil || *final.Facts.Usage.InputTokens != 3 ||
		final.Facts.Usage.OutputTokens == nil || *final.Facts.Usage.OutputTokens != 5 ||
		!slices.Equal(final.Blocks, []codesessions.HarnessModelBlock{{Index: 0, Thinking: true}, {Index: 1, Text: "answer"}}) ||
		!reflect.DeepEqual(final.AssistantBlocks, wantAssistantBlocks) ||
		len(final.Reasoning) != 0 ||
		strings.Contains(string(previewEncoded), "private") ||
		strings.Contains(string(blocksEncoded), "private") {
		t.Fatalf("unexpected final stream result: %+v", final)
	}
}

func TestHarnessWorkerStreamsMultipleToolCalls(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, _ *http.Request) {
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
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	worker, starter := newDirectTestWorker(server.URL)
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn"}},
		CodeSession: db.CodeSession{ExternalID: "test", Model: "test", Metadata: json.RawMessage(`{"config":{"system_prompt":"Test."}}`)},
	}
	catalog := llmproviders.NewCatalog([]db.LLMProvider{{Slug: "default", Models: db.LLMModels{{ID: "test"}}}})
	config, err := resolveModelConfig(claim, nil, catalog)
	if err != nil {
		t.Fatal(err)
	}
	user := cloudharness.UserMessage{Text: "Read both."}
	input := cloudharness.StepInput{Message: cloudharness.InputMessage{GroupID: "thread", Content: user}}
	if err := worker.runModelStream(t.Context(), claim, config, nil, []cloudharness.Message{user}, []cloudharness.StepInput{input}, nil); err != nil {
		t.Fatal(err)
	}
	received := starter.latestFrames()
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
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-test-upstream" {
			t.Errorf("Authorization = %q, want Bearer sk-test-upstream", r.Header.Get("Authorization"))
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
		if payload.Model != "deepseek-flash" || !payload.Stream || !payload.StreamOptions.IncludeUsage {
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
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	worker, starter := newDirectTestWorker(server.URL)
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
	if err := worker.runModelStream(t.Context(), claim, config, nil, []cloudharness.Message{user}, []cloudharness.StepInput{input}, nil); err != nil {
		t.Fatal(err)
	}
	received := starter.latestFrames()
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
	wantAssistantBlocks := []cloudharness.AssistantBlock{
		cloudharness.ReasoningAssistantBlock(cloudharness.ReasoningBlock{Text: "secret-thought", Provider: "openai", Model: "openai/deepseek-flash"}),
		cloudharness.TextAssistantBlock("hello world"),
	}
	if final == nil || final.Next != codesessions.HarnessModelDone || !slices.Equal(final.Blocks, wantBlocks) ||
		!reflect.DeepEqual(final.AssistantBlocks, wantAssistantBlocks) ||
		len(final.Reasoning) != 0 ||
		final.Facts.Usage.InputTokens == nil || *final.Facts.Usage.InputTokens != 18 ||
		final.Facts.Usage.OutputTokens == nil || *final.Facts.Usage.OutputTokens != 7 {
		t.Fatalf("chat final = %+v, want blocks %+v", final, wantBlocks)
	}
}

func TestHarnessWorkerCommitsMaxTokensStreamedText(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_len\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-6\",\"content\":[],\"usage\":{\"input_tokens\":12,\"output_tokens\":0}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"partial long answer\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\"},\"usage\":{\"output_tokens\":16384}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		} {
			_, _ = fmt.Fprint(w, event)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	worker, starter := newDirectTestWorker(server.URL)
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn"}},
		CodeSession: db.CodeSession{ExternalID: "test", Model: "anthropic/claude-sonnet-4-6", Metadata: json.RawMessage(`{"config":{"system_prompt":"Test."}}`)},
	}
	catalog := llmproviders.NewCatalog([]db.LLMProvider{
		{Slug: "anthropic", APIBackend: llmproviders.Messages, Models: db.LLMModels{{ID: "claude-sonnet-4-6"}}},
	})
	config, err := resolveModelConfig(claim, nil, catalog)
	if err != nil {
		t.Fatal(err)
	}
	user := cloudharness.UserMessage{Text: "Write a long document."}
	input := cloudharness.StepInput{Message: cloudharness.InputMessage{GroupID: "thread", Content: user}}
	msg, committed, err := worker.runModelStreamWithResult(t.Context(), claim, config, nil, []cloudharness.Message{user}, []cloudharness.StepInput{input}, nil)
	if err != nil || !committed || msg.TextContent("\n") != "partial long answer" {
		t.Fatalf("runModelStreamWithResult = (%+v, committed=%t, err=%v)", msg, committed, err)
	}
	received := starter.latestFrames()
	final := received[len(received)-1].Result
	wantBlocks := []codesessions.HarnessModelBlock{{Index: 0, Text: "partial long answer"}}
	if final == nil || final.Next != codesessions.HarnessModelDone || !slices.Equal(final.Blocks, wantBlocks) {
		t.Fatalf("max-tokens final = %+v, want blocks %+v", final, wantBlocks)
	}
}

func TestHarnessWorkerCommitsMaxTokensThinkingOnlyStream(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_think_len\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-6\",\"content\":[],\"usage\":{\"input_tokens\":12,\"output_tokens\":0}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"long reasoning only\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\"},\"usage\":{\"output_tokens\":16384}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		} {
			_, _ = fmt.Fprint(w, event)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	worker, starter := newDirectTestWorker(server.URL)
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn"}},
		CodeSession: db.CodeSession{ExternalID: "test", Model: "anthropic/claude-sonnet-4-6", Metadata: json.RawMessage(`{"config":{"system_prompt":"Test."}}`)},
	}
	catalog := llmproviders.NewCatalog([]db.LLMProvider{
		{Slug: "anthropic", APIBackend: llmproviders.Messages, Models: db.LLMModels{{ID: "claude-sonnet-4-6"}}},
	})
	config, err := resolveModelConfig(claim, nil, catalog)
	if err != nil {
		t.Fatal(err)
	}
	user := cloudharness.UserMessage{Text: "Think deeply."}
	input := cloudharness.StepInput{Message: cloudharness.InputMessage{GroupID: "thread", Content: user}}
	msg, committed, err := worker.runModelStreamWithResult(t.Context(), claim, config, nil, []cloudharness.Message{user}, []cloudharness.StepInput{input}, nil)
	reasoning := msg.ReasoningBlocks()
	if err != nil || !committed || msg.TextContent("\n") != "" || len(reasoning) != 1 || reasoning[0].Text != "long reasoning only" {
		t.Fatalf("runModelStreamWithResult = (%+v, committed=%t, err=%v)", msg, committed, err)
	}
	received := starter.latestFrames()
	final := received[len(received)-1].Result
	wantBlocks := []codesessions.HarnessModelBlock{{Index: 0, Thinking: true}}
	if final == nil || final.Next != codesessions.HarnessModelDone || !slices.Equal(final.Blocks, wantBlocks) {
		t.Fatalf("thinking-only max-tokens final = %+v, want blocks %+v", final, wantBlocks)
	}
}

func TestHarnessWorkerDropsCompleteToolCallOnMaxTokensWithoutError(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_tool_len\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-6\",\"content\":[],\"usage\":{\"input_tokens\":12,\"output_tokens\":0}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"Bash\",\"input\":{}}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"command\\\":\\\"echo hi\\\"}\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\"},\"usage\":{\"output_tokens\":16384}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		} {
			_, _ = fmt.Fprint(w, event)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	worker, starter := newDirectTestWorker(server.URL)
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn"}},
		CodeSession: db.CodeSession{ExternalID: "test", Model: "anthropic/claude-sonnet-4-6", Metadata: json.RawMessage(`{"config":{"system_prompt":"Test."}}`)},
	}
	catalog := llmproviders.NewCatalog([]db.LLMProvider{
		{Slug: "anthropic", APIBackend: llmproviders.Messages, Models: db.LLMModels{{ID: "claude-sonnet-4-6"}}},
	})
	config, err := resolveModelConfig(claim, nil, catalog)
	if err != nil {
		t.Fatal(err)
	}
	user := cloudharness.UserMessage{Text: "Run bash."}
	input := cloudharness.StepInput{Message: cloudharness.InputMessage{GroupID: "thread", Content: user}}
	msg, committed, err := worker.runModelStreamWithResult(t.Context(), claim, config, nil, []cloudharness.Message{user}, []cloudharness.StepInput{input}, nil)
	if err != nil || !committed || msg.TextContent("\n") != "" || len(msg.ToolCalls()) != 0 {
		t.Fatalf("runModelStreamWithResult = (%+v, committed=%t, err=%v)", msg, committed, err)
	}
	received := starter.latestFrames()
	final := received[len(received)-1].Result
	if final == nil || final.Next != codesessions.HarnessModelDone || len(final.Calls) != 0 || len(final.Blocks) != 0 {
		t.Fatalf("tool-only max-tokens final = %+v, want HarnessModelDone with 0 calls and 0 blocks", final)
	}
}

func TestShouldPrepareRequestHeader(t *testing.T) {
	header := cloudharness.RequestHeader{
		Reason: cloudharness.RequestHeaderReasonInitial,
		Digest: "abc",
		Config: cloudharness.RequestModelConfig{Model: "claude-sonnet-4-6"},
	}
	compactionCheckpoint := cloudharness.UserMessage{
		Text:   "[Compacted conversation summary]\nsummary",
		Source: &cloudharness.UserMessageSource{Kind: cloudharness.MessageSourceCompactionCheckpoint},
	}

	cases := []struct {
		name            string
		stepNumber      int
		history         []cloudharness.Message
		compactionReset bool
		want            bool
	}{
		{
			name:       "first step of turn evaluates even when header exists",
			stepNumber: 1,
			history:    []cloudharness.Message{header, cloudharness.UserMessage{Text: "next turn"}},
			want:       true,
		},
		{
			name:       "zero step evaluates",
			stepNumber: 0,
			history:    []cloudharness.Message{header},
			want:       true,
		},
		{
			name:       "mid-turn continuation skips when header already exists",
			stepNumber: 2,
			history:    []cloudharness.Message{header, cloudharness.UserMessage{Text: "hi"}},
			want:       false,
		},
		{
			name:       "mid-turn continuation evaluates when no header exists",
			stepNumber: 2,
			history:    []cloudharness.Message{cloudharness.UserMessage{Text: "hi"}},
			want:       true,
		},
		{
			name:       "mid-turn continuation evaluates after compaction checkpoint",
			stepNumber: 3,
			history:    []cloudharness.Message{header, compactionCheckpoint, cloudharness.UserMessage{Text: "after compact"}},
			want:       true,
		},
		{
			name:            "mid-turn continuation evaluates when compaction reset is pending despite surviving header",
			stepNumber:      3,
			history:         []cloudharness.Message{compactionCheckpoint, header, cloudharness.UserMessage{Text: "after recompact"}},
			compactionReset: true,
			want:            true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldPrepareRequestHeader(tc.stepNumber, tc.history, tc.compactionReset); got != tc.want {
				t.Fatalf("shouldPrepareRequestHeader(%d, history, %t) = %t, want %t", tc.stepNumber, tc.compactionReset, got, tc.want)
			}
		})
	}
}

func TestNeedsCompactionHeaderReset(t *testing.T) {
	header := cloudharness.RequestHeader{
		Reason: cloudharness.RequestHeaderReasonCompaction,
		Digest: "abc",
		Config: cloudharness.RequestModelConfig{Model: "claude-sonnet-4-6"},
	}
	checkpoint := cloudharness.UserMessage{
		Text:   "[Compacted conversation summary]\nsummary",
		Source: &cloudharness.UserMessageSource{Kind: cloudharness.MessageSourceCompactionCheckpoint},
	}
	user := cloudharness.UserMessage{Text: "next"}

	cases := []struct {
		name          string
		exec          *stepExecution
		history       []cloudharness.Message
		checkpointSeq int64
		want          bool
	}{
		{
			name:          "no compaction",
			exec:          &stepExecution{params: stepParams{loadedSeqs: []int64{1, 2}}},
			history:       []cloudharness.Message{header, user},
			checkpointSeq: 0,
			want:          false,
		},
		{
			name:          "surviving header predates recompaction checkpoint",
			exec:          &stepExecution{params: stepParams{loadedSeqs: []int64{5, 14, 16}}},
			history:       []cloudharness.Message{checkpoint, header, user},
			checkpointSeq: 21,
			want:          true,
		},
		{
			name:          "header written after latest checkpoint does not force reset",
			exec:          &stepExecution{params: stepParams{loadedSeqs: []int64{5, 14, 23, 25}}},
			history:       []cloudharness.Message{checkpoint, header, header, user},
			checkpointSeq: 21,
			want:          false,
		},
		{
			name:          "in-step compaction always forces reset",
			exec:          &stepExecution{params: stepParams{loadedSeqs: []int64{5, 14}}, compactedInStep: true},
			history:       []cloudharness.Message{checkpoint, header, user},
			checkpointSeq: 12,
			want:          true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.exec.needsCompactionHeaderReset(tc.history, tc.checkpointSeq); got != tc.want {
				t.Fatalf("needsCompactionHeaderReset() = %t, want %t", got, tc.want)
			}
		})
	}
}
