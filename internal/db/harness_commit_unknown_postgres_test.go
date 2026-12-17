//go:build integration

package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/testutil/harnesstrace"
	"github.com/superduck-ai/yourbatis"
)

var errHiddenHarnessCommit = fmt.Errorf("hidden transaction result: %w", context.DeadlineExceeded)

func hideHarnessCommit(t *testing.T, store *DB, commit bool, apply func(yourbatis.Executor) error) error {
	tx, err := store.mapperDB.BeginTx(t.Context(), nil)
	if err != nil {
		return err
	}
	if err = apply(tx); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	if commit {
		err = tx.Commit()
	} else {
		err = tx.Rollback()
	}
	if err != nil {
		return err
	}
	return errHiddenHarnessCommit
}

func unknownHarnessClaim(t *testing.T, store *DB, ref HarnessTurnRef, token string, commit bool) (HarnessTurnClaim, error) {
	var c HarnessTurnClaim
	err := hideHarnessCommit(t, store, commit, func(tx yourbatis.Executor) error {
		var err error
		c, err = claimHarnessTurnTx(t.Context(), tx, ref, HarnessTurnDelivery{}, token, time.Now().Add(time.Minute))
		return err
	})
	return c, err
}

func TestHarnessUnstartedRetryBudgetPostgres(t *testing.T) {
	ctx, _, store, ref := newHarnessControlInput(t)
	token := uuid.NewString()
	lost, err := unknownHarnessClaim(t, store, ref, token, true)
	if err != errHiddenHarnessCommit {
		t.Fatal(err)
	}
	abandon := func(want bool) {
		t.Helper()
		ok, err := store.AbandonUnstartedHarnessClaim(ctx, harnessControlSessionID, lost.Lease, token)
		if ok != want || err != nil {
			t.Fatalf("abandon=%t, want %t: %v", ok, want, err)
		}
	}
	abandon(true)
	stale := HarnessTurnDelivery{InputUUID: ref.UUID, FromTurnsQueue: true}
	if _, err := store.ClaimHarnessTurn(ctx, ref, stale, uuid.NewString(), time.Now().Add(time.Minute)); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("stale delivery: %v", err)
	}
	delivery, err := recoveryTestDelivery(ctx, store, ref)
	if err != nil {
		t.Fatal(err)
	}
	c, err := store.ClaimHarnessTurn(ctx, ref, delivery, uuid.NewString(), time.Now().Add(time.Minute))
	if err != nil || c.Lease.Epoch != lost.Lease.Epoch+1 {
		t.Fatalf("recovery epoch=%d: %v", c.Lease.Epoch, err)
	}
	abandon(false)
	if _, err = store.RecordHarnessModelEvents(ctx, c.Lease, c.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = store.RecordHarnessModelEvents(ctx, c.Lease, c.CodeSession, HarnessModelError, nil, nil); err != nil {
		t.Fatal(err)
	}
	row, found, err := NewCloudHarnessMapper(store.mapperDB).Find(ctx, ref)
	if err != nil || !found || row.State != "pending" || row.Attempts != 1 {
		t.Fatalf("after first model failure state=%s attempts=%d: %v", row.State, row.Attempts, err)
	}
	abandon(false)
	next, found, err := NewCloudHarnessMapper(store.mapperDB).Find(ctx, ref)
	if err != nil || !found || next.Attempts != 1 || next.WorkerEpoch != row.WorkerEpoch {
		t.Fatalf("after compensation attempts=%d epoch=%d: %v", next.Attempts, next.WorkerEpoch, err)
	}
}

type unknownCommitState struct {
	Phase       string `json:"phase"`
	Epoch       int64  `json:"epoch"`
	Attempts    int    `json:"attempts"`
	ClaimResult string `json:"claimResult"`
	Resolved    bool   `json:"resolved"`
	Refunded    bool   `json:"refunded"`
	Repeated    bool   `json:"repeated"`
	Starts      int    `json:"starts"`
	WriteResult string `json:"writeResult"`
	Replies     int    `json:"replies"`
	Acked       bool   `json:"acked"`
}

type unknownCommitReplay struct {
	t                                   *testing.T
	database                            *sql.DB
	store                               *DB
	ref                                 HarnessTurnRef
	lost, current                       HarnessTurnClaim
	claimResult, writeResult            string
	resolved, refunded, repeated, acked bool
}

func TestHarnessTraceCommitUnknown(t *testing.T) {
	RunHarnessTraces(t, "commitUnknown", func(t *testing.T, source, data []byte) error {
		r := unknownCommitReplay{t: t}
		return harnesstrace.Replay("commitUnknown", source, data, r.apply, r.observe)
	})
}

func (r *unknownCommitReplay) race(pair [2]string) (bool, error) {
	if r.claimResult != "rolledBack" || pair[0] != "resolveClaim" || (pair[1] != "claim" && pair[1] != "start") {
		return false, fmt.Errorf("invalid resolution race %v", pair)
	}
	a, b := raceHarnessActions(func() error { return r.apply(harnesstrace.Command{Op: pair[0]}) }, func() error { return r.apply(harnesstrace.Command{Op: pair[1]}) })
	return false, errors.Join(a, b)
}

func (r *unknownCommitReplay) apply(cmd harnesstrace.Command) error {
	ctx := r.t.Context()
	switch cmd.Op {
	case "init":
		_, r.database, r.store, r.ref = newHarnessControlInput(r.t)
	case "claimLost", "claimRollback":
		committed := cmd.Op == "claimLost"
		c, err := unknownHarnessClaim(r.t, r.store, r.ref, "lost", committed)
		if err != errHiddenHarnessCommit {
			return fmt.Errorf("claim outcome: %w", err)
		}
		r.lost = c
		r.claimResult = "rolledBack"
		if committed {
			r.claimResult = "committed"
		}
	case "resolveClaim", "repeat":
		ok, err := r.store.AbandonUnstartedHarnessClaim(ctx, harnessControlSessionID, r.lost.Lease, "lost")
		if err != nil {
			return err
		}
		if cmd.Op == "repeat" {
			if ok {
				return errors.New("duplicate compensation succeeded")
			}
			r.repeated = true
		} else {
			r.resolved, r.refunded = true, ok
		}
	case "claim", "ack":
		delivery := HarnessTurnDelivery{InputUUID: r.ref.UUID}
		if cmd.Op == "claim" && (r.writeResult == "rolledBack" || r.claimResult == "committed" && r.refunded) {
			var err error
			delivery, err = recoveryTestDelivery(ctx, r.store, r.ref)
			if err != nil {
				return err
			}
		}
		c, err := r.store.ClaimHarnessTurn(ctx, r.ref, delivery, uuid.NewString(), time.Now().Add(time.Minute))
		if err != nil {
			return err
		}
		if cmd.Op == "ack" {
			if c.State != "completed" || c.Lease.Epoch != 0 {
				return fmt.Errorf("redelivery state=%s epoch=%d", c.State, c.Lease.Epoch)
			}
			r.acked = true
		} else {
			if c.Lease.Epoch == 0 {
				return errors.New("missing lease")
			}
			r.current = c
		}
	case "start":
		event := harnessReplayEvent(r.ref, "span.model_request_start", `{"model":"priced"}`)
		_, err := r.store.RecordHarnessModelEvents(ctx, r.current.Lease, r.current.CodeSession, HarnessModelStart, []SessionEvent{event}, nil)
		return err
	case "writeLost", "writeRollback", "finishRetry":
		return r.write(cmd.Op)
	default:
		return fmt.Errorf("unknown op %s", cmd.Op)
	}
	return nil
}

func (r *unknownCommitReplay) write(op string) error {
	ctx := r.t.Context()
	c := r.current
	events := []SessionEvent{harnessReplayEvent(r.ref, "agent.message", `{"content":[{"type":"text","text":"done"}]}`)}
	completion := &HarnessModelCompletion{UserText: "read", Message: harness.AssistantMessage{Text: "done"}}
	if op == "finishRetry" {
		_, err := r.store.RecordHarnessModelEvents(ctx, c.Lease, c.CodeSession, HarnessModelEnd, events, completion)
		return err
	}
	err := hideHarnessCommit(r.t, r.store, op == "writeLost", func(tx yourbatis.Executor) error {
		_, err := recordHarnessEventsTx(ctx, tx, c.Lease, c.CodeSession, HarnessModelEnd, events, completion, r.store.RuntimeUSDPerHour())
		return err
	})
	if err != errHiddenHarnessCommit {
		return fmt.Errorf("write outcome: %w", err)
	}
	_, state, err := r.store.HarnessTurnTask(ctx, r.ref)
	if err != nil {
		return err
	}
	switch state {
	case "completed":
		r.writeResult = "committed"
		return nil
	case "running":
		r.writeResult = "rolledBack"
		return r.store.ReleaseHarnessTurn(ctx, c.Lease)
	default:
		return fmt.Errorf("unexpected state %s", state)
	}
}

func (r *unknownCommitReplay) observe() (unknownCommitState, error) {
	ctx := r.t.Context()
	s := unknownCommitState{Phase: "queued", ClaimResult: r.claimResult, Resolved: r.resolved, Refunded: r.refunded, Repeated: r.repeated, WriteResult: r.writeResult, Acked: r.acked}
	row, found, err := NewCloudHarnessMapper(r.store.mapperDB).LockCurrentTurn(ctx, r.ref)
	if err != nil {
		return s, err
	}
	if found {
		s.Phase, s.Epoch, s.Attempts = row.State, row.WorkerEpoch, row.Attempts
		running := row.State == "running"
		if (row.ModelLeaseMS > 0) != running || (row.TurnLeaseMS > 0) != running {
			return s, fmt.Errorf("inconsistent leases for %s", row.State)
		}
	}
	var idle, usage int
	err = r.database.QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE event_type='span.model_request_start'),
 count(*) FILTER(WHERE event_type='agent.message'),count(*) FILTER(WHERE event_type='session.status_idle'),
 count(*) FILTER(WHERE event_type='session.usage') FROM session_events WHERE session_uuid=$1`, r.ref.SessionUUID).Scan(&s.Starts, &s.Replies, &idle, &usage)
	if err != nil {
		return s, err
	}
	_, queued, err := r.store.FindHarnessTurn(ctx, r.ref)
	if err == nil && (idle != s.Replies || usage != s.Replies || queued != (s.Replies == 0)) {
		return s, fmt.Errorf("replies=%d idle=%d usage=%d queued=%t", s.Replies, idle, usage, queued)
	}
	return s, err
}
