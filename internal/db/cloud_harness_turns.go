package db

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/tracecontext"
	"github.com/superduck-ai/yourbatis"
	"math/big"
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
	LedgerArm         *HarnessLLMAttempt   `json:"-"`
	DirectDelivery    bool                 `json:"-"`
	LedgerReplay      *HarnessLedgerReplay `json:"-"`
	LedgerAttemptUUID string               `json:"-"`
	Ref               HarnessTurnRef
	CodeSessionUUID   string
	Epoch             int64
}

func (l HarnessTurnLease) normalized() HarnessTurnLease {
	l.Ref = l.Ref.normalized()
	return l
}

type HarnessTurnDelivery struct {
	FromTurnsQueue bool
	RedisLease     bool
	WorkerID       string
	InputUUID      string
	TaskUUID       string
	ToolUUID       string
	Kind           string
}

type HarnessTurnClaim struct {
	Attempts          int
	RecoveryScheduled bool
	Lease             HarnessTurnLease
	Session           Session
	CodeSession       CodeSession
	State             string
	TurnNumber        int
	StepNumber        int
	InputEventUUID    string
	ParentTurnUUID    string
	DelegationPrompt  string
	Subagent          *SessionThread
	Task              HarnessTask
	Watermark         HarnessThreadWatermark
	TraceAnchor       HarnessTraceAnchor
	LLMRetry          *HarnessLLMRetryState
	HitMaxTokens      bool
	TurnContinuations int
	ContinueMessages  []HarnessContinuationMessage
	Superseded        bool
	StatusEvents      []SessionEvent
}

func (c HarnessTurnClaim) CanContinueTurn() bool {
	return c.TurnContinuations < HarnessMaxTurnContinuations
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
	HarnessModelDeferRetry
	HarnessModelTerminalError
	HarnessModelRejected
	HarnessModelRetryBlocked
	HarnessModelDrained
	HarnessModelStepFailure
)

type HarnessStepSummary struct {
	Facts              HarnessSummaryFacts
	ThreadID           harness.ThreadID
	CompactionID       string
	Summary            string
	UpToSeq            int64
	RetainedToolPrunes []harness.ToolPruneTarget
}

type HarnessModelCompletion struct {
	Facts               harness.EventFacts
	SummaryModel        harness.SummaryModel
	StepSummary         *HarnessStepSummary
	Message             harness.AssistantMessage
	Pending             harness.Work
	UserText            string
	UserBlocks          []harness.UserContentBlock
	UserInputResolved   bool
	RequestHeader       *harness.MessageWithID
	InjectedMessages    []harness.MessageWithID
	ContinueMessages    []harness.MessageWithID
	Compact             bool
	HitMaxTokens        bool
	PreCompactionTokens int64
	CompactionSummary   string
	CompactedThroughSeq int64
	TokenAnchor         *HarnessTokenAnchor
	DeferredRetry       *HarnessLLMRetryState
	ErrorType           string
	RejectReason        string
	FormatUsage         func(SessionUsageTotals, json.RawMessage) json.RawMessage
	UsageSynced         *bool
	NeedsBudgetCheck    *bool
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
	case "pending", "running", HarnessWaitingChoice, HarnessWaitingTool, HarnessWaitingSubagent, HarnessWaitingBudget:
		return true
	default:
		return false
	}
}

func (d *DB) HarnessCurrentTurnState(ctx context.Context, sessionUUID, threadUUID string) (string, bool, error) {
	ref := HarnessTurnRef{SessionUUID: sessionUUID, ThreadUUID: threadUUID}.normalized()
	row, found, err := NewCloudHarnessMapper(d.mapperDB).FindCurrentTurn(ctx, ref)
	if err != nil || !found {
		return "", false, err
	}
	return row.State, true, nil
}

func (d *DB) HarnessTurnState(ctx context.Context, ref HarnessTurnRef) (string, error) {
	state, _, err := d.HarnessTurnStateAndEpoch(ctx, ref)
	return state, err
}

func (d *DB) HarnessTurnStateAndEpoch(ctx context.Context, ref HarnessTurnRef) (string, int64, error) {
	turn, found, err := NewCloudHarnessMapper(d.mapperDB).Find(ctx, ref.normalized())
	if err == nil && !found {
		err = ErrNotFound
	}
	return turn.State, turn.WorkerEpoch, err
}

type HarnessClaimConflict struct {
	Reason         string
	RemainingLease time.Duration
}

func (e *HarnessClaimConflict) Error() string { return ErrWorkerEpochMismatch.Error() }
func (e *HarnessClaimConflict) Unwrap() error { return ErrWorkerEpochMismatch }

func (r harnessTurnRow) isRedisLease() bool {
	return r.LeaseTokenHash != nil && !r.HasLeaseExpiry
}

func (r harnessTurnRow) claimConflictError() error {
	if r.isRedisLease() {
		return &HarnessClaimConflict{Reason: "model_lease_held"}
	}
	if r.ModelLeaseMS > 0 {
		return &HarnessClaimConflict{Reason: "model_lease_held", RemainingLease: time.Duration(r.ModelLeaseMS) * time.Millisecond}
	}
	return &HarnessClaimConflict{Reason: "lease_grant_rejected"}
}

type HarnessClaimFailure struct {
	Phase string
	Cause error
}

func (e *HarnessClaimFailure) Error() string { return e.Cause.Error() }
func (e *HarnessClaimFailure) Unwrap() error { return e.Cause }

func (e *HarnessClaimFailure) BeforeCommit() bool {
	return e.Phase == "begin" || e.Phase == "transaction"
}

func claimFailure(ctx context.Context, phase string, err error) error {
	if err == nil || ctx.Err() == nil {
		return err
	}
	return &HarnessClaimFailure{Phase: phase, Cause: err}
}

func (d *DB) ClaimHarnessTurn(ctx context.Context, ref HarnessTurnRef, delivery HarnessTurnDelivery, tokenHash string, leaseUntil time.Time) (HarnessTurnClaim, error) {
	ref = ref.normalized()
	var claim HarnessTurnClaim
	phase := "begin"
	if _, paused := ctx.(interface{ PauseClaim(string) }); !paused && canFastClaimQueuedRoot(ref, delivery) {
		fastClaim, ok, fastErr := d.claimQueuedRootFast(ctx, ref, delivery, tokenHash, leaseUntil)
		if fastErr != nil {
			return HarnessTurnClaim{}, claimFailure(ctx, "transaction", fastErr)
		}
		if ok {
			claim = fastClaim
			phase = "commit"
			return claim, claimFailure(ctx, phase, nil)
		}
	}
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		phase = "transaction"
		var txErr error
		claim, txErr = claimHarnessTurnTx(ctx, executor, ref, delivery, tokenHash, leaseUntil)
		if txErr == nil {
			phase = "commit"
		}
		return txErr
	})
	if err != nil && claim.RecoveryScheduled {
		claim = HarnessTurnClaim{}
	}
	return claim, claimFailure(ctx, phase, err)
}

func canFastClaimQueuedRoot(ref HarnessTurnRef, delivery HarnessTurnDelivery) bool {
	return ref.ThreadUUID == ref.SessionUUID && delivery.TaskUUID == "" && delivery.Kind == "" && delivery.ToolUUID == ""
}

func newDefaultTraceAnchor() HarnessTraceAnchor {
	nowMs := time.Now().UTC().UnixMilli()
	return HarnessTraceAnchor{
		TraceID:          tracecontext.NewTraceID(),
		TurnSpanID:       tracecontext.NewSpanID(),
		Sampled:          true,
		TurnStartedAt:    nowMs,
		SegmentStartedAt: nowMs,
	}
}

func (d *DB) claimQueuedRootFast(ctx context.Context, ref HarnessTurnRef, delivery HarnessTurnDelivery, tokenHash string, leaseUntil time.Time) (HarnessTurnClaim, bool, error) {
	pgLeaseUntil, workerID := claimLeaseOptions(delivery, leaseUntil)
	traceAnchor := newDefaultTraceAnchor()
	row, err := NewCloudHarnessMapper(d.mapperDB).ClaimQueuedRootFast(ctx, harnessFastClaimParams{
		Ref:        ref,
		TokenHash:  tokenHash,
		LeaseUntil: pgLeaseUntil,
		WorkerID:   workerID,
		Trace:      traceAnchor,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return HarnessTurnClaim{}, false, nil
	}
	if err != nil {
		return HarnessTurnClaim{}, false, err
	}
	watermark, err := watermarkFromRow(row.watermarkRow())
	if err != nil {
		return HarnessTurnClaim{}, false, err
	}
	session := row.toSessionRow().session()
	code := row.toCodeSessionRow().session()
	return HarnessTurnClaim{
		Lease:          HarnessTurnLease{Ref: ref, CodeSessionUUID: code.UUID, Epoch: row.WorkerEpoch},
		Session:        session,
		CodeSession:    code,
		State:          "running",
		TurnNumber:     row.TurnNumber,
		StepNumber:     row.StepNumber,
		Attempts:       1,
		InputEventUUID: ref.UUID,
		Task:           HarnessTask{Ref: ref},
		Watermark:      watermark,
		TraceAnchor:    traceAnchor,
	}, true, nil
}

func (r harnessTurnRow) needsQueuedRecovery(delivery HarnessTurnDelivery) bool {
	if r.isRedisLease() {
		return false
	}
	return delivery.FromTurnsQueue && delivery.InputUUID == r.UUID && delivery.Kind == "" && delivery.TaskUUID == "" && delivery.ToolUUID == "" &&
		r.State == "running" && r.ResumeInputUUID == nil && r.TaskKind == "" && r.ModelLeaseMS == 0 && r.TurnLeaseMS == 0
}

func handoffExpiredTurn(ctx context.Context, executor yourbatis.Executor, session Session, mapper CloudHarnessMapper, ref HarnessTurnRef) (HarnessTurnClaim, error) {
	inputUUID, affected, err := scheduleHarnessRecovery(ctx, mapper, harnessExpiredRunningRow{SessionUUID: ref.SessionUUID, ThreadUUID: ref.ThreadUUID, TurnUUID: ref.UUID})
	if err != nil {
		return HarnessTurnClaim{}, err
	}
	if affected != 1 {
		return HarnessTurnClaim{}, ErrWorkerEpochMismatch
	}
	statusEvents, err := emitHarnessThreadStatusTx(ctx, executor, session, ref.EffectiveThreadUUID(), "session.thread_status_rescheduled", "rescheduled:"+ref.UUID+":"+inputUUID)
	if err != nil {
		return HarnessTurnClaim{}, err
	}
	return HarnessTurnClaim{RecoveryScheduled: true, Session: session, StatusEvents: statusEvents}, nil
}

func claimResultWatermark(ctx context.Context, executor yourbatis.Executor, ref HarnessTurnRef, claimed harnessClaimResultRow) (HarnessThreadWatermark, error) {
	if claimed.HasWatermark {
		return watermarkFromRow(claimed.watermarkRow())
	}
	return claimWatermark(ctx, NewHarnessConversationMapper(executor), ref)
}

func claimWatermark(ctx context.Context, mapper HarnessConversationMapper, ref HarnessTurnRef) (HarnessThreadWatermark, error) {
	key := harnessThreadKey{Scope: ref.conversationScope(), UUID: ref.EffectiveThreadUUID()}
	row, found, err := mapper.FindWatermark(ctx, key)
	if err != nil {
		return HarnessThreadWatermark{}, err
	}
	if !found && key.UUID == ref.SessionUUID {
		if _, err := mapper.EnsureRoot(ctx, key); err != nil {
			return HarnessThreadWatermark{}, err
		}
		row, found, err = mapper.FindWatermark(ctx, key)
	}
	if err != nil || !found {
		return HarnessThreadWatermark{}, err
	}
	return watermarkFromRow(row)
}

func claimHarnessTurnTx(ctx context.Context, executor yourbatis.Executor, ref HarnessTurnRef, delivery HarnessTurnDelivery, tokenHash string, leaseUntil time.Time) (HarnessTurnClaim, error) {
	sessionMapper := NewSessionMapper(executor)
	isChild := ref.ThreadUUID != ref.SessionUUID
	var (
		locked sessionRow
		found  bool
		err    error
	)
	if isChild {
		locked, found, err = sessionMapper.FindRawByUUID(ctx, ref.WorkspaceUUID, ref.SessionUUID)
		if err == nil && found && locked.Status == "rescheduling" {
			locked, found, err = sessionMapper.LockByUUID(ctx, ref.WorkspaceUUID, ref.SessionUUID)
		}
	} else {
		locked, found, err = sessionMapper.LockByUUID(ctx, ref.WorkspaceUUID, ref.SessionUUID)
	}
	if err != nil {
		return HarnessTurnClaim{}, err
	}
	if !found {
		return HarnessTurnClaim{}, ErrNotFound
	}
	session := locked.session()
	if !harnessSessionMatches(session, ref) {
		return HarnessTurnClaim{}, ErrInvalidState
	}
	code, codeFound, err := NewCodeSessionMapper(executor).FindLatestForClaim(ctx, session.WorkspaceUUID, session.UUID)
	if err != nil {
		return HarnessTurnClaim{}, err
	}
	mapper := NewCloudHarnessMapper(executor)
	row, err := lockHarnessDelivery(ctx, mapper, NewHarnessTurnMapper(executor), ref.normalized(), delivery)
	if err != nil {
		return HarnessTurnClaim{}, err
	}
	switch row.State {
	case "completed", "failed", HarnessWaitingChoice, HarnessWaitingSubagent, HarnessWaitingBudget, HarnessInterrupted:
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
	if row.needsQueuedRecovery(delivery) {
		return handoffExpiredTurn(ctx, executor, session, mapper, ref)
	}
	if !codeFound || code.SessionExternalID != session.ExternalID {
		return HarnessTurnClaim{}, &HarnessClaimConflict{Reason: "code_session_missing"}
	}
	pgLeaseUntil, workerID := claimLeaseOptions(delivery, leaseUntil)
	claimed, err := mapper.Claim(ctx, harnessClaimParams{
		Ref: ref, CodeSessionUUID: code.UUID, TokenHash: tokenHash, LeaseUntil: pgLeaseUntil, WorkerID: workerID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return HarnessTurnClaim{}, row.claimConflictError()
	}
	if err != nil {
		return HarnessTurnClaim{}, err
	}
	epoch := claimed.WorkerEpoch
	lease := HarnessTurnLease{Ref: ref, CodeSessionUUID: code.UUID, Epoch: epoch}
	subagent, err := harnessSubagentThread(ctx, executor, ref, row)
	if err != nil {
		return HarnessTurnClaim{}, err
	}
	statusEvents, err := emitClaimRunningStatusTx(ctx, executor, &session, subagent, ref, epoch)
	if err != nil {
		return HarnessTurnClaim{}, err
	}
	watermark, err := claimResultWatermark(ctx, executor, ref, claimed)
	if err != nil {
		return HarnessTurnClaim{}, err
	}
	parentTurnUUID, delegation, err := claimDelegation(ctx, executor, ref, row)
	if err != nil {
		return HarnessTurnClaim{}, err
	}
	return HarnessTurnClaim{
		Lease:             lease,
		Session:           session,
		CodeSession:       code.session(),
		State:             "running",
		TurnNumber:        row.TurnNumber,
		StepNumber:        row.StepNumber,
		Attempts:          row.Attempts + 1,
		InputEventUUID:    row.historyInputID(),
		ParentTurnUUID:    parentTurnUUID,
		DelegationPrompt:  delegation,
		Subagent:          subagent,
		Task:              task,
		Watermark:         watermark,
		TraceAnchor:       row.traceAnchor(),
		LLMRetry:          row.llmRetry(task),
		HitMaxTokens:      row.HitMaxTokens,
		TurnContinuations: row.TurnContinuations,
		ContinueMessages:  row.continueMessages(task),
		StatusEvents:      statusEvents,
	}, nil
}

func claimLeaseOptions(delivery HarnessTurnDelivery, leaseUntil time.Time) (*time.Time, *string) {
	var pgLeaseUntil *time.Time
	if !delivery.RedisLease && !leaseUntil.IsZero() {
		pgLeaseUntil = &leaseUntil
	}
	var workerID *string
	if delivery.WorkerID != "" {
		workerID = &delivery.WorkerID
	}
	return pgLeaseUntil, workerID
}

func emitClaimRunningStatusTx(ctx context.Context, executor yourbatis.Executor, session *Session, subagent *SessionThread, ref HarnessTurnRef, epoch int64) ([]SessionEvent, error) {
	if session.Status != "rescheduling" && (subagent == nil || subagent.Status != "rescheduling") {
		return nil, nil
	}
	events, err := emitHarnessThreadStatusTx(ctx, executor, *session, ref.EffectiveThreadUUID(), "session.thread_status_running", fmt.Sprintf("running:%s:%d", ref.UUID, epoch))
	if err != nil {
		return nil, err
	}
	if len(events) > 0 {
		session.Status = "running"
	}
	return events, nil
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
			traceAnchor, err := resolveQueuedTurnTraceAnchor(ctx, turns, ref)
			if err != nil {
				return harnessTurnRow{}, err
			}
			row, err := mapper.CreateForInput(ctx, harnessCreateTurnParams{Ref: ref, Trace: traceAnchor})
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
		return harnessTurnRow{}, &HarnessClaimConflict{Reason: "turn_queued"}
	}
	return harnessTurnRow{}, ErrNotFound
}

func harnessSessionMatches(session Session, ref HarnessTurnRef) bool {
	return session.UUID == ref.SessionUUID && session.OrganizationUUID == ref.OrganizationUUID &&
		session.ExecutionRuntime == sessioncontract.CloudHarnessRuntime && session.ArchivedAt == nil && session.Status != "terminated"
}

func (d *DB) RenewHarnessTurn(ctx context.Context, lease HarnessTurnLease, leaseUntil time.Time) error {
	return d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		return renewHarnessTurnTx(ctx, executor, lease.normalized(), leaseUntil)
	})
}

func renewHarnessTurnTx(ctx context.Context, executor yourbatis.Executor, lease HarnessTurnLease, leaseUntil time.Time) error {
	mapper := NewCloudHarnessMapper(executor)
	if err := lockHarnessModelLease(ctx, mapper, lease); err != nil {
		return err
	}
	return requireHarnessLease(mapper.RenewTurn(ctx, harnessLeaseParams{Lease: lease, LeaseUntil: &leaseUntil}))
}

func (d *DB) HarnessModelReleased(ctx context.Context, lease HarnessTurnLease, task HarnessTask) (bool, error) {
	lease = lease.normalized()
	row, found, err := NewCloudHarnessMapper(d.mapperDB).LockCurrentTurn(ctx, lease.Ref)
	if err != nil || !found {
		return false, err
	}
	return row.UUID == lease.Ref.UUID && row.State == "pending" && row.WorkerEpoch == lease.Epoch && row.LeaseTokenHash == nil && row.ModelLeaseMS == 0 && row.LLMRetryRaw == nil && (!row.WakePending || row.ResumeInputKind == HarnessTurnRecovery) && row.task(lease.Ref).SameIdentity(task), nil
}

func (d *DB) AbandonUnstartedHarnessClaim(ctx context.Context, sessionID string, lease HarnessTurnLease, tokenHash string) (bool, error) {
	if tokenHash == "" || lease.Epoch <= 0 {
		return false, nil
	}
	var count int64
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		session, err := lockSessionForEvents(ctx, NewSessionMapper(executor), lease.Ref.WorkspaceUUID, sessionID)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if !harnessSessionMatches(session, lease.Ref) {
			return nil
		}
		count, err = NewCloudHarnessMapper(executor).AbandonUnstartedClaim(ctx, harnessAbandonParams{Lease: lease.normalized(), TokenHash: tokenHash})
		return err
	})
	return err == nil && count == 1, err
}

func (d *DB) ReleaseHarnessTurn(ctx context.Context, lease HarnessTurnLease) error {
	return d.releaseHarnessTurn(ctx, lease, false)
}

func (d *DB) HandoffHarnessTurn(ctx context.Context, lease HarnessTurnLease) error {
	return d.releaseHarnessTurn(ctx, lease, true)
}

func (d *DB) releaseHarnessTurn(ctx context.Context, lease HarnessTurnLease, handoff bool) error {
	lease = lease.normalized()
	return d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		return requireHarnessLease(NewCloudHarnessMapper(executor).ReleaseTurn(ctx, lease, handoff))
	})
}

func (d *DB) SaveHarnessLLMRetry(ctx context.Context, lease HarnessTurnLease, state HarnessLLMRetryState) error {
	lease = lease.normalized()
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewCloudHarnessMapper(executor)
		if err := lockHarnessModelLease(ctx, mapper, lease); err != nil {
			return err
		}
		return requireHarnessLease(mapper.SaveLLMRetry(ctx, harnessLLMRetryParams{
			Lease:     lease,
			RetryJSON: string(raw),
		}))
	})
}

func lockHarnessModelLease(ctx context.Context, mapper CloudHarnessMapper, lease HarnessTurnLease) error {
	_, err := mapper.LockModelLease(ctx, lease)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrWorkerEpochMismatch
	}
	return err
}

func requireHarnessLease(count int64, err error) error {
	if err == nil && count != 1 {
		return ErrWorkerEpochMismatch
	}
	return err
}

var errRecoveredBudget = errors.New("recovered model usage reached budget")
var errMoreRecovery = errors.New("recheck budget after recovery batch")

func (d *DB) modelTransaction(ctx context.Context, key tokenSessionKey, run func(yourbatis.Executor) error) error {
	return d.modelThreadTransaction(ctx, key, "", run)
}

func (d *DB) modelThreadTransaction(ctx context.Context, key tokenSessionKey, threadUUID string, run func(yourbatis.Executor) error) error {
	for {
		var decision error
		err := d.tokenThreadTransaction(ctx, key, threadUUID, func(tx yourbatis.Executor) error {
			decision = run(tx)
			if errors.Is(decision, errMoreRecovery) || errors.Is(decision, errRecoveredBudget) {
				return nil
			}
			return decision
		})
		if err != nil {
			return err
		}
		if errors.Is(decision, errRecoveredBudget) {
			return ErrSessionBudgetReached
		}
		if !errors.Is(decision, errMoreRecovery) {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

func harnessModelMayEmitSessionStatus(phase HarnessModelPhase, completion *HarnessModelCompletion) bool {
	switch phase {
	case HarnessModelStart, HarnessModelThinking, HarnessModelRetryBlocked, HarnessModelDrained, HarnessModelDeferRetry:
		return false
	case HarnessModelEnd:
		if completion == nil {
			return false
		}
		if _, isTool := completion.Pending.(harness.ToolWork); isTool {
			return false
		}
		if len(completion.ContinueMessages) > 0 || completion.Compact {
			return false
		}
		return true
	default:
		return true
	}
}

func harnessModelNeedsWorkerLock(phase HarnessModelPhase, events []SessionEvent, completion *HarnessModelCompletion) bool {
	return sessionHistoryNeedsWorkerLock(sessioncontract.CloudHarnessRuntime, events) || harnessModelMayEmitSessionStatus(phase, completion)
}

func (d *DB) RecordHarnessModelEvents(ctx context.Context, lease HarnessTurnLease, codeSession CodeSession, phase HarnessModelPhase, events []SessionEvent, completion *HarnessModelCompletion) ([]SessionEvent, error) {
	lease = lease.normalized()
	if lease.LedgerReplay != nil && lease.LedgerAttemptUUID != "" {
		if err := d.waitForLedgerReplay(ctx, lease); err != nil {
			return nil, err
		}
	}
	threadScope := ""
	if lease.Ref.ThreadUUID != lease.Ref.SessionUUID && !harnessModelNeedsWorkerLock(phase, events, completion) {
		threadScope = lease.Ref.ThreadUUID
	}
	var stored []SessionEvent
	err := d.modelThreadTransaction(ctx, tokenSessionKey{WorkspaceUUID: lease.Ref.WorkspaceUUID, SessionID: codeSession.SessionExternalID}, threadScope, func(tx yourbatis.Executor) error {
		var txErr error
		stored, txErr = recordHarnessEventsTx(ctx, tx, lease, codeSession, phase, events, completion, d.RuntimeUSDPerHour())
		return txErr
	})
	if err != nil {
		return nil, err
	}
	return stored, nil
}

func recordHarnessEventsTx(ctx context.Context, executor yourbatis.Executor, lease HarnessTurnLease, codeSession CodeSession, phase HarnessModelPhase, events []SessionEvent, completion *HarnessModelCompletion, usdPerHour *big.Rat) ([]SessionEvent, error) {
	needWorkerLock := harnessModelNeedsWorkerLock(phase, events, completion)
	session, primary, worker, hasEventState, row, err := lockHarnessEventRecordTx(ctx, executor, lease, codeSession, phase, needWorkerLock)
	if err != nil {
		return nil, err
	}

	var confirmed []SessionEvent
	if shouldConfirmHarnessModelInput(phase, events) && row.TaskKind == "" && !row.isChild() {
		confirmed, err = confirmHarnessModelInputTx(ctx, executor, session, row, events)
		if err != nil {
			return nil, err
		}
	}
	events, err = bindHarnessLedgerEvents(ctx, executor, lease, events)
	if err != nil {
		return nil, err
	}
	var batch sessionEventBatchResult
	if hasEventState {
		batch, err = insertSessionHistoryWithStateTx(ctx, executor, &session, &primary, &worker, nil, events, usdPerHour)
	} else {
		batch, err = insertSessionHistoryTx(ctx, executor, &session, events, usdPerHour)
	}
	if err != nil {
		return nil, err
	}
	if completion != nil && completion.StepSummary != nil {
		if phase != HarnessModelThinking {
			return nil, ErrInvalidState
		}
		if err := saveHarnessStepSummary(ctx, executor, session, row.historyKey(lease.Ref), *completion.StepSummary, events, batch.Events); err != nil {
			return nil, err
		}
	}
	if phase == HarnessModelStart && lease.LedgerArm != nil {
		if err := armModelStart(ctx, executor, lease, batch.Events); err != nil {
			return nil, err
		}
	}
	if phase == HarnessModelStart || phase == HarnessModelThinking || phase == HarnessModelRetryBlocked {
		return append(confirmed, batch.Events...), nil
	}
	if phase == HarnessModelDrained {
		return batch.Events, finishHarnessModelTx(ctx, NewCloudHarnessMapper(executor), lease, phase, "pending")
	}
	if phase == HarnessModelDeferRetry {
		return deferHarnessModelRetryTx(ctx, NewCloudHarnessMapper(executor), lease, batch.Events, completion)
	}
	if row.TaskKind == HarnessCompactionTask {
		return completeHarnessCompactionTx(ctx, executor, &session, codeSession, lease, row, phase, batch.Events, completion, usdPerHour)
	}
	if phase == HarnessModelEnd && completion == nil {
		return nil, ErrInvalidState
	}
	modelEvent := harness.ModelOutcomeEvent{
		Outcome:     harnessModelOutcomeKind(phase),
		Attempts:    row.Attempts,
		MaxAttempts: HarnessModelAttempts,
	}
	if completion != nil {
		modelEvent.Pending = completion.Pending
		modelEvent.HasContinueMessages = len(completion.ContinueMessages) > 0
		modelEvent.CompactRequested = completion.Compact
	}
	decision, err := reduceHarnessTurn(row.turnState(true), modelEvent)
	if err != nil {
		return nil, err
	}
	var tools []HarnessTool
	if phase == HarnessModelEnd {
		tools, err = recordHarnessModelHistory(ctx, executor, lease.Ref, row, *completion)
		if err != nil {
			return nil, err
		}
	}
	result, err := applyHarnessModelDecisionTx(ctx, executor, &session, primary, worker, hasEventState, codeSession, lease, row, phase, batch.Events, completion, tools, decision, usdPerHour)
	if err != nil {
		return nil, err
	}
	if err := syncHarnessCompletionUsageTx(ctx, executor, &session, result, completion); err != nil {
		return nil, err
	}
	return result, nil
}

func syncHarnessCompletionUsageTx(ctx context.Context, executor yourbatis.Executor, session *Session, events []SessionEvent, completion *HarnessModelCompletion) error {
	if completion == nil || completion.FormatUsage == nil || len(events) == 0 {
		return nil
	}
	if !slices.ContainsFunc(events, func(e SessionEvent) bool {
		return e.EventType == "span.model_request_end" || e.EventType == "agent.tool_result" || e.EventType == "session.status_idle" || e.EventType == "session.thread_status_idle"
	}) {
		return nil
	}
	budgeted := len(session.Budget) > 0 && session.BudgetReachedAt == nil
	if budgeted {
		if _, _, err := syncSessionUsageTx(ctx, executor, session, completion.FormatUsage); err != nil {
			return err
		}
	}
	if completion.UsageSynced != nil {
		*completion.UsageSynced = true
	}
	if completion.NeedsBudgetCheck != nil {
		*completion.NeedsBudgetCheck = budgeted
	}
	return nil
}

func (d *DB) CheckHarnessModelRetry(ctx context.Context, lease HarnessTurnLease, codeSession CodeSession) error {
	return d.checkHarnessModelRetry(ctx, lease, codeSession, true)
}

func (d *DB) CheckHarnessModelLeaseRetry(ctx context.Context, lease HarnessTurnLease, codeSession CodeSession) error {
	return d.checkHarnessModelRetry(ctx, lease, codeSession, false)
}

func (d *DB) checkHarnessModelRetry(ctx context.Context, lease HarnessTurnLease, codeSession CodeSession, requireModelStarted bool) error {
	lease = lease.normalized()
	return d.modelTransaction(ctx, tokenSessionKey{WorkspaceUUID: lease.Ref.WorkspaceUUID, SessionID: codeSession.SessionExternalID}, func(tx yourbatis.Executor) error {
		session, err := lockHarnessModelSession(ctx, tx, lease, codeSession, true)
		if err != nil {
			return err
		}
		budgetErr := recoverAndCheckBudget(ctx, tx, session)
		if budgetErr != nil && !errors.Is(budgetErr, ErrSessionBudgetReached) && !errors.Is(budgetErr, errRecoveredBudget) && !errors.Is(budgetErr, errMoreRecovery) {
			return budgetErr
		}
		mapper := NewCloudHarnessMapper(tx)
		if requireModelStarted {
			if _, err = mapper.LockModelRetry(ctx, lease); errors.Is(err, sql.ErrNoRows) {
				return ErrWorkerEpochMismatch
			} else if err != nil {
				return err
			}
			return budgetErr
		}
		if err = lockHarnessModelLease(ctx, mapper, lease); err != nil {
			return err
		}
		row, found, err := mapper.Lock(ctx, lease.Ref)
		if err != nil {
			return err
		}
		if !found || row.WorkerEpoch != lease.Epoch || row.State != "running" {
			return ErrWorkerEpochMismatch
		}
		return budgetErr
	})
}

func recoverAndCheckBudget(ctx context.Context, tx yourbatis.Executor, session Session) error {
	if len(session.Budget) == 0 || session.BudgetReachedAt != nil {
		return checkHarnessModelBudget(ctx, tx, session)
	}
	pending, err := NewHarnessLLMMapper(tx).LockCosts(ctx, session.WorkspaceUUID, session.UUID)
	if err != nil {
		return err
	}
	if pending.Count != 1 && pending.Amount != "" {
		safe, err := pending.fitsBudget(ctx, tx, session)
		if err != nil || safe {
			return err
		}
		if pending.Count == 0 {
			return ErrSessionBudgetReached
		}
	}
	count, err := recoverHarnessUsageTx(ctx, tx, session, tokenRecoveryBatch)
	if err != nil {
		return err
	}
	err = checkHarnessModelBudget(ctx, tx, session)
	if count > 0 && errors.Is(err, ErrSessionBudgetReached) {
		return errRecoveredBudget
	}
	if err == nil && count == tokenRecoveryBatch {
		return errMoreRecovery
	}
	return err
}

func lockHarnessModelSession(ctx context.Context, executor yourbatis.Executor, lease HarnessTurnLease, codeSession CodeSession, tokenOnly bool) (Session, error) {
	ref := lease.Ref
	var session Session
	var err error
	if tokenOnly {
		session, err = lockTokenSession(ctx, executor, ref.WorkspaceUUID, codeSession.SessionExternalID)
	} else {
		session, err = lockSessionForEvents(ctx, NewSessionMapper(executor), ref.WorkspaceUUID, codeSession.SessionExternalID)
	}
	if err != nil {
		return Session{}, err
	}
	if !harnessSessionMatches(session, ref) || codeSession.UUID != lease.CodeSessionUUID {
		return Session{}, ErrWorkerEpochMismatch
	}
	return session, nil
}

func lockHarnessEventRecordTx(ctx context.Context, executor yourbatis.Executor, lease HarnessTurnLease, codeSession CodeSession, phase HarnessModelPhase, lockCodeSession bool) (Session, SessionThread, codeSessionInputStateRow, bool, harnessTurnRow, error) {
	var (
		session Session
		err     error
	)
	if !lockCodeSession && (lease.Ref.ThreadUUID != lease.Ref.SessionUUID || phase == HarnessModelStart) {
		row, found, findErr := NewSessionMapper(executor).FindRawByExternalID(ctx, lease.Ref.WorkspaceUUID, codeSession.SessionExternalID)
		if findErr != nil {
			return Session{}, SessionThread{}, codeSessionInputStateRow{}, false, harnessTurnRow{}, findErr
		}
		if !found {
			return Session{}, SessionThread{}, codeSessionInputStateRow{}, false, harnessTurnRow{}, ErrNotFound
		}
		session = row.session()
		if !harnessSessionMatches(session, lease.Ref) || codeSession.UUID != lease.CodeSessionUUID {
			return Session{}, SessionThread{}, codeSessionInputStateRow{}, false, harnessTurnRow{}, ErrWorkerEpochMismatch
		}
		if phase == HarnessModelStart && len(session.Budget) > 0 {
			session, err = lockHarnessModelSession(ctx, executor, lease, codeSession, true)
			if err != nil {
				return Session{}, SessionThread{}, codeSessionInputStateRow{}, false, harnessTurnRow{}, err
			}
		}
	} else {
		session, err = lockHarnessModelSession(ctx, executor, lease, codeSession, phase == HarnessModelStart || phase == HarnessModelDeferRetry)
		if err != nil {
			return Session{}, SessionThread{}, codeSessionInputStateRow{}, false, harnessTurnRow{}, err
		}
	}
	if phase == HarnessModelStart {
		if err := recoverAndCheckBudget(ctx, executor, session); err != nil {
			return Session{}, SessionThread{}, codeSessionInputStateRow{}, false, harnessTurnRow{}, err
		}
	}
	var (
		primary       SessionThread
		worker        codeSessionInputStateRow
		hasEventState bool
	)
	if lockCodeSession {
		primary, worker, err = lockSessionEventStateTx(ctx, executor, session, true)
		if err != nil {
			return Session{}, SessionThread{}, codeSessionInputStateRow{}, false, harnessTurnRow{}, err
		}
		hasEventState = true
	}
	mapper := NewCloudHarnessMapper(executor)
	lock := mapper.LockModelTurn
	if phase == HarnessModelStart {
		lock = mapper.StartModel
	}
	row, err := lock(ctx, lease)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, SessionThread{}, codeSessionInputStateRow{}, false, harnessTurnRow{}, ErrWorkerEpochMismatch
	}
	return session, primary, worker, hasEventState, row, err
}

func deferHarnessModelRetryTx(ctx context.Context, mapper CloudHarnessMapper, lease HarnessTurnLease, stored []SessionEvent, completion *HarnessModelCompletion) ([]SessionEvent, error) {
	if completion == nil || completion.DeferredRetry == nil {
		return nil, ErrInvalidState
	}
	raw, err := json.Marshal(completion.DeferredRetry)
	if err != nil {
		return nil, err
	}
	if err := requireHarnessLease(mapper.DeferModelRetry(ctx, harnessLLMRetryParams{
		Lease:          lease,
		RetryJSON:      string(raw),
		NextDispatchAt: completion.DeferredRetry.NextDispatchAt,
	})); err != nil {
		return nil, err
	}
	return stored, nil
}

func hasStoredModelOutput(stored []SessionEvent) bool {
	return slices.ContainsFunc(stored, func(event SessionEvent) bool {
		return event.EventType == "agent.message" || event.EventType == "agent.thinking" || event.EventType == "span.model_request_end"
	})
}

func applyHarnessModelDecisionTx(ctx context.Context, executor yourbatis.Executor, session *Session, primary SessionThread, worker codeSessionInputStateRow, hasEventState bool, codeSession CodeSession, lease HarnessTurnLease, row harnessTurnRow, phase HarnessModelPhase, stored []SessionEvent, completion *HarnessModelCompletion, tools []HarnessTool, decision harness.TurnDecision, usdPerHour *big.Rat) ([]SessionEvent, error) {
	mapper := NewCloudHarnessMapper(executor)
	switch decision.Action {
	case harness.TurnActionParkChoice:
		if err := markHarnessCompactAfterToolsTx(ctx, mapper, lease, decision.CompactAfterTools, completion.PreCompactionTokens); err != nil {
			return nil, err
		}
		waiting, err := parkHarnessChoiceTx(ctx, executor, session, codeSession, lease, row, tools, stored, usdPerHour)
		return append(stored, waiting...), err
	case harness.TurnActionRunTool:
		if err := markHarnessCompactAfterToolsTx(ctx, mapper, lease, decision.CompactAfterTools, completion.PreCompactionTokens); err != nil {
			return nil, err
		}
		first := tools[0]
		for _, tool := range tools {
			if !tool.IsAsyncExecute() {
				first = tool
				break
			}
		}
		return stored, checkpointHarnessTool(ctx, mapper, lease, first, "pending")
	case harness.TurnActionContinueTurn:
		if !row.isChild() && !hasStoredModelOutput(stored) {
			return nil, ErrInvalidState
		}
		return stored, advanceHarnessTurnContinueTx(ctx, mapper, lease, completion.ContinueMessages, completion.HitMaxTokens)
	case harness.TurnActionStartCompaction:
		if !row.isChild() && !hasStoredModelOutput(stored) {
			return nil, ErrInvalidState
		}
		hasReport := row.isChild() && !decision.CompactContinue && completion.Message.HasContent()
		return stored, startHarnessCompactionTx(ctx, mapper, harnessStartCompactionParams{
			Lease:               lease,
			TaskUUID:            uuid.NewString(),
			CompactContinue:     decision.CompactContinue,
			HitMaxTokens:        completion.HitMaxTokens,
			PreCompactionTokens: completion.PreCompactionTokens,
			HasReport:           hasReport,
		})
	case harness.TurnActionCompleteSubagent:
		var childCompletion *HarnessModelCompletion
		if phase == HarnessModelEnd || phase == HarnessModelRejected {
			childCompletion = completion
		}
		extra, err := completeHarnessSubagentTx(ctx, executor, session, codeSession, lease, row, phase, childCompletion, usdPerHour)
		return append(stored, extra...), err
	default:
		errorType := ""
		if completion != nil {
			errorType = completion.ErrorType
		}
		return finishHarnessEventsTx(ctx, executor, session, primary, worker, hasEventState, lease, row, phase, errorType, stored, decision, usdPerHour)
	}
}

func markHarnessCompactAfterToolsTx(ctx context.Context, mapper CloudHarnessMapper, lease HarnessTurnLease, shouldCompact bool, tokens int64) error {
	if !shouldCompact {
		return nil
	}
	return requireHarnessLease(mapper.MarkCompactAfterTools(ctx, harnessCompactionMarkParams{
		Lease: lease, PreCompactionTokens: tokens,
	}))
}

func advanceHarnessTurnContinueTx(ctx context.Context, mapper CloudHarnessMapper, lease HarnessTurnLease, messages []harness.MessageWithID, hitMaxTokens bool) error {
	payload := make([]HarnessContinuationMessage, 0, len(messages))
	for _, entry := range messages {
		user, ok := entry.Message.(harness.UserMessage)
		if !ok || user.Text == "" {
			return ErrInvalidState
		}
		payload = append(payload, HarnessContinuationMessage{
			ID:     entry.ID,
			Text:   user.Text,
			Source: user.Source,
		})
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return requireHarnessLease(mapper.AdvanceTurnContinue(ctx, harnessTurnContinueParams{
		Lease:        lease,
		TaskUUID:     uuid.NewString(),
		MessagesJSON: string(raw),
		HitMaxTokens: hitMaxTokens,
	}))
}

func shouldConfirmHarnessModelInput(phase HarnessModelPhase, events []SessionEvent) bool {
	if phase == HarnessModelStart {
		return true
	}
	if phase != HarnessModelThinking {
		return false
	}
	return slices.ContainsFunc(events, func(event SessionEvent) bool {
		return event.EventType == "span.model_request_start"
	})
}

func confirmHarnessModelInputTx(ctx context.Context, executor yourbatis.Executor, session Session, row harnessTurnRow, events []SessionEvent) ([]SessionEvent, error) {
	mapper := NewSessionEventMapper(executor)
	at := time.Now().UTC()
	if index := slices.IndexFunc(events, func(event SessionEvent) bool {
		return event.EventType == "span.model_request_start" && !event.ProcessedAt.IsZero()
	}); index >= 0 {
		at = events[index].ProcessedAt
	}
	processed, applied, err := mapper.MarkInputProcessedByUUID(ctx, session.WorkspaceUUID, session.UUID, row.InputEventUUID, at)
	if err != nil || !applied {
		return nil, err
	}
	return []SessionEvent{processed.event()}, nil
}

func finishHarnessModelTx(ctx context.Context, mapper CloudHarnessMapper, lease HarnessTurnLease, phase HarnessModelPhase, state string) error {
	params := harnessFinishParams{Lease: lease, State: state, AllowUnstarted: phase == HarnessModelRejected || phase == HarnessModelStepFailure, Drained: phase == HarnessModelDrained}
	return requireHarnessLease(mapper.Finish(ctx, params))
}

func finishHarnessEventsTx(ctx context.Context, executor yourbatis.Executor, session *Session, primary SessionThread, worker codeSessionInputStateRow, hasEventState bool, lease HarnessTurnLease, row harnessTurnRow, phase HarnessModelPhase, errorType string, stored []SessionEvent, decision harness.TurnDecision, usdPerHour *big.Rat) ([]SessionEvent, error) {
	mapper := NewCloudHarnessMapper(executor)
	if phase == HarnessModelEnd && !hasStoredModelOutput(stored) {
		return nil, ErrInvalidState
	}
	if decision.SettleFailedHistory {
		if err := settleFailedHarnessHistory(ctx, executor, lease.Ref, row); err != nil {
			return nil, err
		}
	}
	if decision.StopReason == "" {
		if err := finishHarnessModelTx(ctx, mapper, lease, phase, string(decision.NextPhase)); err != nil {
			return nil, err
		}
		return stored, nil
	}
	settleRow, err := mapper.FinishAndSettle(ctx, harnessFinishParams{
		Lease:          lease,
		State:          string(decision.NextPhase),
		AllowUnstarted: phase == HarnessModelRejected || phase == HarnessModelStepFailure,
		Drained:        phase == HarnessModelDrained,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrWorkerEpochMismatch
	}
	if err != nil {
		return nil, err
	}
	settled, err := settleFinishedHarnessTurnTx(ctx, executor, session, primary, worker, hasEventState, settleRow, decision.StopReason, errorType, time.Time{}, usdPerHour)
	return append(stored, settled...), err
}

func settleFinishedHarnessTurnTx(ctx context.Context, executor yourbatis.Executor, session *Session, primary SessionThread, worker codeSessionInputStateRow, hasEventState bool, settleRow harnessFinishSettleRow, stopReason, errorType string, at time.Time, usdPerHour *big.Rat) ([]SessionEvent, error) {
	mapper := NewSessionEventMapper(executor)
	if at.IsZero() {
		at = time.Now().UTC()
	}
	input := sessionEventRow{
		WorkspaceUUID:     session.WorkspaceUUID,
		SessionExternalID: session.ExternalID,
		ExternalID:        settleRow.InputExternalID,
		ProcessedAt:       settleRow.InputProcessedAt,
	}
	result, err := confirmHarnessInputTx(ctx, mapper, input, at)
	if err != nil {
		return nil, err
	}
	insertHistory := func(evs []SessionEvent) (sessionEventBatchResult, error) {
		if hasEventState {
			return insertSessionHistoryWithStateTx(ctx, executor, session, &primary, &worker, nil, evs, usdPerHour)
		}
		return insertSessionHistoryTx(ctx, executor, session, evs, usdPerHour)
	}
	if stopReason == "retries_exhausted" {
		publicErrorType := cmp.Or(errorType, "model_request_failed_error")
		errID := derivedStatusEventID(input.ExternalID, "session.error")
		errPayload, err := json.Marshal(map[string]any{
			"id":           errID,
			"type":         "session.error",
			"processed_at": at.UTC().Format(time.RFC3339Nano),
			"error": map[string]any{
				"type":         publicErrorType,
				"message":      "The model request could not be completed.",
				"retry_status": map[string]any{"type": "exhausted"},
			},
		})
		if err != nil {
			return nil, err
		}
		errBatch, err := insertHistory([]SessionEvent{{
			UUID: uuid.NewString(), ExternalID: errID,
			EventType: "session.error", Payload: errPayload, CreatedAt: at, ProcessedAt: at,
		}})
		if err != nil {
			return nil, err
		}
		result = append(result, errBatch.Events...)
	}
	payload, err := json.Marshal(sessionStatusPayload{StopReason: &sessionStopReason{Type: stopReason}})
	if err != nil {
		return nil, err
	}
	batch, err := insertHistory([]SessionEvent{{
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
	if settleRow.NextPendingTurnUUID == nil || *settleRow.NextPendingTurnUUID == "" {
		return events, nil
	}
	nextInput, err := mapper.FindByUUID(ctx, session.WorkspaceUUID, session.UUID, *settleRow.NextPendingTurnUUID)
	if err != nil {
		return nil, err
	}
	running, err := insertHistory([]SessionEvent{{
		UUID: uuid.NewString(), ExternalID: derivedStatusEventID(nextInput.ExternalID, "session.status_running"),
		EventType: "session.status_running", CreatedAt: at, ProcessedAt: at,
	}})
	if err != nil {
		return nil, err
	}
	return append(events, running.Events...), nil
}

func settleHarnessTurnTx(ctx context.Context, executor yourbatis.Executor, session *Session, turnUUID, stopReason string, at time.Time, usdPerHour *big.Rat) ([]SessionEvent, error) {
	return settleHarnessTurnWithErrorTx(ctx, executor, session, turnUUID, stopReason, "", at, usdPerHour)
}

func settleHarnessTurnWithErrorTx(ctx context.Context, executor yourbatis.Executor, session *Session, turnUUID, stopReason, errorType string, at time.Time, usdPerHour *big.Rat) ([]SessionEvent, error) {
	if err := NewHarnessTurnMapper(executor).Delete(ctx, harnessTurnRef(*session, turnUUID)); err != nil {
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
	if stopReason == "retries_exhausted" {
		publicErrorType := cmp.Or(errorType, "model_request_failed_error")
		errID := derivedStatusEventID(input.ExternalID, "session.error")
		errPayload, err := json.Marshal(map[string]any{
			"id":           errID,
			"type":         "session.error",
			"processed_at": at.UTC().Format(time.RFC3339Nano),
			"error": map[string]any{
				"type":         publicErrorType,
				"message":      "The model request could not be completed.",
				"retry_status": map[string]any{"type": "exhausted"},
			},
		})
		if err != nil {
			return nil, err
		}
		errBatch, err := insertSessionHistoryTx(ctx, executor, session, []SessionEvent{{
			UUID: uuid.NewString(), ExternalID: errID,
			EventType: "session.error", Payload: errPayload, CreatedAt: at, ProcessedAt: at,
		}}, usdPerHour)
		if err != nil {
			return nil, err
		}
		result = append(result, errBatch.Events...)
	}
	payload, err := json.Marshal(sessionStatusPayload{StopReason: &sessionStopReason{Type: stopReason}})
	if err != nil {
		return nil, err
	}
	batch, err := insertSessionHistoryTx(ctx, executor, session, []SessionEvent{{
		UUID: uuid.NewString(), ExternalID: derivedStatusEventID(input.ExternalID, "session.status_idle"),
		EventType: "session.status_idle", Payload: payload, CreatedAt: at, ProcessedAt: at,
	}}, usdPerHour)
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
	nextTurnUUID, hasNext, err := NewHarnessTurnMapper(executor).FindFirstPending(ctx, harnessTurnRef(*session, ""))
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
	}}, usdPerHour)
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

func resolveQueuedTurnTraceAnchor(ctx context.Context, turns HarnessTurnMapper, ref HarnessTurnRef) (HarnessTraceAnchor, error) {
	nowMs := time.Now().UTC().UnixMilli()
	anchor := HarnessTraceAnchor{
		TurnSpanID:       tracecontext.NewSpanID(),
		Sampled:          true,
		TurnStartedAt:    nowMs,
		SegmentStartedAt: nowMs,
	}
	row, found, err := turns.Find(ctx, ref)
	if err != nil {
		return HarnessTraceAnchor{}, err
	}
	if found && len(row.InputMessage) > 0 {
		var message HarnessTurnMessage
		if json.Unmarshal(row.InputMessage, &message) == nil {
			if parts, ok := tracecontext.ParseParts(message.TraceParent, message.TraceState); ok {
				anchor.TraceID = parts.TraceID
				anchor.ParentSpanID = parts.SpanID
				anchor.TraceState = parts.TraceState
				anchor.Sampled = parts.Sampled
				return anchor, nil
			}
		}
	}
	anchor.TraceID = tracecontext.NewTraceID()
	return anchor, nil
}

func (d *DB) ParkHarnessBudget(ctx context.Context, lease HarnessTurnLease) (bool, error) {
	lease = lease.normalized()
	var parked bool
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		session, found, txErr := NewSessionMapper(executor).FindByUUID(ctx, lease.Ref.WorkspaceUUID, lease.Ref.SessionUUID)
		if txErr != nil {
			return txErr
		}
		if !found {
			return ErrNotFound
		}
		locked, txErr := lockSessionForEvents(ctx, NewSessionMapper(executor), lease.Ref.WorkspaceUUID, session.ExternalID)
		if txErr != nil {
			return txErr
		}
		mapper := NewCloudHarnessMapper(executor)
		if err := lockHarnessModelLease(ctx, mapper, lease); err != nil {
			return err
		}
		parked = locked.BudgetReachedAt != nil
		return requireHarnessLease(mapper.ParkBudget(ctx, lease, parked))
	})
	return parked && err == nil, err
}

func resumeHarnessBudgetTx(ctx context.Context, executor yourbatis.Executor, session Session) (bool, error) {
	mapper := NewCloudHarnessMapper(executor)
	rows, err := mapper.ListWaitingBudget(ctx, session.UUID)
	if err != nil || len(rows) == 0 {
		return false, err
	}
	resumed := false
	for _, row := range rows {
		count, err := mapper.ResumeBudget(ctx, harnessBudgetResumeParams{
			SessionUUID: row.SessionUUID,
			ThreadUUID:  row.ThreadUUID,
			TurnUUID:    row.UUID,
			InputUUID:   uuid.NewString(),
			ResumeKind:  HarnessBudgetResumed,
		})
		if err != nil {
			return false, err
		}
		if count > 0 {
			resumed = true
		}
	}
	return resumed, nil
}
