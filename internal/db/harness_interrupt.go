package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/yourbatis"
	"math/big"
)

const (
	HarnessControlActionCancel = "cancel"
	HarnessControlActionReplay = "replay"

	HarnessControlReasonUserInterrupt     = "user_interrupt"
	HarnessControlReasonSessionTerminated = "session_terminated"
	HarnessControlReasonThreadArchived    = "thread_archived"
	HarnessControlReasonBudgetReached     = "budget_reached"

	harnessInterruptedToolPublicText = "Tool execution was interrupted before completion. Please retry."
)

type HarnessInterruptedTurnSpan struct {
	OrganizationUUID      string
	WorkspaceUUID         string
	SessionExternalID     string
	CodeSessionExternalID string
	ThreadExternalID      string
	IsChild               bool
	AgentExternalID       string
	AgentVersion          int
	AgentName             string
	TurnNumber            int
	TraceAnchor           HarnessTraceAnchor
	EndedAt               time.Time
}

type HarnessInterruptedBlock struct {
	Index int    `json:"index"`
	Type  string `json:"type"`
	Text  string `json:"text,omitempty"`
}

type HarnessInterruptedPreview struct {
	TurnUUID    string                    `json:"turn_uuid,omitempty"`
	ThreadUUID  string                    `json:"thread_uuid,omitempty"`
	WorkerEpoch int64                     `json:"worker_epoch,omitempty"`
	Text        string                    `json:"text,omitempty"`
	Blocks      []HarnessInterruptedBlock `json:"blocks,omitempty"`
}

type HarnessControlSignal struct {
	Action           string
	Reason           string
	SessionUUID      string
	ThreadUUID       string
	TurnUUID         string
	RootTurnUUID     string
	InterruptedTurns []HarnessInterruptedTurnSpan
}

func harnessInterruptEvent(session Session, event SessionEvent) bool {
	return session.ExecutionRuntime == sessioncontract.CloudHarnessRuntime && event.EventType == "user.interrupt"
}

func primaryHarnessInterruptEvent(session Session, primary SessionThread, event SessionEvent) bool {
	return harnessInterruptEvent(session, event) && (event.ThreadExternalID == nil || *event.ThreadExternalID == primary.ExternalID)
}

func primaryHarnessInterruptBeforeInputs(session Session, primary SessionThread, events []SessionEvent) bool {
	if session.ExecutionRuntime != sessioncontract.CloudHarnessRuntime || primary.Status == "terminated" {
		return false
	}
	for _, event := range events {
		if primaryHarnessInterruptEvent(session, primary, event) {
			return true
		}
		if !harnessInterruptEvent(session, event) {
			return false
		}
	}
	return false
}

func primaryHarnessInterruptPrecedesMessages(session Session, primary SessionThread, events []SessionEvent) bool {
	if session.ExecutionRuntime != sessioncontract.CloudHarnessRuntime || primary.Status == "terminated" {
		return false
	}
	seenInterrupt := false
	for _, event := range events {
		if primaryHarnessInterruptEvent(session, primary, event) {
			seenInterrupt = true
			continue
		}
		if event.EventType == "user.message" && !seenInterrupt {
			return false
		}
	}
	return seenInterrupt
}

func insertHarnessInterruptTx(ctx context.Context, executor yourbatis.Executor, session *Session, primary SessionThread, worker *codeSessionInputStateRow, event SessionEvent, usdPerHour *big.Rat) ([]SessionEvent, *HarnessControlSignal, error) {
	if primary.Status == "terminated" {
		return nil, nil, ErrSessionInterruptTargetInvalid
	}
	clamped := []SessionEvent{event}
	if err := clampHarnessSettledEventTimesTx(ctx, executor, *session, clamped); err != nil {
		return nil, nil, err
	}
	event = clamped[0]
	write, err := insertSessionEventTx(ctx, executor, session, primary, event, usdPerHour)
	if err != nil || !write.Inserted {
		return nil, nil, err
	}
	events := []SessionEvent{write.Event}
	if event.ThreadExternalID != nil && *event.ThreadExternalID != primary.ExternalID {
		stopped, signal, err := interruptHarnessChildByIDTx(ctx, executor, *session, primary, *event.ThreadExternalID, event.HarnessInterruptedText, event.ProcessedAt, usdPerHour)
		return append(events, stopped...), signal, err
	}
	childStopped, childSpans, hadActiveChildren, err := interruptAllHarnessChildrenTx(ctx, executor, *session, primary, event.ProcessedAt, usdPerHour)
	if err != nil {
		return nil, nil, err
	}
	events = append(events, childStopped...)
	row, found, err := NewCloudHarnessMapper(executor).LockCurrentTurn(ctx, harnessTurnRef(*session, ""))
	if err != nil {
		return events, nil, err
	}
	decision, err := reduceHarnessTurn(row.turnState(found), harness.TurnInterruptEvent{})
	if err != nil {
		return events, nil, err
	}
	if decision.Action == harness.TurnActionCancelQueued {
		stopped, err := cancelQueuedHarnessTurnTx(ctx, executor, *session, event.ProcessedAt, usdPerHour)
		var signal *HarnessControlSignal
		if hadActiveChildren || len(childSpans) > 0 {
			signal = &HarnessControlSignal{
				Action:           HarnessControlActionCancel,
				Reason:           HarnessControlReasonUserInterrupt,
				SessionUUID:      session.UUID,
				InterruptedTurns: childSpans,
			}
		}
		return orderHarnessInterruptEvents(write.Event, childStopped, stopped), signal, err
	}
	stopped, rootSpan, err := interruptPrimaryHarnessTurnTx(ctx, executor, *session, primary, worker, row, event.HarnessInterruptedText, event.ProcessedAt, usdPerHour)
	var interrupted []HarnessInterruptedTurnSpan
	if rootSpan != nil {
		interrupted = append(interrupted, *rootSpan)
	}
	interrupted = append(interrupted, childSpans...)
	signal := &HarnessControlSignal{
		Action:           HarnessControlActionCancel,
		Reason:           HarnessControlReasonUserInterrupt,
		SessionUUID:      session.UUID,
		RootTurnUUID:     row.UUID,
		InterruptedTurns: interrupted,
	}
	return orderHarnessInterruptEvents(write.Event, childStopped, stopped), signal, err
}

func orderHarnessInterruptEvents(interruptEvent SessionEvent, childStopped, stopped []SessionEvent) []SessionEvent {
	ordered := make([]SessionEvent, 0, 1+len(childStopped)+len(stopped))
	trailing := make([]SessionEvent, 0, len(stopped))
	for _, item := range stopped {
		if item.EventType == "user.message" {
			ordered = append(ordered, item)
			continue
		}
		trailing = append(trailing, item)
	}
	ordered = append(ordered, interruptEvent)
	ordered = append(ordered, childStopped...)
	ordered = append(ordered, trailing...)
	return ordered
}

func latestHarnessCodeSessionTx(ctx context.Context, executor yourbatis.Executor, session Session) (CodeSession, error) {
	record, err := NewCodeSessionMapper(executor).FindLatestBySessionExternalID(ctx, session.WorkspaceUUID, session.ExternalID)
	if errors.Is(err, sql.ErrNoRows) {
		return CodeSession{}, nil
	}
	if err != nil {
		return CodeSession{}, err
	}
	return record.session(), nil
}

func interruptHarnessChildByIDTx(ctx context.Context, executor yourbatis.Executor, session Session, primary SessionThread, threadExternalID string, preview *HarnessInterruptedPreview, at time.Time, usdPerHour *big.Rat) ([]SessionEvent, *HarnessControlSignal, error) {
	threadRow, err := NewSessionThreadMapper(executor).FindByExternalID(ctx, session.WorkspaceUUID, session.ExternalID, threadExternalID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	child := threadRow.thread()
	if child.ParentThreadUUID == nil || *child.ParentThreadUUID != primary.UUID {
		return nil, nil, nil
	}
	return interruptHarnessChildTx(ctx, executor, session, primary, child, preview, true, at, usdPerHour)
}

func interruptHarnessChildTx(ctx context.Context, executor yourbatis.Executor, session Session, primary, child SessionThread, preview *HarnessInterruptedPreview, wakeParent bool, at time.Time, usdPerHour *big.Rat) ([]SessionEvent, *HarnessControlSignal, error) {
	childScope := HarnessTurnRef{
		OrganizationUUID: session.OrganizationUUID,
		WorkspaceUUID:    session.WorkspaceUUID,
		SessionUUID:      session.UUID,
		ThreadUUID:       child.UUID,
	}
	mapper := NewCloudHarnessMapper(executor)
	row, found, err := mapper.LockCurrentTurn(ctx, childScope)
	if err != nil {
		return nil, nil, err
	}
	code, err := latestHarnessCodeSessionTx(ctx, executor, session)
	if err != nil {
		return nil, nil, err
	}
	decision, err := reduceHarnessTurn(row.turnState(found), harness.TurnInterruptEvent{WakeParent: wakeParent})
	if err != nil {
		return nil, nil, err
	}
	if decision.Action == harness.TurnActionInterruptActive {
		events, err := interruptActiveChildTurnTx(ctx, executor, mapper, session, primary, code, child, row, preview, decision, at, usdPerHour)
		var interrupted []HarnessInterruptedTurnSpan
		if span := interruptedTurnSpan(session, code, &child, row, at); span != nil {
			interrupted = append(interrupted, *span)
		}
		signal := &HarnessControlSignal{
			Action:           HarnessControlActionCancel,
			Reason:           HarnessControlReasonUserInterrupt,
			SessionUUID:      session.UUID,
			ThreadUUID:       child.UUID,
			TurnUUID:         row.UUID,
			InterruptedTurns: interrupted,
		}
		return events, signal, err
	}
	turns := NewHarnessTurnMapper(executor)
	turnUUID, pending, err := turns.FindFirstPending(ctx, childScope)
	if err != nil || !pending {
		return nil, nil, err
	}
	childScope.UUID = turnUUID
	queued, found, err := turns.Find(ctx, childScope)
	if err != nil || !found {
		return nil, nil, err
	}
	events, err := interruptQueuedChildTurnTx(ctx, executor, mapper, turns, session, primary, code, child, queued, wakeParent, at, usdPerHour)
	return events, nil, err
}

func interruptAllHarnessChildrenTx(ctx context.Context, executor yourbatis.Executor, session Session, primary SessionThread, at time.Time, usdPerHour *big.Rat) ([]SessionEvent, []HarnessInterruptedTurnSpan, bool, error) {
	mapper := NewCloudHarnessMapper(executor)
	turns := NewHarnessTurnMapper(executor)
	activeChildren, err := mapper.ListActiveChildTurns(ctx, session.UUID)
	if err != nil {
		return nil, nil, false, err
	}
	queuedChildren, err := turns.ListQueuedChildren(ctx, session.UUID)
	if err != nil {
		return nil, nil, false, err
	}
	if len(activeChildren) == 0 && len(queuedChildren) == 0 {
		return nil, nil, false, nil
	}
	code, err := latestHarnessCodeSessionTx(ctx, executor, session)
	if err != nil {
		return nil, nil, false, err
	}
	threads := NewSessionThreadMapper(executor)
	var events []SessionEvent
	var spans []HarnessInterruptedTurnSpan
	for _, row := range activeChildren {
		threadRow, err := threads.FindByUUID(ctx, session.OrganizationUUID, session.WorkspaceUUID, session.UUID, row.ThreadUUID)
		if err != nil {
			return nil, nil, false, mapNoRows(err)
		}
		child := threadRow.thread()
		decision, err := reduceHarnessTurn(row.turnState(true), harness.TurnInterruptEvent{WakeParent: false})
		if err != nil {
			return nil, nil, false, err
		}
		stopped, err := interruptActiveChildTurnTx(ctx, executor, mapper, session, primary, code, child, row, nil, decision, at, usdPerHour)
		if err != nil {
			return nil, nil, false, err
		}
		events = append(events, stopped...)
		if span := interruptedTurnSpan(session, code, &child, row, at); span != nil {
			spans = append(spans, *span)
		}
	}
	for _, queued := range queuedChildren {
		threadRow, err := threads.FindByUUID(ctx, session.OrganizationUUID, session.WorkspaceUUID, session.UUID, queued.ThreadUUID)
		if err != nil {
			return nil, nil, false, mapNoRows(err)
		}
		stopped, err := interruptQueuedChildTurnTx(ctx, executor, mapper, turns, session, primary, code, threadRow.thread(), queued, false, at, usdPerHour)
		if err != nil {
			return nil, nil, false, err
		}
		events = append(events, stopped...)
	}
	return events, spans, len(activeChildren) > 0, nil
}

func interruptActiveChildTurnTx(ctx context.Context, executor yourbatis.Executor, mapper CloudHarnessMapper, session Session, primary SessionThread, code CodeSession, child SessionThread, row harnessTurnRow, preview *HarnessInterruptedPreview, decision harness.TurnDecision, at time.Time, usdPerHour *big.Rat) ([]SessionEvent, error) {
	if row.ParentTurnUUID == nil || row.DelegationToolUUID == nil {
		return nil, ErrInvalidState
	}
	ref := row.reference(HarnessTurnRef{
		OrganizationUUID: session.OrganizationUUID,
		WorkspaceUUID:    session.WorkspaceUUID,
		SessionUUID:      session.UUID,
		ThreadUUID:       child.UUID,
	})
	if err := cancelHarnessSandboxTask(ctx, executor, ref, row, code, &child); err != nil {
		return nil, err
	}
	previewBlocks := matchedInterruptedPreviewBlocks(preview, row)
	cancelledEvents, err := harnessCancelledModelEvents(ctx, executor, session, primary, code, row, &child, previewBlocks, at)
	if err != nil {
		return nil, err
	}
	interruptedTools, err := stopHarnessHistory(ctx, executor, session.ExternalID, ref, row, previewBlocks)
	if err != nil {
		return nil, err
	}
	toolEvents, err := harnessInterruptedToolEvents(code, primary, &child, interruptedTools, at)
	if err != nil {
		return nil, err
	}
	cancelledEvents = append(cancelledEvents, toolEvents...)
	if err := clearHarnessChildInterruptChoices(ctx, executor, session, primary, child); err != nil {
		return nil, err
	}
	if err := requireHarnessLease(mapper.InterruptTurn(ctx, harnessInterruptParams{Ref: ref, State: HarnessInterrupted})); err != nil {
		return nil, err
	}
	if err := NewHarnessTurnMapper(executor).Delete(ctx, ref); err != nil {
		return nil, err
	}
	var events []SessionEvent
	if len(cancelledEvents) > 0 {
		batch, err := insertSessionHistoryTx(ctx, executor, session, cancelledEvents, usdPerHour)
		if err != nil {
			return nil, err
		}
		events = append(events, batch.Events...)
	}
	parentRef := harnessTurnRef(session, *row.ParentTurnUUID)
	reportEvents, err := settleParentDelegationTx(ctx, executor, mapper, session, code, primary, child, parentRef, *row.DelegationToolUUID, harness.ToolOutcomeUnknownText, HarnessInterrupted, true, false, decision.WakeParent, at, usdPerHour)
	if err != nil {
		return nil, err
	}
	events = append(events, reportEvents...)
	if decision.SettleWaitingParent {
		settledParent, settleErr := settleInterruptedWaitingParentTx(ctx, executor, mapper, session, parentRef, *row.DelegationToolUUID, at, usdPerHour)
		if settleErr != nil {
			return nil, settleErr
		}
		events = append(events, settledParent...)
	}
	return events, nil
}

func settleInterruptedWaitingParentTx(ctx context.Context, executor yourbatis.Executor, mapper CloudHarnessMapper, session Session, parentRef HarnessTurnRef, toolUUID string, at time.Time, usdPerHour *big.Rat) ([]SessionEvent, error) {
	parentRow, parentFound, err := mapper.Lock(ctx, parentRef)
	if err != nil || !parentFound || parentRow.State != HarnessWaitingSubagent {
		return nil, err
	}
	parentBatch, err := mapper.ListToolBatch(ctx, parentRef, toolUUID)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(parentBatch, func(item harnessToolRow) bool { return item.Result == nil }) {
		return nil, nil
	}
	if err := requireHarnessLease(mapper.InterruptTurn(ctx, harnessInterruptParams{Ref: parentRef, State: HarnessInterrupted})); err != nil {
		return nil, err
	}
	return settleHarnessTurnTx(ctx, executor, session, parentRow.InputEventUUID, HarnessInterrupted, at, usdPerHour)
}

func interruptQueuedChildTurnTx(ctx context.Context, executor yourbatis.Executor, mapper CloudHarnessMapper, turns HarnessTurnMapper, session Session, primary SessionThread, code CodeSession, child SessionThread, queued harnessSessionTurnRow, wakeParent bool, at time.Time, usdPerHour *big.Rat) ([]SessionEvent, error) {
	if queued.ParentTurnUUID == nil || queued.DelegationToolUUID == nil {
		return nil, ErrInvalidState
	}
	childRef := HarnessTurnRef{
		UUID:             queued.TurnUUID,
		OrganizationUUID: session.OrganizationUUID,
		WorkspaceUUID:    session.WorkspaceUUID,
		SessionUUID:      session.UUID,
		ThreadUUID:       queued.ThreadUUID,
	}
	if err := requireHarnessLease(turns.DeleteQueued(ctx, childRef)); err != nil {
		return nil, err
	}
	parentRef := harnessTurnRef(session, *queued.ParentTurnUUID)
	return settleParentDelegationTx(ctx, executor, mapper, session, code, primary, child, parentRef, *queued.DelegationToolUUID, harness.ToolAbortedBeforeDispatchText, HarnessInterrupted, true, false, wakeParent, at, usdPerHour)
}

func cancelQueuedHarnessTurnTx(ctx context.Context, executor yourbatis.Executor, session Session, at time.Time, usdPerHour *big.Rat) ([]SessionEvent, error) {
	ref := harnessTurnRef(session, "")
	mapper := NewHarnessTurnMapper(executor)
	turnUUID, exists, err := mapper.FindFirstPending(ctx, ref)
	if err != nil || !exists {
		return nil, err
	}
	ref.UUID = turnUUID
	if err := requireHarnessLease(mapper.DeleteQueued(ctx, ref)); err != nil {
		return nil, err
	}
	return settleHarnessTurnTx(ctx, executor, session, turnUUID, HarnessInterrupted, at, usdPerHour)
}

func interruptPrimaryHarnessTurnTx(ctx context.Context, executor yourbatis.Executor, session Session, primary SessionThread, worker *codeSessionInputStateRow, row harnessTurnRow, preview *HarnessInterruptedPreview, at time.Time, usdPerHour *big.Rat) ([]SessionEvent, *HarnessInterruptedTurnSpan, error) {
	mapper := NewCloudHarnessMapper(executor)
	ref := row.reference(harnessTurnRef(session, ""))
	code, err := latestHarnessCodeSessionTx(ctx, executor, session)
	if err != nil {
		return nil, nil, err
	}
	if err := cancelHarnessSandboxTask(ctx, executor, ref, row, code, nil); err != nil {
		return nil, nil, err
	}
	previewBlocks := matchedInterruptedPreviewBlocks(preview, row)
	events, err := harnessCancelledModelEvents(ctx, executor, session, primary, code, row, nil, previewBlocks, at)
	if err != nil {
		return nil, nil, err
	}
	interruptedTools, err := stopHarnessHistory(ctx, executor, session.ExternalID, ref, row, previewBlocks)
	if err != nil {
		return nil, nil, err
	}
	toolEvents, err := harnessInterruptedToolEvents(code, primary, nil, interruptedTools, at)
	if err != nil {
		return nil, nil, err
	}
	events = append(events, toolEvents...)
	if err := clearHarnessInterruptChoices(ctx, executor, session, primary, worker); err != nil {
		return nil, nil, err
	}
	if err := requireHarnessLease(mapper.InterruptTurn(ctx, harnessInterruptParams{Ref: ref, State: HarnessInterrupted})); err != nil {
		return nil, nil, err
	}
	batch, err := insertSessionHistoryTx(ctx, executor, session, events, usdPerHour)
	if err != nil {
		return nil, nil, err
	}
	final, err := settleHarnessTurnTx(ctx, executor, session, row.InputEventUUID, HarnessInterrupted, at, usdPerHour)
	return append(batch.Events, final...), interruptedTurnSpan(session, code, nil, row, at), err
}

func interruptedTurnSpan(session Session, code CodeSession, child *SessionThread, row harnessTurnRow, at time.Time) *HarnessInterruptedTurnSpan {
	anchor := row.traceAnchor()
	if anchor.TraceID == "" || anchor.TurnSpanID == "" {
		return nil
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	span := &HarnessInterruptedTurnSpan{
		OrganizationUUID:      session.OrganizationUUID,
		WorkspaceUUID:         session.WorkspaceUUID,
		SessionExternalID:     session.ExternalID,
		CodeSessionExternalID: code.ExternalID,
		AgentExternalID:       session.AgentExternalID,
		AgentVersion:          session.AgentVersion,
		TurnNumber:            row.TurnNumber,
		TraceAnchor:           anchor,
		EndedAt:               at.UTC(),
	}
	if child != nil {
		span.ThreadExternalID = child.ExternalID
		span.IsChild = true
		if name, err := threadAgentName(child.AgentSnapshot); err == nil {
			span.AgentName = name
		}
	}
	return span
}

func clearHarnessInterruptChoices(ctx context.Context, executor yourbatis.Executor, session Session, primary SessionThread, worker *codeSessionInputStateRow) error {
	metadata, err := maevents.ClearPendingToolRequests(worker.WorkerExternalMetadata, primary.ExternalID, "")
	if err != nil || worker.ExternalID == "" {
		return err
	}
	if _, err := NewCodeSessionMapper(executor).UpdateWorkerToolMetadata(ctx, session.WorkspaceUUID, worker.ExternalID, metadata, true); err != nil {
		return err
	}
	worker.WorkerExternalMetadata = metadata
	if worker.WorkerStatus == "requires_action" {
		worker.WorkerStatus = "idle"
	}
	return nil
}

func clearHarnessChildInterruptChoices(ctx context.Context, executor yourbatis.Executor, session Session, primary, child SessionThread) error {
	workers := NewCodeSessionMapper(executor)
	worker, found, err := workers.LockLatestInputState(ctx, session.WorkspaceUUID, session.UUID)
	if err != nil || !found || worker.ExternalID == "" {
		return err
	}
	metadata, err := maevents.ClearPendingToolRequests(worker.WorkerExternalMetadata, primary.ExternalID, child.ExternalID)
	if err != nil {
		return err
	}
	remaining, err := maevents.PendingToolEventIDs(metadata, primary.ExternalID, "")
	if err != nil {
		return err
	}
	_, err = workers.UpdateWorkerToolMetadata(ctx, session.WorkspaceUUID, worker.ExternalID, metadata, len(remaining) == 0)
	return err
}

func matchedInterruptedPreviewBlocks(preview *HarnessInterruptedPreview, row harnessTurnRow) []HarnessInterruptedBlock {
	if preview == nil {
		return nil
	}
	if row.State != "running" || row.TaskKind == HarnessToolTask || row.TaskKind == HarnessCompactionTask {
		return nil
	}
	if preview.TurnUUID != "" && preview.TurnUUID != row.UUID {
		return nil
	}
	if preview.ThreadUUID != "" && preview.ThreadUUID != row.ThreadUUID {
		return nil
	}
	if preview.WorkerEpoch != 0 && preview.WorkerEpoch != row.WorkerEpoch {
		return nil
	}
	if len(preview.Blocks) > 0 {
		out := make([]HarnessInterruptedBlock, 0, len(preview.Blocks))
		for _, block := range preview.Blocks {
			if block.Type != harness.AssistantBlockTypeText && block.Type != harness.AssistantBlockTypeReasoning {
				continue
			}
			if strings.TrimSpace(block.Text) == "" {
				continue
			}
			out = append(out, block)
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	if strings.TrimSpace(preview.Text) == "" {
		return nil
	}
	return []HarnessInterruptedBlock{{
		Index: 0,
		Type:  harness.AssistantBlockTypeText,
		Text:  preview.Text,
	}}
}

func interruptedAssistantBlocks(blocks []HarnessInterruptedBlock) []harness.AssistantBlock {
	out := make([]harness.AssistantBlock, 0, len(blocks))
	for _, block := range blocks {
		switch block.Type {
		case harness.AssistantBlockTypeText:
			out = append(out, harness.TextAssistantBlock(block.Text))
		case harness.AssistantBlockTypeReasoning:
			out = append(out, harness.ReasoningAssistantBlock(harness.ReasoningBlock{Text: block.Text}))
		}
	}
	return out
}

func stopHarnessHistory(ctx context.Context, executor yourbatis.Executor, sessionExternalID string, ref HarnessTurnRef, row harnessTurnRow, blocks []HarnessInterruptedBlock) ([]harnessToolRow, error) {
	key := row.historyKey(ref)
	conversation := NewHarnessConversationMapper(executor)
	state, err := lockHarnessThreadState(ctx, executor, key)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	state.Choices = nil
	historyTurnUUID := row.historyTurnUUID()
	if len(blocks) > 0 && row.State == "running" && row.TaskKind != HarnessToolTask && row.TaskKind != HarnessCompactionTask {
		inputs, inputErr := loadInterruptedTurnInputsTx(ctx, executor, sessionExternalID, ref, row)
		if inputErr == nil {
			messages := make([]harness.MessageWithID, 0, len(inputs)+1)
			messages = append(messages, inputs...)
			messageID := fmt.Sprintf("transition:%s:%d:0", key.UUID, state.Version+1)
			messages = append(messages, harness.MessageWithID{
				ID:      messageID,
				Message: harness.NewInterruptedAssistantMessage(interruptedAssistantBlocks(blocks)),
			})
			prevTail := state.TailSeq
			state.TailSeq, err = appendHarnessMessages(ctx, conversation, key, &historyTurnUUID, state.TailSeq, messages)
			if err != nil {
				return nil, err
			}
			if state.TailSeq > prevTail {
				state.SetLatestMessageNow = true
			}
			state.Version++
			if err := saveHarnessTransition(ctx, executor, key, state); err != nil {
				return nil, err
			}
			return nil, nil
		}
	}
	if err := discardUnvalidatedHarnessHistory(ctx, conversation, key, historyTurnUUID, &state); err != nil {
		return nil, err
	}
	var interruptedTools []harnessToolRow
	if row.TaskKind == HarnessToolTask || row.TaskKind == HarnessModelTask || row.TaskKind == HarnessSubagentTask {
		results, interrupted, err := stopHarnessPendingTools(ctx, executor, NewCloudHarnessMapper(executor), ref, row)
		if err != nil {
			return nil, err
		}
		interruptedTools = interrupted
		prevTail := state.TailSeq
		state.TailSeq, err = appendHarnessMessages(ctx, conversation, key, &historyTurnUUID, state.TailSeq, results)
		if err != nil {
			return nil, err
		}
		if state.TailSeq > prevTail {
			state.SetLatestMessageNow = true
		}
	}
	state.Version++
	if err := saveHarnessTransition(ctx, executor, key, state); err != nil {
		return nil, err
	}
	return interruptedTools, nil
}

func loadInterruptedTurnInputsTx(ctx context.Context, executor yourbatis.Executor, sessionExternalID string, ref HarnessTurnRef, row harnessTurnRow) ([]harness.MessageWithID, error) {
	if row.TaskKind != "" || row.isChild() {
		return harnessCompletionInputs(ctx, executor, sessionExternalID, ref, row, "", nil)
	}
	queued, found, err := NewHarnessTurnMapper(executor).Find(ctx, ref)
	if err != nil {
		return nil, err
	}
	var userText string
	var userBlocks []harness.UserContentBlock
	if found {
		turn, err := queued.turn(ref)
		if err != nil {
			return nil, err
		}
		userText = turn.Message.Text
		userBlocks = convertHarnessUserContentBlocks(turn.Message.Blocks)
	}
	if userText == "" && len(userBlocks) == 0 {
		ev, err := NewSessionEventMapper(executor).FindByUUID(ctx, ref.WorkspaceUUID, ref.SessionUUID, row.InputEventUUID)
		if err != nil {
			return nil, err
		}
		if ev.PayloadBlobUUID == nil {
			input, err := sessioncontract.ParseHarnessUserInput(ev.Payload)
			if err != nil {
				return nil, err
			}
			userText = input.Text
			userBlocks = convertHarnessUserContentBlocks(input.Blocks)
		}
	}
	return harnessCompletionInputs(ctx, executor, sessionExternalID, ref, row, userText, userBlocks)
}

func convertHarnessUserContentBlocks(blocks []sessioncontract.HarnessUserContentBlock) []harness.UserContentBlock {
	if len(blocks) == 0 {
		return nil
	}
	converted := make([]harness.UserContentBlock, len(blocks))
	for i, block := range blocks {
		converted[i] = harness.UserContentBlock{
			Type:              block.Type,
			Text:              block.Text,
			SourceType:        block.SourceType,
			MediaType:         block.MediaType,
			Data:              block.Data,
			URL:               block.URL,
			FileID:            block.FileID,
			Title:             block.Title,
			Context:           block.Context,
			AttachmentFileID:  block.AttachmentFileID,
			SandboxPath:       block.SandboxPath,
			UnavailableReason: block.UnavailableReason,
			AttachmentSHA256:  block.AttachmentSHA256,
			SizeBytes:         block.SizeBytes,
			Width:             block.Width,
			Height:            block.Height,
		}
	}
	return converted
}

func harnessToolWasDispatched(tool harnessToolRow) bool {
	return tool.DispatchedAt != nil ||
		tool.SandboxCallUUID != nil ||
		tool.SubagentThreadUUID != nil ||
		tool.DispatchState == HarnessToolDispatchDispatched
}

func harnessInterruptedToolHistoryText(tool harnessToolRow, userCancel bool) string {
	if harnessToolWasDispatched(tool) {
		return harness.ToolOutcomeUnknownText
	}
	if userCancel {
		return harness.ToolAbortedBeforeDispatchText
	}
	return harness.ToolNotStartedText
}

func stopHarnessSandboxBatch(ctx context.Context, mapper SandboxToolCallMapper, ref HarnessTurnRef, batch []harnessToolRow) error {
	for _, tool := range batch {
		if tool.SandboxCallUUID == nil || tool.Result != nil {
			continue
		}
		call, found, err := mapper.Lock(ctx, ref.OrganizationUUID, ref.WorkspaceUUID, *tool.SandboxCallUUID)
		if err != nil {
			return err
		}
		if !found || call.ExternalID != tool.UUID {
			return ErrInvalidState
		}
		if call.State != "pending" && call.State != "dispatched" && call.State != "running" {
			continue
		}
		now, err := mapper.Now(ctx)
		if err != nil {
			return err
		}
		stopSandboxToolCall(&call, "user", now)
		call.UpdatedAt = now
		if err := mapper.Update(ctx, call); err != nil {
			return err
		}
	}
	return nil
}

func stopHarnessPendingTools(ctx context.Context, executor yourbatis.Executor, mapper CloudHarnessMapper, ref HarnessTurnRef, row harnessTurnRow) ([]harness.MessageWithID, []harnessToolRow, error) {
	batch, err := harnessHistoryToolBatch(ctx, mapper, ref, row)
	if err != nil {
		return nil, nil, err
	}
	if err := stopHarnessSandboxBatch(ctx, NewSandboxToolCallMapper(executor), ref, batch); err != nil {
		return nil, nil, err
	}
	if err := mapper.CancelTurnToolExecutions(ctx, ref); err != nil {
		return nil, nil, err
	}
	if err := NewHarnessSandboxProvisionMapper(executor).CancelQueuedWithoutWaitingTools(ctx, ref.SessionUUID); err != nil {
		return nil, nil, err
	}
	results := make([]harness.MessageWithID, 0, len(batch))
	var interrupted []harnessToolRow
	for _, tool := range batch {
		if tool.Result == nil {
			historyText := harnessInterruptedToolHistoryText(tool, true)
			tool.Result, tool.Failed = &historyText, true
			if err := requireHarnessLease(mapper.FinishTool(ctx, harnessToolResultParams{
				Ref: ref, ToolUUID: tool.UUID, Text: *tool.Result, Failed: true,
			})); err != nil {
				return nil, nil, err
			}
			interrupted = append(interrupted, tool)
		}
		results = append(results, harnessHistoryToolResult(tool))
	}
	return results, interrupted, nil
}

func harnessInterruptedToolEvents(code CodeSession, primary SessionThread, child *SessionThread, tools []harnessToolRow, at time.Time) ([]SessionEvent, error) {
	if code.ExternalID == "" || len(tools) == 0 {
		return nil, nil
	}
	owner := primary.ExternalID
	toolThreadID := ""
	if child != nil {
		owner = child.ExternalID
		toolThreadID = child.ExternalID
	}
	events := make([]SessionEvent, 0, len(tools))
	for _, tool := range tools {
		if tool.Name == sessioncontract.HarnessSkillTool {
			continue
		}
		resultText := harnessInterruptedToolPublicText
		eventID := maevents.StablePublicEventID(code.ExternalID, tool.UUID+":result")
		toolUseID := maevents.ToolUseEventID(code.ExternalID, tool.CallID, toolThreadID)
		eventType := "agent.tool_result"
		var payload any
		if sessioncontract.IsMCPToolName(tool.Name) {
			eventType = "agent.mcp_tool_result"
			payload = struct {
				ID           string              `json:"id"`
				Type         string              `json:"type"`
				MCPToolUseID string              `json:"mcp_tool_use_id"`
				Content      []harnessThreadText `json:"content"`
				IsError      bool                `json:"is_error"`
				ProcessedAt  time.Time           `json:"processed_at"`
			}{
				ID:           eventID,
				Type:         eventType,
				MCPToolUseID: toolUseID,
				Content:      []harnessThreadText{{Type: "text", Text: resultText}},
				IsError:      true,
				ProcessedAt:  at,
			}
		} else {
			payload = struct {
				ID          string              `json:"id"`
				Type        string              `json:"type"`
				ToolUseID   string              `json:"tool_use_id"`
				Content     []harnessThreadText `json:"content"`
				IsError     bool                `json:"is_error"`
				ProcessedAt time.Time           `json:"processed_at"`
			}{
				ID:          eventID,
				Type:        eventType,
				ToolUseID:   toolUseID,
				Content:     []harnessThreadText{{Type: "text", Text: resultText}},
				IsError:     true,
				ProcessedAt: at,
			}
		}
		event, err := newHarnessSubagentEvent(eventID, eventType, &owner, payload, at)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, nil
}

func cancelHarnessSandboxTask(ctx context.Context, executor yourbatis.Executor, ref HarnessTurnRef, row harnessTurnRow, code CodeSession, child *SessionThread) error {
	if row.TaskKind != HarnessToolTask || row.ToolUUID == nil || code.Status != "active" || row.WorkerEpoch == 0 {
		return nil
	}
	threadID := "root"
	if child != nil {
		threadID = child.ExternalID
	}
	_, err := cancelSandboxToolCallTx(ctx, NewSandboxToolCallMapper(executor), SandboxToolCallScope{
		OrganizationUUID: ref.OrganizationUUID, WorkspaceUUID: ref.WorkspaceUUID, CodeSessionID: code.ExternalID,
		ThreadID: threadID, CallID: *row.ToolUUID, WorkerEpoch: row.WorkerEpoch,
	})
	return err
}

func harnessCancelledModelEvents(ctx context.Context, executor yourbatis.Executor, session Session, primary SessionThread, code CodeSession, row harnessTurnRow, child *SessionThread, blocks []HarnessInterruptedBlock, at time.Time) ([]SessionEvent, error) {
	if code.UUID == "" || row.State != "running" || row.TaskKind == HarnessToolTask {
		return nil, nil
	}
	startID := maevents.HarnessModelRequestID(code.ExternalID, row.UUID, row.WorkerEpoch)
	mapper := NewSessionEventMapper(executor)
	start, err := mapper.FindByExternalID(ctx, session.WorkspaceUUID, session.ExternalID, startID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	eventID := startID + "_end"
	if _, err := mapper.FindByExternalID(ctx, session.WorkspaceUUID, session.ExternalID, eventID); !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	owner := primary.ExternalID
	if child != nil {
		owner = child.ExternalID
	}
	var original struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(start.Payload, &original); err != nil {
		return nil, err
	}
	var events []SessionEvent
	var eventIDs []string
	if row.TaskKind != HarnessCompactionTask {
		events, eventIDs, err = buildCancelledModelPublicEvents(ctx, mapper, session, code.ExternalID, startID, owner, blocks, at)
		if err != nil {
			return nil, err
		}
	}
	payload := struct {
		ID        string `json:"id"`
		Type      string `json:"type"`
		StartID   string `json:"model_request_start_id"`
		RequestID string `json:"request_id"`
		Model     string `json:"model"`
		IsError   bool   `json:"is_error"`
		Error     struct {
			Type string `json:"type"`
		} `json:"error"`
		EventIDs []string `json:"event_ids,omitempty"`
	}{ID: eventID, Type: "span.model_request_end", StartID: startID, RequestID: startID, Model: original.Model, IsError: true,
		EventIDs: eventIDs}
	payload.Error.Type = "cancelled"
	event, err := newHarnessSubagentEvent(eventID, payload.Type, &owner, payload, at)
	if err != nil {
		return nil, err
	}
	events = append(events, event)
	return events, nil
}

func buildCancelledModelPublicEvents(
	ctx context.Context,
	mapper SessionEventMapper,
	session Session,
	codeSessionExternalID string,
	startID string,
	owner string,
	blocks []HarnessInterruptedBlock,
	at time.Time,
) ([]SessionEvent, []string, error) {
	messageID := maevents.StablePublicEventID(codeSessionExternalID, startID+":message")
	var events []SessionEvent
	var eventIDs []string
	var textContents []harnessThreadText
	seenThinking := make(map[string]struct{})
	for _, block := range blocks {
		switch block.Type {
		case harness.AssistantBlockTypeReasoning:
			blockID := maevents.StableAssistantEventID(codeSessionExternalID, startID, block.Index, "agent.thinking")
			thinkingID := maevents.StablePublicEventID(codeSessionExternalID, startID+":thinking:"+blockID)
			if _, dup := seenThinking[thinkingID]; dup {
				continue
			}
			seenThinking[thinkingID] = struct{}{}
			eventIDs = append(eventIDs, thinkingID)
			if _, findErr := mapper.FindByExternalID(ctx, session.WorkspaceUUID, session.ExternalID, thinkingID); errors.Is(findErr, sql.ErrNoRows) {
				thinkingPayload := struct {
					ID          string    `json:"id"`
					Type        string    `json:"type"`
					ProcessedAt time.Time `json:"processed_at"`
				}{
					ID:          thinkingID,
					Type:        "agent.thinking",
					ProcessedAt: at,
				}
				thinkingEvent, err := newHarnessSubagentEvent(thinkingID, "agent.thinking", &owner, thinkingPayload, at)
				if err != nil {
					return nil, nil, err
				}
				events = append(events, thinkingEvent)
			} else if findErr != nil {
				return nil, nil, findErr
			}
		case harness.AssistantBlockTypeText:
			textContents = append(textContents, harnessThreadText{Type: "text", Text: block.Text})
		}
	}
	if len(textContents) > 0 {
		eventIDs = append(eventIDs, messageID)
		msgPayload := struct {
			ID          string              `json:"id"`
			Type        string              `json:"type"`
			Content     []harnessThreadText `json:"content"`
			ProcessedAt time.Time           `json:"processed_at"`
		}{
			ID:          messageID,
			Type:        "agent.message",
			Content:     textContents,
			ProcessedAt: at,
		}
		msgEvent, err := newHarnessSubagentEvent(messageID, "agent.message", &owner, msgPayload, at)
		if err != nil {
			return nil, nil, err
		}
		events = append(events, msgEvent)
	} else if len(eventIDs) == 0 {
		eventIDs = []string{messageID}
	}
	return events, eventIDs, nil
}
