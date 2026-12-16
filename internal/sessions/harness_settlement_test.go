package sessions

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestHarnessSettlementDoesNotReplayUncertainResults(t *testing.T) {
	rollback := &pgconn.PgError{Code: "40001"}
	for _, cause := range []error{io.EOF, context.DeadlineExceeded, context.Canceled, db.ErrWorkerEpochMismatch, db.ErrInvalidState, &pgconn.PgError{Code: "40003"}, &pgconn.PgError{Code: "23505"}, errors.Join(rollback, io.EOF)} {
		calls := 0
		_, err := retryHarnessSettlement(t.Context(), func() ([]db.SessionEvent, error, bool) {
			calls++
			return nil, cause, true
		}, func() ([]db.SessionEvent, error) { t.Fatal("unexpected failure write"); return nil, nil })
		if calls != 1 || !errors.Is(err, cause) {
			t.Fatal(calls, err)
		}
	}
	calls := 0
	_, err := retryHarnessSettlement(t.Context(), func() ([]db.SessionEvent, error, bool) { calls++; return nil, rollback, false }, nil)
	if calls != 1 || !errors.Is(err, rollback) {
		t.Fatal("post-commit replay", calls, err)
	}
}

func TestHarnessSettlementCancellationAndFencing(t *testing.T) {
	for _, cancelled := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		calls := 0
		_, err := retryHarnessSettlement(ctx, func() ([]db.SessionEvent, error, bool) {
			calls++
			if calls == 1 {
				if cancelled {
					cancel()
				}
				return nil, &pgconn.PgError{Code: "40P01"}, true
			}
			return nil, db.ErrWorkerEpochMismatch, true
		}, nil)
		cancel()
		if cancelled && (calls != 1 || !errors.Is(err, context.Canceled)) || !cancelled && (calls != 2 || !errors.Is(err, db.ErrWorkerEpochMismatch)) {
			t.Fatal(cancelled, calls, err)
		}
	}
}

func TestHarnessSettlementRetryLimit(t *testing.T) {
	for _, terminalErr := range []error{db.ErrWorkerEpochMismatch, nil} {
		attempts, failures := 0, 0
		events, err := retryHarnessSettlement(t.Context(), func() ([]db.SessionEvent, error, bool) {
			attempts++
			return nil, &pgconn.PgError{Code: "40001"}, true
		}, func() ([]db.SessionEvent, error) {
			failures++
			if terminalErr != nil {
				return nil, terminalErr
			}
			return []db.SessionEvent{{EventType: "session.error"}}, nil
		})
		if attempts != 4 || failures != 1 || terminalErr != nil && (!errors.Is(err, terminalErr) || len(events) != 0) || terminalErr == nil && (err != nil || len(events) != 1) {
			t.Fatal(attempts, failures, err, events)
		}
	}
}

func TestHarnessSettlementReusesResult(t *testing.T) {
	calls := 0
	events, err := retryHarnessSettlement(t.Context(), func() ([]db.SessionEvent, error, bool) {
		calls++
		if calls < 4 {
			return nil, fmt.Errorf("transaction: %w", &pgconn.PgError{Code: "40001"}), true
		}
		return []db.SessionEvent{{UUID: "original"}}, nil, false
	}, nil)
	if calls != 4 || err != nil || len(events) != 1 || events[0].UUID != "original" {
		t.Fatal(calls, events, err)
	}
}

func TestSettlementScopeAndPreparedResult(t *testing.T) {
	ref := db.HarnessTurnRef{SessionUUID: "main"}
	for _, completion := range []*db.HarnessModelCompletion{nil, {Compact: true}, {CompactionSummary: "summary"}} {
		if retryableModelEnd(ref, db.HarnessModelEnd, completion) {
			t.Fatal("unexpected retry scope")
		}
	}
	completion := &db.HarnessModelCompletion{}
	if retryableModelEnd(ref, db.HarnessModelStart, completion) || retryableModelEnd(db.HarnessTurnRef{SessionUUID: "main", ThreadUUID: "child"}, db.HarnessModelEnd, completion) {
		t.Fatal("unexpected phase or thread")
	}
	h := &Handler{}
	events := []db.SessionEvent{{UUID: "same"}}
	attempts := 0
	_, exhausted, err := h.commitHarnessModel(t.Context(), ref, db.HarnessModelEnd, events, completion, func(_ context.Context, phase db.HarnessModelPhase, batch []db.SessionEvent, c *db.HarnessModelCompletion) ([]db.SessionEvent, error) {
		attempts++
		if phase != db.HarnessModelEnd || c != completion || len(batch) != 1 || batch[0].UUID != "same" {
			t.Fatal("prepared result changed")
		}
		if attempts == 1 {
			return nil, &pgconn.PgError{Code: "40P01"}
		}
		return nil, nil
	})
	if err != nil || exhausted || attempts != 2 {
		t.Fatal(attempts, exhausted, err)
	}
}
