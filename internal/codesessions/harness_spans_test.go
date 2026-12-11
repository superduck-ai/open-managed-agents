package codesessions

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/superduck-ai/open-managed-agents/internal/agentspans"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/tracecontext"
)

func collectSpanTestSink(t *testing.T) (*agentspans.Sink, func() []*tracepb.ResourceSpans) {
	t.Helper()
	var (
		mu       sync.Mutex
		captured []*tracepb.ResourceSpans
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err == nil {
			var req coltracepb.ExportTraceServiceRequest
			if proto.Unmarshal(body, &req) == nil {
				mu.Lock()
				captured = append(captured, req.ResourceSpans...)
				mu.Unlock()
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	sink := agentspans.NewSink(config.ObservabilityConfig{
		Enabled:               true,
		Backend:               config.ObservabilityBackendOpenObserve,
		ContentCaptureEnabled: true,
		OpenObserve: config.OpenObserveConfig{
			BaseURL:      server.URL,
			Organization: "default",
			SpansStream:  "oma_agent_spans",
		},
	}, nil, nil, nil)
	return sink, func() []*tracepb.ResourceSpans {
		sink.Close(context.Background())
		mu.Lock()
		defer mu.Unlock()
		out := make([]*tracepb.ResourceSpans, len(captured))
		copy(out, captured)
		return out
	}
}

func TestEmitHarnessInterruptedTurnSpans(t *testing.T) {
	sink, flush := collectSpanTestSink(t)
	svc := (&Service{}).WithAgentSpans(sink)
	svc.primaryThreadIDs.Store("sess_01", "sthr_primary")
	now := time.Now().UTC().Truncate(time.Millisecond)
	svc.emitHarnessInterruptedTurnSpans(context.Background(), []db.HarnessInterruptedTurnSpan{
		{
			OrganizationUUID:      "org-1",
			WorkspaceUUID:         "ws-1",
			SessionExternalID:     "sess_01",
			CodeSessionExternalID: "cs_01",
			ThreadExternalID:      "sthr_child",
			IsChild:               true,
			AgentExternalID:       "agt_01",
			AgentVersion:          2,
			AgentName:             "researcher",
			TurnNumber:            3,
			TraceAnchor: db.HarnessTraceAnchor{
				TraceID:          "4bf92f3577b34da6a3ce929d0e0e4736",
				TurnSpanID:       "00f067aa0ba902b7",
				ParentSpanID:     "11f067aa0ba902b7",
				Sampled:          true,
				TurnStartedAt:    now.Add(-2 * time.Second).UnixMilli(),
				SegmentStartedAt: now.Add(-time.Second).UnixMilli(),
			},
			EndedAt: now,
		},
	})
	resources := flush()
	if len(resources) != 1 || len(resources[0].ScopeSpans) != 1 || len(resources[0].ScopeSpans[0].Spans) != 1 {
		t.Fatalf("unexpected captured resource spans: %+v", resources)
	}
	span := resources[0].ScopeSpans[0].Spans[0]
	if span.Name != "oma.session.turn" {
		t.Fatalf("span.Name = %q, want oma.session.turn", span.Name)
	}
	if span.Status != nil && span.Status.Code != tracepb.Status_STATUS_CODE_UNSET {
		t.Fatalf("expected unset status for interrupted turn, got %+v", span.Status)
	}
	if got := hex.EncodeToString(span.SpanId); got != "00f067aa0ba902b7" {
		t.Fatalf("span id = %q", got)
	}
	attrs := make(map[string]string)
	for _, kv := range span.Attributes {
		if kv.Value.GetStringValue() != "" {
			attrs[kv.Key] = kv.Value.GetStringValue()
		}
	}
	if attrs["oma.session.turn.stop_reason"] != "interrupted" || attrs["oma.segment.id"] != "sthr_child" {
		t.Fatalf("unexpected string attrs: %+v", attrs)
	}
}

func TestEmitHarnessToolSpanBuiltInMCPDeniedAndChild(t *testing.T) {
	sink, flush := collectSpanTestSink(t)
	svc := (&Service{}).WithAgentSpans(sink)
	svc.primaryThreadIDs.Store("sess-uuid", "sthr_primary")
	handler := (&Handler{service: svc}).WithAgentSpans(sink)

	anchor := db.HarnessTraceAnchor{
		TraceID:    "4bf92f3577b34da6a3ce929d0e0e4736",
		TurnSpanID: "00f067aa0ba902b7",
		Sampled:    true,
	}
	code := db.CodeSession{
		OrganizationUUID:  "org-1",
		WorkspaceUUID:     "ws-1",
		SessionUUID:       "sess-uuid",
		SessionExternalID: "sess_01",
		ExternalID:        "cs_01",
	}
	end := time.Now().UTC().Truncate(time.Millisecond)
	start := end.Add(-500 * time.Millisecond)

	handler.emitHarnessToolSpan(context.Background(), harnessToolSpanInput{
		Code: code,
		Tool: db.HarnessTool{
			UUID:      "11111111-1111-1111-1111-111111111111",
			CallID:    "call_bash",
			Name:      "bash",
			Arguments: json.RawMessage(`{"command":"pwd"}`),
			Decision:  "allow",
		},
		TurnNumber:     1,
		StepNumber:     2,
		TraceAnchor:    anchor,
		Start:          start,
		End:            end,
		Result:         sessioncontract.HarnessToolResult{Text: "/workspace"},
		ExportCustomer: true,
	})

	handler.emitHarnessToolSpan(context.Background(), harnessToolSpanInput{
		Code: code,
		Tool: db.HarnessTool{
			UUID:      "22222222-2222-2222-2222-222222222222",
			CallID:    "call_mcp",
			Name:      "mcp__github__list_issues",
			Arguments: json.RawMessage(`{"repo":"oma"}`),
			Decision:  "deny",
		},
		TurnNumber:       1,
		StepNumber:       3,
		TraceAnchor:      anchor,
		ThreadExternalID: "sthr_child",
		AgentSnapshot:    json.RawMessage(`{"type":"inline","name":"reviewer"}`),
		Start:            start,
		End:              end,
		Result:           sessioncontract.HarnessToolResult{Text: "denied", Failed: true},
		ErrorType:        "mcp_authentication_failed_error",
		ExportCustomer:   false,
	})

	resources := flush()
	var spans []*tracepb.Span
	for _, rs := range resources {
		for _, ss := range rs.ScopeSpans {
			spans = append(spans, ss.Spans...)
		}
	}
	if len(spans) != 2 {
		t.Fatalf("expected 2 emitted tool spans, got %d", len(spans))
	}

	builtin := spans[0]
	if builtin.Name != "oma.tool_use bash" {
		t.Fatalf("builtin.Name = %q", builtin.Name)
	}
	if got := hex.EncodeToString(builtin.SpanId); got != tracecontext.SpanIDFromUUID("11111111-1111-1111-1111-111111111111") {
		t.Fatalf("builtin span id = %q", got)
	}

	mcp := spans[1]
	if mcp.Name != "oma.mcp_tool_use list_issues" {
		t.Fatalf("mcp.Name = %q", mcp.Name)
	}
	if mcp.Status == nil || mcp.Status.Code != tracepb.Status_STATUS_CODE_ERROR {
		t.Fatalf("expected error status on failed tool span, got %+v", mcp.Status)
	}
	strAttrs := make(map[string]string)
	var childAttr bool
	for _, kv := range mcp.Attributes {
		if kv.Value.GetStringValue() != "" {
			strAttrs[kv.Key] = kv.Value.GetStringValue()
		}
		if kv.Key == "oma.thread.child" {
			childAttr = kv.Value.GetBoolValue()
		}
	}
	if !childAttr || strAttrs["oma.segment.id"] != "sthr_child" || strAttrs["oma.mcp.server.name"] != "github" ||
		strAttrs["gen_ai.tool.name"] != "list_issues" || strAttrs["oma.tool.raw_name"] != "mcp__github__list_issues" ||
		strAttrs["oma.tool.evaluated_permission"] != "deny" || strAttrs["error.type"] != "mcp_authentication_failed_error" {
		t.Fatalf("unexpected mcp attrs: child=%v attrs=%+v", childAttr, strAttrs)
	}
}
