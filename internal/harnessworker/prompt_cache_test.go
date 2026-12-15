package harnessworker

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	compactionbasic "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/basic"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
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
		cloudharness.UserMessage{Text: "inspect repo"},
		cloudharness.AssistantMessage{Text: "checking files"},
		lastUser,
	}
	input := cloudharness.StepInput{Message: cloudharness.InputMessage{GroupID: "thread", Content: lastUser}}

	if err := worker.runModelStream(t.Context(), claim, cfg, tools, history, []cloudharness.StepInput{input}, nil); err != nil {
		t.Fatal(err)
	}

	stepCtx := withStepScope(t.Context(), stepScope{
		claim: claim,
		model: cfg,
	})
	if _, err := worker.summarizeCompactionRegion(stepCtx, compactionbasic.SummarizationInput{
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
	if err := worker.runCompactionStream(stepCtx, claim, cfg, compactionHistory); err != nil {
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
