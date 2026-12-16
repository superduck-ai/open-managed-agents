package agentspans

import (
	"testing"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

func attrMap(attrs []*commonpb.KeyValue) map[string]*commonpb.AnyValue {
	out := make(map[string]*commonpb.AnyValue, len(attrs))
	for _, attr := range attrs {
		out[attr.Key] = attr.Value
	}
	return out
}

func TestBuildOpenObserveRequestEmitsTypedDefaultsAndContentPolicy(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	ttft := int64(120)
	record := Record{
		Scope: Scope{
			OrganizationUUID: "org-1",
			WorkspaceUUID:    "ws-1",
			SessionID:        "sesn_1",
			CodeSessionID:    "cse_1",
			PrimaryThreadID:  "sthr_root",
			ThreadID:         "sthr_root",
			SegmentID:        "cse_1",
			AgentID:          "agent_1",
			AgentVersion:     3,
		},
		Span: Span{
			Kind:                KindModelRequest,
			TraceID:             "4bf92f3577b34da6a3ce929d0e0e4736",
			SpanID:              "00f067aa0ba902b7",
			ParentSpanID:        "11f067aa0ba902b7",
			Name:                "oma.model_request",
			Start:               now,
			End:                 now.Add(500 * time.Millisecond),
			Status:              StatusOK,
			Turn:                1,
			Step:                2,
			Attempt:             1,
			Model:               "openai/deepseek-chat",
			Provider:            "openai",
			ModelPurpose:        "main",
			PromptCacheBucket:   "warm",
			TTFTMs:              &ttft,
			InputTokens:         100,
			OutputTokens:        25,
			CacheReadTokens:     80,
			CacheWriteTokens:    10,
			ReasoningTokens:     5,
			SystemInstructions:  "full system prompt",
			OutputText:          "hello world",
			ReasoningText:       "thinking",
			ToolCallsJSON:       `[{"id":"call_1","name":"Bash","arguments":"{}"}]`,
			ToolDefinitionsJSON: `[{"name":"Bash","description":"Run shell","parameters":{"type":"object"}}]`,
			ContextMessagesJSON: `[{"kind":"runtime-reminder","text":"today is 2026-12-10"}]`,
		},
	}

	req := BuildOpenObserveRequest([]Record{record}, true, DefaultMaxContentBytes)
	if len(req.ResourceSpans) != 1 || len(req.ResourceSpans[0].ScopeSpans[0].Spans) != 1 {
		t.Fatalf("unexpected resource/scope spans: %+v", req.ResourceSpans)
	}
	resAttrs := attrMap(req.ResourceSpans[0].Resource.Attributes)
	if resAttrs["oma.organization.uuid"].GetStringValue() != "org-1" || resAttrs["oma.agent.version"].GetIntValue() != 3 {
		t.Fatalf("unexpected resource attrs: %+v", resAttrs)
	}
	spanPb := req.ResourceSpans[0].ScopeSpans[0].Spans[0]
	if spanPb.Status.GetCode() != tracepb.Status_STATUS_CODE_OK {
		t.Fatalf("status = %v, want OK", spanPb.Status)
	}
	attrs := attrMap(spanPb.Attributes)
	requiredKeys := []string{
		"gen_ai.operation.name", "gen_ai.conversation.id", "gen_ai.request.model", "gen_ai.provider.name",
		"gen_ai.tool.name", "gen_ai.tool.call.id", "gen_ai.agent.id", "gen_ai.agent.name",
		"gen_ai.usage.input_tokens", "gen_ai.usage.output_tokens", "gen_ai.usage.cache_read.input_tokens",
		"gen_ai.usage.cache_creation.input_tokens", "gen_ai.usage.reasoning.output_tokens",
		"oma.turn", "oma.step", "oma.attempt", "oma.segment.id", "oma.thread.child",
		"oma.turn.segment_kind", "oma.session.turn.stop_reason", "oma.model_request.ttft_ms",
		"oma.model_request.purpose", "oma.prompt_cache.bucket", "oma.prompt_cache.total_input_tokens", "oma.prompt_cache.hit_ratio",
		"oma.mcp.server.name", "oma.tool.raw_name", "oma.tool.evaluated_permission",
		"error.type", "oma.tool.is_error", "oma.model_request.status", "oma.compaction.ok",
	}
	for _, key := range requiredKeys {
		if _, ok := attrs[key]; !ok {
			t.Fatalf("missing required typed attribute %q", key)
		}
	}
	if attrs["oma.model_request.purpose"].GetStringValue() != "main" ||
		attrs["oma.prompt_cache.bucket"].GetStringValue() != "warm" ||
		attrs["oma.prompt_cache.total_input_tokens"].GetIntValue() != 190 {
		t.Fatalf("unexpected prompt cache attrs: %+v", attrs)
	}
	if gotRatio := attrs["oma.prompt_cache.hit_ratio"].GetDoubleValue(); gotRatio < 0.42 || gotRatio > 0.43 {
		t.Fatalf("hit_ratio = %v, want ~0.421", gotRatio)
	}
	if attrs["gen_ai.output.messages"].GetStringValue() == "" || attrs["oma.output.text"].GetStringValue() != "hello world" ||
		attrs["oma.model_request.reasoning"].GetStringValue() != "thinking" ||
		attrs["oma.system.instructions"].GetStringValue() != "full system prompt" ||
		attrs["oma.request.tools"].GetStringValue() == "" ||
		attrs["oma.context.messages"].GetStringValue() == "" {
		t.Fatalf("expected content attrs when capture enabled: %+v", attrs)
	}

	noContent := BuildOpenObserveRequest([]Record{record}, false, DefaultMaxContentBytes)
	noContentAttrs := attrMap(noContent.ResourceSpans[0].ScopeSpans[0].Spans[0].Attributes)
	if _, exists := noContentAttrs["gen_ai.output.messages"]; exists {
		t.Fatal("content attribute emitted when content capture is disabled")
	}
	for _, hiddenKey := range []string{"oma.output.text", "oma.system.instructions", "oma.request.tools", "oma.context.messages"} {
		if _, exists := noContentAttrs[hiddenKey]; exists {
			t.Fatalf("%s emitted when content capture is disabled", hiddenKey)
		}
	}
}

func TestBuildCustomerRequestRespectsSampledAndExportFlags(t *testing.T) {
	base := Record{
		Scope: Scope{SessionID: "sesn_1", AgentID: "agent_1"},
		Span: Span{
			Kind:           KindTurn,
			TraceID:        "4bf92f3577b34da6a3ce929d0e0e4736",
			SpanID:         "00f067aa0ba902b7",
			Name:           "oma.session.turn",
			Start:          time.Unix(1700000000, 0).UTC(),
			End:            time.Unix(1700000001, 0).UTC(),
			Sampled:        true,
			ExportCustomer: true,
			StopReason:     "end_turn",
		},
	}
	if _, ok := BuildCustomerRequest(base); !ok {
		t.Fatal("expected sampled + exportable span to build")
	}
	unsampled := base
	unsampled.Span.Sampled = false
	if _, ok := BuildCustomerRequest(unsampled); ok {
		t.Fatal("unsampled span must not export to customer")
	}
	internal := base
	internal.Span.ExportCustomer = false
	if _, ok := BuildCustomerRequest(internal); ok {
		t.Fatal("non-customer span must not export to customer")
	}
}
