package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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

	harnessInterruptedToolPublicText = sessioncontract.HarnessInterruptedToolPublicText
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

type HarnessInterruptedBlock = harness.InterruptedBlock

type HarnessInterruptedPreview struct {
	TurnUUID    string                    `json:"turn_uuid,omitempty"`
	ThreadUUID  string                    `json:"thread_uuid,omitempty"`
	WorkerEpoch int64                     `json:"worker_epoch,omitempty"`
	Text        string                    `json:"text,omitempty"`
	Blocks      []HarnessInterruptedBlock `json:"blocks,omitempty"`
}

type HarnessControlSignal struct {
	Action               string
	Reason               string
	SessionUUID          string
	ThreadUUID           string
	TurnUUID             string
	RootTurnUUID         string
	InterruptedTurns     []HarnessInterruptedTurnSpan
	SandboxCancellations []SandboxCancellation
}

type SandboxCancellation struct {
	CodeSessionUUID string
	SandboxUUID     string
	SandboxCallStop
}

type harnessInterrupt struct {
	cancellations []SandboxCancellation
}

func (tx *harnessInterrupt) recordCancellation(row sandboxInterruptRow) {
	if row.State != "cancel_requested" || row.SandboxUUID == nil || row.Reason == nil {
		return
	}
	tx.cancellations = append(tx.cancellations, SandboxCancellation{
		CodeSessionUUID: row.CodeSessionUUID, SandboxUUID: *row.SandboxUUID,
		SandboxCallStop: SandboxCallStop{SandboxCallAttempt: SandboxCallAttempt{UUID: row.UUID, Attempt: row.Attempt}, Reason: *row.Reason},
	})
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
	code, err := latestHarnessCodeSessionTx(ctx, executor, *session)
	if err != nil {
		return nil, nil, err
	}
	var tx harnessInterrupt
	childStopped, childSpans, hadActiveChildren, err := tx.interruptAllHarnessChildrenTx(ctx, executor, *session, primary, code, worker, event.ProcessedAt, usdPerHour)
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
		stopped, err := cancelQueuedHarnessTurnTx(ctx, executor, session, event.ProcessedAt, usdPerHour)
		var signal *HarnessControlSignal
		if hadActiveChildren || len(childSpans) > 0 {
			signal = &HarnessControlSignal{
				Action:               HarnessControlActionCancel,
				Reason:               HarnessControlReasonUserInterrupt,
				SessionUUID:          session.UUID,
				InterruptedTurns:     childSpans,
				SandboxCancellations: tx.cancellations,
			}
		}
		return orderHarnessInterruptEvents(write.Event, childStopped, stopped), signal, err
	}
	stopped, rootSpan, err := tx.interruptPrimaryHarnessTurnTx(ctx, executor, session, primary, code, worker, row, event.HarnessInterruptedText, event.ProcessedAt, usdPerHour)
	var interrupted []HarnessInterruptedTurnSpan
	if rootSpan != nil {
		interrupted = append(interrupted, *rootSpan)
	}
	interrupted = append(interrupted, childSpans...)
	signal := &HarnessControlSignal{
		Action:               HarnessControlActionCancel,
		Reason:               HarnessControlReasonUserInterrupt,
		SessionUUID:          session.UUID,
		RootTurnUUID:         row.UUID,
		InterruptedTurns:     interrupted,
		SandboxCancellations: tx.cancellations,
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
		var tx harnessInterrupt
		events, err := tx.interruptActiveChildTurnTx(ctx, executor, mapper, session, primary, code, child, row, nil, preview, decision, at, usdPerHour)
		var interrupted []HarnessInterruptedTurnSpan
		if span := interruptedTurnSpan(session, code, &child, row, at); span != nil {
			interrupted = append(interrupted, *span)
		}
		signal := &HarnessControlSignal{
			Action:               HarnessControlActionCancel,
			Reason:               HarnessControlReasonUserInterrupt,
			SessionUUID:          session.UUID,
			ThreadUUID:           child.UUID,
			TurnUUID:             row.UUID,
			InterruptedTurns:     interrupted,
			SandboxCancellations: tx.cancellations,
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

func (tx *harnessInterrupt) interruptAllHarnessChildrenTx(ctx context.Context, executor yourbatis.Executor, session Session, primary SessionThread, code CodeSession, worker *codeSessionInputStateRow, at time.Time, usdPerHour *big.Rat) ([]SessionEvent, []HarnessInterruptedTurnSpan, bool, error) {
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
		stopped, err := tx.interruptActiveChildTurnTx(ctx, executor, mapper, session, primary, code, child, row, worker, nil, decision, at, usdPerHour)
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

func (tx *harnessInterrupt) interruptActiveChildTurnTx(ctx context.Context, executor yourbatis.Executor, mapper CloudHarnessMapper, session Session, primary SessionThread, code CodeSession, child SessionThread, row harnessTurnRow, worker *codeSessionInputStateRow, preview *HarnessInterruptedPreview, decision harness.TurnDecision, at time.Time, usdPerHour *big.Rat) ([]SessionEvent, error) {
	if !row.validDelegation() || row.ThreadUUID != child.UUID {
		return nil, ErrInvalidState
	}
	ref := row.reference(HarnessTurnRef{
		OrganizationUUID: session.OrganizationUUID,
		WorkspaceUUID:    session.WorkspaceUUID,
		SessionUUID:      session.UUID,
		ThreadUUID:       child.UUID,
	})

	cancelledEvents, interruptedTools, err := tx.settleInterruptedModelTx(ctx, executor, session, primary, code, ref, row, &child, preview, at)
	if err != nil {
		return nil, err
	}
	toolEvents, err := harnessInterruptedToolEvents(code, primary, &child, interruptedTools, at)
	if err != nil {
		return nil, err
	}
	cancelledEvents = append(cancelledEvents, toolEvents...)
	if err := clearHarnessChildInterruptChoices(ctx, executor, session, primary, child, worker); err != nil {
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
		batch, err := insertInterruptedHistoryTx(ctx, executor, &session, child, cancelledEvents, usdPerHour)
		if err != nil {
			return nil, err
		}
		events = append(events, batch.Events...)
	}
	parentRef := harnessTurnRef(session, *row.ParentTurnUUID)
	reportEvents, err := settleParentDelegationTx(ctx, executor, mapper, &session, code, primary, child, worker, parentRef, *row.DelegationToolUUID, sessioncontract.InterruptedSubagent(harness.ToolOutcomeUnknownText), decision.WakeParent, at, usdPerHour)
	if err != nil {
		return nil, err
	}
	events = append(events, reportEvents...)
	if decision.SettleWaitingParent {
		settledParent, settleErr := settleInterruptedWaitingParentTx(ctx, executor, mapper, &session, parentRef, *row.DelegationToolUUID, at, usdPerHour)
		if settleErr != nil {
			return nil, settleErr
		}
		events = append(events, settledParent...)
	}
	return events, nil
}

func settleInterruptedWaitingParentTx(ctx context.Context, executor yourbatis.Executor, mapper CloudHarnessMapper, session *Session, parentRef HarnessTurnRef, toolUUID string, at time.Time, usdPerHour *big.Rat) ([]SessionEvent, error) {
	parentRow, parentFound, err := mapper.Lock(ctx, parentRef)
	if err != nil || !parentFound || parentRow.State != HarnessWaitingSubagent {
		return nil, err
	}
	parentBatch, err := loadHarnessToolBatch(ctx, mapper, parentRef, toolUUID)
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
	if queued.ParentTurnUUID == nil || queued.DelegationToolUUID == nil || queued.TurnUUID != *queued.DelegationToolUUID || queued.ThreadUUID != child.UUID {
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
	return settleParentDelegationTx(ctx, executor, mapper, &session, code, primary, child, nil, parentRef, *queued.DelegationToolUUID, sessioncontract.InterruptedSubagent(harness.ToolAbortedBeforeDispatchText), wakeParent, at, usdPerHour)
}

func cancelQueuedHarnessTurnTx(ctx context.Context, executor yourbatis.Executor, session *Session, at time.Time, usdPerHour *big.Rat) ([]SessionEvent, error) {
	ref := harnessTurnRef(*session, "")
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

func (tx *harnessInterrupt) interruptPrimaryHarnessTurnTx(ctx context.Context, executor yourbatis.Executor, session *Session, primary SessionThread, code CodeSession, worker *codeSessionInputStateRow, row harnessTurnRow, preview *HarnessInterruptedPreview, at time.Time, usdPerHour *big.Rat) ([]SessionEvent, *HarnessInterruptedTurnSpan, error) {
	mapper := NewCloudHarnessMapper(executor)
	ref := row.reference(harnessTurnRef(*session, ""))

	events, interruptedTools, err := tx.settleInterruptedModelTx(ctx, executor, *session, primary, code, ref, row, nil, preview, at)
	if err != nil {
		return nil, nil, err
	}
	toolEvents, err := harnessInterruptedToolEvents(code, primary, nil, interruptedTools, at)
	if err != nil {
		return nil, nil, err
	}
	events = append(events, toolEvents...)
	if err := clearHarnessInterruptChoices(ctx, executor, *session, primary, worker); err != nil {
		return nil, nil, err
	}
	if err := requireHarnessLease(mapper.InterruptTurn(ctx, harnessInterruptParams{Ref: ref, State: HarnessInterrupted})); err != nil {
		return nil, nil, err
	}
	batch, err := insertInterruptedHistoryTx(ctx, executor, session, primary, events, usdPerHour)
	if err != nil {
		return nil, nil, err
	}
	final, err := settleHarnessTurnTx(ctx, executor, session, row.InputEventUUID, HarnessInterrupted, at, usdPerHour)
	return append(batch.Events, final...), interruptedTurnSpan(*session, code, nil, row, at), err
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

func clearHarnessChildInterruptChoices(ctx context.Context, executor yourbatis.Executor, session Session, primary, child SessionThread, worker *codeSessionInputStateRow) error {
	workers := NewCodeSessionMapper(executor)
	if worker == nil {
		locked, found, err := workers.LockLatestInputState(ctx, session.WorkspaceUUID, session.UUID)
		if err != nil || !found {
			return err
		}
		worker = &locked
	}
	if worker.ExternalID == "" {
		return nil
	}
	metadata, err := maevents.ClearPendingToolRequests(worker.WorkerExternalMetadata, primary.ExternalID, child.ExternalID)
	if err != nil {
		return err
	}
	remaining, err := maevents.PendingToolEventIDs(metadata, primary.ExternalID, "")
	if err != nil {
		return err
	}
	worker.WorkerExternalMetadata = metadata
	_, err = workers.UpdateWorkerToolMetadata(ctx, session.WorkspaceUUID, worker.ExternalID, metadata, len(remaining) == 0)
	return err
}

func matchedInterruptedPrefix(preview *HarnessInterruptedPreview, row harnessTurnRow) harness.InterruptedPrefix {
	if preview == nil || row.State != "running" || row.TaskKind == HarnessToolTask || row.TaskKind == HarnessCompactionTask {
		return harness.InterruptedPrefix{}
	}
	if preview.TurnUUID != row.UUID || preview.ThreadUUID != row.ThreadUUID || preview.WorkerEpoch != row.WorkerEpoch {
		return harness.InterruptedPrefix{}
	}
	return harness.ProjectInterruptedPrefix(preview.Blocks, preview.Text)
}

type stoppedHarnessHistory struct {
	public harness.InterruptedPublic
	tools  []harnessToolRow
}

func (tx *harnessInterrupt) stopHarnessHistory(ctx context.Context, executor yourbatis.Executor, ref HarnessTurnRef, row harnessTurnRow, prefix harness.InterruptedPrefix, current sandboxInterruptCall) (stoppedHarnessHistory, error) {
	key := row.historyKey(ref)
	conversation := NewHarnessConversationMapper(executor)
	state, err := lockHarnessThreadState(ctx, executor, key)
	if errors.Is(err, ErrNotFound) {
		return stoppedHarnessHistory{}, nil
	}
	if err != nil {
		return stoppedHarnessHistory{}, err
	}
	state.Choices = nil
	historyTurnUUID := row.historyTurnUUID()
	if prefix.Message.Interrupted {
		inputs, err := loadInterruptedTurnInputsTx(ctx, executor, ref, row)
		if err != nil {
			return stoppedHarnessHistory{}, err
		}
		if len(inputs) > 0 {
			messageID := fmt.Sprintf("transition:%s:%d:0", key.UUID, state.Version+1)
			messages := append(inputs, harness.MessageWithID{ID: messageID, Message: prefix.Message, Facts: harness.EventFacts{Turn: row.TurnNumber, Step: row.StepNumber}})
			if err := appendHarnessTransition(ctx, executor, key, &historyTurnUUID, state, messages); err != nil {
				return stoppedHarnessHistory{}, err
			}
			return stoppedHarnessHistory{public: prefix.Public}, nil
		}
	}
	if err := discardUnvalidatedHarnessHistory(ctx, conversation, key, historyTurnUUID, &state); err != nil {
		return stoppedHarnessHistory{}, err
	}
	state.Version++
	if row.TaskKind != HarnessToolTask && row.TaskKind != HarnessModelTask && row.TaskKind != HarnessSubagentTask {
		return stoppedHarnessHistory{}, saveHarnessTransition(ctx, executor, key, state)
	}
	results, interrupted, err := tx.stopHarnessPendingTools(ctx, executor, NewCloudHarnessMapper(executor), ref, row, current)
	if err != nil {
		return stoppedHarnessHistory{}, err
	}
	if err := saveInterruptedMessages(ctx, executor, key, historyTurnUUID, state, results); err != nil {
		return stoppedHarnessHistory{}, err
	}
	return stoppedHarnessHistory{tools: interrupted}, nil
}

func saveInterruptedMessages(ctx context.Context, executor yourbatis.Executor, key harnessThreadKey, turnUUID string, state harnessThreadState, results []harness.MessageWithID) error {
	mapper := NewHarnessConversationMapper(executor)
	if len(results) == 0 || len(results) > harnessEntryBatchSize {
		tail, err := appendHarnessMessages(ctx, mapper, key, &turnUUID, state.TailSeq, results)
		if err != nil {
			return err
		}
		state.SetLatestMessageNow = tail > state.TailSeq
		state.TailSeq = tail
		return saveHarnessTransition(ctx, executor, key, state)
	}
	batch, err := encodeHarnessMessages(results)
	if err != nil {
		return err
	}
	row, err := encodeHarnessStateRow(state)
	if err != nil {
		return err
	}
	written, err := mapper.AppendInterruptedTransition(ctx, key, &turnUUID, batch.ids, batch.kinds, batch.data, state.TailSeq, false, state.LatestMessageAt, row)
	if err != nil || written == int64(len(batch.ids)) {
		return err
	}
	return validateSkippedMessageIDs(ctx, mapper, key, batch.ids)
}

func loadInterruptedTurnInputsTx(ctx context.Context, executor yourbatis.Executor, ref HarnessTurnRef, row harnessTurnRow) ([]harness.MessageWithID, error) {
	if row.TaskKind != "" || row.isChild() {
		return harnessCompletionInputs(ctx, executor, ref, row, "", nil)
	}
	queued, found, err := NewHarnessTurnMapper(executor).Find(ctx, ref)
	if err != nil {
		return nil, err
	}
	if !found || queued.State != harnessTurnClaimed {
		return nil, nil
	}
	turn, err := queued.turn(ref)
	if err != nil {
		return nil, err
	}
	message := turn.Message
	if !message.prepared() {
		return nil, nil
	}
	return harnessCompletionInputs(ctx, executor, ref, row, message.Text, convertHarnessUserContentBlocks(message.Blocks))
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

func (tx *harnessInterrupt) stopHarnessSandboxBatch(ctx context.Context, mapper SandboxToolCallMapper, ref HarnessTurnRef, batch []harnessToolRow, current sandboxInterruptCall) error {
	var calls []sandboxInterruptCall
	for _, tool := range batch {
		if tool.SandboxCallUUID == nil || tool.Result != nil {
			continue
		}
		call := sandboxInterruptCall{UUID: *tool.SandboxCallUUID, ExternalID: tool.UUID}
		if call != current {
			calls = append(calls, call)
		}
	}
	if len(calls) == 0 {
		return nil
	}
	matched, err := mapper.InterruptLinkedCalls(ctx, ref, calls, int64(sandboxToolCallStopGrace/time.Second))
	if err != nil {
		return err
	}
	if len(matched) != len(calls) {
		return ErrInvalidState
	}
	for _, row := range matched {
		tx.recordCancellation(row)
	}
	return nil
}

func (tx *harnessInterrupt) stopHarnessPendingTools(ctx context.Context, executor yourbatis.Executor, mapper CloudHarnessMapper, ref HarnessTurnRef, row harnessTurnRow, current sandboxInterruptCall) ([]harness.MessageWithID, []harnessToolRow, error) {
	batch, err := harnessHistoryToolBatch(ctx, mapper, ref, row)
	if err != nil {
		return nil, nil, err
	}
	if err := tx.stopHarnessSandboxBatch(ctx, NewSandboxToolCallMapper(executor), ref, batch, current); err != nil {
		return nil, nil, err
	}
	if err := mapper.CancelTurnToolExecutions(ctx, ref); err != nil {
		return nil, nil, err
	}
	if err := NewHarnessSandboxProvisionMapper(executor).CancelQueuedWithoutWaitingTools(ctx, ref.SessionUUID); err != nil {
		return nil, nil, err
	}
	var interrupted []harnessToolRow
	for i, tool := range batch {
		if tool.Result == nil {
			historyText := harnessInterruptedToolHistoryText(tool, true)
			tool.Result, tool.Failed = &historyText, true
			if err := requireHarnessLease(mapper.FinishTool(ctx, harnessToolResultParams{
				Ref: ref, ToolUUID: tool.UUID, Text: *tool.Result, Failed: true,
			})); err != nil {
				return nil, nil, err
			}
			batch[i] = tool
			interrupted = append(interrupted, tool)
		}
	}
	results, err := positionedToolResults(ctx, NewHarnessConversationMapper(executor), row.historyKey(ref), batch)
	return results, interrupted, err
}

func insertInterruptedHistoryTx(ctx context.Context, executor yourbatis.Executor, session *Session, owner SessionThread, events []SessionEvent, usdPerHour *big.Rat) (sessionEventBatchResult, error) {
	if len(events) == 0 {
		return sessionEventBatchResult{}, nil
	}
	if !canBatchInterruptedTools(*session, owner, events) {
		return insertSessionHistoryTx(ctx, executor, session, events, usdPerHour)
	}
	return insertSimpleEventBatchTx(ctx, executor, session, owner, events, usdPerHour)
}

func canBatchInterruptedTools(session Session, owner SessionThread, events []SessionEvent) bool {
	if session.BudgetReachedAt != nil || owner.SessionUUID != session.UUID || owner.WorkspaceUUID != session.WorkspaceUUID || owner.UUID == "" {
		return false
	}
	seen := make(map[string]bool, len(events))
	for _, event := range events {
		if event.ThreadExternalID == nil || *event.ThreadExternalID != owner.ExternalID || seen[event.ExternalID] {
			return false
		}
		if event.EventType != "agent.tool_result" && event.EventType != "agent.mcp_tool_result" {
			return false
		}
		seen[event.ExternalID] = true
	}
	return true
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
		eventID := maevents.StablePublicEventID(code.ExternalID, harness.ToolResultID(tool.UUID))
		toolUseID := maevents.ToolUseEventID(code.ExternalID, tool.CallID, toolThreadID)
		payload := maevents.NewToolResultEvent(eventID, toolUseID, tool.Name, sessioncontract.HarnessToolResult{Text: harnessInterruptedToolPublicText, Failed: true})
		payload.ProcessedAt = at
		event, err := newHarnessSubagentEvent(eventID, payload.Type, &owner, payload, at)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, nil
}

func (tx *harnessInterrupt) cancelHarnessSandboxTask(ctx context.Context, executor yourbatis.Executor, ref HarnessTurnRef, row harnessTurnRow, code CodeSession, child *SessionThread) (sandboxInterruptCall, error) {
	if row.TaskKind != HarnessToolTask || row.ToolUUID == nil || code.Status != "active" || row.WorkerEpoch == 0 {
		return sandboxInterruptCall{}, nil
	}
	threadID := "root"
	if child != nil {
		threadID = child.ExternalID
	}
	stopped, found, err := NewSandboxToolCallMapper(executor).InterruptWorkerCall(ctx, SandboxToolCallScope{
		OrganizationUUID: ref.OrganizationUUID, WorkspaceUUID: ref.WorkspaceUUID, CodeSessionID: code.ExternalID,
		ThreadID: threadID, CallID: *row.ToolUUID, WorkerEpoch: row.WorkerEpoch,
	}, ref.SessionUUID, int64(sandboxToolCallStopGrace/time.Second))
	if err == nil && !found {
		err = ErrWorkerEpochMismatch
	}
	if err != nil {
		return sandboxInterruptCall{}, err
	}
	tx.recordCancellation(stopped)
	return sandboxInterruptCall{UUID: stopped.UUID, ExternalID: *row.ToolUUID}, nil
}

type interruptedRequest struct {
	startID string
	model   string
}

func openInterruptedRequest(ctx context.Context, mapper SessionEventMapper, session Session, code CodeSession, row harnessTurnRow) (interruptedRequest, error) {
	if code.UUID == "" || row.State != "running" || row.TaskKind == HarnessToolTask {
		return interruptedRequest{}, nil
	}
	startID := maevents.HarnessModelRequestID(code.ExternalID, row.UUID, row.WorkerEpoch)
	start, err := mapper.FindByExternalID(ctx, session.WorkspaceUUID, session.ExternalID, startID)
	if errors.Is(err, sql.ErrNoRows) {
		return interruptedRequest{}, nil
	}
	if err != nil {
		return interruptedRequest{}, err
	}
	eventID := startID + "_end"
	if _, err := mapper.FindByExternalID(ctx, session.WorkspaceUUID, session.ExternalID, eventID); !errors.Is(err, sql.ErrNoRows) {
		return interruptedRequest{}, err
	}
	var original struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(start.Payload, &original); err != nil {
		return interruptedRequest{}, err
	}
	return interruptedRequest{startID: startID, model: original.Model}, nil
}

func (tx *harnessInterrupt) settleInterruptedModelTx(ctx context.Context, executor yourbatis.Executor, session Session, primary SessionThread, code CodeSession, ref HarnessTurnRef, row harnessTurnRow, child *SessionThread, preview *HarnessInterruptedPreview, at time.Time) ([]SessionEvent, []harnessToolRow, error) {
	mapper := NewSessionEventMapper(executor)
	current, err := tx.cancelHarnessSandboxTask(ctx, executor, ref, row, code, child)
	if err != nil {
		return nil, nil, err
	}
	request, err := openInterruptedRequest(ctx, mapper, session, code, row)
	if err != nil {
		return nil, nil, err
	}
	var prefix harness.InterruptedPrefix
	if request.startID != "" {
		prefix = matchedInterruptedPrefix(preview, row)
		prefix.Message.Source = harness.ModelSource(request.model)
	}
	history, err := tx.stopHarnessHistory(ctx, executor, ref, row, prefix, current)
	if err != nil || request.startID == "" {
		return nil, history.tools, err
	}
	owner := primary.ExternalID
	if child != nil {
		owner = child.ExternalID
	}
	events, err := request.events(ctx, mapper, session, code.ExternalID, owner, row.TaskKind == HarnessCompactionTask, history.public, at)
	return events, history.tools, err
}

func (r interruptedRequest) events(ctx context.Context, mapper SessionEventMapper, session Session, codeID, owner string, compaction bool, prefix harness.InterruptedPublic, at time.Time) ([]SessionEvent, error) {
	startID := r.startID
	eventID := startID + "_end"
	var err error
	var events []SessionEvent
	var eventIDs []string
	if !compaction {
		events, eventIDs, err = buildCancelledModelPublicEvents(ctx, mapper, session, codeID, startID, owner, prefix, at)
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
	}{ID: eventID, Type: "span.model_request_end", StartID: startID, RequestID: startID, Model: r.model, IsError: true,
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
	prefix harness.InterruptedPublic,
	at time.Time,
) ([]SessionEvent, []string, error) {
	messageID := maevents.HarnessMessageID(codeSessionExternalID, startID)
	var events []SessionEvent
	var eventIDs []string
	for _, index := range prefix.ThinkingIndexes {
		blockID := maevents.StableAssistantEventID(codeSessionExternalID, startID, index, "agent.thinking")
		thinkingID := maevents.HarnessThinkingID(codeSessionExternalID, startID, blockID)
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
	}
	if len(prefix.Texts) > 0 {
		textContents := make([]harnessThreadText, len(prefix.Texts))
		for i, text := range prefix.Texts {
			textContents[i] = harnessThreadText{Type: "text", Text: text}
		}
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
