//go:build integration

package db

import (
	"context"
	"errors"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestHarnessCanceledTransactionReleasesLockPostgres(t *testing.T) {
	ctx, database, store, claim := newHarnessControlTurn(t)
	cfg, err := harnessWorkerPoolConfig(os.Getenv("TEST_MIGRATION_DATABASE_URL"), 1)
	if err != nil {
		t.Fatal(err)
	}
	var schema string
	if err := database.QueryRowContext(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	dial := cfg.ConnConfig.DialFunc
	var delay atomic.Bool
	attempted := make(chan struct{})
	resume := make(chan struct{})
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		if delay.CompareAndSwap(true, false) {
			close(attempted)
			select {
			case <-resume:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return dial(ctx, network, address)
	}
	pool, err := connectPool(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	worker := newDB(pool, nil)
	defer worker.Close()
	defer close(resume)
	held, err := store.mapperDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Rollback() }()
	ref := claim.Lease.Ref
	if err := NewHarnessTurnMapper(held).MarkPublished(ctx, ref); err != nil {
		t.Fatal(err)
	}
	err = worker.mapperDB.Transaction(ctx, func(ex yourbatis.Executor) error {
		if _, found, err := NewCloudHarnessMapper(ex).LockCurrentTurn(ctx, ref); err != nil {
			return err
		} else if !found {
			return ErrNotFound
		}
		delay.Store(true)
		query, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		defer cancel()
		return NewHarnessTurnMapper(ex).MarkPublished(query, ref)
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected canceled update, got %v", err)
	}
	select {
	case <-attempted:
	case <-time.After(2 * time.Second):
		t.Fatal("missing asynchronous cancellation")
	}
	if err := held.Rollback(); err != nil {
		t.Fatal(err)
	}
	settle, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := store.ReleaseHarnessTurn(settle, claim.Lease); err != nil {
		t.Fatalf("release blocked behind canceled transaction: %v", err)
	}
	delivery, err := recoveryTestDelivery(settle, store, ref)
	if err != nil {
		t.Fatal(err)
	}
	next, err := worker.ClaimHarnessTurn(settle, ref, delivery, "new-owner", time.Now().Add(time.Minute))
	if err != nil || next.Lease.Epoch <= claim.Lease.Epoch {
		t.Fatalf("takeover epoch %d after %d: %v", next.Lease.Epoch, claim.Lease.Epoch, err)
	}
	if err := store.ReleaseHarnessTurn(settle, claim.Lease); !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("stale release: %v", err)
	}
	if err := worker.ReleaseHarnessTurn(settle, next.Lease); err != nil {
		t.Fatal(err)
	}
}
