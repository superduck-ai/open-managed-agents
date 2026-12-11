package harnessworker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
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
