package codesessions

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/billing"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/skill"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/skill/toolskill"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/ids"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/messagemedia"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

// ModelRequest owns one proxy attempt. Each worker retry gets a new span.
type ModelRequest struct {
	LedgerReplay            *db.HarnessLedgerReplay `json:"-"`
	LedgerAttemptUUID       string                  `json:"-"`
	frozenPrice             *billing.ModelPrice
	calculator              *billing.Calculator
	SuppressPublicOutput    bool
	StartID                 string
	CodeSessionID           string
	ThreadID                string
	Model                   string
	codeSession             db.CodeSession
	toolThreadID            string
	harnessLease            *db.HarnessTurnLease
	harnessPreview          harnessModelPreview
	harnessCompaction       bool
	harnessInStepCompaction bool
	harnessRetryBlocked     bool
	harnessDrained          bool
	ResponseCost            *billing.ResponseCostRule
}

// ModelRequestUsage is cumulative within one provider response, never a turn total.
type ModelRequestUsage struct {
	ServerToolUse            *ModelRequestServerToolUsage `json:"server_tool_use,omitzero"`
	CacheCreation            *ModelRequestCacheUsage      `json:"cache_creation,omitzero"`
	InputTokens              *int64                       `json:"input_tokens,omitzero"`
	OutputTokens             *int64                       `json:"output_tokens,omitzero"`
	CacheCreationInputTokens *int64                       `json:"cache_creation_input_tokens,omitzero"`
	CacheReadInputTokens     *int64                       `json:"cache_read_input_tokens,omitzero"`
}

type ModelRequestServerToolUsage struct {
	WebSearchRequests *int64 `json:"web_search_requests,omitzero"`
	WebFetchRequests  *int64 `json:"web_fetch_requests,omitzero"`
}

type ModelRequestCacheUsage struct {
	Ephemeral5mInputTokens *int64 `json:"ephemeral_5m_input_tokens,omitzero"`
	Ephemeral1hInputTokens *int64 `json:"ephemeral_1h_input_tokens,omitzero"`
}

type ModelRequestResult struct {
	harnessStream              []harness.StreamRecord
	ProviderCost               *billing.ProviderCost
	Messages                   []ModelRequestMessage
	ToolUseIDs                 []string
	ToolUses                   []ModelRequestToolUse
	EndedAt                    time.Time
	Usage                      ModelRequestUsage
	EventIDs                   []string
	UpstreamRequestID          string
	ErrorType                  string
	harnessNext                HarnessModelNext
	harnessAssistantBlocks     []harness.AssistantBlock
	harnessReasoning           []harness.ReasoningBlock
	harnessRequestHeader       *harness.MessageWithID
	harnessInjectedMessages    []harness.MessageWithID
	harnessContinueMessages    []harness.MessageWithID
	harnessCompact             bool
	harnessHitMaxTokens        bool
	harnessPreCompactionTokens int64
	harnessCompactionSummary   string
	harnessSummaryModel        harness.SummaryModel
	harnessCompactedThroughSeq int64
	harnessTokenAnchor         *db.HarnessTokenAnchor
	harnessDeferredRetry       *db.HarnessLLMRetryState
	harnessTerminalError       bool
	harnessPublicErrorType     string
	harnessUserText            string
	harnessUserInputResolved   bool
}

type ModelRequestToolUse struct {
	ID            string
	Name          string
	Input         json.RawMessage
	InputRejected bool
}

// ModelRequestMessage is a completed public message observed at the proxy.
// Publishing it with the end avoids depending on the worker's later echo.
type ModelRequestMessage struct {
	ID      string                `json:"id"`
	Type    string                `json:"type"`
	Content []ModelRequestContent `json:"content,omitempty"`
}

type ModelRequestContent struct {
	Type   string               `json:"type"`
	Text   *string              `json:"text,omitempty"`
	Source *messagemedia.Source `json:"source,omitempty"`
}

type modelRequestEvent struct {
	ProviderCost      *billing.ProviderCost `json:"_provider_cost,omitzero"`
	PriceSnapshot     *billing.ModelPrice   `json:"_model_price,omitzero"`
	Billing           map[string]string     `json:"billing,omitempty"`
	IsError           *bool                 `json:"is_error,omitzero"`
	ToolUseIDs        []string              `json:"tool_use_ids,omitempty"`
	ID                string                `json:"id"`
	Type              string                `json:"type"`
	OwnerThreadID     string                `json:"_owner_session_thread_id,omitempty"`
	Model             string                `json:"model"`
	RequestID         string                `json:"request_id"`
	CreatedAt         time.Time             `json:"created_at"`
	ProcessedAt       time.Time             `json:"processed_at"`
	StartID           string                `json:"model_request_start_id,omitempty"`
	Usage             *ModelRequestUsage    `json:"model_usage,omitzero"`
	EventIDs          []string              `json:"event_ids,omitempty"`
	UpstreamRequestID string                `json:"upstream_request_id,omitempty"`
	Error             *modelRequestError    `json:"error,omitzero"`
}

type modelRequestError struct {
	Type string `json:"type"`
}

func (s *Service) BeginModelRequest(ctx context.Context, workspaceID, sessionID, codeSessionID, agentID, model string) (*ModelRequest, error) {
	return s.beginModelRequest(ctx, workspaceID, sessionID, codeSessionID, agentID, model, nil)
}

func (s *Service) CheckHarnessModelRetry(ctx context.Context, request *ModelRequest) error {
	if request == nil || request.harnessLease == nil {
		return db.ErrInvalidState
	}
	var err error
	if request.harnessInStepCompaction {
		err = s.db.CheckHarnessModelLeaseRetry(ctx, *request.harnessLease, request.codeSession)
	} else {
		err = s.db.CheckHarnessModelRetry(ctx, *request.harnessLease, request.codeSession)
	}
	request.harnessRetryBlocked = errors.Is(err, db.ErrSessionBudgetReached)
	return err
}

func (s *Service) BeginHarnessInStepCompaction(ctx context.Context, claim db.HarnessTurnClaim, model string) (*ModelRequest, error) {
	startID, err := ids.New("sevt_")
	if err != nil {
		return nil, err
	}
	return s.beginHarnessModelTurn(ctx, claim, model, false, true, startID)
}

func (s *Service) BeginHarnessModelTurn(ctx context.Context, claim db.HarnessTurnClaim, model string, compaction bool) (*ModelRequest, error) {
	startID, err := modelRequestStartID(claim.CodeSession.ExternalID, &claim.Lease)
	if err != nil {
		return nil, err
	}
	return s.beginHarnessModelTurn(ctx, claim, model, compaction, false, startID)
}

func (s *Service) beginHarnessModelTurn(ctx context.Context, claim db.HarnessTurnClaim, model string, compaction, inStepCompaction bool, startID string) (*ModelRequest, error) {
	codeSession := claim.CodeSession
	if codeSession.Status != "active" || s.sink == nil {
		return nil, db.ErrInvalidState
	}
	lease := claim.Lease
	if codeSession.UUID != lease.CodeSessionUUID ||
		codeSession.OrganizationUUID != lease.Ref.OrganizationUUID ||
		codeSession.SessionUUID != lease.Ref.SessionUUID {
		return nil, db.ErrWorkerEpochMismatch
	}
	threadID, child, err := s.resolveClaimedHarnessThread(ctx, claim)
	if err != nil {
		return nil, err
	}
	calculator, err := s.billing.Scope(ctx, codeSession.OrganizationUUID, codeSession.WorkspaceUUID, model)
	if err != nil {
		return nil, err
	}
	if inStepCompaction || !calculator.HasModel(model) {
		if err := s.validateHarnessModelRequestBudget(ctx, claim, codeSession, calculator, model, inStepCompaction); err != nil {
			return nil, err
		}
	}
	request := &ModelRequest{
		calculator:              calculator,
		frozenPrice:             calculator.PriceSnapshot(model),
		ResponseCost:            calculator.ResponseCost(model),
		SuppressPublicOutput:    compaction || inStepCompaction,
		StartID:                 startID,
		CodeSessionID:           codeSession.ExternalID,
		ThreadID:                threadID,
		Model:                   model,
		codeSession:             codeSession,
		harnessLease:            &lease,
		harnessCompaction:       compaction,
		harnessInStepCompaction: inStepCompaction,
	}
	if child {
		request.toolThreadID = threadID
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	event := modelRequestEvent{ID: request.StartID, Type: "span.model_request_start", PriceSnapshot: request.frozenPrice, CreatedAt: now, ProcessedAt: now}
	if err := s.publishHarnessStart(ctx, request, event); err != nil {
		return nil, err
	}
	return request, nil
}

func (s *Service) publishHarnessStart(ctx context.Context, request *ModelRequest, event modelRequestEvent) error {
	lease := request.harnessLease
	arm := lease.LedgerArm
	lease.LedgerArm = nil
	if arm == nil || request.harnessInStepCompaction {
		return s.publishModelRequestEvent(ctx, request, event, nil, nil)
	}
	attempt := *arm
	attempt.StartID, attempt.Price = request.StartID, request.frozenPrice
	lease.LedgerArm = &attempt
	err := s.publishModelRequestEvent(ctx, request, event, nil, nil)
	lease.LedgerArm = nil
	if errors.Is(err, db.ErrHarnessLedgerArm) && ctx.Err() == nil {
		return s.publishModelRequestEvent(ctx, request, event, nil, nil)
	}
	if err == nil {
		request.LedgerAttemptUUID = attempt.UUID
	}
	return err
}

func (s *Service) PublishHarnessCompactedEvent(ctx context.Context, claim db.HarnessTurnClaim, compactionID string, preCompactionTokens int64, summary *db.HarnessStepSummary) error {
	codeSession := claim.CodeSession
	if codeSession.Status != "active" || s.sink == nil {
		return db.ErrInvalidState
	}
	lease := claim.Lease
	if codeSession.UUID != lease.CodeSessionUUID ||
		codeSession.OrganizationUUID != lease.Ref.OrganizationUUID ||
		codeSession.SessionUUID != lease.Ref.SessionUUID {
		return db.ErrWorkerEpochMismatch
	}
	sink, ok := s.sink.(harnessModelEventSink)
	if !ok {
		return db.ErrInvalidState
	}
	if compactionID == "" || (summary != nil && (summary.CompactionID != compactionID || string(summary.ThreadID) != lease.Ref.EffectiveThreadUUID() || summary.UpToSeq <= 0 || summary.Summary == "")) {
		return db.ErrInvalidState
	}
	threadID, _, err := s.resolveClaimedHarnessThread(ctx, claim)
	if err != nil {
		return err
	}
	eventID := maevents.StableAssistantEventID(codeSession.ExternalID, compactionID, 0, maevents.ThreadContextCompacted)
	payload, err := jsonv2.Marshal(struct {
		maevents.CompactionNotice
		OwnerThreadID string    `json:"_owner_session_thread_id"`
		ProcessedAt   time.Time `json:"processed_at"`
	}{
		CompactionNotice: maevents.NewCompactionNotice(eventID, preCompactionTokens),
		OwnerThreadID:    threadID,
		ProcessedAt:      time.Now().UTC().Truncate(time.Microsecond),
	})
	if err != nil {
		return err
	}
	var commit *db.HarnessModelCompletion
	if summary != nil {
		commit = &db.HarnessModelCompletion{StepSummary: summary}
	}
	return sink.PublishHarnessModelEvents(ctx, codeSession, lease, db.HarnessModelThinking, []json.RawMessage{payload}, commit)
}

func (s *Service) resolveClaimedHarnessThread(ctx context.Context, claim db.HarnessTurnClaim) (string, bool, error) {
	if claim.Subagent != nil && claim.Subagent.ExternalID != "" {
		return claim.Subagent.ExternalID, true, nil
	}
	if claim.Lease.Ref.EffectiveThreadUUID() != claim.Lease.Ref.SessionUUID {
		return s.resolveModelRequestThread(ctx, claim.CodeSession, "", &claim.Lease)
	}
	if claim.CodeSession.SessionUUID != "" {
		if cached, ok := s.primaryThreadIDs.Load(claim.CodeSession.SessionUUID); ok {
			if id, valid := cached.(string); valid && id != "" {
				return id, false, nil
			}
		}
	}
	id, err := s.modelRequestThread(ctx, claim.CodeSession, "")
	if err != nil {
		return "", false, err
	}
	if claim.CodeSession.SessionUUID != "" && id != "" {
		s.primaryThreadIDs.Store(claim.CodeSession.SessionUUID, id)
	}
	return id, false, nil
}

func (s *Service) beginModelRequest(ctx context.Context, workspaceID, sessionID, codeSessionID, agentID, model string, lease *db.HarnessTurnLease) (*ModelRequest, error) {
	codeSession, err := s.db.GetCodeSessionBySessionExternalID(ctx, workspaceID, sessionID)
	if err != nil {
		return nil, err
	}
	if codeSession.ExternalID != codeSessionID || codeSession.Status != "active" || s.sink == nil {
		return nil, db.ErrInvalidState
	}
	request, err := s.modelRequest(ctx, codeSession, agentID, model, lease)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	err = s.publishModelRequestEvent(ctx, request, modelRequestEvent{ID: request.StartID, Type: "span.model_request_start", CreatedAt: now, ProcessedAt: now}, nil, nil)
	if err != nil {
		return nil, err
	}
	return request, nil
}

func (s *Service) modelRequest(ctx context.Context, codeSession db.CodeSession, agentID, model string, lease *db.HarnessTurnLease) (*ModelRequest, error) {
	if lease != nil && (codeSession.UUID != lease.CodeSessionUUID ||
		codeSession.OrganizationUUID != lease.Ref.OrganizationUUID || codeSession.SessionUUID != lease.Ref.SessionUUID) {
		return nil, db.ErrWorkerEpochMismatch
	}
	threadID, child, err := s.resolveModelRequestThread(ctx, codeSession, agentID, lease)
	if err != nil {
		return nil, err
	}
	startID, err := modelRequestStartID(codeSession.ExternalID, lease)
	if err != nil {
		return nil, err
	}
	calculator, err := s.billing.Scope(ctx, codeSession.OrganizationUUID, codeSession.WorkspaceUUID, model)
	if err != nil {
		return nil, err
	}
	if err := s.validateModelRequestBudget(ctx, codeSession, calculator, model); err != nil {
		return nil, err
	}
	request := &ModelRequest{ResponseCost: calculator.ResponseCost(model), calculator: calculator, StartID: startID, CodeSessionID: codeSession.ExternalID, ThreadID: threadID, Model: model, codeSession: codeSession, harnessLease: lease}
	if agentID != "" || child {
		request.toolThreadID = threadID
	}
	return request, nil
}

func (s *Service) resolveModelRequestThread(ctx context.Context, code db.CodeSession, agentID string, lease *db.HarnessTurnLease) (string, bool, error) {
	if lease != nil {
		thread, err := s.db.HarnessSubagent(ctx, *lease)
		if err != nil {
			return "", false, err
		}
		if thread != nil {
			return thread.ExternalID, true, nil
		}
	}
	id, err := s.modelRequestThread(ctx, code, agentID)
	return id, false, err
}

func modelRequestStartID(codeSessionID string, lease *db.HarnessTurnLease) (string, error) {
	if lease == nil {
		return ids.New("sevt_")
	}
	return maevents.HarnessModelRequestID(codeSessionID, lease.Ref.UUID, lease.Epoch), nil
}

func (s *Service) StartModelThinking(ctx context.Context, request *ModelRequest, messageID string, index int) error {
	if request.SuppressPublicOutput || usesBrainClaimTransport(request.codeSession) {
		return nil
	}
	if request.harnessLease != nil && !request.harnessInStepCompaction {
		s.publishHarnessThinking(ctx, request, messageID, index)
		return nil
	}
	message := ModelRequestMessage{ID: maevents.StableAssistantEventID(request.CodeSessionID, messageID, index, "agent.thinking"), Type: "agent.thinking"}
	preview := modelPreviewStart{Type: "event_start", Event: modelPreviewTarget{Type: message.Type, ID: message.ID}, ThreadID: request.toolThreadID}
	raw, err := jsonv2.Marshal(preview)
	if err != nil {
		return err
	}
	s.publishWorkerStreamPayload(ctx, CodeSessionStreamRoute{
		CodeSessionID: request.CodeSessionID, WorkspaceUUID: request.codeSession.WorkspaceUUID,
		SessionExternalID: request.codeSession.SessionExternalID,
	}, request.codeSession.CurrentWorkerEpoch, raw)
	return nil
}

func modelMessagePayload(request *ModelRequest, message ModelRequestMessage, processedAt time.Time) (json.RawMessage, error) {
	if message.Type == "agent.thinking" {
		message.Content = nil
	}
	return jsonv2.Marshal(struct {
		ModelRequestMessage
		OwnerThreadID string    `json:"_owner_session_thread_id"`
		StartID       string    `json:"model_request_start_id"`
		ProcessedAt   time.Time `json:"processed_at"`
	}{ModelRequestMessage: message, OwnerThreadID: request.ThreadID, StartID: request.StartID, ProcessedAt: processedAt})
}

func (s *Service) FailHarnessStep(ctx context.Context, claim db.HarnessTurnClaim) error {
	sink, ok := s.sink.(harnessModelEventSink)
	if !ok {
		return db.ErrInvalidState
	}
	return sink.PublishHarnessModelEvents(ctx, claim.CodeSession, claim.Lease, db.HarnessModelStepFailure, nil, &db.HarnessModelCompletion{ErrorType: "api_error"})
}

func (s *Service) RejectHarnessStep(ctx context.Context, claim db.HarnessTurnClaim, reason string) error {
	sink, ok := s.sink.(harnessModelEventSink)
	if !ok {
		return db.ErrInvalidState
	}
	return sink.PublishHarnessModelEvents(ctx, claim.CodeSession, claim.Lease, db.HarnessModelRejected, nil, &db.HarnessModelCompletion{
		RejectReason: reason,
	})
}

func (s *Service) EndModelRequest(ctx context.Context, request *ModelRequest, result ModelRequestResult) error {
	var rejection error
	var completion *harness.Transition
	var commit *db.HarnessModelCompletion
	if request.harnessLease != nil && !request.harnessInStepCompaction {
		if request.harnessCompaction {
			if result.ErrorType == "" {
				if result.harnessNext != HarnessModelCompacted || result.harnessCompactionSummary == "" || result.harnessCompactedThroughSeq <= 0 {
					return fmt.Errorf("%w: compaction requires a summary and history boundary", ErrProtocol)
				}
				commit = &db.HarnessModelCompletion{SummaryModel: result.harnessSummaryModel, CompactionSummary: result.harnessCompactionSummary, CompactedThroughSeq: result.harnessCompactedThroughSeq}
			}
		} else {
			if err := validateHarnessRequestHeader(result.harnessRequestHeader); err != nil {
				return err
			}
			if err := validateHarnessInjectedMessages(result.harnessInjectedMessages); err != nil {
				return err
			}
			if err := validateHarnessContinueMessages(result.harnessContinueMessages); err != nil {
				return err
			}
			if err := s.validateHarnessModelTools(ctx, request, &result); err != nil {
				return err
			}
			request.harnessPreview.finished = true
			step, err := deriveHarnessStep(request, result)
			if err != nil {
				return err
			}
			result, completion, rejection = step.result, step.transition, step.rejection
		}
	}
	if request.SuppressPublicOutput {
		result.Messages = nil
		result.EventIDs = nil
		result.ToolUses = nil
		result.ToolUseIDs = nil
	}
	processedAt := request.harnessPreview.processedAt(result.EndedAt)
	event := modelRequestEvent{ID: request.StartID + "_end", Type: "span.model_request_end", StartID: request.StartID,
		CreatedAt: result.EndedAt, ProcessedAt: processedAt, IsError: new(result.ErrorType != "" && result.ErrorType != "observation_limit"), Usage: &result.Usage, EventIDs: result.EventIDs, ToolUseIDs: result.ToolUseIDs, UpstreamRequestID: result.UpstreamRequestID}
	if result.ErrorType != "" {
		event.Error = &modelRequestError{Type: result.ErrorType}
	}
	event.applyRequestPricing(request, result)
	tools, err := s.modelToolUsePayloads(ctx, request, modelRequestPublicTools(result), processedAt, completion)
	if err != nil {
		return err
	}
	if completion != nil {
		var assistant harness.AssistantMessage
		if len(completion.Messages) > 0 {
			parsed, ok := completion.Messages[0].(harness.AssistantMessage)
			if !ok {
				return db.ErrInvalidState
			}
			assistant = parsed
			assistant.Source = harness.ModelSource(request.Model)
		}
		commit = &db.HarnessModelCompletion{
			Message:             assistant,
			Facts:               harness.EventFacts{Stream: result.harnessStream, Usage: result.Usage.eventUsage()},
			Pending:             completion.Pending,
			UserText:            result.harnessUserText,
			UserInputResolved:   result.harnessUserInputResolved,
			RequestHeader:       result.harnessRequestHeader,
			InjectedMessages:    result.harnessInjectedMessages,
			ContinueMessages:    result.harnessContinueMessages,
			Compact:             result.harnessCompact,
			HitMaxTokens:        result.harnessHitMaxTokens,
			PreCompactionTokens: result.harnessPreCompactionTokens,
			TokenAnchor:         result.harnessTokenAnchor,
		}
	} else if request.harnessLease != nil && result.ErrorType != "" {
		if result.harnessDeferredRetry != nil {
			commit = &db.HarnessModelCompletion{DeferredRetry: result.harnessDeferredRetry}
		} else if result.harnessTerminalError {
			publicErrorType := result.harnessPublicErrorType
			if publicErrorType == "" {
				publicErrorType = "model_request_failed_error"
			}
			commit = &db.HarnessModelCompletion{ErrorType: publicErrorType}
		}
	}
	payloads := make([]json.RawMessage, 0, len(result.Messages)+len(tools)+1)
	if result.ErrorType == "" {
		for _, message := range result.Messages {
			if request.harnessPreview.thinkingCompleted[message.ID] {
				continue
			}
			payload, err := modelMessagePayload(request, message, processedAt)
			if err != nil {
				return err
			}
			payloads = append(payloads, payload)
		}
	}
	payloads = append(payloads, tools...)
	if err := s.publishModelRequestEvent(ctx, request, event, payloads, commit); err != nil {
		return err
	}
	return rejection
}

func (s *Service) validateHarnessModelTools(ctx context.Context, request *ModelRequest, result *ModelRequestResult) error {
	if result.ErrorType == "" && slices.ContainsFunc(result.ToolUses, func(tool ModelRequestToolUse) bool {
		return tool.Name == sessioncontract.HarnessAskUserQuestion
	}) {
		policies, err := s.currentRuntimeToolsets(ctx, request.codeSession, "")
		if err != nil {
			return err
		}
		if resolveAgentToolPermission(policies, "ask_user_question") == resolvedToolPermissionDeny {
			result.ErrorType = "invalid_response"
		}
	}
	if request.toolThreadID != "" && slices.ContainsFunc(result.ToolUses, func(tool ModelRequestToolUse) bool {
		return isHarnessDelegationTool(tool.Name) || tool.Name == sessioncontract.HarnessAskUserQuestion
	}) {
		result.ErrorType = "invalid_response"
	}
	if result.ErrorType == "" && slices.ContainsFunc(result.ToolUses, func(tool ModelRequestToolUse) bool {
		return tool.Name == sessioncontract.HarnessSkillTool
	}) {
		hasSkills, err := s.harnessRequestHasSkills(ctx, request)
		if err != nil {
			return err
		}
		if !hasSkills {
			result.ErrorType = "invalid_response"
		}
	}
	if result.ErrorType == "" && slices.ContainsFunc(result.ToolUses, func(tool ModelRequestToolUse) bool {
		return sessioncontract.IsMCPToolName(tool.Name)
	}) {
		valid, err := s.harnessRequestMCPToolsAllowed(ctx, request, result.ToolUses)
		if err != nil {
			return err
		}
		if !valid {
			result.ErrorType = "invalid_response"
		}
	}
	return nil
}

func (s *Service) harnessRequestMCPToolsAllowed(ctx context.Context, request *ModelRequest, tools []ModelRequestToolUse) (bool, error) {
	if request.harnessLease == nil {
		return false, nil
	}
	snapshot, _, err := harnessThreadAgentSnapshot(ctx, s.db, *request.harnessLease)
	if err != nil {
		return false, err
	}
	specs, err := parseHarnessMCPServers(snapshot)
	if err != nil {
		return false, err
	}
	catalogs, err := s.db.ListHarnessMCPCatalogs(ctx, request.harnessLease.Ref.SessionUUID, request.harnessLease.Ref.EffectiveThreadUUID())
	if err != nil {
		return false, err
	}
	available := collectHarnessMCPTools(specs, indexMCPCatalogs(catalogs))
	allowedNames := make(map[string]struct{}, len(available))
	for _, item := range available {
		allowedNames[item.Name] = struct{}{}
	}
	for _, tool := range tools {
		if !sessioncontract.IsMCPToolName(tool.Name) {
			continue
		}
		if _, ok := allowedNames[tool.Name]; !ok {
			return false, nil
		}
		permission, _ := resolveToolPermissionFromAgentSnapshot(snapshot, tool.Name)
		if permission == resolvedToolPermissionDeny {
			return false, nil
		}
	}
	return true, nil
}

func (s *Service) harnessRequestHasSkills(ctx context.Context, request *ModelRequest) (bool, error) {
	if request.harnessLease == nil {
		return false, nil
	}
	snapshot, _, err := harnessThreadAgentSnapshot(ctx, s.db, *request.harnessLease)
	if err != nil {
		return false, err
	}
	return AgentSnapshotHasSkills(snapshot)
}

func validateHarnessRequestHeader(record *harness.MessageWithID) error {
	if record == nil {
		return nil
	}
	if record.ID == "" {
		return fmt.Errorf("%w: harness request header requires an id", ErrProtocol)
	}
	header, ok := record.Message.(harness.RequestHeader)
	if !ok {
		return fmt.Errorf("%w: harness request header must carry a request header message", ErrProtocol)
	}
	switch header.Reason {
	case harness.RequestHeaderReasonInitial, harness.RequestHeaderReasonChange, harness.RequestHeaderReasonCompaction:
	default:
		return fmt.Errorf("%w: invalid harness request header reason %q", ErrProtocol, header.Reason)
	}
	if header.Digest == "" || header.Config.Model == "" {
		return fmt.Errorf("%w: harness request header requires digest and model", ErrProtocol)
	}
	return nil
}

func validateHarnessInjectedMessages(messages []harness.MessageWithID) error {
	for _, entry := range messages {
		if err := ValidateHarnessInjectedMessage(entry); err != nil {
			return err
		}
	}
	return nil
}

func validateHarnessContinueMessages(messages []harness.MessageWithID) error {
	for _, entry := range messages {
		user, ok := entry.Message.(harness.UserMessage)
		if !ok || user.Text == "" {
			return fmt.Errorf("%w: turn continuation message requires non-empty user text", ErrProtocol)
		}
		if err := harness.ValidateMessage(user); err != nil {
			return fmt.Errorf("%w: turn continuation message requires valid source: %v", ErrProtocol, err)
		}
	}
	return nil
}

func ValidateHarnessInjectedMessage(entry harness.MessageWithID) error {
	if err := validateHarnessInjection(entry); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidHarnessInjection, err)
	}
	return nil
}

func validateHarnessInjection(entry harness.MessageWithID) error {
	if entry.ID == "" {
		return fmt.Errorf("%w: injected message requires an id", ErrProtocol)
	}
	user, ok := entry.Message.(harness.UserMessage)
	if !ok || user.Text == "" || user.Source == nil {
		return fmt.Errorf("%w: injected message requires user text and source", ErrProtocol)
	}
	switch user.Source.Kind {
	case harness.MessageSourceSkillCatalog:
		if user.Source.Form != toolskill.CatalogForm {
			return fmt.Errorf("%w: invalid injected skill catalog metadata", ErrProtocol)
		}
	case harness.MessageSourceSkillInvocation:
		if user.Source.Form != skill.InvocationForm || !skill.IsName(user.Source.Name) {
			return fmt.Errorf("%w: invalid injected skill invocation name", ErrProtocol)
		}
	case harness.MessageSourceMCPInstructions:
		if len(user.Source.MCPServers) == 0 && !user.Source.Update {
			return fmt.Errorf("%w: injected mcp instructions requires servers or update", ErrProtocol)
		}
		for _, item := range user.Source.MCPServers {
			if item.ServerName == "" || item.Digest == "" {
				return fmt.Errorf("%w: invalid injected mcp instruction entry", ErrProtocol)
			}
		}
	case harness.MessageSourceTimeContext:
		if user.Source.Form != "snapshot" || user.Source.SampledAtMs <= 0 || len(user.Source.Sections) == 0 {
			return fmt.Errorf("%w: invalid injected time context metadata", ErrProtocol)
		}
		return validateHarnessContextSections(user.Source.Sections, "time context")
	case harness.MessageSourceRepeatGuard:
		return validateRepeatNotice(user.Source)
	case harness.MessageSourceRuntimeContext:
		if user.Source.Form != "snapshot" || (len(user.Source.Sections) == 0 && !user.Source.Update) {
			return fmt.Errorf("%w: invalid injected runtime context metadata", ErrProtocol)
		}
		return validateHarnessContextSections(user.Source.Sections, "runtime context")
	default:
		return fmt.Errorf("%w: unsupported injected message source", ErrProtocol)
	}
	return nil
}

func validateRepeatNotice(source *harness.UserMessageSource) error {
	if source.Form != harness.ContextFormNotice || source.Name == "" || source.RepeatLevel > harness.RepeatSummarize || source.Update || len(source.Sections) != 0 {
		return fmt.Errorf("%w: invalid repeat guard notice metadata", ErrProtocol)
	}
	return nil
}

func validateHarnessContextSections(sections []harness.ContextSection, label string) error {
	for _, section := range sections {
		if section.Name == "" || section.Text == "" {
			return fmt.Errorf("%w: invalid injected %s section", ErrProtocol, label)
		}
	}
	return nil
}

func modelRequestPublicTools(result ModelRequestResult) []ModelRequestToolUse {
	if result.ErrorType == "" {
		return result.ToolUses
	}
	if result.ErrorType != "" && result.ErrorType != "invalid_response" {
		return nil
	}
	var rejected []ModelRequestToolUse
	for _, tool := range result.ToolUses {
		if tool.InputRejected {
			rejected = append(rejected, tool)
		}
	}
	return rejected
}

func (s *Service) publishModelRequestEvent(ctx context.Context, request *ModelRequest, event modelRequestEvent, preceding []json.RawMessage, completion *db.HarnessModelCompletion) error {
	event.OwnerThreadID, event.Model = request.ThreadID, request.Model
	if lease := request.harnessLease; lease != nil && event.Type == "span.model_request_start" && lease.Ref.EffectiveThreadUUID() == lease.Ref.SessionUUID {
		event.OwnerThreadID = ""
	}
	event.RequestID = request.StartID
	payload, err := jsonv2.Marshal(event)
	if err != nil {
		return err
	}
	if request.harnessLease != nil {
		sink, ok := s.sink.(harnessModelEventSink)
		if !ok {
			return db.ErrInvalidState
		}
		phase := db.HarnessModelStart
		if request.harnessInStepCompaction {
			phase = db.HarnessModelThinking
		} else if event.Type == "span.model_request_end" {
			phase = db.HarnessModelEnd
			if event.Error != nil {
				phase = db.HarnessModelError
				if request.harnessRetryBlocked {
					phase = db.HarnessModelRetryBlocked
				} else if request.harnessDrained {
					phase = db.HarnessModelDrained
				} else if completion != nil {
					if completion.DeferredRetry != nil {
						phase = db.HarnessModelDeferRetry
					} else if completion.ErrorType != "" {
						phase = db.HarnessModelTerminalError
					}
				}
			}
		}
		lease := *request.harnessLease
		if event.Type == "span.model_request_end" {
			lease.LedgerAttemptUUID = request.LedgerAttemptUUID
			lease.LedgerReplay = request.LedgerReplay
		}
		return sink.PublishHarnessModelEvents(ctx, request.codeSession, lease, phase, append(preceding, payload), completion)
	}
	return s.sink.PublishCodeSessionEvents(ctx, request.codeSession, append(preceding, payload))
}

type harnessModelEventSink interface {
	PublishHarnessModelEvents(context.Context, db.CodeSession, db.HarnessTurnLease, db.HarnessModelPhase, []json.RawMessage, *db.HarnessModelCompletion) error
}

func (s *Service) modelRequestThread(ctx context.Context, codeSession db.CodeSession, agentID string) (string, error) {
	if agentID == "" {
		primary, found, err := s.db.GetPrimarySessionThreadExternalID(ctx, codeSession.WorkspaceUUID, codeSession.SessionExternalID)
		if err != nil {
			return "", err
		}
		if !found {
			return "", db.ErrNotFound
		}
		return primary, nil
	}
	// CCR task_started and HTTP requests travel independently. Wait before dispatch,
	// so a delayed task mapping never sends a child request into the primary lane.
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		mappings, err := s.subagentThreadMappings(ctx, codeSession)
		if err != nil {
			return "", err
		}
		if threadID := mappings[agentID]; threadID != "" {
			return threadID, nil
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("resolve model request thread: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// The task registry is already persisted as thread_created events. Page it rather
// than maintaining a second registry or assuming at most 500 tasks per session.
func (s *Service) subagentThreadMappings(ctx context.Context, codeSession db.CodeSession) (map[string]string, error) {
	params := db.ListSessionEventsPageParams{WorkspaceUUID: codeSession.WorkspaceUUID, SessionExternalID: codeSession.SessionExternalID,
		PrimaryOnly: true, Limit: 500, Order: "asc", Types: []string{"session.thread_created"}}
	mappings := make(map[string]string)
	for {
		events, more, err := s.eventPayloads.ListSessionEventsPage(ctx, params)
		if err != nil {
			return nil, err
		}
		for _, event := range events {
			var task subagentLifecycle
			if err := jsonv2.Unmarshal(event.Payload, &task); err != nil {
				return nil, fmt.Errorf("decode thread mapping: %w", err)
			}
			task.addMappings(mappings)
		}
		if !more {
			return mappings, nil
		}
		if len(events) == 0 {
			return nil, errors.New("empty thread mapping page")
		}
		params.Cursor = &db.SessionEventPageCursor{ExternalID: events[len(events)-1].ExternalID}
	}
}

func (event *modelRequestEvent) applyRequestPricing(request *ModelRequest, result ModelRequestResult) {
	if request.harnessLease != nil && !request.harnessInStepCompaction {
		event.PriceSnapshot = request.frozenPrice
		if amount, ok := billing.TokenAmount(request.frozenPrice, result.Usage.BillingUsage()); ok {
			event.Billing = map[string]string{"list_cost": amount, "currency": "USD"}
		}
	} else {
		event.Billing = modelRequestBilling(request.calculator, request.Model, result.Usage)
		if result.ProviderCost != nil {
			event.ProviderCost = result.ProviderCost
			event.Billing = map[string]string{"list_cost": strconv.FormatInt(result.ProviderCost.USDCents, 10), "currency": "USD", "source": "provider"}
		}
		event.PriceSnapshot = request.calculator.PriceSnapshot(request.Model)
	}
}

func (r *ModelRequest) TokenPrice() *billing.ModelPrice {
	if r.frozenPrice == nil {
		return nil
	}
	return r.frozenPrice.Clone()
}

func (u ModelRequestUsage) BillingUsage() billing.Usage {
	v := billing.Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, CacheReadTokens: u.CacheReadInputTokens, CacheWriteTokens: u.CacheCreationInputTokens}
	if u.CacheCreation != nil {
		v.CacheCreation = &billing.CacheUsage{FiveMinutes: u.CacheCreation.Ephemeral5mInputTokens, OneHour: u.CacheCreation.Ephemeral1hInputTokens}
	}
	return v
}

func modelRequestBilling(calculator *billing.Calculator, model string, usage ModelRequestUsage) map[string]string {
	if usage.InputTokens == nil || usage.OutputTokens == nil {
		return nil
	}
	counters := usage.BillingUsage().Tokens()
	amount, priced := calculator.BudgetRequestAmount(model, counters)
	if !priced {
		return nil
	}
	return map[string]string{"list_cost": amount, "currency": "USD"}
}

func harnessAssistantMessage(result ModelRequestResult) harness.AssistantMessage {
	if len(result.harnessAssistantBlocks) > 0 {
		return harness.NewAssistantMessage(result.harnessAssistantBlocks)
	}
	separator := "\n"
	if len(result.ToolUses) > 0 {
		separator = ""
	}
	text := harnessReplyText(result.Messages, separator)
	total := len(result.harnessReasoning) + len(result.ToolUses)
	if text != "" {
		total++
	}
	if total == 0 {
		return harness.AssistantMessage{}
	}
	blocks := make([]harness.AssistantBlock, 0, total)
	for _, block := range result.harnessReasoning {
		blocks = append(blocks, harness.ReasoningAssistantBlock(block))
	}
	if text != "" {
		blocks = append(blocks, harness.TextAssistantBlock(text))
	}
	for _, call := range result.ToolUses {
		blocks = append(blocks, harness.ToolCallAssistantBlock(harness.ToolCall{
			ID: harness.ToolCallID(call.ID), Name: call.Name, Arguments: string(call.Input),
		}))
	}
	return harness.NewAssistantMessage(blocks)
}

func HarnessModelWork(subagent bool) harness.ModelWork {
	work := harness.ModelWork{AutoExecuteTools: true}
	if !subagent {
		work.UserChoiceTool = sessioncontract.HarnessAskUserQuestion
	}
	return work
}

func harnessModelTransition(request *ModelRequest, result ModelRequestResult) (harness.Transition, error) {
	message := harnessAssistantMessage(result)
	transition := harness.Transition{Messages: []harness.Message{message}}
	calls := message.ToolCalls()
	hasChoice := slices.ContainsFunc(calls, func(call harness.ToolCall) bool {
		return call.Name == sessioncontract.HarnessAskUserQuestion
	})
	validCalls := len(calls) > 0 && !slices.ContainsFunc(calls, func(call harness.ToolCall) bool {
		return call.ID == "" || call.Name == ""
	})
	switch result.harnessNext {
	case HarnessModelDone:
		if len(calls) == 0 {
			if !message.HasContent() {
				return harness.Transition{}, nil
			}
			return transition, nil
		}
	case HarnessModelTool:
		if validCalls && !hasChoice {
			transition.Pending = harness.ToolWork{Calls: calls}
			return transition, nil
		}
	case HarnessModelUserChoice:
		if validCalls && request.toolThreadID == "" && hasChoice {
			transition.Pending = harness.UserChoiceWork{Calls: calls}
			return transition, nil
		}
	}
	return harness.Transition{}, fmt.Errorf("%w: model action does not match the completion", ErrProtocol)
}

func (s *Service) validateHarnessModelRequestBudget(ctx context.Context, claim db.HarnessTurnClaim, code db.CodeSession, calculator *billing.Calculator, model string, inStepCompaction bool) error {
	if !inStepCompaction &&
		claim.Session.UUID != "" &&
		claim.Session.UUID == code.SessionUUID &&
		claim.Session.WorkspaceUUID == code.WorkspaceUUID {
		return checkSessionModelBudget(claim.Session, calculator, model)
	}
	return s.validateModelRequestBudget(ctx, code, calculator, model)
}

func (s *Service) validateModelRequestBudget(ctx context.Context, code db.CodeSession, calculator *billing.Calculator, model string) error {
	session, found, err := s.db.GetSession(ctx, code.WorkspaceUUID, code.SessionExternalID)
	if err != nil {
		return err
	}
	if !found {
		return db.ErrNotFound
	}
	return checkSessionModelBudget(session, calculator, model)
}

func checkSessionModelBudget(session db.Session, calculator *billing.Calculator, model string) error {
	if session.BudgetReachedAt != nil {
		return db.ErrSessionBudgetReached
	}
	if len(session.Budget) > 0 && !calculator.HasModel(model) {
		return ErrModelPriceUnavailable
	}
	return nil
}

func (u ModelRequestUsage) eventUsage() *harness.SummaryUsage {
	if u.InputTokens == nil && u.OutputTokens == nil && u.CacheCreationInputTokens == nil && u.CacheReadInputTokens == nil {
		return nil
	}
	token := func(p *int64) int64 {
		if p == nil {
			return 0
		}
		return *p
	}
	usage := harness.SummaryUsage{Input: token(u.InputTokens), Output: token(u.OutputTokens), CacheRead: token(u.CacheReadInputTokens), CacheWrite: token(u.CacheCreationInputTokens)}
	usage.Total = usage.Input + usage.Output + usage.CacheRead + usage.CacheWrite
	return &usage
}
