//go:build integration

package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/testutil/harnesstrace"
	"github.com/superduck-ai/yourbatis"
)

const expireHarnessLeasesSQL = `UPDATE harness_thread_state SET lease_expires_at=statement_timestamp(),
 execution=execution||jsonb_build_object('lease_until',statement_timestamp()) WHERE execution_input_uuid=$1`

func expireWhileBlocked(ctx context.Context, database *sql.DB, lease HarnessTurnLease, action func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var pid int
	if err = tx.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM harness_thread_state WHERE execution_input_uuid=$1 FOR UPDATE`, lease.Ref.UUID).Scan(&pid); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- action(ctx) }()
	for {
		var waiting bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE NOT granted AND $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting); err != nil {
			return err
		}
		if waiting {
			break
		}
		select {
		case err := <-done:
			return fmt.Errorf("operation skipped lock: %v", err)
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	if _, err = tx.ExecContext(ctx, expireHarnessLeasesSQL, lease.Ref.UUID); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	return <-done
}

func TestHarnessRenewAfterLockPostgres(t *testing.T) {
	ctx, database, store, c := newHarnessControlTurn(t)
	err := expireWhileBlocked(ctx, database, c.Lease, func(ctx context.Context) error {
		return store.RenewHarnessTurn(ctx, c.Lease, time.Now().Add(2*time.Minute))
	})
	if !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("renewal after expiry: %v", err)
	}
}

func TestHarnessExpiredTargetPostgres(t *testing.T) {
	ctx, _, store, c := newHarnessControlTurn(t)
	if err := store.RenewHarnessTurn(ctx, c.Lease, time.Now().Add(-time.Minute)); !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("expired target accepted: %v", err)
	}
	if err := store.RenewHarnessTurn(ctx, c.Lease, time.Now().Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
}

func TestHarnessStartAfterLockPostgres(t *testing.T) {
	ctx, database, store, c := newHarnessControlTurn(t)
	err := expireWhileBlocked(ctx, database, c.Lease, func(ctx context.Context) error {
		_, err := store.RecordHarnessModelEvents(ctx, c.Lease, c.CodeSession, HarnessModelStart, nil, nil)
		return err
	})
	if !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("start after expiry: %v", err)
	}
}

func TestHarnessFinishAfterLockPostgres(t *testing.T) {
	ctx, database, store, c := newHarnessControlTurn(t)
	if _, err := store.RecordHarnessModelEvents(ctx, c.Lease, c.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	err := expireWhileBlocked(ctx, database, c.Lease, func(ctx context.Context) error {
		return finishRenewalModel(ctx, store, c)
	})
	if !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("completion after expiry: %v", err)
	}
}

func finishRenewalModel(ctx context.Context, store *DB, c HarnessTurnClaim) error {
	event := harnessReplayEvent(c.Lease.Ref, "agent.message", `{"content":[{"type":"text","text":"done"}]}`)
	_, err := store.RecordHarnessModelEvents(ctx, c.Lease, c.CodeSession, HarnessModelEnd, []SessionEvent{event}, &HarnessModelCompletion{UserText: "read", Message: harness.AssistantMessage{Text: "done"}})
	return err
}

type renewalState struct {
	Phase   string `json:"phase"`
	Lease   string `json:"lease"`
	Result  string `json:"result"`
	Epoch   int64  `json:"epoch"`
	Starts  int    `json:"starts"`
	Replies int    `json:"replies"`
	OldDone bool   `json:"oldDone"`
	Stale   bool   `json:"stale"`
	Probed  bool   `json:"probed"`
}

type renewalReplay struct {
	t                      *testing.T
	database               *sql.DB
	store                  *DB
	old, next              HarnessTurnClaim
	until                  time.Time
	result                 string
	oldDone, stale, probed bool
}

func TestHarnessTraceRenewal(t *testing.T) {
	RunHarnessTraces(t, "renewal", func(t *testing.T, source, data []byte) error {
		r := renewalReplay{t: t}
		return harnesstrace.Replay("renewal", source, data, r.apply, r.observe)
	})
}

func (r *renewalReplay) race(pair [2]string) (bool, error) {
	if pair != [2]string{"stale", "takeover"} && pair != [2]string{"late", "finish"} {
		return false, fmt.Errorf("invalid renewal race %v", pair)
	}
	a, b := raceHarnessActions(func() error { return r.apply(harnesstrace.Command{Op: pair[0]}) }, func() error { return r.apply(harnesstrace.Command{Op: pair[1]}) })
	return false, errors.Join(a, b)
}

func (r *renewalReplay) start(c HarnessTurnClaim) error {
	event := harnessReplayEvent(c.Lease.Ref, "span.model_request_start", `{"model":"priced"}`)
	_, err := r.store.RecordHarnessModelEvents(r.t.Context(), c.Lease, c.CodeSession, HarnessModelStart, []SessionEvent{event}, nil)
	return err
}

func (r *renewalReplay) apply(cmd harnesstrace.Command) error {
	ctx := r.t.Context()
	switch cmd.Op {
	case "init":
		_, r.database, r.store, r.old = newHarnessControlTurn(r.t)
		r.until = time.Now().UTC().Add(3 * time.Minute).Truncate(time.Microsecond)
		return r.start(r.old)
	case "lost", "rollback":
		err := hideHarnessCommit(r.t, r.store, cmd.Op == "lost", func(tx yourbatis.Executor) error {
			return renewHarnessTurnTx(ctx, tx, r.old.Lease, r.until)
		})
		if err != errHiddenHarnessCommit {
			return fmt.Errorf("renewal transaction: %w", err)
		}
		r.result = cmd.Op
	case "blocked":
		err := expireWhileBlocked(ctx, r.database, r.old.Lease, func(ctx context.Context) error {
			return r.store.RenewHarnessTurn(ctx, r.old.Lease, r.until)
		})
		if !errors.Is(err, ErrWorkerEpochMismatch) {
			return fmt.Errorf("blocked renewal: %v", err)
		}
		r.result = cmd.Op
	case "probe", "takeover":
		c, err := r.store.ClaimHarnessTurn(ctx, r.old.Lease.Ref, HarnessTurnDelivery{}, "next", time.Now().Add(time.Minute))
		if cmd.Op == "probe" {
			var conflict *HarnessClaimConflict
			if !errors.As(err, &conflict) || conflict.RemainingLease <= 0 {
				return fmt.Errorf("expected live lease conflict: %v", err)
			}
			r.probed = true
			return nil
		}
		if err != nil {
			return err
		}
		r.next = c
	case "release":
		return r.store.ReleaseHarnessTurn(ctx, r.old.Lease)
	case "expire":
		_, err := r.database.ExecContext(ctx, expireHarnessLeasesSQL, r.old.Lease.Ref.UUID)
		return err
	case "stale":
		err := r.store.RenewHarnessTurn(ctx, r.old.Lease, r.until)
		if !errors.Is(err, ErrWorkerEpochMismatch) {
			return fmt.Errorf("stale renewal: %v", err)
		}
		r.stale = true
	case "win", "late":
		err := finishRenewalModel(ctx, r.store, r.old)
		if cmd.Op == "late" {
			if !errors.Is(err, ErrWorkerEpochMismatch) {
				return fmt.Errorf("late completion: %v", err)
			}
		} else if err != nil {
			return err
		}
		r.oldDone = true
	case "start":
		return r.start(r.next)
	case "finish":
		return finishRenewalModel(ctx, r.store, r.next)
	default:
		return fmt.Errorf("unknown renewal action %s", cmd.Op)
	}
	return nil
}

func (r *renewalReplay) observe() (renewalState, error) {
	s := renewalState{Lease: "none", Result: r.result, OldDone: r.oldDone, Stale: r.stale, Probed: r.probed}
	ctx := r.t.Context()
	ref := r.old.Lease.Ref
	var model, turn sql.NullTime
	err := r.database.QueryRowContext(ctx, `SELECT execution->>'state',worker_epoch,lease_expires_at,
 CAST(execution->>'lease_until' AS timestamptz) FROM harness_thread_state WHERE execution_input_uuid=$1`, ref.UUID).Scan(&s.Phase, &s.Epoch, &model, &turn)
	if err != nil {
		return s, err
	}
	if model.Valid != turn.Valid || !model.Time.Equal(turn.Time) {
		return s, errors.New("model and turn deadlines diverged")
	}
	row, found, err := NewCloudHarnessMapper(r.store.mapperDB).LockCurrentTurn(ctx, ref)
	if err != nil {
		return s, err
	}
	if !found || row.WorkerEpoch != s.Epoch || row.ModelLeaseMS != row.TurnLeaseMS {
		return s, errors.New("lease projection diverged")
	}
	if row.ModelLeaseMS > 0 {
		switch {
		case model.Time.Equal(r.until):
			s.Lease = "extended"
		case s.Epoch == 1:
			s.Lease = "initial"
		default:
			s.Lease = "new"
		}
	}
	var idle, usage int
	err = r.database.QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE event_type='span.model_request_start'),
 count(*) FILTER(WHERE event_type='agent.message'),count(*) FILTER(WHERE event_type='session.status_idle'),
 count(*) FILTER(WHERE event_type='session.usage') FROM session_events WHERE session_uuid=$1`, ref.SessionUUID).Scan(&s.Starts, &s.Replies, &idle, &usage)
	if err == nil && (idle != s.Replies || usage != s.Replies) {
		return s, fmt.Errorf("replies=%d idle=%d usage=%d", s.Replies, idle, usage)
	}
	return s, err
}

func TestHarnessBudgetParkAfterLockPostgres(t *testing.T) {
	ctx, database, store, c := newHarnessControlTurn(t)
	err := expireWhileBlocked(ctx, database, c.Lease, func(ctx context.Context) error {
		_, err := store.ParkHarnessBudget(ctx, c.Lease)
		return err
	})
	if !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("expired worker changed budget wait after lock: %v", err)
	}
}
