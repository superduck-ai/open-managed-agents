package harnessworker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	compactionbasic "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/basic"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

type capturedAnthropicRequest struct {
	Raw    string `json:"-"`
	System []struct {
		Text         string         `json:"text"`
		CacheControl map[string]any `json:"cache_control"`
	} `json:"system"`
	Tools []struct {
		Name         string         `json:"name"`
		CacheControl map[string]any `json:"cache_control"`
	} `json:"tools"`
}

func (r capturedAnthropicRequest) systemTexts() []string {
	out := make([]string, 0, len(r.System))
	for _, block := range r.System {
		out = append(out, block.Text)
	}
	return out
}

func (r capturedAnthropicRequest) toolNames() []string {
	out := make([]string, 0, len(r.Tools))
	for _, tool := range r.Tools {
		out = append(out, tool.Name)
	}
	return out
}

func TestHarnessPromptCachingAndCompactionPrefixReuse(t *testing.T) {
	var mu sync.Mutex
	var captured []capturedAnthropicRequest

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		var req capturedAnthropicRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Errorf("unmarshal body: %v", err)
		}
		req.Raw = string(raw)
		mu.Lock()
		captured = append(captured, req)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "event: message_start\ndata: %s\n\n", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":100,"output_tokens":0}}}`)
		_, _ = fmt.Fprintf(w, "event: content_block_start\ndata: %s\n\n", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
		_, _ = fmt.Fprintf(w, "event: content_block_delta\ndata: %s\n\n", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"## Goal\nDone"}}`)
		_, _ = fmt.Fprintf(w, "event: content_block_stop\ndata: %s\n\n", `{"type":"content_block_stop","index":0}`)
		_, _ = fmt.Fprintf(w, "event: message_delta\ndata: %s\n\n", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":10}}`)
		_, _ = fmt.Fprintf(w, "event: message_stop\ndata: %s\n\n", `{"type":"message_stop"}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	worker, _ := newDirectTestWorker(server.URL)
	compactionWorker := worker
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-1", SessionUUID: "sess-1"}},
		CodeSession: db.CodeSession{ExternalID: "cs-1", Model: "test"},
	}
	cfg := modelConfig{
		id:              "claude-sonnet-4-6",
		prompt:          "Main agent system prompt.",
		maxOutputTokens: 1024,
		contextWindow:   200_000,
	}
	tools := []cloudharness.ToolSchema{
		{Name: "Bash", Description: "run bash", InputSchema: json.RawMessage(`{"type":"object"}`)},
		{Name: "Read", Description: "read file", InputSchema: json.RawMessage(`{"type":"object"}`)},
	}
	lastUser := cloudharness.UserMessage{Text: "continue"}
	history := []cloudharness.Message{
		cloudharness.UserMessage{Text: "inspect repo"}, cloudharness.TextAssistantMessage("checking files"), lastUser,
	}
	input := cloudharness.StepInput{Message: cloudharness.InputMessage{GroupID: "thread", Content: lastUser}}

	if err := worker.runModelStream(t.Context(), claim, cfg, tools, history, []cloudharness.StepInput{input}, nil); err != nil {
		t.Fatal(err)
	}

	step, err := worker.newStepExecution(t.Context(), stepParams{claim: claim, model: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worker.summarizeCompactionRegion(t.Context(), step, compactionbasic.SummarizationInput{
		SystemPrompt: "Compaction summarizer system prompt.",
		Messages:     history,
		MaxTokens:    512,
		Provider:     "anthropic",
		Model:        cfg.id,
	}); err != nil {
		t.Fatal(err)
	}

	summaryPrompt, err := codesessions.HarnessSummaryPrompt()
	if err != nil {
		t.Fatal(err)
	}
	compactionHistory := append(slices.Clone(history), cloudharness.UserMessage{Text: codesessions.HarnessSummaryUserPrompt() + "\n\n" + summaryPrompt})
	if err := compactionWorker.runCompactionStream(t.Context(), step, claim, claim.Session, cfg, compactionHistory, 7); err != nil {
		t.Fatal(err)
	}

	if len(captured) != 3 {
		t.Fatalf("captured %d requests, want 3", len(captured))
	}
	mainReq := captured[0]
	inStepCompactionReq := captured[1]
	standaloneCompactionReq := captured[2]

	t.Run("main_model_request_has_cache_control", func(t *testing.T) {
		if !strings.Contains(mainReq.Raw, `"cache_control"`) {
			t.Errorf("main model request has no cache_control: %s", mainReq.Raw)
		}
	})

	t.Run("in_step_compaction_reuses_main_system_and_tools_prefix", func(t *testing.T) {
		if !slices.Equal(inStepCompactionReq.systemTexts(), mainReq.systemTexts()) {
			t.Errorf("in-step compaction system prompt mismatch: got %q, want %q", inStepCompactionReq.systemTexts(), mainReq.systemTexts())
		}
		if !slices.Equal(inStepCompactionReq.toolNames(), mainReq.toolNames()) {
			t.Errorf("in-step compaction tools mismatch: got %v, want %v", inStepCompactionReq.toolNames(), mainReq.toolNames())
		}
	})

	t.Run("standalone_compaction_reuses_main_system_and_tools_prefix", func(t *testing.T) {
		if !slices.Equal(standaloneCompactionReq.systemTexts(), mainReq.systemTexts()) {
			t.Errorf("standalone compaction system prompt mismatch: got %q, want %q", standaloneCompactionReq.systemTexts(), mainReq.systemTexts())
		}
		if !slices.Equal(standaloneCompactionReq.toolNames(), mainReq.toolNames()) {
			t.Errorf("standalone compaction tools mismatch: got %v, want %v", standaloneCompactionReq.toolNames(), mainReq.toolNames())
		}
	})
}

type anthropicWireRequest struct {
	Raw          string
	Tools        []any
	System       []any
	Messages     []any
	ToolChoice   any
	OutputConfig any
	Thinking     any
}

func parseAnthropicWireRequest(t *testing.T, raw []byte) anthropicWireRequest {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal anthropic wire request: %v", err)
	}
	req := anthropicWireRequest{
		Raw:          string(raw),
		ToolChoice:   body["tool_choice"],
		OutputConfig: body["output_config"],
		Thinking:     body["thinking"],
	}
	if v, ok := body["tools"].([]any); ok {
		req.Tools = v
	}
	if v, ok := body["system"].([]any); ok {
		req.System = v
	}
	if v, ok := body["messages"].([]any); ok {
		req.Messages = v
	}
	return req
}

func stripCacheControl(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, v := range typed {
			if k == "cache_control" {
				continue
			}
			out[k] = stripCacheControl(v)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, v := range typed {
			out[i] = stripCacheControl(v)
		}
		return out
	default:
		return value
	}
}

func canonicalJSONWithoutCacheControl(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(stripCacheControl(value))
	if err != nil {
		t.Fatalf("marshal canonical json: %v", err)
	}
	return string(encoded)
}

func countCacheControlMarkers(value any) int {
	switch typed := value.(type) {
	case map[string]any:
		total := 0
		for k, v := range typed {
			if k == "cache_control" && v != nil {
				total++
				continue
			}
			total += countCacheControlMarkers(v)
		}
		return total
	case []any:
		total := 0
		for _, v := range typed {
			total += countCacheControlMarkers(v)
		}
		return total
	default:
		return 0
	}
}

func hasCacheControl(value any) bool {
	m, ok := value.(map[string]any)
	if !ok {
		return false
	}
	cc, ok := m["cache_control"].(map[string]any)
	return ok && cc["type"] == "ephemeral"
}

func lastMessageHasCacheControl(req anthropicWireRequest) bool {
	if len(req.Messages) == 0 {
		return false
	}
	lastMsg, ok := req.Messages[len(req.Messages)-1].(map[string]any)
	if !ok {
		return false
	}
	content, ok := lastMsg["content"].([]any)
	if !ok || len(content) == 0 {
		return false
	}
	return hasCacheControl(content[len(content)-1])
}

func assertAnthropicCacheBreakpoints(t *testing.T, label string, req anthropicWireRequest) {
	t.Helper()
	var parsed any
	if err := json.Unmarshal([]byte(req.Raw), &parsed); err != nil {
		t.Fatalf("%s: unmarshal raw: %v", label, err)
	}
	total := countCacheControlMarkers(parsed)
	if total == 0 || total > 4 {
		t.Errorf("%s: cache_control breakpoint count = %d, want in [1, 4]", label, total)
	}
	if len(req.Tools) > 0 && !hasCacheControl(req.Tools[len(req.Tools)-1]) {
		t.Errorf("%s: last tool missing ephemeral cache_control", label)
	}
	if len(req.System) > 0 && !hasCacheControl(req.System[len(req.System)-1]) {
		t.Errorf("%s: last system block missing ephemeral cache_control", label)
	}
	if len(req.Messages) > 0 && !lastMessageHasCacheControl(req) {
		t.Errorf("%s: last message content block missing ephemeral cache_control", label)
	}
}

func assertAnthropicPrefixStable(t *testing.T, label string, prev, curr anthropicWireRequest) {
	t.Helper()
	if got, want := canonicalJSONWithoutCacheControl(t, curr.Tools), canonicalJSONWithoutCacheControl(t, prev.Tools); got != want {
		t.Errorf("%s: tools prefix mutated\ngot:  %s\nwant: %s", label, got, want)
	}
	if got, want := canonicalJSONWithoutCacheControl(t, curr.System), canonicalJSONWithoutCacheControl(t, prev.System); got != want {
		t.Errorf("%s: system prefix mutated\ngot:  %s\nwant: %s", label, got, want)
	}
	if len(curr.Messages) < len(prev.Messages) {
		t.Errorf("%s: messages shrunk from %d to %d", label, len(prev.Messages), len(curr.Messages))
		return
	}
	for i := range prev.Messages {
		got := canonicalJSONWithoutCacheControl(t, curr.Messages[i])
		want := canonicalJSONWithoutCacheControl(t, prev.Messages[i])
		if got != want {
			t.Errorf("%s: message[%d] prefix mutated\ngot:  %s\nwant: %s", label, i, got, want)
		}
	}
	if got, want := canonicalJSONWithoutCacheControl(t, curr.ToolChoice), canonicalJSONWithoutCacheControl(t, prev.ToolChoice); got != want {
		t.Errorf("%s: tool_choice changed: got %s, want %s", label, got, want)
	}
	if got, want := canonicalJSONWithoutCacheControl(t, curr.OutputConfig), canonicalJSONWithoutCacheControl(t, prev.OutputConfig); got != want {
		t.Errorf("%s: output_config changed: got %s, want %s", label, got, want)
	}
	if got, want := canonicalJSONWithoutCacheControl(t, curr.Thinking), canonicalJSONWithoutCacheControl(t, prev.Thinking); got != want {
		t.Errorf("%s: thinking changed: got %s, want %s", label, got, want)
	}
}

func writeAnthropicTextSSE(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = fmt.Fprintf(w, "event: message_start\ndata: %s\n\n", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","usage":{"input_tokens":100,"output_tokens":0}}}`)
	_, _ = fmt.Fprintf(w, "event: content_block_start\ndata: %s\n\n", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
	encoded, _ := json.Marshal(text)
	_, _ = fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%s}}\n\n", encoded)
	_, _ = fmt.Fprintf(w, "event: content_block_stop\ndata: %s\n\n", `{"type":"content_block_stop","index":0}`)
	_, _ = fmt.Fprintf(w, "event: message_delta\ndata: %s\n\n", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":10}}`)
	_, _ = fmt.Fprintf(w, "event: message_stop\ndata: %s\n\n", `{"type":"message_stop"}`)
}

func writeAnthropicToolUseSSE(w http.ResponseWriter, callID, toolName, rawInput string) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = fmt.Fprintf(w, "event: message_start\ndata: %s\n\n", `{"type":"message_start","message":{"id":"msg_tool","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","usage":{"input_tokens":100,"output_tokens":0}}}`)
	_, _ = fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":%q,\"name\":%q,\"input\":{}}}\n\n", callID, toolName)
	encoded, _ := json.Marshal(rawInput)
	_, _ = fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":%s}}\n\n", encoded)
	_, _ = fmt.Fprintf(w, "event: content_block_stop\ndata: %s\n\n", `{"type":"content_block_stop","index":0}`)
	_, _ = fmt.Fprintf(w, "event: message_delta\ndata: %s\n\n", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":15}}`)
	_, _ = fmt.Fprintf(w, "event: message_stop\ndata: %s\n\n", `{"type":"message_stop"}`)
}

func TestHarnessMultiStepPrefixStabilityAndBreakpoints(t *testing.T) {
	var mu sync.Mutex
	var captured []anthropicWireRequest
	stepIndex := 0

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		mu.Lock()
		captured = append(captured, parseAnthropicWireRequest(t, raw))
		current := stepIndex
		stepIndex++
		mu.Unlock()

		switch current {
		case 0:
			writeAnthropicToolUseSSE(w, "call_1", "Bash", `{"command":"ls"}`)
		case 1:
			writeAnthropicToolUseSSE(w, "call_2", "Read", `{"path":"README.md"}`)
		default:
			writeAnthropicTextSSE(w, "Done.")
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	baseTime := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	now := baseTime
	worker, starter := newDirectTestWorker(server.URL)
	worker.WithClock(func() time.Time { return now })

	tools := []cloudharness.ToolSchema{
		{Name: "Bash", Description: "run bash", InputSchema: json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"}}}`)},
		{Name: "Read", Description: "read file", InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)},
	}
	cfg := modelConfig{
		id:              "claude-sonnet-4-6",
		prompt:          "Main agent system prompt.",
		effort:          "high",
		maxOutputTokens: 1024,
		contextWindow:   200_000,
	}

	var history []cloudharness.Message
	runStep := func(turnNum, stepNum int, at time.Time, prevMsgAt time.Time, msg cloudharness.Message, content cloudharness.Input, dedupID string) {
		t.Helper()
		now = at
		history = append(history, msg)
		var prevPtr *time.Time
		if !prevMsgAt.IsZero() {
			prevCopy := prevMsgAt
			prevPtr = &prevCopy
		}
		atCopy := at
		claim := db.HarnessTurnClaim{
			Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: fmt.Sprintf("turn-%d", turnNum), SessionUUID: "sess-prefix"}},
			CodeSession: db.CodeSession{ExternalID: "cs-prefix", Model: cfg.id},
			TurnNumber:  turnNum,
			StepNumber:  stepNum,
			Watermark: db.HarnessThreadWatermark{
				ServerNow:       &atCopy,
				LatestMessageAt: prevPtr,
			},
		}
		input := cloudharness.StepInput{
			Message: cloudharness.InputMessage{GroupID: "sess-prefix", Content: content},
			DedupID: dedupID,
		}
		assistant, _, err := worker.runModelStep(t.Context(), modelStepRequest{
			claim:   claim,
			config:  cfg,
			tools:   tools,
			history: slices.Clone(history),
			inputs:  []cloudharness.StepInput{input},
		})
		if err != nil {
			t.Fatalf("turn %d step %d failed: %v", turnNum, stepNum, err)
		}
		frames := starter.latestFrames()
		if len(frames) > 0 && frames[len(frames)-1].Result != nil {
			for _, inj := range frames[len(frames)-1].Result.InjectedMessages {
				history = append(history, cloudharness.UserMessage{Text: inj.Text, Source: inj.Source})
			}
		}
		history = append(history, assistant)
	}

	u1 := cloudharness.UserMessage{Text: "inspect repo"}
	tr1 := cloudharness.ToolResult{CallID: "call_1", Text: "README.md\ngo.mod"}
	tr2 := cloudharness.ToolResult{CallID: "call_2", Text: "permission denied", Failed: true}
	u2 := cloudharness.UserMessage{Text: "try again"}

	runStep(1, 1, baseTime, time.Time{}, u1, u1, "u1")
	runStep(1, 2, baseTime.Add(2*time.Minute), baseTime, tr1, tr1, "tr1")
	runStep(1, 3, baseTime.Add(5*time.Minute), baseTime.Add(2*time.Minute), tr2, tr2, "tr2")
	runStep(2, 1, baseTime.Add(12*time.Minute), baseTime.Add(5*time.Minute), u2, u2, "u2")

	if len(captured) != 4 {
		t.Fatalf("captured %d requests, want 4", len(captured))
	}
	for i, req := range captured {
		assertAnthropicCacheBreakpoints(t, fmt.Sprintf("step_%d", i+1), req)
	}
	for i := 1; i < len(captured); i++ {
		assertAnthropicPrefixStable(t, fmt.Sprintf("step_%d_to_%d", i, i+1), captured[i-1], captured[i])
	}
}

func TestHarnessMCPToolOrderingPrefixStability(t *testing.T) {
	session := db.Session{
		AgentSnapshot: json.RawMessage(`{"mcp_servers":[{"name":"srv","url":"http://example.invalid"}]}`),
	}
	claim := db.HarnessTurnClaim{
		CodeSession: db.CodeSession{ExternalID: "cs-mcp"},
	}
	coreTools, err := (&Worker{}).baseToolRegistry()
	if err != nil {
		t.Fatal(err)
	}

	mcpToolsOrderA := []sessioncontract.HarnessMCPToolDefinition{
		{Name: "mcp__srv__zeta", Description: "z tool", InputSchema: json.RawMessage(`{"type":"object","properties":{"b":{"type":"string"},"a":{"type":"number"}}}`)},
		{Name: "mcp__srv__alpha", Description: "a tool", InputSchema: json.RawMessage(`{"type":"object","properties":{"x":{"type":"boolean"}}}`)},
	}
	mcpToolsOrderB := []sessioncontract.HarnessMCPToolDefinition{
		{Name: "mcp__srv__alpha", Description: "a tool", InputSchema: json.RawMessage(`{"properties":{"x":{"type":"boolean"}},"type":"object"}`)},
		{Name: "mcp__srv__zeta", Description: "z tool", InputSchema: json.RawMessage(`{"properties":{"a":{"type":"number"},"b":{"type":"string"}},"type":"object"}`)},
	}

	stepA, _, err := composeToolStep(t.Context(), coreTools, session, claim, func(context.Context) (sessioncontract.HarnessMCPToolsResponse, error) {
		return sessioncontract.HarnessMCPToolsResponse{Tools: mcpToolsOrderA}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	stepB, _, err := composeToolStep(t.Context(), coreTools, session, claim, func(context.Context) (sessioncontract.HarnessMCPToolsResponse, error) {
		return sessioncontract.HarnessMCPToolsResponse{Tools: mcpToolsOrderB}, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var captured []anthropicWireRequest
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		mu.Lock()
		captured = append(captured, parseAnthropicWireRequest(t, raw))
		mu.Unlock()
		writeAnthropicTextSSE(w, "ok")
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	worker, _ := newDirectTestWorker(server.URL)
	cfg := modelConfig{id: "claude-sonnet-4-6", prompt: "Work.", maxOutputTokens: 1024, contextWindow: 200_000}
	msg := cloudharness.UserMessage{Text: "hi"}
	input := cloudharness.StepInput{Message: cloudharness.InputMessage{GroupID: "t-mcp", Content: msg}}
	turnClaim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-mcp", SessionUUID: "t-mcp"}},
		CodeSession: db.CodeSession{ExternalID: "cs-mcp", Model: cfg.id},
	}

	if err := worker.runModelStream(t.Context(), turnClaim, cfg, stepA.Schemas(), []cloudharness.Message{msg}, []cloudharness.StepInput{input}, nil); err != nil {
		t.Fatal(err)
	}
	if err := worker.runModelStream(t.Context(), turnClaim, cfg, stepB.Schemas(), []cloudharness.Message{msg}, []cloudharness.StepInput{input}, nil); err != nil {
		t.Fatal(err)
	}
	if len(captured) != 2 {
		t.Fatalf("captured %d requests, want 2", len(captured))
	}
	if got, want := canonicalJSONWithoutCacheControl(t, captured[1].Tools), canonicalJSONWithoutCacheControl(t, captured[0].Tools); got != want {
		t.Errorf("MCP tool reordering changed wire tools prefix\ngot:  %s\nwant: %s", got, want)
	}
}

func TestHarnessCompactionKVCacheGaps(t *testing.T) {
	var mu sync.Mutex
	var captured []anthropicWireRequest

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		mu.Lock()
		captured = append(captured, parseAnthropicWireRequest(t, raw))
		mu.Unlock()
		writeAnthropicTextSSE(w, "## Goal\nDone")
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	workerA, starterA := newDirectTestWorker(server.URL)
	workerB, _ := newDirectTestWorker(server.URL)
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-gap", SessionUUID: "sess-gap"}},
		CodeSession: db.CodeSession{ExternalID: "cs-gap", Model: "claude-sonnet-4-6"},
		StepNumber:  1,
	}
	cfg := modelConfig{
		id:              "claude-sonnet-4-6",
		prompt:          "Main agent system prompt.",
		effort:          "high",
		maxOutputTokens: 1024,
		contextWindow:   200_000,
	}
	tools := []cloudharness.ToolSchema{
		{Name: "Bash", Description: "run bash", InputSchema: json.RawMessage(`{"type":"object"}`)},
		{Name: "Read", Description: "read file", InputSchema: json.RawMessage(`{"type":"object"}`)},
	}
	lastUser := cloudharness.UserMessage{Text: "continue"}
	history := []cloudharness.Message{
		cloudharness.UserMessage{Text: "inspect repo"}, cloudharness.TextAssistantMessage("checking files"), lastUser,
	}
	input := cloudharness.StepInput{Message: cloudharness.InputMessage{GroupID: "sess-gap", Content: lastUser}}

	if err := workerA.runModelStream(t.Context(), claim, cfg, tools, history, []cloudharness.StepInput{input}, nil); err != nil {
		t.Fatal(err)
	}
	var persistedHeader []cloudharness.Message
	if frames := starterA.latestFrames(); len(frames) > 0 && frames[len(frames)-1].Result != nil && frames[len(frames)-1].Result.RequestHeader != nil {
		persistedHeader = append(persistedHeader, frames[len(frames)-1].Result.RequestHeader.Header)
	}
	historyWithHeader := append(persistedHeader, history...)

	step, err := workerA.newStepExecution(t.Context(), stepParams{claim: claim, model: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workerA.summarizeCompactionRegion(t.Context(), step, compactionbasic.SummarizationInput{
		SystemPrompt: "Compaction summarizer system prompt.",
		Messages:     historyWithHeader,
		MaxTokens:    512,
		Provider:     "anthropic",
		Model:        cfg.id,
	}); err != nil {
		t.Fatal(err)
	}

	summaryPrompt, err := codesessions.HarnessSummaryPrompt()
	if err != nil {
		t.Fatal(err)
	}
	compactionHistory := append(slices.Clone(historyWithHeader), cloudharness.UserMessage{Text: codesessions.HarnessSummaryUserPrompt() + "\n\n" + summaryPrompt})
	if err := workerB.runCompactionStream(t.Context(), step, claim, claim.Session, cfg, compactionHistory, 7); err != nil {
		t.Fatal(err)
	}

	if len(captured) != 3 {
		t.Fatalf("captured %d requests, want 3", len(captured))
	}
	mainReq := captured[0]
	inStepCompactionReq := captured[1]
	crossWorkerStandaloneReq := captured[2]

	t.Run("cross_worker_standalone_compaction_reuses_tools_and_system_prefix", func(t *testing.T) {
		if got, want := canonicalJSONWithoutCacheControl(t, crossWorkerStandaloneReq.Tools), canonicalJSONWithoutCacheControl(t, mainReq.Tools); got != want {
			t.Errorf("cross-worker standalone compaction lost tools prefix\ngot:  %s\nwant: %s", got, want)
		}
		if got, want := canonicalJSONWithoutCacheControl(t, crossWorkerStandaloneReq.System), canonicalJSONWithoutCacheControl(t, mainReq.System); got != want {
			t.Errorf("cross-worker standalone compaction system mismatch\ngot:  %s\nwant: %s", got, want)
		}
	})

	t.Run("default_compaction_preserves_effort_and_tool_choice_for_message_prefix_cache", func(t *testing.T) {
		for _, req := range []anthropicWireRequest{inStepCompactionReq, crossWorkerStandaloneReq} {
			if canonicalJSONWithoutCacheControl(t, req.Thinking) != canonicalJSONWithoutCacheControl(t, mainReq.Thinking) {
				t.Errorf("compaction changed thinking: got %v, want %v", req.Thinking, mainReq.Thinking)
			}
		}
		if got, want := canonicalJSONWithoutCacheControl(t, inStepCompactionReq.OutputConfig), canonicalJSONWithoutCacheControl(t, mainReq.OutputConfig); got != want {
			t.Errorf("in-step compaction changed output_config (effort): got %s, want %s", got, want)
		}
		if got, want := canonicalJSONWithoutCacheControl(t, inStepCompactionReq.ToolChoice), canonicalJSONWithoutCacheControl(t, mainReq.ToolChoice); got != want {
			t.Errorf("in-step compaction changed tool_choice: got %s, want %s", got, want)
		}
		if got, want := canonicalJSONWithoutCacheControl(t, crossWorkerStandaloneReq.OutputConfig), canonicalJSONWithoutCacheControl(t, mainReq.OutputConfig); got != want {
			t.Errorf("standalone compaction changed output_config (effort): got %s, want %s", got, want)
		}
	})
}

func TestHarnessPostCompactionReloadMatchesInStepCheckpointPrefix(t *testing.T) {
	rawSummary := "## Goal\nFinish task.\n## Progress\nDone."
	inStepCheckpoint := cloudharness.UserMessage{
		Text: "This is an automatically generated checkpoint condensing an earlier span of the conversation to free up context. Treat the captured context as established background and build on it without restating it. Continue the task directly from the messages that follow, without acknowledging this checkpoint.\n\n<compacted-summary>\n" + rawSummary + "\n</compacted-summary>",
		Source: &cloudharness.UserMessageSource{
			Kind: cloudharness.MessageSourceCompactionCheckpoint,
		},
	}
	reloaded := db.HarnessSummaryMessage(inStepCheckpoint.Text)
	if reloaded.Text != inStepCheckpoint.Text {
		t.Fatalf("reloaded framed summary text mutated prefix:\ngot:  %q\nwant: %q", reloaded.Text, inStepCheckpoint.Text)
	}
	if reloaded.Source == nil || reloaded.Source.Kind != cloudharness.MessageSourceCompactionCheckpoint {
		t.Fatalf("reloaded framed summary lost checkpoint source: %+v", reloaded.Source)
	}
	legacy := db.HarnessSummaryMessage(rawSummary)
	if legacy.Text != "[Compacted conversation summary]\n"+rawSummary {
		t.Fatalf("legacy unframed summary changed unexpectedly: %q", legacy.Text)
	}
}
