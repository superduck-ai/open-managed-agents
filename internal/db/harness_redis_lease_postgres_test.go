//go:build integration

package db

import (
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestHarnessRedisLeaseClaimFenceAndRecoverPostgres(t *testing.T) {
	ctx, database, store, ref := newHarnessControlInput(t)
	tokenHash := "redis-lease-hash-1"
	claim, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{
		RedisLease: true,
		WorkerID:   "worker-a",
	}, tokenHash, time.Now().Add(30*time.Second))
	if err != nil {
		t.Fatalf("claim redis lease: %v", err)
	}

	var workerID sql.NullString
	var leaseExpires sql.NullTime
	var leaseClaimed sql.NullTime
	var executionState string
	if err := database.QueryRowContext(ctx, `
		SELECT l.worker_id, l.expires_at, l.claimed_at, hts.execution_state
		FROM harness_thread_state hts
		JOIN harness_thread_leases l
		  ON l.session_uuid = hts.session_uuid AND l.thread_uuid = hts.thread_uuid
		WHERE hts.session_uuid = $1 AND hts.thread_uuid = $2 AND hts.execution_input_uuid = $3
	`, ref.SessionUUID, ref.EffectiveThreadUUID(), ref.UUID).Scan(&workerID, &leaseExpires, &leaseClaimed, &executionState); err != nil {
		t.Fatalf("inspect lease row: %v", err)
	}
	if !workerID.Valid || workerID.String != "worker-a" {
		t.Fatalf("lease_worker_id = %+v, want worker-a", workerID)
	}
	if leaseExpires.Valid || executionState != "running" {
		t.Fatalf("expected null pg lease expiry and running state, got lease_expires_at=%+v state=%q", leaseExpires, executionState)
	}
	if !leaseClaimed.Valid {
		t.Fatal("expected lease_claimed_at populated")
	}

	if _, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{
		FromTurnsQueue: true,
		RedisLease:     true,
		WorkerID:       "worker-b",
		InputUUID:      ref.UUID,
	}, "redis-lease-hash-2", time.Now().Add(30*time.Second)); !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("concurrent claim err = %v, want ErrWorkerEpochMismatch", err)
	} else {
		var conflict *HarnessClaimConflict
		if !errors.As(err, &conflict) || conflict.Reason != "model_lease_held" {
			t.Fatalf("unexpected conflict = %+v", conflict)
		}
	}

	expired, err := NewCloudHarnessMapper(store.mapperDB).ListExpiredRunningTurns(ctx, 64)
	if err != nil {
		t.Fatalf("list expired: %v", err)
	}
	if len(expired) != 0 {
		t.Fatalf("expected Redis-leased turn excluded from PG expiry sweep, got %+v", expired)
	}

	if _, err := NewCloudHarnessMapper(store.mapperDB).LockModelLease(ctx, claim.Lease); err != nil {
		t.Fatalf("LockModelLease on Redis lease: %v", err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatalf("HarnessModelStart on Redis lease: %v", err)
	}

	stale, err := store.ListStaleRunningRedisHarnessTurns(ctx, time.Now().Add(time.Minute), 16)
	if err != nil {
		t.Fatalf("list stale redis turns: %v", err)
	}
	if len(stale) != 1 || stale[0].TurnUUID != ref.UUID || stale[0].TokenHash != tokenHash {
		t.Fatalf("unexpected stale redis turns: %+v", stale)
	}

	target := HarnessTokenLeaseTarget{
		WorkspaceUUID: ref.WorkspaceUUID,
		SessionUUID:   ref.SessionUUID,
		ThreadUUID:    ref.EffectiveThreadUUID(),
		TurnUUID:      ref.UUID,
		TokenHash:     tokenHash,
	}
	wrong := target
	wrong.TokenHash = "wrong-hash"
	recovered, _, err := store.RecoverHarnessTurnByToken(ctx, wrong)
	if err != nil || recovered {
		t.Fatalf("wrong token recovered=%v err=%v", recovered, err)
	}

	recovered, batch, err := store.RecoverHarnessTurnByToken(ctx, target)
	if err != nil || !recovered || batch == nil || len(batch.Events) == 0 {
		t.Fatalf("recover by token: recovered=%v batch=%+v err=%v", recovered, batch, err)
	}
	recoveredAgain, _, err := store.RecoverHarnessTurnByToken(ctx, target)
	if err != nil || recoveredAgain {
		t.Fatalf("repeat recover should be idempotent: recovered=%v err=%v", recoveredAgain, err)
	}

	if _, err := NewCloudHarnessMapper(store.mapperDB).LockModelLease(ctx, claim.Lease); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected old epoch fenced after recovery, got %v", err)
	}
	var leaseRows int
	if err := database.QueryRowContext(ctx, `
		SELECT count(*)
		FROM harness_thread_leases
		WHERE session_uuid = $1 AND thread_uuid = $2 AND turn_uuid = $3
	`, ref.SessionUUID, ref.EffectiveThreadUUID(), ref.UUID).Scan(&leaseRows); err != nil {
		t.Fatalf("inspect recovered lease row: %v", err)
	}
	if leaseRows != 0 {
		t.Fatalf("expected lease row deleted after recovery, got %d", leaseRows)
	}
}

func TestHarnessRedisLeaseReleaseAndAbandonPostgres(t *testing.T) {
	ctx, database, store, ref := newHarnessControlInput(t)
	tokenHash := "redis-lease-release-hash"
	claim, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{
		RedisLease: true,
		WorkerID:   "worker-r",
	}, tokenHash, time.Now().Add(30*time.Second))
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := store.ReleaseHarnessTurn(ctx, claim.Lease); err != nil {
		t.Fatalf("release redis lease: %v", err)
	}
	released, err := store.HarnessModelReleased(ctx, claim.Lease, claim.Task)
	if err != nil || !released {
		t.Fatalf("expected released=true, got released=%v err=%v", released, err)
	}
	var leaseCount int
	if err := database.QueryRowContext(ctx, `
		SELECT count(*)
		FROM harness_thread_leases
		WHERE session_uuid = $1 AND thread_uuid = $2 AND turn_uuid = $3
	`, ref.SessionUUID, ref.EffectiveThreadUUID(), ref.UUID).Scan(&leaseCount); err != nil {
		t.Fatalf("inspect released row: %v", err)
	}
	if leaseCount != 0 {
		t.Fatalf("expected released lease row deleted, got %d", leaseCount)
	}

	ctx2, database2, store2, ref2 := newHarnessControlInput(t)
	secondHash := "redis-lease-abandon-hash"
	second, err := store2.ClaimHarnessTurn(ctx2, ref2, HarnessTurnDelivery{
		RedisLease: true,
		WorkerID:   "worker-a2",
	}, secondHash, time.Now().Add(30*time.Second))
	if err != nil {
		t.Fatalf("claim for abandon: %v", err)
	}
	ok, abandonErr := store2.AbandonUnstartedHarnessClaim(ctx2, harnessControlSessionID, second.Lease, secondHash)
	if abandonErr != nil || !ok {
		t.Fatalf("abandon redis lease: ok=%v err=%v", ok, abandonErr)
	}
	if err := database2.QueryRowContext(ctx2, `
		SELECT count(*)
		FROM harness_thread_leases
		WHERE session_uuid = $1 AND thread_uuid = $2 AND turn_uuid = $3
	`, ref2.SessionUUID, ref2.EffectiveThreadUUID(), ref2.UUID).Scan(&leaseCount); err != nil {
		t.Fatalf("inspect abandoned row: %v", err)
	}
	if leaseCount != 0 {
		t.Fatalf("expected abandoned lease row deleted, got %d", leaseCount)
	}
}
