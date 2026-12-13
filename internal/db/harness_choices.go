package db

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/tracecontext"
	"github.com/superduck-ai/yourbatis"
)

type harnessBlockingTool struct {
	tool  HarnessTool
	event SessionEvent
}

func parkHarnessChoiceTx(ctx context.Context, executor yourbatis.Executor, session Session, codeSession CodeSession, lease HarnessTurnLease, row harnessTurnRow, tools []HarnessTool, events []SessionEvent) ([]SessionEvent, error) {
	if len(tools) == 0 {
		return nil, ErrInvalidState
	}
	var childThreadID string
	if row.isChild() {
		threadRow, err := NewSessionThreadMapper(executor).FindByUUID(ctx, session.OrganizationUUID, session.WorkspaceUUID, session.UUID, row.ThreadUUID)
		if err != nil {
			return nil, mapNoRows(err)
		}
		childThreadID = threadRow.ExternalID
	}
	blocking, err := matchBlockingTools(codeSession.ExternalID, childThreadID, tools, events)
	if err != nil {
		return nil, err
	}
	if err := saveHarnessQuestions(ctx, executor, session, lease, blocking); err != nil {
		return nil, err
	}
	if err := checkpointHarnessTool(ctx, NewCloudHarnessMapper(executor), lease, tools[0], HarnessWaitingChoice); err != nil {
		return nil, err
	}
	if err := setHarnessChoiceMetadata(ctx, executor, session, childThreadID, blocking); err != nil {
		return nil, err
	}
	eventIDs := make([]string, 0, len(blocking))
	for _, entry := range blocking {
		eventIDs = append(eventIDs, entry.event.ExternalID)
	}
	first := blocking[0].event
	if childThreadID != "" {
		payload, err := json.Marshal(sessionStatusPayload{
			SessionThreadID: childThreadID,
			StopReason:      &sessionStopReason{Type: "requires_action", EventIDs: eventIDs},
		})
		if err != nil {
			return nil, err
		}
		batch, err := insertSessionHistoryTx(ctx, executor, session, []SessionEvent{{
			UUID: uuid.NewString(), ExternalID: derivedStatusEventID(first.ExternalID, "session.thread_status_idle"),
			EventType: "session.thread_status_idle", StatusThreadID: childThreadID, Payload: payload,
			CreatedAt: first.CreatedAt, ProcessedAt: first.CreatedAt,
		}})
		return batch.Events, err
	}
	payload, err := json.Marshal(sessionStatusPayload{StopReason: &sessionStopReason{Type: "requires_action", EventIDs: eventIDs}})
	if err != nil {
		return nil, err
	}
	batch, err := insertSessionHistoryTx(ctx, executor, session, []SessionEvent{{
		UUID: uuid.NewString(), ExternalID: derivedStatusEventID(first.ExternalID, "session.status_idle"),
		EventType: "session.status_idle", Payload: payload, CreatedAt: first.CreatedAt, ProcessedAt: first.CreatedAt,
	}})
	return batch.Events, err
}

func matchBlockingTools(codeSessionID, childThreadID string, tools []HarnessTool, events []SessionEvent) ([]harnessBlockingTool, error) {
	if codeSessionID == "" {
		return nil, ErrInvalidState
	}
	used := make([]bool, len(events))
	var blocking []harnessBlockingTool
	for _, tool := range tools {
		if tool.Name != sessioncontract.HarnessAskUserQuestion && !tool.ApprovalRequired {
			continue
		}
		if tool.CallID == "" {
			return nil, ErrInvalidState
		}
		eventType := "agent.tool_use"
		if tool.Name == sessioncontract.HarnessAskUserQuestion {
			eventType = "agent.custom_tool_use"
		} else if sessioncontract.IsMCPToolName(tool.Name) {
			eventType = "agent.mcp_tool_use"
		}
		expectedID := maevents.ToolUseEventID(codeSessionID, tool.CallID, childThreadID)
		index := -1
		if childThreadID != "" {
			primaryID := maevents.DerivedPrimarySessionEventID(codeSessionID, expectedID, eventType)
			index = findBlockingEvent(events, used, eventType, primaryID)
		}
		if index < 0 {
			index = findBlockingEvent(events, used, eventType, expectedID)
		}
		if index < 0 {
			return nil, ErrInvalidState
		}
		used[index] = true
		blocking = append(blocking, harnessBlockingTool{tool: tool, event: events[index]})
	}
	if len(blocking) == 0 {
		return nil, ErrInvalidState
	}
	return blocking, nil
}

func findBlockingEvent(events []SessionEvent, used []bool, eventType, expectedID string) int {
	for index, event := range events {
		if !used[index] && event.EventType == eventType && event.ExternalID == expectedID {
			return index
		}
	}
	return -1
}

func saveHarnessQuestions(ctx context.Context, executor yourbatis.Executor, session Session, lease HarnessTurnLease, blocking []harnessBlockingTool) error {
	var choices []harness.UserChoice
	for _, entry := range blocking {
		if entry.tool.Name != sessioncontract.HarnessAskUserQuestion {
			continue
		}
		questionnaire, err := sessioncontract.ParseHarnessChoiceQuestionnaire(entry.tool.Arguments)
		if err != nil {
			return err
		}
		questions := make([]harness.UserChoiceQuestion, 0, len(questionnaire.Questions))
		for _, question := range questionnaire.Questions {
			options := make([]string, 0, len(question.Options))
			for _, option := range question.Options {
				options = append(options, option.Label)
			}
			questions = append(questions, harness.UserChoiceQuestion{
				ID:          question.ID,
				Header:      question.Header,
				Question:    question.Question,
				Options:     options,
				MultiSelect: question.IsMultiSelect(),
			})
		}
		choices = append(choices, harness.UserChoice{
			ID:          harness.ChoiceID(entry.event.ExternalID),
			Prompt:      questions[0].Question,
			Choices:     questions[0].Options,
			ResponseURL: "/v1/sessions/" + session.ExternalID + "/events",
			Questions:   questions,
		})
	}
	if len(choices) == 0 {
		return nil
	}
	key := harnessRootKey(lease.Ref)
	state, err := lockHarnessThreadState(ctx, executor, key)
	if err != nil {
		return err
	}
	if len(state.Choices) != 0 {
		return ErrInvalidState
	}
	state.Choices = choices
	return saveHarnessState(ctx, NewHarnessStateMapper(executor), key, state)
}

func setHarnessChoiceMetadata(ctx context.Context, executor yourbatis.Executor, session Session, childThreadID string, blocking []harnessBlockingTool) error {
	workers := NewCodeSessionMapper(executor)
	worker, found, err := workers.LockLatestInputState(ctx, session.WorkspaceUUID, session.UUID)
	if err != nil {
		return err
	}
	if !found || worker.Status != "active" {
		return ErrInvalidState
	}
	type request struct {
		PublicEventID   string `json:"public_event_id"`
		RequestID       string `json:"request_id"`
		ToolUseID       string `json:"provider_tool_use_id"`
		SessionThreadID string `json:"session_thread_id,omitempty"`
	}
	entries := make(map[string]request, len(blocking))
	for _, entry := range blocking {
		entries[maevents.ToolPermissionRequestMetadataKey+":"+entry.event.ExternalID] = request{
			PublicEventID: entry.event.ExternalID, RequestID: entry.event.UUID, ToolUseID: entry.tool.CallID, SessionThreadID: childThreadID,
		}
	}
	patch, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	metadata, err := mergeCodeSessionWorkerExternalMetadata(worker.WorkerExternalMetadata, patch)
	if err != nil {
		return err
	}
	_, err = workers.UpdateWorkerToolMetadata(ctx, session.WorkspaceUUID, worker.ExternalID, metadata, false)
	return err
}

func acceptHarnessChoiceTx(ctx context.Context, executor yourbatis.Executor, session Session, primary SessionThread, worker *codeSessionInputStateRow, event SessionEvent) ([]SessionEvent, error) {
	if event.ToolUseID == nil {
		return nil, ErrSessionToolUseNotPending
	}
	requestedThreadID := ""
	if event.ThreadExternalID != nil {
		requestedThreadID = *event.ThreadExternalID
	}
	providerCallID, targetThreadID, err := maevents.PendingToolTarget(worker.WorkerExternalMetadata, worker.ExternalID, primary.ExternalID, requestedThreadID, *event.ToolUseID)
	if err != nil {
		return nil, err
	}
	if providerCallID == "" {
		return nil, ErrSessionToolUseNotPending
	}
	ref := harnessTurnRef(session, "")
	targetThread := primary
	isChild := targetThreadID != primary.ExternalID
	if isChild {
		threadRow, err := NewSessionThreadMapper(executor).FindByExternalID(ctx, session.WorkspaceUUID, session.ExternalID, targetThreadID)
		if err != nil {
			return nil, mapNoRows(err)
		}
		targetThread = threadRow.thread()
		ref.ThreadUUID = targetThread.UUID
	}
	mapper := NewCloudHarnessMapper(executor)
	row, found, err := mapper.LockWaitingChoice(ctx, ref)
	if err != nil {
		return nil, err
	}
	if !found || row.ToolUUID == nil {
		return nil, ErrSessionToolUseNotPending
	}
	ref = row.reference(ref)
	batch, err := mapper.ListToolBatch(ctx, ref, *row.ToolUUID)
	if err != nil {
		return nil, err
	}
	index := slices.IndexFunc(batch, func(item harnessToolRow) bool { return item.CallID == providerCallID })
	if index < 0 {
		return nil, ErrSessionToolUseNotPending
	}
	if event.EventType == "user.tool_confirmation" {
		if err := applyHarnessConfirmation(ctx, mapper, ref, &batch[index], &event); err != nil {
			return nil, err
		}
	} else if err := finishHarnessQuestion(ctx, executor, mapper, ref, &batch[index], event); err != nil {
		return nil, err
	}
	if isChild {
		event.TargetThreadUUID = targetThread.UUID
	}
	choiceEvents, err := harnessChoiceEventCopies(event, primary, targetThread)
	if err != nil {
		return nil, err
	}
	stillWaiting := slices.ContainsFunc(batch, func(item harnessToolRow) bool { return item.awaitsUserAction() })
	metadata, err := maevents.SettlePendingToolRequest(worker.WorkerExternalMetadata, worker.ExternalID, primary.ExternalID, targetThreadID, *event.ToolUseID)
	if err != nil {
		return nil, err
	}
	remainingPending, err := maevents.PendingToolEventIDs(metadata, primary.ExternalID, "")
	if err != nil {
		return nil, err
	}
	if _, err := NewCodeSessionMapper(executor).UpdateWorkerToolMetadata(ctx, session.WorkspaceUUID, worker.ExternalID, metadata, !stillWaiting && len(remainingPending) == 0); err != nil {
		return nil, err
	}
	worker.WorkerExternalMetadata = metadata
	if stillWaiting {
		return choiceEvents, nil
	}
	if err := resumeResolvedHarnessChoiceTx(ctx, executor, mapper, ref, row, batch, event.UUID); err != nil {
		return nil, err
	}
	running := event
	running.UUID = uuid.NewString()
	running.Payload = nil
	if isChild {
		running.EventType = "session.thread_status_running"
		running.StatusThreadID = targetThreadID
		running.ThreadExternalID = nil
		running.ExternalID = derivedStatusEventID(event.ExternalID, running.EventType)
	} else {
		running.EventType = "session.status_running"
		running.ExternalID = derivedStatusEventID(event.ExternalID, running.EventType)
	}
	status, err := sessionStatusEventsTx(ctx, executor, session, primary, worker, running)
	return append(choiceEvents, status...), err
}

func resumeResolvedHarnessChoiceTx(ctx context.Context, executor yourbatis.Executor, mapper CloudHarnessMapper, ref HarnessTurnRef, row harnessTurnRow, batch []harnessToolRow, eventUUID string) error {
	if _, err := mapper.StageBatchToolExecutions(ctx, ref, batch[0].UUID); err != nil {
		return err
	}
	for index := range batch {
		if batch[index].Result == nil && batch[index].Pool != "" && batch[index].DispatchState == HarnessToolDispatchPendingApproval && batch[index].Decision != "deny" {
			batch[index].DispatchState = HarnessToolDispatchStaged
		}
	}
	if _, err := promoteToolBatchFrontierTx(ctx, mapper, ref, batch, HarnessMaxParallelToolCalls); err != nil {
		return err
	}
	nextTaskUUID, nextToolUUID, nextKind, _ := nextBatchTask(batch, batch[len(batch)-1].UUID)
	if nextKind == HarnessModelTask && row.CompactAfterTools && row.canAutoCompact() {
		if err := appendToolBatchResultsTx(ctx, executor, row.historyKey(ref), row.UUID, batch); err != nil {
			return err
		}
		if err := requireHarnessLease(mapper.ResumeWaitingCompaction(ctx, harnessResumeWaitingParams{
			Ref: ref, FromState: HarnessWaitingChoice, ResumeKind: HarnessChoiceResponse, TaskUUID: eventUUID, InputUUID: eventUUID,
		})); err != nil {
			return err
		}
		return requireHarnessLease(mapper.UpdateTurnTraceSegment(ctx, ref, tracecontext.NewSpanID(), time.Now().UTC().UnixMilli()))
	}
	if nextKind == HarnessModelTask {
		nextTaskUUID = eventUUID
	}
	if err := requireHarnessLease(mapper.ResumeWaitingTools(ctx, harnessResumeWaitingParams{
		Ref: ref, FromState: HarnessWaitingChoice, ResumeKind: HarnessChoiceResponse,
		TaskUUID: nextTaskUUID, ToolUUID: nextToolUUID, Kind: nextKind, InputUUID: eventUUID,
	})); err != nil {
		return err
	}
	return requireHarnessLease(mapper.UpdateTurnTraceSegment(ctx, ref, tracecontext.NewSpanID(), time.Now().UTC().UnixMilli()))
}

func harnessChoiceEventCopies(event SessionEvent, primary, target SessionThread) ([]SessionEvent, error) {
	if target.ExternalID == primary.ExternalID {
		return []SessionEvent{event}, nil
	}
	destination, label := target, "thread"
	if event.ThreadExternalID != nil && *event.ThreadExternalID == target.ExternalID {
		destination, label = primary, "primary"
	}
	mirror, err := harnessChoiceEventCopy(event, destination, label)
	if err != nil {
		return nil, err
	}
	return []SessionEvent{event, mirror}, nil
}

func harnessChoiceEventCopy(event SessionEvent, destination SessionThread, label string) (SessionEvent, error) {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return SessionEvent{}, err
	}
	mirror := event
	mirror.CrossPostedCopy = true
	mirror.TargetThreadUUID = ""
	mirror.UUID = uuid.NewString()
	mirror.ExternalID = derivedStatusEventID(event.ExternalID, label)
	mirror.ThreadExternalID = &destination.ExternalID
	mirror.ThreadUUID = &destination.UUID
	rawID, err := json.Marshal(mirror.ExternalID)
	if err != nil {
		return SessionEvent{}, err
	}
	payload["id"] = rawID
	if _, hasThread := payload["session_thread_id"]; hasThread {
		rawThread, err := json.Marshal(destination.ExternalID)
		if err != nil {
			return SessionEvent{}, err
		}
		payload["session_thread_id"] = rawThread
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return SessionEvent{}, err
	}
	mirror.Payload = raw
	return mirror, nil
}

func applyHarnessConfirmation(ctx context.Context, mapper CloudHarnessMapper, ref HarnessTurnRef, tool *harnessToolRow, event *SessionEvent) error {
	if tool.Name == sessioncontract.HarnessAskUserQuestion || !tool.ApprovalRequired || tool.Decision != "" || tool.Result != nil {
		return ErrSessionToolUseNotPending
	}
	var confirmation struct {
		Result      string `json:"result"`
		DenyMessage string `json:"deny_message"`
	}
	if json.Unmarshal(event.Payload, &confirmation) != nil || (confirmation.Result != "allow" && confirmation.Result != "deny") {
		return ErrSessionInputConflict
	}
	if confirmation.Result != "deny" {
		confirmation.DenyMessage = ""
	}
	if err := requireHarnessLease(mapper.DecideTool(ctx, harnessToolDecisionParams{
		Ref: ref, ToolUUID: tool.UUID, Decision: confirmation.Result, DenyMessage: confirmation.DenyMessage,
	})); err != nil {
		return err
	}
	tool.Decision = confirmation.Result
	tool.DenyMessage = confirmation.DenyMessage
	event.ProcessedAt = event.CreatedAt
	return nil
}

func clearHarnessChoice(ctx context.Context, executor yourbatis.Executor, ref HarnessTurnRef, choiceID string) error {
	key := harnessRootKey(ref)
	state, err := lockHarnessThreadState(ctx, executor, key)
	if err != nil {
		return err
	}
	index := slices.IndexFunc(state.Choices, func(choice harness.UserChoice) bool { return string(choice.ID) == choiceID })
	if index < 0 {
		return ErrSessionToolUseNotPending
	}
	state.Choices = slices.Delete(state.Choices, index, index+1)
	return saveHarnessState(ctx, NewHarnessStateMapper(executor), key, state)
}

func finishHarnessQuestion(ctx context.Context, executor yourbatis.Executor, mapper CloudHarnessMapper, ref HarnessTurnRef, tool *harnessToolRow, event SessionEvent) error {
	answer, err := sessioncontract.ParseHarnessChoiceResponse(event.Payload)
	if err != nil {
		return err
	}
	if tool.Name != sessioncontract.HarnessAskUserQuestion || tool.Result != nil {
		return ErrSessionToolUseNotPending
	}
	questionnaire, err := sessioncontract.ParseHarnessChoiceQuestionnaire(tool.Arguments)
	if err != nil {
		return err
	}
	if !questionnaire.Accepts(answer) {
		return ErrSessionInputConflict
	}
	if err := clearHarnessChoice(ctx, executor, ref, answer.ID); err != nil {
		return err
	}
	if err := requireHarnessLease(mapper.FinishTool(ctx, harnessToolResultParams{
		Ref: ref, ToolUUID: tool.UUID, Text: answer.Text, Failed: answer.Failed,
	})); err != nil {
		return err
	}
	tool.Result = &answer.Text
	tool.Failed = answer.Failed
	return nil
}
