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

const expireHarnessLeasesSQL = `UPDATE harness_thread_leases SET expires_at=statement_timestamp() WHERE turn_uuid=$1`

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
	if _, err = tx.ExecContext(ctx, `SELECT 1 FROM harness_thread_leases WHERE turn_uuid=$1 FOR UPDATE`, lease.Ref.UUID); err != nil {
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
	_, err := store.RecordHarnessModelEvents(ctx, c.Lease, c.CodeSession, HarnessModelEnd, []SessionEvent{event}, &HarnessModelCompletion{UserText: "read", Message: harness.TextAssistantMessage("done")})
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

func recoveryTestDelivery(ctx context.Context, store *DB, ref HarnessTurnRef) (HarnessTurnDelivery, error) {
	var delivery HarnessTurnDelivery
	row, found, err := NewCloudHarnessMapper(store.mapperDB).Find(ctx, ref)
	if err != nil {
		return delivery, err
	}
	if !found || row.State != "pending" || !row.WakePending || row.ResumeInputKind != HarnessTurnRecovery || row.ResumeInputUUID == nil || *row.ResumeInputUUID == "" || *row.ResumeInputUUID == ref.UUID {
		return delivery, errors.New("missing pending recovery wake")
	}
	input := ref
	input.UUID = *row.ResumeInputUUID
	task, found, err := store.HarnessResumeWork(ctx, input, HarnessTurnRecovery)
	if err != nil {
		return delivery, err
	}
	if !found || task.Ref != ref || task.InputUUID != input.UUID {
		return delivery, errors.New("recovery wake did not resolve original turn")
	}
	return HarnessTurnDelivery{InputUUID: task.InputUUID, TaskUUID: task.UUID, Kind: task.Kind, ToolUUID: task.ToolUUID}, nil
}

type renewalReplay struct {
	delivery               HarnessTurnDelivery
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
		c, err := r.store.ClaimHarnessTurn(ctx, r.old.Lease.Ref, r.delivery, "next", time.Now().Add(time.Minute))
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
		if err := r.store.ReleaseHarnessTurn(ctx, r.old.Lease); err != nil {
			return err
		}
		ref := r.old.Lease.Ref
		_, err := r.store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: ref.UUID}, "obsolete", time.Now().Add(time.Minute))
		if !errors.Is(err, ErrInvalidState) {
			return fmt.Errorf("obsolete input after release: %v", err)
		}
		r.delivery, err = recoveryTestDelivery(ctx, r.store, ref)
		return err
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
	var model sql.NullTime
	err := r.database.QueryRowContext(ctx, `SELECT hts.execution_state,hts.worker_epoch,l.expires_at FROM harness_thread_state hts LEFT JOIN harness_thread_leases l ON l.session_uuid=hts.session_uuid AND l.thread_uuid=hts.thread_uuid WHERE hts.execution_input_uuid=$1`, ref.UUID).Scan(&s.Phase, &s.Epoch, &model)
	if err != nil {
		return s, err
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

func TestHarnessQueueHandoffPostgres(t *testing.T) {
	for _, commit := range []bool{false, true} {
		t.Run(fmt.Sprintf("commit_%t_response_lost", commit), func(t *testing.T) {
			ctx, database, store, c := newHarnessControlTurn(t)
			ref := c.Lease.Ref
			input := HarnessTurnDelivery{FromTurnsQueue: true, InputUUID: ref.UUID}
			execClaimTest(t, ctx, database, expireHarnessLeasesSQL, ref.UUID)
			err := hideHarnessCommit(t, store, commit, func(tx yourbatis.Executor) error {
				result, err := claimHarnessTurnTx(ctx, tx, ref, input, "duplicate", time.Now().Add(time.Minute))
				if err == nil && (!result.RecoveryScheduled || result.Lease.Epoch != 0) {
					return fmt.Errorf("ordinary delivery took over at epoch %d", result.Lease.Epoch)
				}
				return err
			})
			if !errors.Is(err, errHiddenHarnessCommit) {
				t.Fatal(err)
			}
			before, err := store.ListReadyHarnessInputs(ctx, 64)
			if err != nil || (commit && len(before) != 1) || (!commit && len(before) != 0) {
				t.Fatalf("after hidden commit: wakes=%d err=%v", len(before), err)
			}
			got, err := store.ClaimHarnessTurn(ctx, ref, input, "retry", time.Now().Add(time.Minute))
			if commit {
				if !errors.Is(err, ErrInvalidState) {
					t.Fatalf("expected stale input after commit: %v", err)
				}
			} else if err != nil || !got.RecoveryScheduled {
				t.Fatalf("retry failed to schedule: %v", err)
			}
			wake := VerifyQueueHandoff(t, store, c)
			if commit && wake.InputUUID != before[0].InputUUID {
				t.Fatal("duplicate replaced the recovery wake")
			}
		})
	}
}

func VerifyQueueHandoff(t *testing.T, store *DB, c HarnessTurnClaim) HarnessWake {
	t.Helper()
	ctx := t.Context()
	ref := c.Lease.Ref
	if n, err := store.RecoverExpiredHarnessTurns(ctx, 64); err != nil || n != 0 {
		t.Fatalf("second sweep: %d %v", n, err)
	}
	ready, err := store.ListReadyHarnessInputs(ctx, 64)
	if err != nil || len(ready) != 1 {
		t.Fatalf("ready=%d err=%v", len(ready), err)
	}
	wake := ready[0]
	if wake.Kind != HarnessTurnRecovery || wake.Turn.UUID != ref.UUID || wake.InputUUID == "" || wake.InputUUID == ref.UUID {
		t.Fatalf("unexpected recovery %+v", wake)
	}
	m := NewCloudHarnessMapper(store.mapperDB)
	row, found, err := m.Find(ctx, ref)
	if err != nil || !found || row.State != "pending" || row.WorkerEpoch != c.Lease.Epoch || row.Attempts != 1 {
		t.Fatalf("handoff state=%s epoch=%d attempts=%d err=%v", row.State, row.WorkerEpoch, row.Attempts, err)
	}
	if err = store.RenewHarnessTurn(ctx, c.Lease, time.Now().Add(time.Minute)); !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("stale owner renewed: %v", err)
	}
	recovered, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: wake.InputUUID}, "recovered", time.Now().Add(time.Minute))
	if err != nil || recovered.RecoveryScheduled || recovered.Lease.Epoch != c.Lease.Epoch+1 {
		t.Fatalf("recovery epoch=%d err=%v", recovered.Lease.Epoch, err)
	}
	return wake
}

func TestHarnessQueueLeaseBoundariesPostgres(t *testing.T) {
	ctx, database, store, c := newHarnessControlTurn(t)
	ref := c.Lease.Ref
	input := HarnessTurnDelivery{FromTurnsQueue: true, InputUUID: ref.UUID}
	for _, query := range []string{
		"",
		"UPDATE harness_thread_leases SET expires_at=NULL WHERE turn_uuid=$1",
	} {
		if query != "" {
			execClaimTest(t, ctx, database, query, ref.UUID)
		}
		got, err := store.ClaimHarnessTurn(ctx, ref, input, "duplicate", time.Now().Add(time.Minute))
		if !errors.Is(err, ErrWorkerEpochMismatch) || got.RecoveryScheduled || got.Lease.Epoch != 0 {
			t.Fatalf("unexpected handoff %q: %v", query, err)
		}
	}
	execClaimTest(t, ctx, database, expireHarnessLeasesSQL, ref.UUID)
	input.FromTurnsQueue = false
	direct, err := store.ClaimHarnessTurn(ctx, ref, input, "direct", time.Now().Add(time.Minute))
	if err != nil || direct.RecoveryScheduled || direct.Lease.Epoch != c.Lease.Epoch+1 {
		t.Fatalf("non-queue takeover: epoch=%d err=%v", direct.Lease.Epoch, err)
	}
	execClaimTest(t, ctx, database, expireHarnessLeasesSQL, ref.UUID)
	input.FromTurnsQueue = true
	if got, err := store.ClaimHarnessTurn(ctx, ref, input, "duplicate-expired", time.Now().Add(time.Minute)); err != nil || !got.RecoveryScheduled {
		t.Fatalf("expected queued recovery on expired lease: got=%+v err=%v", got, err)
	}
}

func TestHarnessQueueRacePostgres(t *testing.T) {
	for _, sweep := range []bool{false, true} {
		t.Run(fmt.Sprintf("sweeper_%t", sweep), func(t *testing.T) {
			ctx, database, store, c := newHarnessControlTurn(t)
			ref := c.Lease.Ref
			execClaimTest(t, ctx, database, expireHarnessLeasesSQL, ref.UUID)
			type result struct {
				scheduled int
				err       error
			}
			start := make(chan struct{})
			const workers = 8
			results := make(chan result, workers)
			for i := range workers {
				go func() {
					<-start
					if sweep && i == 0 {
						n, err := store.RecoverExpiredHarnessTurns(ctx, 64)
						results <- result{n, err}
						return
					}
					input := HarnessTurnDelivery{FromTurnsQueue: true, InputUUID: ref.UUID}
					got, err := store.ClaimHarnessTurn(ctx, ref, input, "duplicate", time.Now().Add(time.Minute))
					switch {
					case errors.Is(err, ErrInvalidState):
						results <- result{}
					case err != nil:
						results <- result{err: err}
					case got.RecoveryScheduled && got.Lease.Epoch == 0:
						results <- result{scheduled: 1}
					default:
						results <- result{err: fmt.Errorf("unexpected epoch %d", got.Lease.Epoch)}
					}
				}()
			}
			close(start)
			scheduled := 0
			for range workers {
				r := <-results
				if r.err != nil {
					t.Error(r.err)
				}
				scheduled += r.scheduled
			}
			if scheduled != 1 {
				t.Fatalf("scheduled %d times", scheduled)
			}
			VerifyQueueHandoff(t, store, c)
		})
	}
}
