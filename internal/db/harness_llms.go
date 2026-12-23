package db

import (
	"context"
	"encoding/json/v2"
	"errors"
	"math/big"
	"reflect"
	"slices"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/yourbatis"
)

type HarnessLLMAttempt struct {
	Recoverable                         bool
	UUID, OperationUUID, StartID, Model string
	Ref                                 HarnessTurnRef
	Epoch                               int64
	Price                               *billing.ModelPrice
}

type HarnessLLMEvidence struct {
	Usage       billing.Usage
	Interrupted bool
}

const HarnessTokenWriteTimeout = 250 * time.Millisecond

func armModelStart(ctx context.Context, tx yourbatis.Executor, lease HarnessTurnLease, events []SessionEvent) error {
	a := *lease.LedgerArm
	if a.Ref != lease.Ref || a.Epoch != lease.Epoch || !a.Recoverable || !slices.ContainsFunc(events, func(event SessionEvent) bool {
		return event.EventType == "span.model_request_start" && event.ExternalID == a.StartID
	}) {
		return ErrInvalidState
	}
	writeCtx, cancel := context.WithTimeout(ctx, HarnessTokenWriteTimeout)
	defer cancel()
	if err := armHarnessLLM(writeCtx, tx, a); err != nil {
		return errors.Join(ErrHarnessLedgerArm, err)
	}
	return nil
}

func (d *DB) ArmHarnessLLM(ctx context.Context, a HarnessLLMAttempt) error {
	return armHarnessLLM(ctx, d.mapperDB, a)
}

func armHarnessLLM(ctx context.Context, executor yourbatis.Executor, a HarnessLLMAttempt) error {
	price, err := json.Marshal(a.Price)
	if err != nil {
		return err
	}
	n, err := NewHarnessLLMMapper(executor).Arm(ctx, a, price)
	if err == nil && n != 1 {
		return ErrInvalidState
	}
	return err
}

func (d *DB) ObserveHarnessLLM(ctx context.Context, a HarnessLLMAttempt, e HarnessLLMEvidence) error {
	price, err := json.Marshal(a.Price)
	if err != nil {
		return err
	}
	first, err := tokenEvidence(tokenAttemptRow{Price: price, State: "started"}, e)
	if err != nil {
		return err
	}
	first.FirstPrice = price
	n, err := NewHarnessLLMMapper(d.mapperDB).Observe(ctx, a, first)
	if err != nil || n == 1 {
		return err
	}
	return d.mapperDB.Transaction(ctx, func(tx yourbatis.Executor) error {
		return observeLockedAttempt(ctx, NewHarnessLLMMapper(tx), a, e)
	})
}

type HarnessLedgerReplay struct {
	Attempt  HarnessLLMAttempt
	Evidence HarnessLLMEvidence
}

func (d *DB) waitForLedgerReplay(ctx context.Context, lease HarnessTurnLease) error {
	a := lease.LedgerReplay.Attempt
	if !a.Recoverable || a.UUID != lease.LedgerAttemptUUID || a.Epoch != lease.Epoch || a.Ref.normalized() != lease.Ref {
		return nil
	}
	m := NewHarnessLLMMapper(d.mapperDB)
	delay := 5 * time.Millisecond
	until := time.Now().Add(2 * time.Second)
	for time.Now().Before(until) {
		busy, err := m.ReplayBusy(ctx, a)
		if err != nil || !busy {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(delay, time.Until(until))):
			delay = min(delay*2, 100*time.Millisecond)
		}
	}
	return ctx.Err()
}

func bindHarnessLedgerEvents(ctx context.Context, executor yourbatis.Executor, lease HarnessTurnLease, events []SessionEvent) ([]SessionEvent, error) {
	if lease.LedgerReplay != nil {
		if err := replayHarnessLedger(ctx, executor, lease, events); err != nil {
			return nil, err
		}
		lease.LedgerAttemptUUID = lease.LedgerReplay.Attempt.UUID
	}
	if lease.LedgerAttemptUUID != "" {
		events = slices.Clone(events)
		for i := range events {
			if events[i].EventType == "span.model_request_end" {
				events[i].ledgerAttemptUUID = lease.LedgerAttemptUUID
			}
		}
	}
	return events, nil
}

func replayHarnessLedger(ctx context.Context, tx yourbatis.Executor, lease HarnessTurnLease, events []SessionEvent) error {
	replay := lease.LedgerReplay
	a := replay.Attempt
	if !a.Recoverable || a.Ref.normalized() != lease.Ref.normalized() || a.Epoch != lease.Epoch || a.UUID == "" || a.OperationUUID == "" || !slices.ContainsFunc(events, func(e SessionEvent) bool { return e.EventType == "span.model_request_end" }) {
		return ErrInvalidState
	}
	m := NewHarnessLLMMapper(tx)
	if lease.LedgerAttemptUUID == "" {
		price, err := json.Marshal(a.Price)
		if err != nil {
			return err
		}
		if _, err = m.Arm(ctx, a, price); err != nil {
			return err
		}
	} else if a.UUID != lease.LedgerAttemptUUID {
		return ErrInvalidState
	}
	return observeLockedAttempt(ctx, m, a, replay.Evidence)
}

func observeLockedAttempt(ctx context.Context, m HarnessLLMMapper, a HarnessLLMAttempt, e HarnessLLMEvidence) error {
	row, found, err := m.LockAttempt(ctx, a)
	if err != nil {
		return err
	}
	if !found {
		return ErrInvalidState
	}
	settlement, err := tokenEvidence(row, e)
	if err != nil || row.State == "settled" {
		return err
	}
	n, err := m.Observe(ctx, a, settlement)
	if err == nil && n != 1 {
		return ErrInvalidState
	}
	return err
}

func tokenEvidence(row tokenAttemptRow, e HarnessLLMEvidence) (tokenSettlement, error) {
	var price *billing.ModelPrice
	var old billing.Usage
	var out tokenSettlement
	if err := json.Unmarshal(row.Price, &price); err != nil {
		return out, err
	}
	if len(row.Usage) > 0 {
		if err := json.Unmarshal(row.Usage, &old); err != nil {
			return out, err
		}
	}
	u := e.Usage
	if !validTokenAdvance(old, u) || row.State == "settled" && (e.Interrupted || !reflect.DeepEqual(old, u)) {
		return out, ErrInvalidState
	}
	out = tokenSettlement{State: "unknown", Outcome: "unknown", Pricing: "unresolved", Input: u.InputTokens, Output: u.OutputTokens}
	if u.Complete() && !e.Interrupted {
		out.State = "settled"
		out.Outcome = "returned"
	} else if u.InputTokens != nil || u.OutputTokens != nil || u.CacheReadTokens != nil || u.CacheWriteTokens != nil || u.CacheCreation != nil {
		out.State = "partial"
	}
	if amount, ok := billing.TokenAmount(price, u); ok {
		out.Cost = &amount
		out.Pricing = "estimated"
		if out.State == "settled" {
			out.Pricing = "confirmed"
		}
	}
	raw, err := json.Marshal(u)
	out.Usage = raw
	return out, err
}

func validTokenAdvance(old, next billing.Usage) bool {
	fields := func(u billing.Usage) []*int64 {
		cache := u.CacheCreation
		if cache == nil {
			cache = &billing.CacheUsage{}
		}
		return []*int64{u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheWriteTokens, cache.FiveMinutes, cache.OneHour}
	}
	before := fields(old)
	for i, v := range fields(next) {
		if v != nil && *v < 0 || before[i] != nil && (v == nil || *v < *before[i]) {
			return false
		}
	}
	return true
}

func lockedSessionCosts(ctx context.Context, tx yourbatis.Executor, s Session) (*big.Rat, *big.Rat, error) {
	m := NewHarnessLLMMapper(tx)
	row, err := m.LockCosts(ctx, s.WorkspaceUUID, s.UUID)
	if err != nil {
		return nil, nil, err
	}
	return row.resolveCosts(ctx, tx, s)
}

func (row costRollupRow) resolveCosts(ctx context.Context, tx yourbatis.Executor, s Session) (*big.Rat, *big.Rat, error) {
	model, mok := new(big.Rat).SetString(row.Model)
	tool, tok := new(big.Rat).SetString(row.Tool)
	delta, dok := new(big.Rat).SetString(row.Delta)
	if mok && dok {
		model.Add(model, delta)
	}
	if mok && dok && tok {
		return model, tool, nil
	}
	mapper := NewSessionUsageMapper(tx)
	params := usageTotalsParams(s.WorkspaceUUID, s.ExternalID, "")
	if !mok || !dok {
		rows, err := mapper.ListSessionModelPayloads(ctx, params)
		if err != nil {
			return nil, nil, err
		}
		model, _ = sessionUsageParts(rows, nil)
	}
	if !tok {
		rows, err := mapper.ListSessionToolPrices(ctx, params)
		if err != nil {
			return nil, nil, err
		}
		_, tool = sessionUsageParts(nil, rows)
		row.Searches = 0
		for _, price := range rows {
			row.Searches += price.Searches
		}
	}
	return model, tool, NewHarnessLLMMapper(tx).SaveCosts(ctx, s.WorkspaceUUID, s.UUID, model.RatString(), tool.RatString(), row.Searches)
}

func lockTokenSession(ctx context.Context, tx yourbatis.Executor, workspaceUUID, sessionID string) (Session, error) {
	row, found, err := NewHarnessLLMMapper(tx).LockTokenSession(ctx, workspaceUUID, sessionID)
	if err != nil {
		return Session{}, err
	}
	if !found {
		return Session{}, ErrNotFound
	}
	return row.session(workspaceUUID, sessionID), nil
}

func (row tokenSessionRow) session(workspaceUUID, sessionID string) Session {
	return Session{UUID: row.UUID, OrganizationUUID: row.OrganizationUUID, WorkspaceUUID: workspaceUUID, ExternalID: sessionID, ExecutionRuntime: row.Runtime, Status: row.Status, ArchivedAt: row.ArchivedAt, Budget: row.Budget, BudgetReachedAt: row.BudgetReachedAt, BudgetRemovedAt: row.BudgetRemovedAt, Usage: row.Usage}
}
