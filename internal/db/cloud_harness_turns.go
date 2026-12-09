package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/yourbatis"
)

const HarnessModelAttempts = 3

type HarnessTurnRef struct {
	UUID             string `json:"turn_uuid"`
	OrganizationUUID string `json:"organization_uuid"`
	WorkspaceUUID    string `json:"workspace_uuid"`
	SessionUUID      string `json:"session_uuid"`
	ThreadUUID       string `json:"thread_uuid,omitempty"`
}

func (r HarnessTurnRef) EffectiveThreadUUID() string {
	if r.ThreadUUID != "" {
		return r.ThreadUUID
	}
	return r.SessionUUID
}

func (r HarnessTurnRef) normalized() HarnessTurnRef {
	r.ThreadUUID = r.EffectiveThreadUUID()
	return r
}

type HarnessTurnLease struct {
	Ref             HarnessTurnRef
	CodeSessionUUID string
	Epoch           int64
}

func (l HarnessTurnLease) normalized() HarnessTurnLease {
	l.Ref = l.Ref.normalized()
	return l
}

type HarnessTurnDelivery struct {
	InputUUID string
	TaskUUID  string
	ToolUUID  string
	Kind      string
}

type HarnessTurnClaim struct {
	Lease          HarnessTurnLease
	Session        Session
	CodeSession    CodeSession
	State          string
	TurnNumber     int
	StepNumber     int
	InputEventUUID string
	ParentTurnUUID string
	Subagent       *SessionThread
	Task           HarnessTask
	Watermark      HarnessThreadWatermark
	Superseded     bool
}

func (c HarnessTurnClaim) RootTurnUUID() string {
	if c.ParentTurnUUID != "" {
		return c.ParentTurnUUID
	}
	return c.Lease.Ref.UUID
}

type HarnessModelPhase uint8

const (
	HarnessModelStart HarnessModelPhase = iota + 1
	HarnessModelEnd
	HarnessModelError
	HarnessModelThinking
)

type HarnessModelCompletion struct {
	Message             harness.AssistantMessage
	Pending             harness.Work
	UserText            string
	UserBlocks          []harness.UserContentBlock
	InjectedMessages    []harness.MessageWithID
	Compact             bool
	PreCompactionTokens int64
	CompactionSummary   string
	TokenAnchor         *HarnessTokenAnchor
}

func (r harnessTurnRow) isChild() bool {
	return r.ThreadUUID != r.SessionUUID
}

func (r harnessTurnRow) reference(scope HarnessTurnRef) HarnessTurnRef {
	threadUUID := r.ThreadUUID
	if threadUUID == "" {
		threadUUID = scope.EffectiveThreadUUID()
	}
	return HarnessTurnRef{
		UUID:             r.UUID,
		OrganizationUUID: scope.OrganizationUUID,
		WorkspaceUUID:    scope.WorkspaceUUID,
		SessionUUID:      r.SessionUUID,
		ThreadUUID:       threadUUID,
	}
}

func (r harnessTurnRow) active() bool {
	switch r.State {
	case "pending", "running", HarnessWaitingChoice, HarnessWaitingTool, HarnessWaitingSubagent:
		return true
	default:
		return false
	}
}

func (d *DB) HarnessTurnState(ctx context.Context, ref HarnessTurnRef) (string, error) {
	turn, found, err := NewCloudHarnessMapper(d.mapperDB).Find(ctx, ref.normalized())
	if err == nil && !found {
		err = ErrNotFound
	}
	return turn.State, err
}

func (d *DB) ClaimHarnessTurn(ctx context.Context, ref HarnessTurnRef, delivery HarnessTurnDelivery, tokenHash string, leaseUntil time.Time) (HarnessTurnClaim, error) {
	ref = ref.normalized()
	session, found, err := d.GetSessionByUUID(ctx, ref.WorkspaceUUID, ref.SessionUUID)
	if err != nil {
		return HarnessTurnClaim{}, err
	}
	if !found {
		return HarnessTurnClaim{}, ErrNotFound
	}
	var claim HarnessTurnClaim
	err = d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		var txErr error
		claim, txErr = claimHarnessTurnTx(ctx, executor, ref, delivery, session.ExternalID, tokenHash, leaseUntil)
		return txErr
	})
	return claim, err
}

func claimHarnessTurnTx(ctx context.Context, executor yourbatis.Executor, ref HarnessTurnRef, delivery HarnessTurnDelivery, sessionID, tokenHash string, leaseUntil time.Time) (HarnessTurnClaim, error) {
	session, err := lockSessionForEvents(ctx, NewSessionMapper(executor), ref.WorkspaceUUID, sessionID)
	if err != nil {
		return HarnessTurnClaim{}, err
	}
	if !harnessSessionMatches(session, ref) {
		return HarnessTurnClaim{}, ErrInvalidState
	}
	if _, _, err := NewCodeSessionMapper(executor).LockLatestInputState(ctx, session.WorkspaceUUID, session.UUID); err != nil {
		return HarnessTurnClaim{}, err
	}
	mapper := NewCloudHarnessMapper(executor)
	row, err := lockHarnessDelivery(ctx, mapper, NewHarnessTurnMapper(executor), ref.normalized(), delivery)
	if err != nil {
		return HarnessTurnClaim{}, err
	}
	if row.State == "completed" || row.State == "failed" || row.State == HarnessWaitingChoice || row.State == HarnessWaitingSubagent || row.State == HarnessInterrupted {
		return HarnessTurnClaim{State: row.State}, nil
	}
	if row.ResumeInputUUID != nil && delivery.InputUUID != *row.ResumeInputUUID {
		return HarnessTurnClaim{}, ErrInvalidState
	}
	task := row.task(ref)
	if task.UUID != delivery.TaskUUID {
		return HarnessTurnClaim{Task: task, Superseded: true}, nil
	}
	if (delivery.Kind != "" && task.Kind != delivery.Kind) || (delivery.ToolUUID != "" && task.ToolUUID != delivery.ToolUUID) {
		return HarnessTurnClaim{}, ErrInvalidState
	}
	ref = task.Ref
	code, err := NewCodeSessionMapper(executor).FindLatestBySessionExternalID(ctx, ref.WorkspaceUUID, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return HarnessTurnClaim{}, ErrWorkerEpochMismatch
	}
	if err != nil {
		return HarnessTurnClaim{}, err
	}
	epoch, err := mapper.GrantModelLease(ctx, harnessClaimParams{
		Ref: ref, CodeSessionUUID: code.UUID, TokenHash: tokenHash, LeaseUntil: leaseUntil,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return HarnessTurnClaim{}, ErrWorkerEpochMismatch
	}
	if err != nil {
		return HarnessTurnClaim{}, err
	}
	lease := HarnessTurnLease{Ref: ref, CodeSessionUUID: code.UUID, Epoch: epoch}
	subagent, err := harnessSubagentThread(ctx, executor, ref, row)
	if err != nil {
		return HarnessTurnClaim{}, err
	}
	count, err := mapper.Claim(ctx, harnessLeaseParams{Lease: lease, LeaseUntil: leaseUntil})
	if err := requireHarnessLease(count, err); err != nil {
		return HarnessTurnClaim{}, err
	}
	convMapper := NewHarnessConversationMapper(executor)
	if _, err := convMapper.EnsureRoot(ctx, harnessRootKey(ref)); err != nil {
		return HarnessTurnClaim{}, err
	}
	wmRow, wmFound, err := convMapper.FindWatermark(ctx, harnessThreadKey{
		Scope: ref.conversationScope(),
		UUID:  ref.EffectiveThreadUUID(),
	})
	if err != nil {
		return HarnessTurnClaim{}, err
	}
	var watermark HarnessThreadWatermark
	if wmFound {
		watermark = watermarkFromRow(wmRow)
	}
	var parentTurnUUID string
	if row.ParentTurnUUID != nil {
		parentTurnUUID = *row.ParentTurnUUID
	}
	return HarnessTurnClaim{
		Lease:          lease,
		Session:        session,
		CodeSession:    code.session(),
		State:          "running",
		TurnNumber:     row.TurnNumber,
		StepNumber:     row.StepNumber,
		InputEventUUID: row.historyInputID(),
		ParentTurnUUID: parentTurnUUID,
		Subagent:       subagent,
		Task:           task,
		Watermark:      watermark,
	}, nil
}

func lockHarnessDelivery(ctx context.Context, mapper CloudHarnessMapper, turns HarnessTurnMapper, ref HarnessTurnRef, delivery HarnessTurnDelivery) (harnessTurnRow, error) {
	current, found, err := mapper.LockCurrentTurn(ctx, ref)
	if err != nil || found && current.UUID == ref.UUID {
		return current, err
	}
	if delivery.TaskUUID != "" {
		return harnessTurnRow{}, ErrNotFound
	}
	if !current.active() {
		first, pending, err := turns.FindFirstPending(ctx, ref)
		if err != nil {
			return harnessTurnRow{}, err
		}
		if !pending {
			return harnessTurnRow{}, ErrNotFound
		}
		if first == ref.UUID {
			row, err := mapper.CreateForInput(ctx, ref)
			if err != nil {
				return harnessTurnRow{}, mapNoRows(err)
			}
			return row, requireHarnessLease(turns.SetQueuedState(ctx, ref, harnessTurnClaimed))
		}
	}
	turn, found, err := turns.Find(ctx, ref)
	if err != nil {
		return harnessTurnRow{}, err
	}
	if found && turn.State == harnessTurnQueued {
		return harnessTurnRow{}, ErrWorkerEpochMismatch
	}
	return harnessTurnRow{}, ErrNotFound
}

func harnessSessionMatches(session Session, ref HarnessTurnRef) bool {
	return session.UUID == ref.SessionUUID && session.OrganizationUUID == ref.OrganizationUUID &&
		session.ExecutionRuntime == sessioncontract.CloudHarnessRuntime && session.ArchivedAt == nil && session.Status != "terminated"
}

func (d *DB) RenewHarnessTurn(ctx context.Context, lease HarnessTurnLease, leaseUntil time.Time) error {
	lease = lease.normalized()
	params := harnessLeaseParams{Lease: lease, LeaseUntil: leaseUntil}
	return d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewCloudHarnessMapper(executor)
		if err := requireHarnessLease(mapper.RenewModelLease(ctx, params)); err != nil {
			return err
		}
		return requireHarnessLease(mapper.RenewTurn(ctx, params))
	})
}

func (d *DB) ReleaseHarnessTurn(ctx context.Context, lease HarnessTurnLease) error {
	lease = lease.normalized()
	return d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewCloudHarnessMapper(executor)
		if err := mapper.RevokeModelLease(ctx, lease); err != nil {
			return err
		}
		return requireHarnessLease(mapper.ReleaseTurn(ctx, lease))
	})
}

func requireHarnessLease(count int64, err error) error {
	if err == nil && count != 1 {
		return ErrWorkerEpochMismatch
	}
	return err
}

func (d *DB) RecordHarnessModelEvents(ctx context.Context, lease HarnessTurnLease, codeSession CodeSession, phase HarnessModelPhase, events []SessionEvent, completion *HarnessModelCompletion) ([]SessionEvent, error) {
	lease = lease.normalized()
	var stored []SessionEvent
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		var txErr error
		stored, txErr = recordHarnessEventsTx(ctx, executor, lease, codeSession, phase, events, completion)
		return txErr
	})
	if err != nil {
		return nil, err
	}
	return stored, nil
}

func recordHarnessEventsTx(ctx context.Context, executor yourbatis.Executor, lease HarnessTurnLease, codeSession CodeSession, phase HarnessModelPhase, events []SessionEvent, completion *HarnessModelCompletion) ([]SessionEvent, error) {
	ref := lease.Ref
	session, err := lockSessionForEvents(ctx, NewSessionMapper(executor), ref.WorkspaceUUID, codeSession.SessionExternalID)
	if err != nil {
		return nil, err
	}
	if !harnessSessionMatches(session, ref) || codeSession.UUID != lease.CodeSessionUUID {
		return nil, ErrWorkerEpochMismatch
	}
	mapper := NewCloudHarnessMapper(executor)
	if _, err := mapper.LockModelLease(ctx, lease); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = ErrWorkerEpochMismatch
		}
		return nil, err
	}
	if phase == HarnessModelStart {
		if err := requireHarnessLease(mapper.StartModel(ctx, lease)); err != nil {
			return nil, err
		}
	}
	row, found, err := mapper.Lock(ctx, ref)
	if err != nil {
		return nil, err
	}
	if !found || row.WorkerEpoch != lease.Epoch || row.State != "running" {
		return nil, ErrWorkerEpochMismatch
	}

	var confirmed []SessionEvent
	if phase == HarnessModelStart && row.TaskKind == "" && !row.isChild() {
		confirmed, err = confirmHarnessModelInputTx(ctx, executor, session, row, events)
		if err != nil {
			return nil, err
		}
	}
	batch, err := insertSessionHistoryTx(ctx, executor, session, events)
	if err != nil {
		return nil, err
	}
	if phase == HarnessModelStart || phase == HarnessModelThinking {
		return append(confirmed, batch.Events...), nil
	}
	if row.TaskKind == HarnessCompactionTask {
		return completeHarnessCompactionTx(ctx, executor, session, codeSession, lease, row, phase, batch.Events, completion)
	}
	if phase == HarnessModelEnd {
		if completion == nil {
			return nil, ErrInvalidState
		}
		handled, resultEvents, err := recordHarnessModelEndTx(ctx, executor, session, codeSession, lease, row, batch.Events, *completion)
		if err != nil || handled {
			return resultEvents, err
		}
	}
	if row.isChild() && (phase == HarnessModelEnd || row.Attempts >= HarnessModelAttempts) {
		extra, err := completeHarnessSubagentTx(ctx, executor, session, codeSession, lease, row, completion)
		return append(batch.Events, extra...), err
	}
	return finishHarnessEventsTx(ctx, executor, session, lease, row, phase, batch.Events)
}

func recordHarnessModelEndTx(ctx context.Context, executor yourbatis.Executor, session Session, codeSession CodeSession, lease HarnessTurnLease, row harnessTurnRow, stored []SessionEvent, completion HarnessModelCompletion) (bool, []SessionEvent, error) {
	tools, err := recordHarnessModelHistory(ctx, executor, session.ExternalID, lease.Ref, row, completion)
	if err != nil {
		return false, nil, err
	}
	mapper := NewCloudHarnessMapper(executor)
	shouldCompact := completion.Compact && row.canAutoCompact()
	switch completion.Pending.(type) {
	case harness.UserChoiceWork:
		if row.isChild() {
			return false, nil, ErrInvalidState
		}
		if err := markHarnessCompactAfterToolsTx(ctx, mapper, lease, shouldCompact, completion.PreCompactionTokens); err != nil {
			return false, nil, err
		}
		waiting, err := parkHarnessChoiceTx(ctx, executor, session, codeSession, lease, row, tools, stored)
		return true, append(stored, waiting...), err
	case harness.ApprovalWork:
		if err := markHarnessCompactAfterToolsTx(ctx, mapper, lease, shouldCompact, completion.PreCompactionTokens); err != nil {
			return false, nil, err
		}
		waiting, err := parkHarnessChoiceTx(ctx, executor, session, codeSession, lease, row, tools, stored)
		return true, append(stored, waiting...), err
	case harness.ToolWork:
		if err := markHarnessCompactAfterToolsTx(ctx, mapper, lease, shouldCompact, completion.PreCompactionTokens); err != nil {
			return false, nil, err
		}
		first := tools[0]
		for _, tool := range tools {
			if !tool.IsAsyncExecute() {
				first = tool
				break
			}
		}
		return true, stored, checkpointHarnessTool(ctx, mapper, lease, first, "pending")
	}
	if !shouldCompact {
		return false, nil, nil
	}
	if !row.isChild() && !slices.ContainsFunc(stored, func(event SessionEvent) bool { return event.EventType == "agent.message" }) {
		return false, nil, ErrInvalidState
	}
	report := ""
	if row.isChild() {
		report = completion.Message.Text
	}
	err = startHarnessCompactionTx(ctx, mapper, harnessStartCompactionParams{
		Lease:               lease,
		TaskUUID:            uuid.NewString(),
		CompactContinue:     false,
		PreCompactionTokens: completion.PreCompactionTokens,
		Report:              report,
	})
	return true, stored, err
}

func markHarnessCompactAfterToolsTx(ctx context.Context, mapper CloudHarnessMapper, lease HarnessTurnLease, shouldCompact bool, tokens int64) error {
	if !shouldCompact {
		return nil
	}
	return requireHarnessLease(mapper.MarkCompactAfterTools(ctx, harnessCompactionMarkParams{
		Lease: lease, PreCompactionTokens: tokens,
	}))
}

func confirmHarnessModelInputTx(ctx context.Context, executor yourbatis.Executor, session Session, row harnessTurnRow, events []SessionEvent) ([]SessionEvent, error) {
	mapper := NewSessionEventMapper(executor)
	input, err := mapper.FindByUUID(ctx, session.WorkspaceUUID, session.UUID, row.InputEventUUID)
	if err != nil {
		return nil, err
	}
	index := slices.IndexFunc(events, func(event SessionEvent) bool {
		return event.EventType == "span.model_request_start" && !event.ProcessedAt.IsZero()
	})
	if index >= 0 {
		return confirmHarnessInputTx(ctx, mapper, input, events[index].ProcessedAt)
	}
	return confirmHarnessInputTx(ctx, mapper, input, time.Now().UTC())
}

func finishHarnessEventsTx(ctx context.Context, executor yourbatis.Executor, session Session, lease HarnessTurnLease, row harnessTurnRow, phase HarnessModelPhase, stored []SessionEvent) ([]SessionEvent, error) {
	mapper := NewCloudHarnessMapper(executor)
	result := harnessFinishParams{Lease: lease, State: "pending"}
	stopReason := ""
	if phase == HarnessModelEnd {
		index := slices.IndexFunc(stored, func(event SessionEvent) bool { return event.EventType == "agent.message" })
		if index < 0 {
			return nil, ErrInvalidState
		}
		result.State, stopReason = "completed", "end_turn"
	} else if row.Attempts >= HarnessModelAttempts {
		if err := settleFailedHarnessHistory(ctx, executor, lease.Ref, row); err != nil {
			return nil, err
		}
		result.State, stopReason = "failed", "retries_exhausted"
	}
	if err := requireHarnessLease(mapper.Finish(ctx, result)); err != nil {
		return nil, err
	}
	if err := mapper.RevokeModelLease(ctx, lease); err != nil {
		return nil, err
	}
	if stopReason == "" {
		return stored, nil
	}
	settled, err := settleHarnessTurnTx(ctx, executor, session, row.InputEventUUID, stopReason, time.Time{})
	return append(stored, settled...), err
}

func settleHarnessTurnTx(ctx context.Context, executor yourbatis.Executor, session Session, turnUUID, stopReason string, at time.Time) ([]SessionEvent, error) {
	if err := NewHarnessTurnMapper(executor).Delete(ctx, harnessTurnRef(session, turnUUID)); err != nil {
		return nil, err
	}
	mapper := NewSessionEventMapper(executor)
	input, err := mapper.FindByUUID(ctx, session.WorkspaceUUID, session.UUID, turnUUID)
	if err != nil {
		return nil, err
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	result, err := confirmHarnessInputTx(ctx, mapper, input, at)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(sessionStatusPayload{StopReason: &sessionStopReason{Type: stopReason}})
	if err != nil {
		return nil, err
	}
	batch, err := insertSessionHistoryTx(ctx, executor, session, []SessionEvent{{
		UUID: uuid.NewString(), ExternalID: derivedStatusEventID(input.ExternalID, "session.status_idle"),
		EventType: "session.status_idle", Payload: payload, CreatedAt: at, ProcessedAt: at,
	}})
	if err != nil {
		return nil, err
	}
	events := append(result, batch.Events...)
	if !slices.ContainsFunc(batch.Events, func(event SessionEvent) bool { return event.EventType == "session.status_idle" }) {
		return events, nil
	}
	if session.BudgetReachedAt != nil || session.Status == "terminated" {
		return events, nil
	}
	session.Status = "idle"
	nextTurnUUID, hasNext, err := NewHarnessTurnMapper(executor).FindFirstPending(ctx, harnessTurnRef(session, ""))
	if err != nil || !hasNext {
		return events, err
	}
	nextInput, err := mapper.FindByUUID(ctx, session.WorkspaceUUID, session.UUID, nextTurnUUID)
	if err != nil {
		return nil, err
	}
	running, err := insertSessionHistoryTx(ctx, executor, session, []SessionEvent{{
		UUID: uuid.NewString(), ExternalID: derivedStatusEventID(nextInput.ExternalID, "session.status_running"),
		EventType: "session.status_running", CreatedAt: at, ProcessedAt: at,
	}})
	if err != nil {
		return nil, err
	}
	return append(events, running.Events...), nil
}

func confirmHarnessInputTx(ctx context.Context, mapper SessionEventMapper, input sessionEventRow, at time.Time) ([]SessionEvent, error) {
	if input.ProcessedAt != nil {
		return nil, nil
	}
	processed, applied, err := mapper.MarkInputProcessed(ctx, input.WorkspaceUUID, input.SessionExternalID, input.ExternalID, at)
	if err != nil || !applied {
		return nil, err
	}
	return []SessionEvent{processed.event()}, nil
}
