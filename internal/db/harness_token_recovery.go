package db

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/billing"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/yourbatis"
)

const tokenRecoveryBatch = 4

type RecoveryResult struct {
	Settled       int
	Deferred      int
	DeferredError error
	sessionLocked bool
	Busy          bool
	More          bool
}

func (d *DB) RecoverHarnessUsage(ctx context.Context, limit int) (RecoveryResult, error) {
	var result RecoveryResult
	if limit <= 0 {
		return result, ErrInvalidState
	}
	pageSize := min(limit, math.MaxInt-1) + 1
	mapper := NewHarnessLLMMapper(d.mapperDB)
	after := d.tokenQueue.cursor.Load()
	probe := after == nil && limit >= 4 && d.tokenQueue.probeLocked.Load()
	rows, err := mapper.ListRecovery(ctx, after, pageSize, probe)
	if err == nil && len(rows) == 0 && after != nil {
		rows, err = mapper.ListRecovery(ctx, nil, pageSize, probe)
	}
	if err != nil {
		return result, err
	}
	var failures []error
	var next *tokenCandidate
	for i, row := range rows {
		key := tokenSessionKey{WorkspaceUUID: row.WorkspaceUUID, SessionID: row.SessionID}
		part := RecoveryResult{Busy: true, sessionLocked: true}
		var sessionErr error
		if !row.Locked {
			part, sessionErr = d.recoverTokenSession(ctx, key, min(limit-result.Settled, tokenRecoveryBatch))
		}
		result.sessionLocked = result.sessionLocked || part.sessionLocked
		if sessionErr != nil {
			failures = append(failures, sessionErr)
		}
		result.Settled += part.Settled
		result.Busy = result.Busy || part.Busy
		if part.Deferred > 0 {
			result.Deferred += part.Deferred
			result.DeferredError = errors.Join(result.DeferredError, part.DeferredError)
		}
		if ctx.Err() != nil || result.Settled >= limit || i+1 == limit {
			next = &row
			result.More = i+1 < len(rows)
			break
		}
	}
	d.tokenQueue.cursor.CompareAndSwap(after, next)
	d.tokenQueue.probeLocked.Store(result.sessionLocked && result.Settled == 0 && len(failures) == 0 && next == nil && len(rows) <= 4)
	return result, errors.Join(failures...)
}

func (d *DB) recoverTokenSession(ctx context.Context, key tokenSessionKey, limit int) (RecoveryResult, error) {
	if _, busy := d.tokenQueue.recovering.LoadOrStore(key, struct{}{}); busy {
		return RecoveryResult{Busy: true}, ctx.Err()
	}
	defer d.tokenQueue.recovering.Delete(key)
	var part RecoveryResult
	err := d.tokenTransaction(ctx, key, func(tx yourbatis.Executor) error {
		row, found, lockErr := NewHarnessLLMMapper(tx).TryLockTokenSession(ctx, key.WorkspaceUUID, key.SessionID)
		if lockErr != nil || !found {
			part.sessionLocked = !found
			return lockErr
		}
		var settleErr error
		part.Settled, settleErr = recoverTokenRowsTx(ctx, tx, row.session(key.WorkspaceUUID, key.SessionID), limit, &part)
		return settleErr
	})
	if err != nil {
		return RecoveryResult{}, err
	}
	part.Busy = part.Settled == 0 && part.Deferred == 0
	return part, nil
}

func recoverHarnessUsageTx(ctx context.Context, tx yourbatis.Executor, s Session, limit int) (int, error) {
	return recoverTokenRowsTx(ctx, tx, s, limit, nil)
}

func recoverTokenRowsTx(ctx context.Context, tx yourbatis.Executor, s Session, limit int, background *RecoveryResult) (int, error) {
	mapper := NewHarnessLLMMapper(tx)
	rows, err := mapper.LockRecovery(ctx, s.WorkspaceUUID, s.UUID, limit, background != nil)
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	primary, err := primaryForTokenEvent(ctx, tx, s)
	if err != nil {
		return 0, err
	}
	return settleTokenRows(ctx, tx, s, primary, rows, background)
}

func requireTokenWrite(n int64, err error) error {
	if err == nil && n != 1 {
		return ErrInvalidState
	}
	return err
}

type recoveredTokenPayload struct {
	ID                string               `json:"id"`
	Type              string               `json:"type"`
	Model             string               `json:"model"`
	StartID           string               `json:"model_request_start_id"`
	RequestID         string               `json:"request_id"`
	CreatedAt         time.Time            `json:"created_at"`
	ProcessedAt       time.Time            `json:"processed_at"`
	Usage             billing.Usage        `json:"model_usage"`
	Price             *billing.ModelPrice  `json:"_model_price,omitzero"`
	Billing           map[string]string    `json:"billing,omitempty"`
	IsError           bool                 `json:"is_error"`
	Error             *recoveredTokenError `json:"error,omitzero"`
	InternalUsageOnly bool                 `json:"_internal_usage_only,omitzero"`
}

type recoveredTokenError struct {
	Type string `json:"type"`
}

func (row tokenRecoveryRow) payload() (recoveredTokenPayload, error) {
	start := row.StartID
	if start == "" {
		start = maevents.StablePublicEventID(row.UUID, "usage")
	}
	observed := row.Observed.UTC()
	p := recoveredTokenPayload{ID: start + "_end", StartID: start, RequestID: start, Model: row.Model, Type: "span.model_request_end", CreatedAt: observed, ProcessedAt: observed}
	if row.EventID != "" {
		p.ID = row.EventID
	}
	if err := jsonv2.Unmarshal(row.Price, &p.Price); err != nil {
		return p, errTokenEvidence
	}
	if bytes.Contains(row.Usage, []byte("null")) {
		return p, errTokenEvidence
	}
	if err := jsonv2.Unmarshal(row.Usage, &p.Usage, jsonv2.RejectUnknownMembers(true)); err != nil {
		return p, errTokenEvidence
	}
	if !validTokenAdvance(billing.Usage{}, p.Usage) || row.State == "settled" && !p.Usage.Complete() {
		return p, errTokenEvidence
	}
	if tool := p.Usage.ServerToolUse; tool != nil && tool.Requests != nil && *tool.Requests < 0 {
		return p, errTokenEvidence
	}
	if p.Usage.InputTokens == nil && p.Usage.OutputTokens == nil && p.Usage.CacheReadTokens == nil && p.Usage.CacheWriteTokens == nil && p.Usage.CacheCreation == nil {
		return p, errTokenEvidence
	}
	if amount, ok := billing.TokenAmount(p.Price, p.Usage); ok {
		p.Billing = map[string]string{"currency": "USD", "list_cost": amount}
	}
	if row.State == "partial" {
		p.IsError = true
		p.Error = &recoveredTokenError{Type: "incomplete_response"}
	}
	return p, nil
}

func latestRecoveredEventTime(ctx context.Context, tx yourbatis.Executor, s Session) (time.Time, error) {
	latest, found, err := NewSessionEventMapper(tx).FindLatestProcessedAt(ctx, s.WorkspaceUUID, s.ExternalID)
	if err != nil || !found || latest.ProcessedAt == nil {
		return time.Time{}, err
	}
	return latest.ProcessedAt.UTC(), nil
}

func clampRecoveredProcessedAt(ctx context.Context, tx yourbatis.Executor, s Session, observed time.Time) (time.Time, error) {
	at := observed.UTC()
	latest, err := latestRecoveredEventTime(ctx, tx, s)
	if err != nil {
		return time.Time{}, err
	}
	if !latest.IsZero() && latest.After(at) {
		return latest, nil
	}
	return at, nil
}

func settleTokenEvidence(ctx context.Context, tx yourbatis.Executor, s Session, primary SessionThread, row tokenRecoveryRow) error {
	p, err := row.payload()
	if err != nil {
		return err
	}
	if row.EventID == "" {
		inserted, err := insertTokenEvidence(ctx, tx, s, primary, row, p, false)
		if err != nil || inserted {
			return err
		}
		p.ID = maevents.StablePublicEventID(row.UUID, "usage") + "_end"
		p.InternalUsageOnly = true
		inserted, err = insertTokenEvidence(ctx, tx, s, primary, row, p, true)
		if err == nil && !inserted {
			return ErrInvalidState
		}
		return err
	}
	stored, err := NewSessionEventMapper(tx).FindByExternalID(ctx, s.WorkspaceUUID, s.ExternalID, p.ID)
	if err != nil {
		return err
	}
	var old sessionUsageEvent
	if err := jsonv2.Unmarshal(stored.Payload, &old); err != nil {
		return errTokenEvidence
	}
	if err := correctTokenEvidence(ctx, tx, stored.event(), old, p); err != nil {
		return err
	}
	return requireTokenWrite(NewUsageRecordMapper(tx).BindEvent(ctx, s.WorkspaceUUID, s.UUID, row.UUID, p.ID, nil))
}

func insertTokenEvidence(ctx context.Context, tx yourbatis.Executor, s Session, primary SessionThread, row tokenRecoveryRow, p recoveredTokenPayload, internalOnly bool) (bool, error) {
	owner := primary.ExternalID
	if row.ThreadUUID != s.UUID && row.ThreadUUID != primary.UUID {
		thread, err := NewSessionThreadMapper(tx).FindByUUID(ctx, s.OrganizationUUID, s.WorkspaceUUID, s.UUID, row.ThreadUUID)
		if err != nil {
			return false, err
		}
		owner = thread.ExternalID
	}
	if !internalOnly {
		clamped, err := clampRecoveredProcessedAt(ctx, tx, s, p.ProcessedAt)
		if err != nil {
			return false, err
		}
		p.ProcessedAt = clamped
	}
	raw, err := jsonv2.Marshal(p)
	if err != nil {
		return false, err
	}
	event := SessionEvent{
		UUID:              uuid.NewString(),
		ExternalID:        p.ID,
		EventType:         p.Type,
		ThreadExternalID:  &owner,
		Payload:           raw,
		CreatedAt:         p.CreatedAt,
		ProcessedAt:       p.ProcessedAt,
		UsageIncrement:    tokenIncrement(nil, p.Usage),
		ledgerAttemptUUID: row.UUID,
		skipThreadSeq:     internalOnly,
	}
	var checks eventThreadChecks
	result, err := checks.insertSessionEventIfAbsentTx(ctx, tx, &s, &primary, event, nil)
	return result.Inserted, err
}

func tokenIncrement(previous *billing.Usage, next billing.Usage) *SessionUsageIncrement {
	var old billing.TokenUsage
	if previous != nil {
		old = previous.Tokens()
	}
	u := next.Tokens()
	inc := &SessionUsageIncrement{InputTokens: new(u.InputTokens - old.InputTokens), OutputTokens: new(u.OutputTokens - old.OutputTokens), CacheReadInputTokens: new(u.CacheReadInputTokens - old.CacheReadInputTokens)}
	if next.CacheCreation != nil {
		inc.CacheCreation5mInputTokens = new(u.CacheWrite5mTokens - old.CacheWrite5mTokens)
		inc.CacheCreation1hInputTokens = new(u.CacheWrite1hTokens - old.CacheWrite1hTokens)
	}
	return inc
}

func correctTokenEvidence(ctx context.Context, tx yourbatis.Executor, event SessionEvent, old sessionUsageEvent, p recoveredTokenPayload) error {
	if event.ThreadUUID == nil || event.EventType != p.Type || old.Model != p.Model || (old.Usage != nil && !validTokenAdvance(*old.Usage, p.Usage)) {
		return ErrInvalidState
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(event.Payload, &envelope); err != nil {
		return err
	}
	var problem recoveredTokenError
	if data := envelope["error"]; len(data) > 0 {
		if err := json.Unmarshal(data, &problem); err != nil {
			return err
		}
	}
	if !p.IsError && problem.Type == "incomplete_response" {
		delete(envelope, "error")
		envelope["is_error"] = json.RawMessage("false")
	}
	updated, err := jsonv2.Marshal(p)
	if err != nil {
		return err
	}
	var patch map[string]json.RawMessage
	if err = json.Unmarshal(updated, &patch); err != nil {
		return err
	}
	for _, key := range []string{"model_usage", "_model_price", "billing"} {
		if data := patch[key]; len(data) > 0 {
			envelope[key] = data
		}
	}
	event.Payload, err = json.Marshal(envelope)
	if err != nil {
		return err
	}
	record, err := sessionUsageRecord(event)
	if err != nil {
		return err
	}
	m := NewHarnessLLMMapper(tx)
	if err = requireTokenWrite(m.CorrectEvent(ctx, event)); err != nil {
		return err
	}
	if err = requireTokenWrite(m.CorrectRecord(ctx, record)); err != nil {
		return err
	}
	_, err = NewSessionMapper(tx).AddUsage(ctx, event.WorkspaceUUID, event.SessionUUID, *event.ThreadUUID, *tokenIncrement(old.Usage, p.Usage))
	return err
}
