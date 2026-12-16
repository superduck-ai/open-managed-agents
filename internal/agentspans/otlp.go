package agentspans

import (
	"cmp"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/superduck-ai/open-managed-agents/internal/telemetryexport"
	"github.com/superduck-ai/open-managed-agents/internal/tracecontext"
)

const DefaultMaxContentBytes = 786432

type resourceKey struct {
	organizationUUID string
	workspaceUUID    string
	sessionID        string
	codeSessionID    string
	agentID          string
	agentVersion     int
}

func BuildOpenObserveRequest(records []Record, contentCapture bool, maxContentBytes int) *coltracepb.ExportTraceServiceRequest {
	if len(records) == 0 {
		return &coltracepb.ExportTraceServiceRequest{}
	}
	if maxContentBytes <= 0 {
		maxContentBytes = DefaultMaxContentBytes
	}
	groups := make(map[resourceKey][]*tracepb.Span)
	order := make([]resourceKey, 0, len(records))
	for _, record := range records {
		key := resourceKey{
			organizationUUID: record.Scope.OrganizationUUID,
			workspaceUUID:    record.Scope.WorkspaceUUID,
			sessionID:        record.Scope.SessionID,
			codeSessionID:    record.Scope.CodeSessionID,
			agentID:          record.Scope.AgentID,
			agentVersion:     record.Scope.AgentVersion,
		}
		if _, exists := groups[key]; !exists {
			order = append(order, key)
		}
		groups[key] = append(groups[key], buildOpenObserveSpan(record, contentCapture, maxContentBytes))
	}
	resourceSpans := make([]*tracepb.ResourceSpans, 0, len(order))
	for _, key := range order {
		resourceSpans = append(resourceSpans, &tracepb.ResourceSpans{
			Resource: &resourcepb.Resource{
				Attributes: []*commonpb.KeyValue{
					stringAttr("service.name", telemetryexport.ServiceName),
					stringAttr("oma.organization.uuid", key.organizationUUID),
					stringAttr("oma.workspace.uuid", key.workspaceUUID),
					stringAttr("oma.session.id", key.sessionID),
					stringAttr("oma.code_session.id", key.codeSessionID),
					stringAttr("oma.agent.id", key.agentID),
					intAttr("oma.agent.version", int64(key.agentVersion)),
				},
			},
			ScopeSpans: []*tracepb.ScopeSpans{{
				Scope: &commonpb.InstrumentationScope{Name: telemetryexport.ScopeName},
				Spans: groups[key],
			}},
		})
	}
	return &coltracepb.ExportTraceServiceRequest{ResourceSpans: resourceSpans}
}

func BuildCustomerRequest(record Record) (*coltracepb.ExportTraceServiceRequest, bool) {
	span := record.Span
	if !span.ExportCustomer || !span.Sampled {
		return nil, false
	}
	start := span.CustomerStart
	if start.IsZero() {
		start = span.Start
	}
	pb := baseSpanProto(span, start)
	attrs := make([]*commonpb.KeyValue, 0, 14)
	if op := operationName(span.Kind); op != "" {
		attrs = append(attrs, stringAttr("gen_ai.operation.name", op))
	}
	if conv := conversationID(record.Scope); conv != "" {
		attrs = append(attrs, stringAttr("gen_ai.conversation.id", conv))
	}
	attrs = appendCustomerKindAttrs(attrs, record.Scope, span)
	attrs = appendCustomerContentAttrs(attrs, record.Scope, span)
	pb.Attributes = attrs
	return &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			ScopeSpans: []*tracepb.ScopeSpans{{
				Scope: &commonpb.InstrumentationScope{Name: telemetryexport.ScopeName},
				Spans: []*tracepb.Span{pb},
			}},
		}},
	}, true
}

func buildOpenObserveSpan(record Record, contentCapture bool, maxContentBytes int) *tracepb.Span {
	scope, span := record.Scope, record.Span
	pb := baseSpanProto(span, span.Start)
	ttft := int64(-1)
	if span.TTFTMs != nil && *span.TTFTMs >= 0 {
		ttft = *span.TTFTMs
	}
	totalInput := span.InputTokens + span.CacheReadTokens + span.CacheWriteTokens
	hitRatio := float64(-1)
	if span.PromptCacheHitRatio != nil {
		hitRatio = *span.PromptCacheHitRatio
	} else if totalInput > 0 {
		hitRatio = float64(span.CacheReadTokens) / float64(totalInput)
	}
	attrs := []*commonpb.KeyValue{
		stringAttr("gen_ai.operation.name", operationName(span.Kind)),
		stringAttr("gen_ai.conversation.id", conversationID(scope)),
		stringAttr("gen_ai.request.model", span.Model),
		stringAttr("gen_ai.provider.name", span.Provider),
		stringAttr("gen_ai.tool.name", span.ToolName),
		stringAttr("gen_ai.tool.call.id", span.ToolCallID),
		stringAttr("gen_ai.agent.id", scope.AgentID),
		stringAttr("gen_ai.agent.name", scope.AgentName),
		intAttr("gen_ai.usage.input_tokens", span.InputTokens),
		intAttr("gen_ai.usage.output_tokens", span.OutputTokens),
		intAttr("gen_ai.usage.cache_read.input_tokens", span.CacheReadTokens),
		intAttr("gen_ai.usage.cache_creation.input_tokens", span.CacheWriteTokens),
		intAttr("gen_ai.usage.reasoning.output_tokens", span.ReasoningTokens),
		intAttr("oma.turn", int64(span.Turn)),
		intAttr("oma.step", int64(span.Step)),
		intAttr("oma.attempt", int64(span.Attempt)),
		stringAttr("oma.segment.id", cmp.Or(scope.SegmentID, scope.CodeSessionID)),
		boolAttr("oma.thread.child", scope.IsChild),
		stringAttr("oma.turn.segment_kind", span.TurnSegmentKind),
		stringAttr("oma.session.turn.stop_reason", span.StopReason),
		intAttr("oma.model_request.ttft_ms", ttft),
		stringAttr("oma.model_request.purpose", span.ModelPurpose),
		stringAttr("oma.prompt_cache.bucket", span.PromptCacheBucket),
		intAttr("oma.prompt_cache.total_input_tokens", totalInput),
		floatAttr("oma.prompt_cache.hit_ratio", hitRatio),
		stringAttr("oma.mcp.server.name", span.MCPServerName),
		stringAttr("oma.tool.raw_name", span.ToolRawName),
		stringAttr("oma.tool.evaluated_permission", span.EvaluatedPermission),
		stringAttr("error.type", span.ErrorType),
		boolAttr("oma.tool.is_error", span.Kind == KindToolUse && span.Status == StatusError),
		stringAttr("oma.model_request.status", modelRequestStatus(span)),
		boolAttr("oma.compaction.ok", span.Kind == KindCompaction && span.Status != StatusError),
	}
	if contentCapture {
		attrs = appendOpenObserveContentAttrs(attrs, scope, span, maxContentBytes)
	}
	pb.Attributes = attrs
	return pb
}

func appendCustomerKindAttrs(attrs []*commonpb.KeyValue, scope Scope, span Span) []*commonpb.KeyValue {
	switch span.Kind {
	case KindTurn:
		if !scope.IsChild && scope.AgentID != "" {
			attrs = append(attrs, stringAttr("gen_ai.agent.id", scope.AgentID))
		}
		if scope.AgentName != "" {
			attrs = append(attrs, stringAttr("gen_ai.agent.name", scope.AgentName))
		}
		if scope.InlineAgent {
			attrs = append(attrs, boolAttr("oma.agent.inline", true))
		}
		attrs = appendOptionalString(attrs, "gen_ai.request.model", span.Model)
		attrs = appendOptionalString(attrs, "oma.session.turn.stop_reason", span.StopReason)
	case KindModelRequest:
		attrs = appendOptionalString(attrs, "gen_ai.request.model", span.Model)
		attrs = appendOptionalString(attrs, "gen_ai.provider.name", span.Provider)
		if span.Step > 0 {
			attrs = append(attrs, intAttr("oma.step", int64(span.Step)))
		}
		if span.TTFTMs != nil && *span.TTFTMs >= 0 {
			attrs = append(attrs, intAttr("oma.model_request.ttft_ms", *span.TTFTMs))
		}
		attrs = appendUsageAttrs(attrs, span)
	case KindToolUse:
		attrs = appendOptionalString(attrs, "gen_ai.tool.name", span.ToolName)
		attrs = appendOptionalString(attrs, "gen_ai.tool.call.id", span.ToolCallID)
		attrs = appendOptionalString(attrs, "oma.mcp.server.name", span.MCPServerName)
		attrs = appendOptionalString(attrs, "oma.tool.evaluated_permission", span.EvaluatedPermission)
		if span.Step > 0 {
			attrs = append(attrs, intAttr("oma.step", int64(span.Step)))
		}
	}
	return appendOptionalString(attrs, "error.type", span.ErrorType)
}

func appendUsageAttrs(attrs []*commonpb.KeyValue, span Span) []*commonpb.KeyValue {
	if span.InputTokens > 0 {
		attrs = append(attrs, intAttr("gen_ai.usage.input_tokens", span.InputTokens))
	}
	if span.OutputTokens > 0 {
		attrs = append(attrs, intAttr("gen_ai.usage.output_tokens", span.OutputTokens))
	}
	if span.CacheReadTokens > 0 {
		attrs = append(attrs, intAttr("gen_ai.usage.cache_read.input_tokens", span.CacheReadTokens))
	}
	if span.CacheWriteTokens > 0 {
		attrs = append(attrs, intAttr("gen_ai.usage.cache_creation.input_tokens", span.CacheWriteTokens))
	}
	if span.ReasoningTokens > 0 {
		attrs = append(attrs, intAttr("gen_ai.usage.reasoning.output_tokens", span.ReasoningTokens))
	}
	return attrs
}

func appendCustomerContentAttrs(attrs []*commonpb.KeyValue, scope Scope, span Span) []*commonpb.KeyValue {
	switch span.Kind {
	case KindTurn:
		if span.Turn <= 1 && !scope.IsChild && span.SystemInstructions != "" {
			attrs = append(attrs, stringAttr("gen_ai.system_instructions", encodeTextParts(span.SystemInstructions, DefaultMaxContentBytes)))
		}
		if span.InputText != "" {
			attrs = append(attrs, stringAttr("gen_ai.input.messages", encodeRoleMessages("user", span.InputText, DefaultMaxContentBytes)))
		}
		if span.OutputText != "" {
			attrs = append(attrs, stringAttr("gen_ai.output.messages", encodeRoleMessages("assistant", span.OutputText, DefaultMaxContentBytes)))
		}
	case KindToolUse:
		if span.ToolArguments != "" {
			attrs = append(attrs, stringAttr("gen_ai.tool.call.arguments", truncateUTF8(span.ToolArguments, DefaultMaxContentBytes)))
		}
		if span.ToolResultText != "" {
			attrs = append(attrs, stringAttr("oma.tool_result.content", truncateUTF8(span.ToolResultText, DefaultMaxContentBytes)))
		}
	}
	return attrs
}

func appendOpenObserveContentAttrs(attrs []*commonpb.KeyValue, scope Scope, span Span, limit int) []*commonpb.KeyValue {
	switch span.Kind {
	case KindTurn:
		if span.SystemInstructions != "" {
			if span.Turn <= 1 && !scope.IsChild {
				attrs = append(attrs, stringAttr("gen_ai.system_instructions", encodeTextParts(span.SystemInstructions, limit)))
			}
			attrs = append(attrs, stringAttr("oma.system.instructions", truncateUTF8(span.SystemInstructions, limit)))
		}
		if span.ToolDefinitionsJSON != "" && len(span.ToolDefinitionsJSON) <= limit {
			attrs = append(attrs, stringAttr("oma.request.tools", span.ToolDefinitionsJSON))
		}
		if span.InputText != "" {
			attrs = append(attrs,
				stringAttr("gen_ai.input.messages", encodeRoleMessages("user", span.InputText, limit)),
				stringAttr("oma.input.text", truncateUTF8(span.InputText, limit)),
			)
		}
		if span.OutputText != "" {
			attrs = append(attrs,
				stringAttr("gen_ai.output.messages", encodeRoleMessages("assistant", span.OutputText, limit)),
				stringAttr("oma.output.text", truncateUTF8(span.OutputText, limit)),
			)
		}
	case KindModelRequest:
		if span.SystemInstructions != "" {
			attrs = append(attrs, stringAttr("oma.system.instructions", truncateUTF8(span.SystemInstructions, limit)))
		}
		if span.ToolDefinitionsJSON != "" && len(span.ToolDefinitionsJSON) <= limit {
			attrs = append(attrs, stringAttr("oma.request.tools", span.ToolDefinitionsJSON))
		}
		if span.ContextMessagesJSON != "" && len(span.ContextMessagesJSON) <= limit {
			attrs = append(attrs, stringAttr("oma.context.messages", span.ContextMessagesJSON))
		}
		if span.OutputText != "" {
			attrs = append(attrs,
				stringAttr("gen_ai.output.messages", encodeRoleMessages("assistant", span.OutputText, limit)),
				stringAttr("oma.output.text", truncateUTF8(span.OutputText, limit)),
			)
		}
		if span.ReasoningText != "" {
			attrs = append(attrs, stringAttr("oma.model_request.reasoning", truncateUTF8(span.ReasoningText, limit)))
		}
		if span.ToolCallsJSON != "" {
			attrs = append(attrs, stringAttr("oma.model_request.tool_calls", truncateUTF8(span.ToolCallsJSON, limit)))
		}
	case KindToolUse:
		if span.ToolArguments != "" {
			attrs = append(attrs, stringAttr("gen_ai.tool.call.arguments", truncateUTF8(span.ToolArguments, limit)))
		}
		if span.ToolResultText != "" {
			attrs = append(attrs, stringAttr("oma.tool_result.content", truncateUTF8(span.ToolResultText, limit)))
		}
	}
	return attrs
}

func baseSpanProto(span Span, start time.Time) *tracepb.Span {
	if start.IsZero() {
		start = time.Now().UTC()
	}
	end := span.End
	if end.Before(start) {
		end = start
	}
	pb := &tracepb.Span{
		TraceId:           decodeHexID(span.TraceID, 16),
		SpanId:            decodeHexID(span.SpanID, 8),
		Name:              span.Name,
		Kind:              tracepb.Span_SPAN_KIND_INTERNAL,
		StartTimeUnixNano: uint64(start.UnixNano()),
		EndTimeUnixNano:   uint64(end.UnixNano()),
		TraceState:        span.TraceState,
	}
	if parent := decodeOptionalHexID(span.ParentSpanID, 8); len(parent) == 8 {
		pb.ParentSpanId = parent
	}
	switch span.Status {
	case StatusOK:
		pb.Status = &tracepb.Status{Code: tracepb.Status_STATUS_CODE_OK}
	case StatusError:
		pb.Status = &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR}
	}
	return pb
}

func operationName(kind Kind) string {
	switch kind {
	case KindTurn:
		return "invoke_agent"
	case KindModelRequest:
		return "chat"
	case KindToolUse:
		return "execute_tool"
	default:
		return ""
	}
}

func modelRequestStatus(span Span) string {
	if span.Kind != KindModelRequest {
		return ""
	}
	switch span.Status {
	case StatusError:
		return "error"
	case StatusUnset:
		return "interrupted"
	default:
		return "ok"
	}
}

func conversationID(scope Scope) string {
	return cmp.Or(scope.ThreadID, scope.PrimaryThreadID, scope.SegmentID, scope.CodeSessionID)
}

func decodeHexID(raw string, size int) []byte {
	if decoded := decodeOptionalHexID(raw, size); len(decoded) == size {
		return decoded
	}
	if size == 16 {
		decoded, _ := hex.DecodeString(tracecontext.NewTraceID())
		return decoded
	}
	decoded, _ := hex.DecodeString(tracecontext.NewSpanID())
	return decoded
}

func decodeOptionalHexID(raw string, size int) []byte {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) != size*2 {
		return nil
	}
	decoded, err := hex.DecodeString(trimmed)
	if err != nil || len(decoded) != size {
		return nil
	}
	for _, b := range decoded {
		if b != 0 {
			return decoded
		}
	}
	return nil
}

func encodeTextParts(text string, limit int) string {
	encoded, _ := json.Marshal([]struct {
		Type    string `json:"type"`
		Content string `json:"content"`
	}{{Type: "text", Content: truncateUTF8(text, limit)}})
	return string(encoded)
}

func encodeRoleMessages(role, text string, limit int) string {
	type part struct {
		Type    string `json:"type"`
		Content string `json:"content"`
	}
	encoded, _ := json.Marshal([]struct {
		Role  string `json:"role"`
		Parts []part `json:"parts"`
	}{{Role: role, Parts: []part{{Type: "text", Content: truncateUTF8(text, limit)}}}})
	return string(encoded)
}

func truncateUTF8(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}

func appendOptionalString(attrs []*commonpb.KeyValue, key, value string) []*commonpb.KeyValue {
	if value == "" {
		return attrs
	}
	return append(attrs, stringAttr(key, value))
}

func stringAttr(key, value string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: value}}}
}

func intAttr(key string, value int64) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: value}}}
}

func floatAttr(key string, value float64) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: value}}}
}

func boolAttr(key string, value bool) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: value}}}
}
