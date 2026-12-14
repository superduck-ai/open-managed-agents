package harnessworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/superduck-ai/open-managed-agents/internal/agentspans"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/tracecontext"
)

func TestMarshalSpanContextMessages(t *testing.T) {
	injected := []cloudharness.InjectedMessage{
		{
			ID: "plain-user",
			Message: cloudharness.UserMessage{
				Text:   "user text",
				Source: &cloudharness.UserMessageSource{Kind: "user"},
			},
		},
		{
			ID:      "nil-source",
			Message: cloudharness.UserMessage{Text: "no source"},
		},
		{
			ID: "empty-text",
			Message: cloudharness.UserMessage{
				Source: &cloudharness.UserMessageSource{Kind: cloudharness.MessageSourceTimeContext},
			},
		},
		{
			ID: "skill-cat",
			Message: cloudharness.UserMessage{
				Text: "<system-reminder>skills</system-reminder>",
				Source: &cloudharness.UserMessageSource{
					Kind:       cloudharness.MessageSourceSkillCatalog,
					Form:       "catalog",
					Update:     true,
					Incomplete: true,
					Entries: []cloudharness.SkillCatalogEntry{
						{Name: "pdf", Description: "Read PDF files"},
					},
				},
			},
		},
		{
			ID: "skill-inv",
			Message: cloudharness.UserMessage{
				Text: "<skill_content name=\"pdf\">run</skill_content>",
				Source: &cloudharness.UserMessageSource{
					Kind:            cloudharness.MessageSourceSkillInvocation,
					Name:            "pdf",
					Form:            "instructions",
					SourceCommandID: "cmd_1",
				},
			},
		},
		{
			ID: "mcp-inst",
			Message: cloudharness.UserMessage{
				Blocks: []cloudharness.UserContentBlock{{Type: "text", Text: "Use linear MCP"}},
				Source: &cloudharness.UserMessageSource{
					Kind: cloudharness.MessageSourceMCPInstructions,
					Form: "instructions",
					MCPServers: []cloudharness.MCPInstructionEntry{
						{ServerName: "linear", Digest: "abc123"},
					},
				},
			},
		},
		{
			ID: "runtime-ctx",
			Message: cloudharness.UserMessage{
				Text: "<system-reminder>cwd=/workspace</system-reminder>",
				Source: &cloudharness.UserMessageSource{
					Kind:     cloudharness.MessageSourceRuntimeContext,
					Form:     "snapshot",
					Sections: []cloudharness.ContextSection{{Name: "cwd", Text: "/workspace"}},
				},
			},
		},
		{
			ID: "time-ctx",
			Message: cloudharness.UserMessage{
				Text: "Time sampled: 2026-12-10T15:00:00+08:00",
				Source: &cloudharness.UserMessageSource{
					Kind:        cloudharness.MessageSourceTimeContext,
					Form:        "snapshot",
					SampledAtMs: 1700000000123,
				},
			},
		},
		{
			ID: "compact-chk",
			Message: cloudharness.UserMessage{
				Text: "Compacted history",
				Source: &cloudharness.UserMessageSource{
					Kind:         cloudharness.MessageSourceCompactionCheckpoint,
					CompactionID: "cmp_1",
				},
			},
		},
	}

	raw := marshalSpanContextMessages(injected, "remember rules")
	if raw == "" {
		t.Fatal("marshalSpanContextMessages returned empty string")
	}
	var got []map[string]any
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if len(got) != 7 {
		t.Fatalf("len(got) = %d, want 7: %s", len(got), raw)
	}
	want := []map[string]any{
		{
			"kind":       "skill-catalog",
			"form":       "catalog",
			"update":     true,
			"incomplete": true,
			"entries": []any{
				map[string]any{"name": "pdf", "description": "Read PDF files"},
			},
			"text": "<system-reminder>skills</system-reminder>",
		},
		{
			"kind":              "skill-invocation",
			"name":              "pdf",
			"form":              "instructions",
			"source_command_id": "cmd_1",
			"text":              "<skill_content name=\"pdf\">run</skill_content>",
		},
		{
			"kind": "mcp-instructions",
			"form": "instructions",
			"mcp_servers": []any{
				map[string]any{"server_name": "linear", "digest": "abc123"},
			},
			"text": "Use linear MCP",
		},
		{
			"kind": "runtime-context",
			"form": "snapshot",
			"sections": []any{
				map[string]any{"name": "cwd", "text": "/workspace"},
			},
			"text": "<system-reminder>cwd=/workspace</system-reminder>",
		},
		{
			"kind":          "time-context",
			"form":          "snapshot",
			"sampled_at_ms": float64(1700000000123),
			"text":          "Time sampled: 2026-12-10T15:00:00+08:00",
		},
		{
			"kind":          "compaction-checkpoint",
			"compaction_id": "cmp_1",
			"text":          "Compacted history",
		},
		{
			"kind": "runtime-reminder",
			"text": "remember rules",
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got = %#v, want %#v", got, want)
	}
}

func TestEmitModelAttemptSpanContextOnlyOnFirstAttempt(t *testing.T) {
	var (
		mu    sync.Mutex
		spans []*tracepb.Span
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var decoded coltracepb.ExportTraceServiceRequest
		_ = proto.Unmarshal(body, &decoded)
		mu.Lock()
		for _, rs := range decoded.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				spans = append(spans, ss.Spans...)
			}
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	sink := agentspans.NewSink(config.ObservabilityConfig{
		Enabled:               true,
		ContentCaptureEnabled: true,
		Backend:               config.ObservabilityBackendOpenObserve,
		OpenObserve: config.OpenObserveConfig{
			BaseURL:      server.URL,
			Organization: "oma",
			SpansStream:  "oma_agent_spans",
		},
	}, nil, func(context.Context, string, string) (string, error) {
		return "wrkspc_1", nil
	}, nil)
	if sink == nil {
		t.Fatal("NewSink returned nil")
	}

	now := time.Unix(1700000000, 0).UTC()
	w := (&Worker{}).WithAgentSpans(sink).WithClock(func() time.Time { return now })
	claim := db.HarnessTurnClaim{
		TurnNumber: 1,
		StepNumber: 2,
		TraceAnchor: db.HarnessTraceAnchor{
			TraceID:    tracecontext.NewTraceID(),
			TurnSpanID: tracecontext.NewSpanID(),
			Sampled:    true,
		},
		Session: db.Session{
			UUID:             "sess-uuid",
			ExternalID:       "sesn_1",
			OrganizationUUID: "org-1",
			WorkspaceUUID:    "ws-1",
		},
		CodeSession: db.CodeSession{ExternalID: "cs_1"},
	}
	req := modelStepRequest{
		claim:  claim,
		config: modelConfig{id: "deepseek/deepseek-chat"},
	}
	prompt := cloudharness.AssembledPrompt{System: "sys"}
	injected := []cloudharness.InjectedMessage{
		{
			ID: "inj_1",
			Message: cloudharness.UserMessage{
				Text: "<system-reminder>skills</system-reminder>",
				Source: &cloudharness.UserMessageSource{
					Kind: cloudharness.MessageSourceSkillCatalog,
					Form: "catalog",
					Entries: []cloudharness.SkillCatalogEntry{
						{Name: "pdf", Description: "Read PDF"},
					},
				},
			},
		},
	}
	facts := codesessions.HarnessModelFacts{StartedAt: now, EndedAt: now.Add(time.Second)}

	w.emitModelAttemptSpan(t.Context(), req, prompt, injected, 1, facts, cloudharness.ModelCompleted{}, errors.New("rate limit"))
	w.emitModelAttemptSpan(t.Context(), req, prompt, injected, 2, facts, cloudharness.ModelCompleted{Message: cloudharness.AssistantMessage{Text: "ok"}}, nil)

	sink.Close(t.Context())

	mu.Lock()
	defer mu.Unlock()
	if len(spans) != 2 {
		t.Fatalf("len(spans) = %d, want 2", len(spans))
	}
	attrValue := func(sp *tracepb.Span, key string) string {
		for _, attr := range sp.Attributes {
			if attr.Key == key && attr.Value != nil {
				return attr.Value.GetStringValue()
			}
		}
		return ""
	}
	if got := attrValue(spans[0], "oma.context.messages"); got == "" {
		t.Fatal("attempt 1 oma.context.messages = empty, want serialized context")
	}
	if got := attrValue(spans[1], "oma.context.messages"); got != "" {
		t.Fatalf("attempt 2 oma.context.messages = %q, want empty", got)
	}
	if got := attrValue(spans[0], "oma.system.instructions"); got != "" {
		t.Fatalf("step 2 attempt 1 oma.system.instructions = %q, want empty", got)
	}
}

func TestStickyMaxTokensAcrossCompactionTurnSpan(t *testing.T) {
	var (
		mu    sync.Mutex
		spans []*tracepb.Span
	)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var decoded coltracepb.ExportTraceServiceRequest
		_ = proto.Unmarshal(body, &decoded)
		mu.Lock()
		for _, rs := range decoded.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				spans = append(spans, ss.Spans...)
			}
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer collector.Close()

	sink := agentspans.NewSink(config.ObservabilityConfig{
		Enabled:               true,
		ContentCaptureEnabled: true,
		Backend:               config.ObservabilityBackendOpenObserve,
		OpenObserve: config.OpenObserveConfig{
			BaseURL:      collector.URL,
			Organization: "oma",
			SpansStream:  "oma_agent_spans",
		},
	}, nil, func(context.Context, string, string) (string, error) {
		return "wrkspc_1", nil
	}, nil)
	if sink == nil {
		t.Fatal("NewSink returned nil")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		stopReason := "end_turn"
		inputTokens := 100
		if string(body) != "" && json.Valid(body) && strings.Contains(string(body), "TRIGGER_MAX_TOKENS_COMPACT") {
			stopReason = "max_tokens"
			inputTokens = 90_000
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_sticky\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"test\",\"usage\":{\"input_tokens\":%d,\"output_tokens\":0}}}\n\n", inputTokens)
		_, _ = fmt.Fprintf(w, "event: content_block_start\ndata: %s\n\n", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
		_, _ = fmt.Fprintf(w, "event: content_block_delta\ndata: %s\n\n", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial answer"}}`)
		_, _ = fmt.Fprintf(w, "event: content_block_stop\ndata: %s\n\n", `{"type":"content_block_stop","index":0}`)
		_, _ = fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":%q},\"usage\":{\"output_tokens\":500}}\n\n", stopReason)
		_, _ = fmt.Fprintf(w, "event: message_stop\ndata: %s\n\n", `{"type":"message_stop"}`)
	})
	llmServer := httptest.NewServer(mux)
	defer llmServer.Close()

	now := time.Unix(1700000100, 0).UTC()
	baseWorker, starter := newDirectTestWorker(llmServer.URL)
	worker := (&baseWorker).WithAgentSpans(sink).WithClock(func() time.Time { return now })

	baseClaim := func(turnNumber int, hitMaxTokens bool) db.HarnessTurnClaim {
		return db.HarnessTurnClaim{
			Lease:        db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: fmt.Sprintf("turn-%d", turnNumber)}},
			TurnNumber:   turnNumber,
			StepNumber:   1,
			HitMaxTokens: hitMaxTokens,
			TraceAnchor: db.HarnessTraceAnchor{
				TraceID:    tracecontext.NewTraceID(),
				TurnSpanID: tracecontext.NewSpanID(),
				Sampled:    true,
			},
			Session: db.Session{
				UUID:             "sess-uuid",
				ExternalID:       "sesn_1",
				OrganizationUUID: "org-1",
				WorkspaceUUID:    "ws-1",
			},
			CodeSession: db.CodeSession{ExternalID: "cs_1", Model: "test"},
		}
	}

	cfg := modelConfig{id: "test", prompt: "Work.", maxOutputTokens: 1024, contextWindow: 100_000}
	step1Msg := cloudharness.UserMessage{Text: "TRIGGER_MAX_TOKENS_COMPACT"}
	step1Claim := baseClaim(1, false)
	if _, committed, err := worker.runModelStep(t.Context(), modelStepRequest{
		claim:   step1Claim,
		config:  cfg,
		history: []cloudharness.Message{step1Msg},
		inputs:  []cloudharness.StepInput{{Message: cloudharness.InputMessage{GroupID: "t1", Content: step1Msg}}},
	}); err != nil || !committed {
		t.Fatalf("step 1 runModelStep = (committed=%t, err=%v)", committed, err)
	}
	frames := starter.latestFrames()
	final := frames[len(frames)-1].Result
	if final == nil || final.Compact || !final.HitMaxTokens {
		t.Fatalf("step 1 final = %+v, want Compact=false and HitMaxTokens=true", final)
	}

	compactionClaim := baseClaim(1, final.HitMaxTokens)
	compactionClaim.Task.Kind = db.HarnessCompactionTask
	worker.emitCompletedCompactionTurnSpan(t.Context(), compactionClaim)

	normalCompactionClaim := baseClaim(2, false)
	normalCompactionClaim.Task.Kind = db.HarnessCompactionTask
	worker.emitCompletedCompactionTurnSpan(t.Context(), normalCompactionClaim)

	stickyStepClaim := baseClaim(3, true)
	stickyMsg := cloudharness.UserMessage{Text: "follow up step in same turn"}
	if _, committed, err := worker.runModelStep(t.Context(), modelStepRequest{
		claim:   stickyStepClaim,
		config:  cfg,
		history: []cloudharness.Message{stickyMsg},
		inputs:  []cloudharness.StepInput{{Message: cloudharness.InputMessage{GroupID: "t3", Content: stickyMsg}}},
	}); err != nil || !committed {
		t.Fatalf("sticky step runModelStep = (committed=%t, err=%v)", committed, err)
	}

	freshTurnClaim := baseClaim(4, false)
	freshMsg := cloudharness.UserMessage{Text: "fresh turn after reset"}
	if _, committed, err := worker.runModelStep(t.Context(), modelStepRequest{
		claim:   freshTurnClaim,
		config:  cfg,
		history: []cloudharness.Message{freshMsg},
		inputs:  []cloudharness.StepInput{{Message: cloudharness.InputMessage{GroupID: "t4", Content: freshMsg}}},
	}); err != nil || !committed {
		t.Fatalf("fresh turn runModelStep = (committed=%t, err=%v)", committed, err)
	}

	sink.Close(t.Context())

	attrValue := func(sp *tracepb.Span, key string) string {
		for _, attr := range sp.Attributes {
			if attr.Key == key && attr.Value != nil {
				return attr.Value.GetStringValue()
			}
		}
		return ""
	}

	mu.Lock()
	defer mu.Unlock()
	turnStopReasons := make([]string, 0, 4)
	for _, sp := range spans {
		if reason := attrValue(sp, "oma.session.turn.stop_reason"); reason != "" {
			turnStopReasons = append(turnStopReasons, reason)
		}
	}
	want := []string{"max_tokens", "max_tokens", "end_turn", "max_tokens", "end_turn"}
	if !reflect.DeepEqual(turnStopReasons, want) {
		t.Fatalf("turn stop reasons = %v, want %v", turnStopReasons, want)
	}
}
