package harnessworker

import (
	"cmp"
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/agentspans"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/telemetry"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/tracecontext"
)

func (w *Worker) primaryThreadExternalID(ctx context.Context, session db.Session) string {
	if session.UUID == "" || w.database == nil {
		return ""
	}
	if w.primaryThreads != nil {
		if cached, ok := w.primaryThreads.Load(session.UUID); ok {
			if id, valid := cached.(string); valid {
				return id
			}
		}
	}
	primary, _, err := w.database.GetPrimarySessionThreadExternalID(ctx, session.WorkspaceUUID, session.ExternalID)
	if err != nil || primary == "" {
		return ""
	}
	if w.primaryThreads != nil {
		w.primaryThreads.Store(session.UUID, primary)
	}
	return primary
}

func (w *Worker) workerSpanScope(ctx context.Context, claim db.HarnessTurnClaim, session db.Session) agentspans.Scope {
	primary := w.primaryThreadExternalID(ctx, session)
	scope := agentspans.Scope{
		OrganizationUUID: claim.Lease.Ref.OrganizationUUID,
		WorkspaceUUID:    claim.Lease.Ref.WorkspaceUUID,
		SessionID:        claim.CodeSession.SessionExternalID,
		CodeSessionID:    claim.CodeSession.ExternalID,
		PrimaryThreadID:  primary,
		ThreadID:         primary,
		SegmentID:        claim.CodeSession.ExternalID,
		AgentID:          session.AgentExternalID,
		AgentVersion:     session.AgentVersion,
	}
	if claim.Subagent != nil {
		scope.IsChild = true
		scope.ThreadID = claim.Subagent.ExternalID
		scope.SegmentID = claim.Subagent.ExternalID
		scope.SubagentThreadIDs = []string{claim.Subagent.ExternalID}
		scope.AgentName, scope.InlineAgent = parseSubagentIdentity(claim.Subagent.AgentSnapshot)
	}
	return scope
}

func parseSubagentIdentity(snapshot json.RawMessage) (string, bool) {
	if len(snapshot) == 0 {
		return "", false
	}
	var parsed struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if json.Unmarshal(snapshot, &parsed) != nil {
		return "", false
	}
	return parsed.Name, parsed.Type == "inline"
}

func (w *Worker) emitModelAttemptSpan(
	ctx context.Context,
	req modelStepRequest,
	prompt cloudharness.AssembledPrompt,
	injected []cloudharness.InjectedMessage,
	attempt int,
	facts codesessions.HarnessModelFacts,
	result cloudharness.ModelCompleted,
	attemptErr error,
) {
	if w.agentSpans == nil {
		return
	}
	scope, ok := stepScopeFromContext(ctx)
	var session db.Session
	if ok {
		session = scope.session
	} else {
		session = req.claim.Session
	}
	trace := req.claim.TraceAnchor
	if trace.TraceID == "" {
		if tc, ok := telemetry.TraceContextFromContext(ctx); ok && tc.TraceID != "" {
			trace = db.HarnessTraceAnchor{
				TraceID:      tc.TraceID,
				TurnSpanID:   tc.SpanID,
				ParentSpanID: tc.ParentSpanID,
				TraceState:   tc.TraceState,
				Sampled:      tc.Sampled,
			}
		}
	}
	if trace.TraceID == "" {
		return
	}
	start := facts.StartedAt
	if start.IsZero() {
		start = w.now().UTC()
	}
	end := facts.EndedAt
	if end.IsZero() || end.Before(start) {
		end = w.now().UTC()
	}
	var ttftMs *int64
	if !facts.FirstTokenAt.IsZero() && !facts.FirstTokenAt.Before(start) && !facts.FirstTokenAt.After(end) {
		v := facts.FirstTokenAt.Sub(start).Milliseconds()
		ttftMs = &v
	}
	usage := effectiveUsage(facts.Usage, result.Usage)
	var inputTok, outputTok, cacheReadTok, cacheWriteTok int64
	if usage != nil {
		inputTok = usage.InputTokens
		outputTok = usage.OutputTokens
		cacheReadTok = usage.CachedInputTokens
		cacheWriteTok = usage.CacheCreationTokens
	}
	status := agentspans.StatusOK
	errorType := ""
	if attemptErr != nil {
		if ctx.Err() != nil {
			status = agentspans.StatusUnset
		} else {
			status = agentspans.StatusError
			errorType = cmp.Or(agentspans.NormalizeModelErrorType(facts.ErrorType), "api_error")
		}
	}
	provider := req.config.providerSlug()
	if provider == "" && strings.Contains(req.config.id, "/") {
		provider, _, _ = strings.Cut(req.config.id, "/")
	}
	var attemptSystem, attemptTools, attemptContext string
	if attempt == 1 {
		attemptContext = marshalSpanContextMessages(injected, prompt.RuntimeReminder)
		if req.claim.StepNumber <= 1 {
			attemptSystem = cmp.Or(prompt.System, req.config.prompt, req.config.promptLayers.Instructions)
			attemptTools = marshalSpanToolDefinitions(req.toolStep)
		}
	}
	w.agentSpans.Emit(agentspans.Record{
		Scope: w.workerSpanScope(ctx, req.claim, session),
		Span: agentspans.Span{
			Kind:                agentspans.KindModelRequest,
			TraceID:             trace.TraceID,
			SpanID:              tracecontext.NewSpanID(),
			ParentSpanID:        trace.TurnSpanID,
			TraceState:          trace.TraceState,
			Sampled:             trace.Sampled,
			Name:                "oma.model_request",
			Start:               start,
			End:                 end,
			Status:              status,
			ErrorType:           errorType,
			Turn:                req.claim.TurnNumber,
			Step:                req.claim.StepNumber,
			Attempt:             attempt,
			Model:               req.config.id,
			Provider:            provider,
			ModelPurpose:        "main",
			PromptCacheBucket:   promptCacheBucket(req.claim, req.history),
			PromptCacheHitRatio: promptCacheHitRatio(inputTok, cacheReadTok, cacheWriteTok),
			TTFTMs:              ttftMs,
			InputTokens:         inputTok,
			OutputTokens:        outputTok,
			CacheReadTokens:     cacheReadTok,
			CacheWriteTokens:    cacheWriteTok,
			SystemInstructions:  attemptSystem,
			OutputText:          result.Message.TextContent("\n"),
			ReasoningText:       joinReasoningText(result.Message.ReasoningBlocks()),
			ToolCallsJSON:       marshalSpanToolCalls(result.Message.ToolCalls()),
			ToolDefinitionsJSON: attemptTools,
			ContextMessagesJSON: attemptContext,
			ExportCustomer:      true,
		},
	})
}

func (w *Worker) emitModelTurnSpan(
	ctx context.Context,
	req modelStepRequest,
	systemPrompt string,
	segmentKind string,
	stopReason string,
	status agentspans.Status,
	errorType string,
	outputText string,
	endedAt time.Time,
) {
	if w.agentSpans == nil {
		return
	}
	trace := req.claim.TraceAnchor
	if trace.TraceID == "" || trace.TurnSpanID == "" {
		return
	}
	session := req.claim.Session
	if scope, ok := stepScopeFromContext(ctx); ok && scope.session.UUID != "" {
		session = scope.session
	}
	if endedAt.IsZero() {
		endedAt = w.now().UTC()
	}
	start := turnSpanStart(trace, segmentKind, endedAt)
	customerStart := time.UnixMilli(trace.SegmentStartedAt).UTC()
	if trace.SegmentStartedAt <= 0 {
		customerStart = start
	}
	w.agentSpans.Emit(agentspans.Record{
		Scope: w.workerSpanScope(ctx, req.claim, session),
		Span: agentspans.Span{
			Kind:                agentspans.KindTurn,
			TraceID:             trace.TraceID,
			SpanID:              trace.TurnSpanID,
			ParentSpanID:        trace.ParentSpanID,
			TraceState:          trace.TraceState,
			Sampled:             trace.Sampled,
			Name:                "oma.session.turn",
			Start:               start,
			CustomerStart:       customerStart,
			End:                 endedAt,
			Status:              status,
			ErrorType:           errorType,
			Turn:                req.claim.TurnNumber,
			TurnSegmentKind:     segmentKind,
			StopReason:          stopReason,
			Model:               req.config.id,
			SystemInstructions:  cmp.Or(systemPrompt, req.config.prompt, req.config.promptLayers.Instructions),
			ToolDefinitionsJSON: marshalSpanToolDefinitions(req.toolStep),
			InputText:           turnInputText(req.inputs, req.history),
			OutputText:          outputText,
			ExportCustomer:      true,
		},
	})
}

func (w *Worker) emitSettledTurnSpan(ctx context.Context, claim db.HarnessTurnClaim, stopReason string, status agentspans.Status, errorType string) {
	if w.agentSpans == nil {
		return
	}
	trace := claim.TraceAnchor
	if trace.TraceID == "" || trace.TurnSpanID == "" {
		return
	}
	end := w.now().UTC()
	start := turnSpanStart(trace, "final", end)
	customerStart := time.UnixMilli(trace.SegmentStartedAt).UTC()
	if trace.SegmentStartedAt <= 0 {
		customerStart = start
	}
	model := claim.CodeSession.Model
	w.agentSpans.Emit(agentspans.Record{
		Scope: w.workerSpanScope(ctx, claim, claim.Session),
		Span: agentspans.Span{
			Kind:            agentspans.KindTurn,
			TraceID:         trace.TraceID,
			SpanID:          trace.TurnSpanID,
			ParentSpanID:    trace.ParentSpanID,
			TraceState:      trace.TraceState,
			Sampled:         trace.Sampled,
			Name:            "oma.session.turn",
			Start:           start,
			CustomerStart:   customerStart,
			End:             end,
			Status:          status,
			ErrorType:       errorType,
			Turn:            claim.TurnNumber,
			TurnSegmentKind: "final",
			StopReason:      stopReason,
			Model:           model,
			ExportCustomer:  true,
		},
	})
}

func (w *Worker) emitCompactionSpan(ctx context.Context, claim db.HarnessTurnClaim, session db.Session, startedAt, endedAt time.Time, runErr error) {
	if w.agentSpans == nil {
		return
	}
	trace := claim.TraceAnchor
	if trace.TraceID == "" || trace.TurnSpanID == "" {
		return
	}
	status := agentspans.StatusOK
	errorType := ""
	if runErr != nil {
		status = agentspans.StatusError
		errorType = "compaction_error"
	}
	w.agentSpans.Emit(agentspans.Record{
		Scope: w.workerSpanScope(ctx, claim, session),
		Span: agentspans.Span{
			Kind:           agentspans.KindCompaction,
			TraceID:        trace.TraceID,
			SpanID:         tracecontext.NewSpanID(),
			ParentSpanID:   trace.TurnSpanID,
			TraceState:     trace.TraceState,
			Sampled:        trace.Sampled,
			Name:           "oma.compaction",
			Start:          startedAt,
			End:            endedAt,
			Status:         status,
			ErrorType:      errorType,
			Turn:           claim.TurnNumber,
			Step:           claim.StepNumber,
			ExportCustomer: true,
		},
	})
}

func (w *Worker) emitCompactionModelSpan(
	ctx context.Context,
	claim db.HarnessTurnClaim,
	session db.Session,
	config modelConfig,
	purpose string,
	facts codesessions.HarnessModelFacts,
	usage *cloudharness.Usage,
	runErr error,
) {
	if w.agentSpans == nil {
		return
	}
	trace := claim.TraceAnchor
	if trace.TraceID == "" {
		if tc, ok := telemetry.TraceContextFromContext(ctx); ok && tc.TraceID != "" {
			trace = db.HarnessTraceAnchor{
				TraceID:      tc.TraceID,
				TurnSpanID:   tc.SpanID,
				ParentSpanID: tc.ParentSpanID,
				TraceState:   tc.TraceState,
				Sampled:      tc.Sampled,
			}
		}
	}
	if trace.TraceID == "" {
		return
	}
	start := facts.StartedAt
	if start.IsZero() {
		start = w.now().UTC()
	}
	end := facts.EndedAt
	if end.IsZero() || end.Before(start) {
		end = w.now().UTC()
	}
	var ttftMs *int64
	if !facts.FirstTokenAt.IsZero() && !facts.FirstTokenAt.Before(start) && !facts.FirstTokenAt.After(end) {
		v := facts.FirstTokenAt.Sub(start).Milliseconds()
		ttftMs = &v
	}
	resolved := effectiveUsage(facts.Usage, usage)
	var inputTok, outputTok, cacheReadTok, cacheWriteTok int64
	if resolved != nil {
		inputTok = resolved.InputTokens
		outputTok = resolved.OutputTokens
		cacheReadTok = resolved.CachedInputTokens
		cacheWriteTok = resolved.CacheCreationTokens
	}
	status := agentspans.StatusOK
	errorType := ""
	if runErr != nil {
		if ctx.Err() != nil {
			status = agentspans.StatusUnset
		} else {
			status = agentspans.StatusError
			errorType = cmp.Or(agentspans.NormalizeModelErrorType(facts.ErrorType), "compaction_error")
		}
	}
	provider := config.providerSlug()
	if provider == "" && strings.Contains(config.id, "/") {
		provider, _, _ = strings.Cut(config.id, "/")
	}
	w.agentSpans.Emit(agentspans.Record{
		Scope: w.workerSpanScope(ctx, claim, session),
		Span: agentspans.Span{
			Kind:                agentspans.KindModelRequest,
			TraceID:             trace.TraceID,
			SpanID:              tracecontext.NewSpanID(),
			ParentSpanID:        trace.TurnSpanID,
			TraceState:          trace.TraceState,
			Sampled:             trace.Sampled,
			Name:                "oma.model_request",
			Start:               start,
			End:                 end,
			Status:              status,
			ErrorType:           errorType,
			Turn:                claim.TurnNumber,
			Step:                claim.StepNumber,
			Attempt:             1,
			Model:               config.id,
			Provider:            provider,
			ModelPurpose:        purpose,
			PromptCacheBucket:   "warm",
			PromptCacheHitRatio: promptCacheHitRatio(inputTok, cacheReadTok, cacheWriteTok),
			TTFTMs:              ttftMs,
			InputTokens:         inputTok,
			OutputTokens:        outputTok,
			CacheReadTokens:     cacheReadTok,
			CacheWriteTokens:    cacheWriteTok,
			ExportCustomer:      false,
		},
	})
}

func promptCacheHitRatio(inputTokens, cacheReadTokens, cacheWriteTokens int64) *float64 {
	total := inputTokens + cacheReadTokens + cacheWriteTokens
	if total <= 0 {
		return nil
	}
	ratio := float64(cacheReadTokens) / float64(total)
	return &ratio
}

func promptCacheBucket(claim db.HarnessTurnClaim, history []cloudharness.Message) string {
	if claim.Task.Kind == db.HarnessCompactionContinueTask || isFirstTurnAfterCompaction(claim, history) {
		return "post_compaction"
	}
	if claim.TurnNumber <= 1 && claim.StepNumber <= 1 {
		return "cold"
	}
	return "warm"
}

func isFirstTurnAfterCompaction(claim db.HarnessTurnClaim, history []cloudharness.Message) bool {
	if claim.Watermark.LatestSummaryAt <= 0 || claim.StepNumber > 1 {
		return false
	}
	if len(history) == 0 {
		return false
	}
	first, ok := history[0].(cloudharness.UserMessage)
	if !ok {
		return false
	}
	if first.Source != nil && first.Source.Kind == cloudharness.MessageSourceCompactionCheckpoint {
		return true
	}
	return strings.HasPrefix(first.Text, "[Compacted conversation summary]\n")
}

func turnSpanStart(trace db.HarnessTraceAnchor, segmentKind string, fallback time.Time) time.Time {
	if segmentKind == "pause" && trace.SegmentStartedAt > 0 {
		return time.UnixMilli(trace.SegmentStartedAt).UTC()
	}
	if trace.TurnStartedAt > 0 {
		return time.UnixMilli(trace.TurnStartedAt).UTC()
	}
	if trace.SegmentStartedAt > 0 {
		return time.UnixMilli(trace.SegmentStartedAt).UTC()
	}
	return fallback
}

func joinReasoningText(blocks []cloudharness.ReasoningBlock) string {
	if len(blocks) == 0 {
		return ""
	}
	parts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.Text != "" {
			parts = append(parts, block.Text)
			continue
		}
		if block.ResponsesData != nil && len(block.ResponsesData.Summary) > 0 {
			parts = append(parts, strings.Join(block.ResponsesData.Summary, "\n"))
		}
	}
	return strings.Join(parts, "\n")
}

func marshalSpanToolCalls(calls []cloudharness.ToolCall) string {
	if len(calls) == 0 {
		return ""
	}
	encoded, err := json.Marshal(calls)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func marshalSpanToolDefinitions(step *cloudharness.ToolStep) string {
	if step == nil {
		return ""
	}
	schemas := step.Schemas()
	if len(schemas) == 0 {
		return ""
	}
	type spanToolDefinition struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	}
	defs := make([]spanToolDefinition, 0, len(schemas))
	for _, schema := range schemas {
		params := schema.InputSchema
		if len(params) == 0 || !json.Valid(params) {
			params = json.RawMessage("{}")
		}
		defs = append(defs, spanToolDefinition{
			Name:        schema.Name,
			Description: schema.Description,
			Parameters:  params,
		})
	}
	encoded, err := json.Marshal(defs)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func marshalSpanContextMessages(injected []cloudharness.InjectedMessage, runtimeReminder string) string {
	type spanContextMessage struct {
		Kind            string                             `json:"kind"`
		Name            string                             `json:"name,omitempty"`
		Form            string                             `json:"form,omitempty"`
		SampledAtMs     int64                              `json:"sampled_at_ms,omitempty"`
		Update          bool                               `json:"update,omitempty"`
		Incomplete      bool                               `json:"incomplete,omitempty"`
		CompactionID    string                             `json:"compaction_id,omitempty"`
		SourceCommandID string                             `json:"source_command_id,omitempty"`
		Entries         []cloudharness.SkillCatalogEntry   `json:"entries,omitempty"`
		MCPServers      []cloudharness.MCPInstructionEntry `json:"mcp_servers,omitempty"`
		Sections        []cloudharness.ContextSection      `json:"sections,omitempty"`
		Text            string                             `json:"text"`
	}
	var items []spanContextMessage
	for _, item := range injected {
		src := item.Message.Source
		if src == nil || src.Kind == "" || src.Kind == "user" {
			continue
		}
		text := extractUserMessageText(item.Message)
		if text == "" {
			continue
		}
		items = append(items, spanContextMessage{
			Kind:            src.Kind,
			Name:            src.Name,
			Form:            src.Form,
			SampledAtMs:     src.SampledAtMs,
			Update:          src.Update,
			Incomplete:      src.Incomplete,
			CompactionID:    src.CompactionID,
			SourceCommandID: src.SourceCommandID,
			Entries:         src.Entries,
			MCPServers:      src.MCPServers,
			Sections:        src.Sections,
			Text:            text,
		})
	}
	if runtimeReminder != "" {
		items = append(items, spanContextMessage{
			Kind: "runtime-reminder",
			Text: runtimeReminder,
		})
	}
	if len(items) == 0 {
		return ""
	}
	encoded, err := json.Marshal(items)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func extractUserMessageText(msg cloudharness.UserMessage) string {
	if msg.Text != "" {
		return msg.Text
	}
	parts := make([]string, 0, len(msg.Blocks))
	for _, block := range msg.Blocks {
		if block.Type == "text" && block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func turnInputText(inputs []cloudharness.StepInput, history []cloudharness.Message) string {
	parts := make([]string, 0, len(inputs))
	for _, input := range inputs {
		msg, ok := input.Message.Content.(cloudharness.UserMessage)
		if !ok {
			continue
		}
		if text := extractUserMessageText(msg); text != "" {
			parts = append(parts, text)
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, "\n")
	}
	for i := len(history) - 1; i >= 0; i-- {
		msg, ok := history[i].(cloudharness.UserMessage)
		if !ok || (msg.Source != nil && msg.Source.Kind != "" && msg.Source.Kind != "user") {
			continue
		}
		if text := extractUserMessageText(msg); text != "" {
			return text
		}
	}
	return ""
}

func withClaimTraceContext(ctx context.Context, anchor db.HarnessTraceAnchor) context.Context {
	if anchor.TraceID == "" {
		return ctx
	}
	return telemetry.WithTraceContext(ctx, telemetry.TraceContext{
		TraceID:      anchor.TraceID,
		SpanID:       anchor.TurnSpanID,
		ParentSpanID: anchor.ParentSpanID,
		TraceState:   anchor.TraceState,
		Sampled:      anchor.Sampled,
	})
}
