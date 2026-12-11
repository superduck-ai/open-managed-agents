package observability

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

const spanTrajectoryFetchLimit = 5000

type projectedSpan struct {
	SpanID                 string
	OperationName          string
	GenAIOperation         string
	SpanStatus             string
	StartMs                int64
	EndMs                  int64
	Turn                   int
	Step                   int
	Attempt                int
	IsChild                bool
	TurnSegmentKind        string
	StopReason             string
	ErrorType              string
	Model                  string
	Provider               string
	TTFTMs                 int64
	ModelStatus            string
	InputTokens            int64
	OutputTokens           int64
	CacheReadTokens        int64
	CacheWriteTokens       int64
	ReasoningTokens        int64
	SystemInstructions     string
	SystemInstructionsText string
	ToolDefinitionsJSON    string
	ContextMessagesJSON    string
	InputMessages          string
	OutputMessages         string
	InputText              string
	OutputText             string
	ReasoningText          string
	ToolCallsJSON          string
	ToolName               string
	ToolRawName            string
	ToolCallID             string
	ToolArguments          string
	ToolResultText         string
	ToolIsError            bool
	CompactionOK           bool
}

type dshProjectedEvent struct {
	Seq       int64  `json:"seq"`
	Time      int64  `json:"time"`
	Type      string `json:"type"`
	SurfaceOp string `json:"surfaceOp,omitempty"`
	Data      any    `json:"data"`
}

func (b *OpenObserve) SpanPage(ctx context.Context, scope Scope, window Window, id string, after int64) (Page, error) {
	if b.config.SpansStream == "" {
		return Page{Events: []json.RawMessage{}, NextSeq: after}, nil
	}
	suffix, err := b.scopedSpanQuery(scope)
	if err != nil {
		return Page{}, err
	}
	sql := "SELECT *" + suffix + " AND oma_segment_id = " + quote(id) + fmt.Sprintf(" ORDER BY oma_turn ASC, start_time ASC, span_id ASC LIMIT %d", spanTrajectoryFetchLimit)
	window.Start = time.UnixMicro(1)
	body, err := b.searchSpanRaw(ctx, window, sql, spanTrajectoryFetchLimit)
	if err != nil {
		return Page{}, err
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var result struct {
		Hits []map[string]any `json:"hits"`
	}
	if err := decoder.Decode(&result); err != nil {
		return Page{}, invalidResponse(err)
	}
	return projectSpansToNativePage(id, after, result.Hits)
}

func projectSpansToNativePage(id string, after int64, hits []map[string]any) (Page, error) {
	if len(hits) == 0 {
		return Page{Events: []json.RawMessage{}, NextSeq: after}, nil
	}
	spans := make([]projectedSpan, 0, len(hits))
	var createdAt int64
	depth := 0
	for _, hit := range hits {
		span := parseProjectedSpan(hit)
		spans = append(spans, span)
		if createdAt == 0 || span.StartMs < createdAt {
			createdAt = span.StartMs
		}
		if span.IsChild {
			depth = 1
		}
	}
	header, err := json.Marshal(struct {
		Version         int    `json:"version"`
		ID              string `json:"id"`
		CreatedAt       int64  `json:"createdAt"`
		DelegationDepth int    `json:"delegationDepth"`
	}{
		Version:         4,
		ID:              id,
		CreatedAt:       createdAt,
		DelegationDepth: depth,
	})
	if err != nil {
		return Page{}, invalidResponse(err)
	}
	events := buildProjectedEvents(spans)
	page := Page{
		Header:  header,
		Events:  make([]json.RawMessage, 0, min(len(events), trajectoryPageSize)),
		NextSeq: after,
	}
	for _, item := range events {
		if item.Seq <= after {
			continue
		}
		if len(page.Events) >= trajectoryPageSize {
			page.HasMore = true
			break
		}
		encoded, err := json.Marshal(item)
		if err != nil {
			return Page{}, invalidResponse(err)
		}
		page.Events = append(page.Events, encoded)
		page.NextSeq = item.Seq
	}
	return page, nil
}

func buildProjectedEvents(spans []projectedSpan) []dshProjectedEvent {
	byTurn := map[int][]projectedSpan{}
	for _, span := range spans {
		turn := span.Turn
		if turn <= 0 {
			turn = 1
		}
		byTurn[turn] = append(byTurn[turn], span)
	}
	turns := slices.Sorted(maps.Keys(byTurn))
	out := make([]dshProjectedEvent, 0, len(spans)*2)
	var seq int64
	appendEvent := func(ts int64, eventType, surfaceOp string, data any) {
		if ts <= 0 {
			ts = 1
		}
		out = append(out, dshProjectedEvent{
			Seq:       seq,
			Time:      ts,
			Type:      eventType,
			SurfaceOp: surfaceOp,
			Data:      data,
		})
		seq++
	}
	promptState := &promptProjectionState{}
	for _, turn := range turns {
		turnSpans := byTurn[turn]
		appendProjectedTurn(turn, turnSpans, promptState, appendEvent)
	}
	return out
}

type promptProjectionState struct {
	emittedInitial bool
	lastSystem     string
	lastTools      string
}

func appendProjectedTurn(turn int, turnSpans []projectedSpan, promptState *promptProjectionState, appendEvent func(int64, string, string, any)) {
	var (
		leadTurn      *projectedSpan
		finalTurn     *projectedSpan
		leadModel     *projectedSpan
		stepSpans     = map[int][]projectedSpan{}
		earliestStart int64
	)
	for i := range turnSpans {
		span := &turnSpans[i]
		if earliestStart == 0 || span.StartMs < earliestStart {
			earliestStart = span.StartMs
		}
		if span.OperationName == "oma.session.turn" {
			if leadTurn == nil || span.StartMs < leadTurn.StartMs {
				leadTurn = span
			}
			if span.TurnSegmentKind != "pause" && (finalTurn == nil || span.EndMs >= finalTurn.EndMs) {
				finalTurn = span
			}
			continue
		}
		if span.OperationName == "oma.model_request" && leadModel == nil {
			leadModel = span
		}
		step := span.Step
		if step <= 0 {
			step = 1
		}
		stepSpans[step] = append(stepSpans[step], *span)
	}
	turnAnchor := leadTurn
	if finalTurn != nil {
		turnAnchor = finalTurn
	}
	turnStartMs := earliestStart
	if leadTurn != nil && leadTurn.StartMs > 0 {
		turnStartMs = leadTurn.StartMs
	}
	appendEvent(turnStartMs, "turn/start", "", map[string]any{"turn": turn})
	appendProjectedPromptHeader(turn, turnStartMs, turnAnchor, leadModel, promptState, appendEvent)
	if turnAnchor != nil {
		if userText := cmp.Or(turnAnchor.InputText, decodeSpanRoleMessages(turnAnchor.InputMessages)); userText != "" {
			appendEvent(turnStartMs, "user/message", "append", map[string]any{
				"id":      fmt.Sprintf("user-%d", turn),
				"source":  map[string]any{"kind": "user"},
				"content": []map[string]any{{"type": "text", "text": userText}},
			})
		}
	}
	steps := slices.Sorted(maps.Keys(stepSpans))
	for _, step := range steps {
		appendProjectedStep(turn, step, turnStartMs, stepSpans[step], appendEvent)
	}
	if finalTurn != nil {
		appendEvent(finalTurn.EndMs, "turn/end", "", map[string]any{
			"turn":   turn,
			"reason": projectedTurnEndReason(*finalTurn),
		})
	}
}

func appendProjectedPromptHeader(turn int, ts int64, turnAnchor, leadModel *projectedSpan, state *promptProjectionState, appendEvent func(int64, string, string, any)) {
	var sysText, toolsJSON, modelName string
	for _, candidate := range []*projectedSpan{turnAnchor, leadModel} {
		if candidate == nil {
			continue
		}
		if sysText == "" {
			sysText = cmp.Or(candidate.SystemInstructionsText, decodeSpanTextParts(candidate.SystemInstructions))
		}
		if toolsJSON == "" {
			toolsJSON = candidate.ToolDefinitionsJSON
		}
		if modelName == "" {
			modelName = candidate.Model
		}
	}
	systemChanged := sysText != "" && (!state.emittedInitial || sysText != state.lastSystem)
	if systemChanged {
		appendEvent(ts, "system/message", "append", map[string]any{
			"message": map[string]any{
				"id":      fmt.Sprintf("system-%d", turn),
				"role":    "system",
				"content": []map[string]any{{"type": "text", "text": sysText}},
				"source":  map[string]any{"kind": "system-prompt"},
			},
		})
	}
	toolsChanged := toolsJSON != "" && (!state.emittedInitial || toolsJSON != state.lastTools)
	if !state.emittedInitial && sysText == "" && toolsJSON == "" {
		return
	}
	if systemChanged || toolsChanged {
		var tools []any
		if toolsJSON == "" || json.Unmarshal([]byte(toolsJSON), &tools) != nil {
			tools = []any{}
		}
		reason := "changed"
		if !state.emittedInitial {
			reason = "initial"
		}
		headerConfig := map[string]any{}
		if modelName != "" {
			headerConfig["model"] = modelName
		}
		appendEvent(ts, "request/header", "", map[string]any{
			"reason": reason,
			"header": map[string]any{
				"config": headerConfig,
				"tools":  tools,
			},
		})
	}
	state.emittedInitial = true
	if sysText != "" {
		state.lastSystem = sysText
	}
	if toolsJSON != "" {
		state.lastTools = toolsJSON
	}
}

func appendProjectedStep(turn, step int, fallbackStart int64, spans []projectedSpan, appendEvent func(int64, string, string, any)) {
	var (
		compactions []projectedSpan
		models      []projectedSpan
		tools       []projectedSpan
		stepStart   int64
		stepEnd     int64
	)
	for _, span := range spans {
		if stepStart == 0 || span.StartMs < stepStart {
			stepStart = span.StartMs
		}
		if span.EndMs > stepEnd {
			stepEnd = span.EndMs
		}
		switch {
		case span.OperationName == "oma.compaction":
			compactions = append(compactions, span)
		case span.OperationName == "oma.model_request":
			models = append(models, span)
		case span.GenAIOperation == "execute_tool":
			tools = append(tools, span)
		}
	}
	if stepStart == 0 {
		stepStart = fallbackStart
	}
	if stepEnd < stepStart {
		stepEnd = stepStart
	}
	slices.SortFunc(compactions, compareSpanTime)
	slices.SortFunc(models, func(a, b projectedSpan) int {
		return cmp.Or(cmp.Compare(a.Attempt, b.Attempt), compareSpanTime(a, b))
	})
	slices.SortFunc(tools, compareSpanTime)

	appendEvent(stepStart, "step/start", "", map[string]any{"turn": turn, "step": step})
	for _, comp := range compactions {
		appendEvent(comp.StartMs, "compaction/start", "", map[string]any{"turn": turn, "step": step})
		endData := map[string]any{"turn": turn, "step": step, "ok": comp.CompactionOK}
		if comp.ErrorType != "" {
			endData["error"] = comp.ErrorType
		}
		appendEvent(comp.EndMs, "compaction/end", "", endData)
	}
	for _, model := range models {
		appendProjectedContextMessages(model, appendEvent)
		appendProjectedModel(turn, step, model, appendEvent)
	}
	for _, tool := range tools {
		toolName := cmp.Or(tool.ToolRawName, tool.ToolName)
		appendEvent(tool.StartMs, "tool/call", "", map[string]any{
			"turn":      turn,
			"step":      step,
			"callId":    tool.ToolCallID,
			"name":      toolName,
			"arguments": tool.ToolArguments,
		})
		appendEvent(tool.EndMs, "tool/result", "append", map[string]any{
			"turn": turn,
			"step": step,
			"message": map[string]any{
				"id":         cmp.Or(tool.SpanID, tool.ToolCallID) + "-result",
				"role":       "tool",
				"source":     map[string]any{"kind": "tool", "callId": tool.ToolCallID},
				"toolCallId": tool.ToolCallID,
				"isError":    tool.ToolIsError,
				"content":    []map[string]any{{"type": "text", "text": tool.ToolResultText}},
			},
		})
	}
	appendEvent(stepEnd, "step/end", "", map[string]any{"turn": turn, "step": step})
}

type projectedContextSkillEntry struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type projectedContextMCPServer struct {
	ServerName string `json:"server_name"`
	Digest     string `json:"digest"`
}

type projectedContextSection struct {
	Name string `json:"name"`
	Text string `json:"text"`
}

type projectedContextMessage struct {
	Kind            string                       `json:"kind"`
	Name            string                       `json:"name,omitempty"`
	Form            string                       `json:"form,omitempty"`
	SampledAtMs     int64                        `json:"sampled_at_ms,omitempty"`
	Update          bool                         `json:"update,omitempty"`
	Incomplete      bool                         `json:"incomplete,omitempty"`
	CompactionID    string                       `json:"compaction_id,omitempty"`
	SourceCommandID string                       `json:"source_command_id,omitempty"`
	Entries         []projectedContextSkillEntry `json:"entries,omitempty"`
	MCPServers      []projectedContextMCPServer  `json:"mcp_servers,omitempty"`
	Sections        []projectedContextSection    `json:"sections,omitempty"`
	Text            string                       `json:"text"`
}

func buildProjectedContextSource(item projectedContextMessage) map[string]any {
	source := map[string]any{"kind": cmp.Or(item.Kind, "runtime-context")}
	if item.Name != "" {
		source["name"] = item.Name
	}
	if item.Form != "" {
		source["form"] = item.Form
	}
	if item.SampledAtMs > 0 {
		source["sampled_at_ms"] = item.SampledAtMs
	}
	if item.Update {
		source["update"] = true
	}
	if item.Incomplete {
		source["incomplete"] = true
	}
	if item.CompactionID != "" {
		source["compaction_id"] = item.CompactionID
	}
	if item.SourceCommandID != "" {
		source["source_command_id"] = item.SourceCommandID
	}
	if len(item.Entries) > 0 {
		source["entries"] = item.Entries
	}
	if len(item.MCPServers) > 0 {
		source["mcp_servers"] = item.MCPServers
	}
	if len(item.Sections) > 0 {
		source["sections"] = item.Sections
	}
	return source
}

func appendProjectedContextMessages(span projectedSpan, appendEvent func(int64, string, string, any)) {
	if span.ContextMessagesJSON == "" {
		return
	}
	var items []projectedContextMessage
	if json.Unmarshal([]byte(span.ContextMessagesJSON), &items) != nil {
		return
	}
	for idx, item := range items {
		if item.Text == "" {
			continue
		}
		appendEvent(span.StartMs, "developer/message", "append", map[string]any{
			"message": map[string]any{
				"id":      fmt.Sprintf("%s-ctx-%d", cmp.Or(span.SpanID, "req"), idx),
				"role":    "developer",
				"source":  buildProjectedContextSource(item),
				"content": []map[string]any{{"type": "text", "text": item.Text}},
			},
		})
	}
}

func appendProjectedModel(turn, step int, span projectedSpan, appendEvent func(int64, string, string, any)) {
	status := span.ModelStatus
	if status == "" {
		switch span.SpanStatus {
		case "ERROR":
			status = "error"
		case "UNSET":
			status = "interrupted"
		default:
			status = "ok"
		}
	}
	if status != "ok" {
		kind := "error"
		if status == "interrupted" {
			kind = "aborted"
		}
		failure := map[string]any{"message": cmp.Or(span.ErrorType, kind)}
		if span.ErrorType != "" {
			failure["code"] = span.ErrorType
		}
		appendEvent(span.EndMs, "assistant/attempt", "", map[string]any{
			"turn": turn,
			"step": step,
			"stream": []map[string]any{{
				"type": "chunk",
				"time": span.EndMs,
				"chunk": map[string]any{
					"type": "finish",
					"reason": map[string]any{
						"kind":    kind,
						"failure": failure,
					},
				},
			}},
		})
		return
	}
	content := make([]map[string]any, 0, 4)
	if span.ReasoningText != "" {
		content = append(content, map[string]any{"type": "reasoning", "text": span.ReasoningText})
	}
	outputText := cmp.Or(span.OutputText, decodeSpanRoleMessages(span.OutputMessages))
	stream := []map[string]any{}
	if outputText != "" {
		textIndex := len(content)
		content = append(content, map[string]any{"type": "text", "text": outputText})
		time0 := span.StartMs
		if span.TTFTMs >= 0 {
			time0 += span.TTFTMs
		}
		if time0 > span.EndMs {
			time0 = span.EndMs
		}
		stream = append(stream, map[string]any{
			"type":  "text-chunks",
			"time0": time0,
			"index": textIndex,
			"dt":    []int64{0},
			"texts": []string{outputText},
		})
	}
	for _, call := range decodeSpanToolCalls(span.ToolCallsJSON) {
		content = append(content, map[string]any{
			"type":      "tool-call",
			"id":        call.ID,
			"name":      call.Name,
			"arguments": call.Arguments,
		})
	}
	appendEvent(span.EndMs, "assistant/message", "append", map[string]any{
		"turn": turn,
		"step": step,
		"message": map[string]any{
			"id":      cmp.Or(span.SpanID, fmt.Sprintf("msg-%d-%d-%d", turn, step, span.Attempt)),
			"role":    "assistant",
			"content": content,
			"source":  map[string]any{"kind": "model", "provider": span.Provider, "model": span.Model},
		},
		"stream": stream,
		"usage": map[string]any{
			"inputTokens":      span.InputTokens,
			"outputTokens":     span.OutputTokens,
			"cacheReadTokens":  span.CacheReadTokens,
			"cacheWriteTokens": span.CacheWriteTokens,
			"reasoningTokens":  span.ReasoningTokens,
		},
	})
}

func projectedTurnEndReason(span projectedSpan) map[string]any {
	stop := span.StopReason
	if stop == "" && span.SpanStatus == "ERROR" {
		stop = "error"
	}
	switch stop {
	case "", "end_turn", "completed":
		return map[string]any{"kind": "completed"}
	case "interrupted", "aborted":
		return map[string]any{"kind": "aborted", "reason": map[string]any{"kind": "user"}}
	case "error":
		errObj := map[string]any{"message": cmp.Or(span.ErrorType, "turn_error")}
		if span.ErrorType != "" {
			errObj["code"] = span.ErrorType
		}
		return map[string]any{"kind": "error", "error": errObj}
	default:
		return map[string]any{"kind": stop}
	}
}

func compareSpanTime(a, b projectedSpan) int {
	return cmp.Or(cmp.Compare(a.StartMs, b.StartMs), cmp.Compare(a.SpanID, b.SpanID))
}

func parseProjectedSpan(hit map[string]any) projectedSpan {
	startMs := spanTimeToMillis(spanHitInt64(hit["start_time"]))
	endMs := spanTimeToMillis(spanHitInt64(hit["end_time"]))
	if startMs <= 0 && endMs > 0 {
		startMs = endMs
	}
	if startMs <= 0 {
		startMs = 1
	}
	if endMs < startMs {
		endMs = startMs
	}
	return projectedSpan{
		SpanID:                 text(hit["span_id"]),
		OperationName:          text(hit["operation_name"]),
		GenAIOperation:         text(hit["gen_ai_operation_name"]),
		SpanStatus:             text(hit["span_status"]),
		StartMs:                startMs,
		EndMs:                  endMs,
		Turn:                   int(spanHitInt64(hit["oma_turn"])),
		Step:                   int(spanHitInt64(hit["oma_step"])),
		Attempt:                int(spanHitInt64(hit["oma_attempt"])),
		IsChild:                spanHitBool(hit["oma_thread_child"]),
		TurnSegmentKind:        text(hit["oma_turn_segment_kind"]),
		StopReason:             text(hit["oma_session_turn_stop_reason"]),
		ErrorType:              text(hit["error_type"]),
		Model:                  text(hit["gen_ai_request_model"]),
		Provider:               text(hit["gen_ai_provider_name"]),
		TTFTMs:                 spanHitInt64(hit["oma_model_request_ttft_ms"]),
		ModelStatus:            text(hit["oma_model_request_status"]),
		InputTokens:            spanHitInt64(hit["gen_ai_usage_input_tokens"]),
		OutputTokens:           spanHitInt64(hit["gen_ai_usage_output_tokens"]),
		CacheReadTokens:        spanHitInt64(hit["gen_ai_usage_cache_read_input_tokens"]),
		CacheWriteTokens:       spanHitInt64(hit["gen_ai_usage_cache_creation_input_tokens"]),
		ReasoningTokens:        spanHitInt64(hit["gen_ai_usage_reasoning_output_tokens"]),
		SystemInstructions:     text(hit["gen_ai_system_instructions"]),
		SystemInstructionsText: text(hit["oma_system_instructions"]),
		ToolDefinitionsJSON:    text(hit["oma_request_tools"]),
		ContextMessagesJSON:    text(hit["oma_context_messages"]),
		InputMessages:          text(hit["gen_ai_input_messages"]),
		OutputMessages:         text(hit["gen_ai_output_messages"]),
		InputText:              text(hit["oma_input_text"]),
		OutputText:             text(hit["oma_output_text"]),
		ReasoningText:          text(hit["oma_model_request_reasoning"]),
		ToolCallsJSON:          text(hit["oma_model_request_tool_calls"]),
		ToolName:               text(hit["gen_ai_tool_name"]),
		ToolRawName:            text(hit["oma_tool_raw_name"]),
		ToolCallID:             text(hit["gen_ai_tool_call_id"]),
		ToolArguments:          text(hit["gen_ai_tool_call_arguments"]),
		ToolResultText:         text(hit["oma_tool_result_content"]),
		ToolIsError:            spanHitBool(hit["oma_tool_is_error"]),
		CompactionOK:           spanHitBool(hit["oma_compaction_ok"]),
	}
}

func spanTimeToMillis(raw int64) int64 {
	if raw >= 1_000_000_000_000_000_000 {
		return raw / 1_000_000
	}
	if raw >= 1_000_000_000_000_000 {
		return raw / 1_000
	}
	return raw
}

func spanHitInt64(value any) int64 {
	switch typed := value.(type) {
	case json.Number:
		if i, err := typed.Int64(); err == nil {
			return i
		}
		if f, err := typed.Float64(); err == nil {
			return int64(f)
		}
	case float64:
		return int64(typed)
	case int64:
		return typed
	case int:
		return int64(typed)
	case string:
		if i, err := strconv.ParseInt(typed, 10, 64); err == nil {
			return i
		}
	}
	return 0
}

func spanHitBool(value any) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case string:
		return typed == "true" || typed == "1"
	case json.Number:
		if i, err := typed.Int64(); err == nil {
			return i != 0
		}
	case float64:
		return typed != 0
	}
	return false
}

func decodeSpanTextParts(raw string) string {
	if raw == "" {
		return ""
	}
	var parts []struct {
		Type    string `json:"type"`
		Content string `json:"content"`
	}
	if json.Unmarshal([]byte(raw), &parts) != nil {
		return raw
	}
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		if part.Content != "" {
			texts = append(texts, part.Content)
		}
	}
	return strings.Join(texts, "\n")
}

func decodeSpanRoleMessages(raw string) string {
	if raw == "" {
		return ""
	}
	var msgs []struct {
		Parts []struct {
			Type    string `json:"type"`
			Content string `json:"content"`
		} `json:"parts"`
	}
	if json.Unmarshal([]byte(raw), &msgs) != nil {
		return raw
	}
	texts := make([]string, 0, len(msgs))
	for _, msg := range msgs {
		for _, part := range msg.Parts {
			if part.Content != "" {
				texts = append(texts, part.Content)
			}
		}
	}
	return strings.Join(texts, "\n")
}

func decodeSpanToolCalls(raw string) []struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
} {
	if raw == "" {
		return nil
	}
	var calls []struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
	if json.Unmarshal([]byte(raw), &calls) != nil {
		return nil
	}
	return calls
}
