package db

import (
	"context"
	"math/big"
	"time"

	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/yourbatis"
)

func canBatchSimpleSessionEvent(session Session, primary SessionThread, event SessionEvent) bool {
	if session.BudgetReachedAt != nil || primary.UUID == "" || primary.WorkspaceUUID != session.WorkspaceUUID || primary.SessionUUID != session.UUID {
		return false
	}
	if event.ProcessedAt.IsZero() || event.PayloadBlobUUID != nil || event.ToolUseID != nil || event.threadStatusMirror {
		return false
	}
	if event.ThreadExternalID != nil && *event.ThreadExternalID != primary.ExternalID {
		return false
	}
	if eventNeedsExistingCheck(event.EventType) || event.EventType == "span.model_request_start" || event.EventType == "session.usage" || event.EventType == "session.deleted" {
		return false
	}
	cat := maevents.CategoryFor(event.EventType)
	if cat == maevents.CategorySessionStatus || cat == maevents.CategoryThreadStatus {
		return false
	}
	if maevents.IsPublicWorkerInputEvent(event.EventType) {
		return false
	}
	if session.ExecutionRuntime != sessioncontract.CloudHarnessRuntime && (event.EventType == "agent.message" || event.EventType == "agent.thinking") && len(event.Payload) > 0 {
		if containsEchoSource(event.Payload) {
			return false
		}
	}
	return true
}

func containsEchoSource(payload []byte) bool {
	return len(payload) > 0 && (bytesContains(payload, []byte(`"_echo_source"`)) || bytesContains(payload, []byte(`"_echo_key"`)))
}

func bytesContains(haystack, needle []byte) bool {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return false
	}
	for i := 0; i <= len(haystack)-len(needle); i++ {
		match := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func buildBatchEventWriteParams(session Session, primary SessionThread, events []SessionEvent) sessionEventBatchWriteParams {
	params := sessionEventBatchWriteParams{
		OrganizationUUID:  session.OrganizationUUID,
		WorkspaceUUID:     session.WorkspaceUUID,
		SessionUUID:       session.UUID,
		SessionExternalID: session.ExternalID,
		ThreadUUID:        primary.UUID,
		ThreadExternalID:  primary.ExternalID,
		UUIDs:             make([]string, len(events)),
		ExternalIDs:       make([]string, len(events)),
		EventTypes:        make([]string, len(events)),
		Payloads:          make([]string, len(events)),
		ToolUseIDs:        make([]*string, len(events)),
		ProcessedAts:      make([]*time.Time, len(events)),
		CreatedAts:        make([]time.Time, len(events)),
		AssignThreadSeqs:  make([]bool, len(events)),
	}
	for i, event := range events {
		params.UUIDs[i] = event.UUID
		params.ExternalIDs[i] = event.ExternalID
		params.EventTypes[i] = event.EventType
		params.Payloads[i] = string(agentJSONArg(event.Payload))
		params.ToolUseIDs[i] = event.ToolUseID
		if !event.ProcessedAt.IsZero() {
			processedAt := event.ProcessedAt
			params.ProcessedAts[i] = &processedAt
		}
		params.CreatedAts[i] = event.CreatedAt
		params.AssignThreadSeqs[i] = !event.skipThreadSeq && !event.ProcessedAt.IsZero() && maevents.IsPublicSessionHistoryEvent(event.EventType)
	}
	return params
}

func tryInsertSimpleEventBatchTx(ctx context.Context, executor yourbatis.Executor, session *Session, primary SessionThread, events []SessionEvent, usdPerHour *big.Rat) (sessionEventBatchResult, bool, error) {
	if len(events) < 2 {
		return sessionEventBatchResult{}, false, nil
	}
	for _, event := range events {
		if !canBatchSimpleSessionEvent(*session, primary, event) {
			return sessionEventBatchResult{}, false, nil
		}
	}
	result, err := insertSimpleEventBatchTx(ctx, executor, session, primary, events, usdPerHour)
	return result, err == nil, err
}

func insertSimpleEventBatchTx(ctx context.Context, executor yourbatis.Executor, session *Session, owner SessionThread, events []SessionEvent, usdPerHour *big.Rat) (sessionEventBatchResult, error) {
	prepared := make([]SessionEvent, len(events))
	byExternalID := make(map[string]SessionEvent, len(events))
	for i, event := range events {
		event.OrganizationUUID, event.WorkspaceUUID = session.OrganizationUUID, session.WorkspaceUUID
		event.SessionUUID, event.SessionExternalID = session.UUID, session.ExternalID
		event.ThreadUUID = &owner.UUID
		event.ThreadExternalID = &owner.ExternalID
		prepared[i] = event
		byExternalID[event.ExternalID] = event
	}
	rows, err := NewSessionEventMapper(executor).InsertBatchIfAbsent(ctx, buildBatchEventWriteParams(*session, owner, prepared))
	if err != nil {
		return sessionEventBatchResult{}, err
	}
	result := sessionEventBatchResult{Events: make([]SessionEvent, 0, len(rows))}
	for _, row := range rows {
		source := byExternalID[row.ExternalID]
		terminated, err := applySessionEventWriteTx(ctx, executor, session, owner, source, usdPerHour)
		if err != nil {
			return sessionEventBatchResult{}, err
		}
		written := row.event()
		written.CrossPostedCopy = source.CrossPostedCopy
		written.TargetThreadUUID = source.TargetThreadUUID
		result.Events = append(result.Events, written)
		result.SessionTerminated = result.SessionTerminated || terminated
	}
	result.SessionTerminated = result.SessionTerminated && session.Status == "terminated"
	return result, nil
}

func canBatchIdleSettlement(session Session, primary SessionThread, batch []SessionEvent) bool {
	if session.BudgetReachedAt != nil || session.Status == "idle" || session.Status == "terminated" || primary.Status == "idle" {
		return false
	}
	if primary.UUID == "" || primary.WorkspaceUUID != session.WorkspaceUUID || primary.SessionUUID != session.UUID {
		return false
	}
	if len(batch) != 3 {
		return false
	}
	if batch[0].EventType != "session.thread_status_idle" || batch[1].EventType != "session.usage" || batch[2].EventType != "session.status_idle" {
		return false
	}
	if batch[0].threadStatusMirror || batch[2].threadStatusMirror {
		return false
	}
	if batch[0].StatusThreadID != "" && batch[0].StatusThreadID != primary.ExternalID {
		return false
	}
	for _, ev := range batch {
		if ev.ProcessedAt.IsZero() || ev.PayloadBlobUUID != nil || ev.ToolUseID != nil {
			return false
		}
		if ev.ThreadExternalID != nil && *ev.ThreadExternalID != primary.ExternalID {
			return false
		}
	}
	return true
}

func tryInsertIdleSettlementBatchTx(ctx context.Context, executor yourbatis.Executor, session *Session, primary *SessionThread, checks *eventThreadChecks, batch []SessionEvent, usdPerHour *big.Rat) ([]SessionEvent, bool, error) {
	if !canBatchIdleSettlement(*session, *primary, batch) {
		return nil, false, nil
	}
	activeOther, err := NewSessionThreadMapper(executor).HasOtherActiveThread(ctx, session.WorkspaceUUID, session.UUID, primary.UUID)
	if err != nil || activeOther {
		return nil, false, err
	}
	if err := closeSessionRunningInterval(ctx, executor, session, batch[1].ProcessedAt, usdPerHour); err != nil {
		return nil, false, err
	}
	usage, err := usageListCostWithRuntime(ctx, executor, *session)
	if err != nil {
		return nil, false, err
	}
	usagePayload, err := sessionUsagePayload(batch[1], usage, session.Budget)
	if err != nil {
		return nil, false, err
	}
	prepared := []SessionEvent{batch[0], batch[1], batch[2]}
	prepared[1].Payload = usagePayload
	for i := range prepared {
		prepared[i].OrganizationUUID, prepared[i].WorkspaceUUID = session.OrganizationUUID, session.WorkspaceUUID
		prepared[i].SessionUUID, prepared[i].SessionExternalID = session.UUID, session.ExternalID
		prepared[i].ThreadUUID = &primary.UUID
		prepared[i].ThreadExternalID = &primary.ExternalID
	}
	params := buildBatchEventWriteParams(*session, *primary, prepared)
	rows, err := NewSessionEventMapper(executor).InsertBatchIfAbsent(ctx, params)
	if err != nil {
		return nil, false, err
	}
	if err := NewSessionThreadMapper(executor).SettleIdleState(ctx, session.WorkspaceUUID, session.ExternalID, primary.ExternalID, usage); err != nil {
		return nil, false, err
	}
	session.Usage = usage
	session.Status = "idle"
	primary.Status = "idle"
	*checks = eventThreadChecks{}
	out := make([]SessionEvent, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.event())
	}
	return out, true, nil
}

func canBatchRunningStart(session Session, primary SessionThread, batch []SessionEvent) bool {
	if session.BudgetReachedAt != nil || session.Status == "running" || session.Status == "terminated" || primary.Status != "idle" {
		return false
	}
	if primary.UUID == "" || primary.WorkspaceUUID != session.WorkspaceUUID || primary.SessionUUID != session.UUID {
		return false
	}
	if len(batch) != 3 {
		return false
	}
	if batch[0].EventType != "session.status_running" || batch[1].EventType != "session.thread_status_running" || batch[2].EventType != "user.message" {
		return false
	}
	if batch[0].threadStatusMirror || batch[1].threadStatusMirror {
		return false
	}
	if batch[1].StatusThreadID != "" && batch[1].StatusThreadID != primary.ExternalID {
		return false
	}
	for _, ev := range batch {
		if ev.PayloadBlobUUID != nil || ev.UsageIncrement != nil {
			return false
		}
		if ev.ThreadExternalID != nil && *ev.ThreadExternalID != primary.ExternalID {
			return false
		}
	}
	return true
}

func tryInsertRunningStartBatchTx(
	ctx context.Context,
	executor yourbatis.Executor,
	session *Session,
	primary *SessionThread,
	batch []SessionEvent,
) ([]SessionEvent, bool, error) {
	if !canBatchRunningStart(*session, *primary, batch) {
		return nil, false, nil
	}
	prepared := []SessionEvent{batch[0], batch[1], batch[2]}
	for i := range prepared {
		prepared[i].OrganizationUUID, prepared[i].WorkspaceUUID = session.OrganizationUUID, session.WorkspaceUUID
		prepared[i].SessionUUID, prepared[i].SessionExternalID = session.UUID, session.ExternalID
		prepared[i].ThreadUUID = &primary.UUID
		prepared[i].ThreadExternalID = &primary.ExternalID
	}
	rows, err := NewSessionEventMapper(executor).InsertBatchIfAbsent(ctx, buildBatchEventWriteParams(*session, *primary, prepared))
	if err != nil {
		return nil, false, err
	}
	if len(rows) != len(prepared) {
		return nil, false, ErrInvalidState
	}
	if _, err := NewSessionMapper(executor).SetStatus(ctx, session.WorkspaceUUID, session.ExternalID, "running"); err != nil {
		return nil, false, err
	}
	if _, err := NewSessionThreadMapper(executor).SetStatus(ctx, session.WorkspaceUUID, session.ExternalID, primary.ExternalID, "running"); err != nil {
		return nil, false, err
	}
	session.Status = "running"
	primary.Status = "running"
	out := make([]SessionEvent, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.event())
	}
	return out, true, nil
}
