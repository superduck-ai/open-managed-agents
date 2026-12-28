package harnessworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	compactionbasic "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/basic"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type failedSummarySettlement struct {
	*recordingTurnSession
}

func (s *failedSummarySettlement) ApplyFrame(context.Context, codesessions.HarnessModelFrame) error {
	return db.ErrWorkerEpochMismatch
}

type failedSummaryStarter struct {
	*recordingTurnStarter
}

func (s *failedSummaryStarter) StartInStepCompaction(context.Context, db.HarnessTurnClaim, string) (modelTurnSession, error) {
	return &failedSummarySettlement{&recordingTurnSession{request: &codesessions.ModelRequest{StartID: "summary"}}}, nil
}

func TestInStepSummaryFallbackRequiresSettlement(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		writeExhaustedThinking(w)
	}))
	defer server.Close()
	worker, base := newDirectTestWorker(server.URL)
	worker.turnStarter = &failedSummaryStarter{base}
	claim := db.HarnessTurnClaim{CodeSession: db.CodeSession{ExternalID: "cs", Model: "test"}}
	step, err := worker.newStepExecution(t.Context(), stepParams{claim: claim, model: modelConfig{id: "test", maxOutputTokens: 2048, contextWindow: 128000}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = worker.summarizeCompactionRegion(t.Context(), step, compactionbasic.SummarizationInput{
		Messages: []cloudharness.Message{cloudharness.UserMessage{Text: "initial"}},
	})
	if !errors.Is(err, db.ErrWorkerEpochMismatch) || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestInStepSummaryFallback(t *testing.T) {
	for _, tc := range []struct {
		name      string
		first     string
		failAgain bool
		inherit   bool
	}{
		{"second empty response is final", "empty", true, false},
		{"thinking consumes output", "length", false, false},
		{"empty summary", "empty", false, false},
		{"unexpected tool", "tool", false, false},
		{"provider requires reasoning", "tool", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type request struct {
				Thinking struct {
					Type string `json:"type"`
				} `json:"thinking"`
				Output struct {
					Effort string `json:"effort"`
				} `json:"output_config"`
				Tools     []json.RawMessage `json:"tools"`
				Messages  json.RawMessage   `json:"messages"`
				MaxTokens int               `json:"max_tokens"`
			}
			var requests []request
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req request
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				requests = append(requests, req)
				if len(requests) > 1 {
					if tc.failAgain {
						writeCompactionSummarySSE(w, "  ")
					} else {
						writeCompactionSummarySSE(w, "checkpoint")
					}
					return
				}
				switch tc.first {
				case "tool":
					writeAnthropicToolUseSSE(w, "call-1", "Read", "{}")
				case "empty":
					writeCompactionSummarySSE(w, "  ")
				case "length":
					writeExhaustedThinking(w)
				}
			}))
			defer server.Close()
			worker, base := newDirectTestWorker(server.URL)
			starter := &inStepCompactionStarter{recordingTurnStarter: base}
			worker.turnStarter = starter
			if tc.inherit {
				worker.inheritSummaryEffort = []string{"test"}
			}
			claim := db.HarnessTurnClaim{Lease: db.HarnessTurnLease{Ref: db.HarnessTurnRef{SessionUUID: "session", UUID: "turn"}}, CodeSession: db.CodeSession{ExternalID: "cs", Model: "test"}}
			worker.recordThreadPrefix("session", "system", []cloudharness.ToolSchema{{Name: "Read", InputSchema: json.RawMessage(`{"type":"object"}`)}})
			step, err := worker.newStepExecution(t.Context(), stepParams{claim: claim, model: modelConfig{id: "test", effort: "high", maxOutputTokens: 4096, contextWindow: 128000}})
			if err != nil {
				t.Fatal(err)
			}
			history := []cloudharness.Message{cloudharness.UserMessage{Text: "initial"}, cloudharness.NewAssistantMessage([]cloudharness.AssistantBlock{
				cloudharness.ReasoningAssistantBlock(cloudharness.ReasoningBlock{Text: "private", Signature: "sig"}),
				cloudharness.TextAssistantBlock("keep this"),
			})}
			res, err := worker.summarizeCompactionRegion(t.Context(), step, compactionbasic.SummarizationInput{Messages: history, MaxTokens: 2048})
			if len(requests) != 2 || len(starter.sessionsByAttempt) != 2 {
				t.Fatalf("requests=%d sessions=%d err=%v", len(requests), len(starter.sessionsByAttempt), err)
			}
			if tc.failAgain {
				if !errors.Is(err, compactionbasic.ErrEmptySummary) || res.Summary != "" {
					t.Fatalf("summary=%q err=%v", res.Summary, err)
				}
			} else if err != nil || res.Summary != "checkpoint" {
				t.Fatalf("summary=%q err=%v", res.Summary, err)
			}
			first, second := requests[0], requests[1]
			if first.Thinking.Type == "disabled" || first.Output.Effort != "high" || len(first.Tools) != 1 || first.MaxTokens != 2048 {
				t.Fatalf("unexpected primary request: %+v", first)
			}
			if len(second.Tools) != 0 || second.MaxTokens != first.MaxTokens || (second.Thinking.Type == "disabled") == tc.inherit || (second.Output.Effort == "high") != tc.inherit {
				t.Fatalf("unexpected fallback: %+v", second)
			}
			if !strings.Contains(string(second.Messages), "keep this") || strings.Contains(string(second.Messages), "private") || len(history[1].(cloudharness.AssistantMessage).ReasoningBlocks()) != 1 || len(worker.threadPrefix("session").tools) != 1 {
				t.Fatal("fallback corrupted replay or shared prefix")
			}
			for i, sess := range starter.sessionsByAttempt {
				frames := sess.snapshot()
				if len(frames) != 1 || frames[0].Result == nil || frames[0].Result.Facts.Usage.OutputTokens == nil || (frames[0].Result.Facts.ErrorType != "") != (i == 0 || tc.failAgain) {
					t.Fatalf("attempt %d settlement: %+v", i, frames)
				}
			}
		})
	}
}

func writeExhaustedThinking(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, line := range []string{
		`{"type":"message_start","message":{"id":"msg","type":"message","role":"assistant","model":"test","content":[],"usage":{"input_tokens":100,"output_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"draft"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":2048}}`,
		`{"type":"message_stop"}`,
	} {
		var event struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal([]byte(line), &event)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.Type, line)
	}
}
