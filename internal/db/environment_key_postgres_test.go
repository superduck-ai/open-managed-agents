//go:build integration

package db

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestEnvironmentKeyTouchConcurrentThrottlePostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	envUUID := "53000000-0000-0000-0000-000000000111"
	keyUUID := "53000000-0000-0000-0000-000000000112"
	keyHash := "hash_concurrent_throttle_test"
	execClaimTest(t, ctx, database, `
		INSERT INTO workspaces (uuid, external_id, organization_uuid, name)
		VALUES ($1, 'wrkspc_claim_test', $2, 'Claim Test')
		ON CONFLICT (uuid) DO NOTHING`,
		claimTestWorkspace, claimTestOrganization,
	)
	execClaimTest(t, ctx, database, `
		INSERT INTO environments (uuid, external_id, organization_uuid, workspace_uuid, name, config)
		VALUES ($1, 'env_key_throttle', $2, $3, 'throttle', '{"type":"cloud"}'::jsonb)`,
		envUUID, claimTestOrganization, claimTestWorkspace,
	)
	execClaimTest(t, ctx, database, `
		INSERT INTO environment_keys (
			uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id,
			key_hash, status, last_used_at
		) VALUES ($1, 'envk_throttle', $2, $3, $4, 'env_key_throttle', $5, 'active', NOW() - INTERVAL '2 minutes')`,
		keyUUID, claimTestOrganization, claimTestWorkspace, envUUID, keyHash,
	)

	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE environment_keys SET last_used_at = NOW() WHERE uuid = $1`, keyUUID); err != nil {
		t.Fatal(err)
	}

	const contenders = 8
	var wg sync.WaitGroup
	errs := make(chan error, contenders)
	for range contenders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key, callErr := store.GetEnvironmentKey(ctx, keyHash)
			if callErr != nil {
				errs <- callErr
				return
			}
			if key.UUID != keyUUID {
				errs <- fmt.Errorf("unexpected key result: uuid=%q", key.UUID)
			}
		}()
	}
	time.Sleep(100 * time.Millisecond)

	var ctidBefore string
	var usedBefore time.Time
	if err := tx.QueryRowContext(ctx, `SELECT ctid::text, last_used_at FROM environment_keys WHERE uuid = $1`, keyUUID).Scan(&ctidBefore, &usedBefore); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	wg.Wait()
	close(errs)
	for callErr := range errs {
		t.Fatal(callErr)
	}

	var ctidAfter string
	var usedAfter time.Time
	if err := database.QueryRowContext(ctx, `SELECT ctid::text, last_used_at FROM environment_keys WHERE uuid = $1`, keyUUID).Scan(&ctidAfter, &usedAfter); err != nil {
		t.Fatal(err)
	}
	if ctidAfter != ctidBefore || !usedAfter.Equal(usedBefore) {
		t.Fatalf("concurrent touch rewrote row under throttle: before=(%s,%v) after=(%s,%v)", ctidBefore, usedBefore, ctidAfter, usedAfter)
	}

	execClaimTest(t, ctx, database, `UPDATE environment_keys SET last_used_at = NOW() - INTERVAL '2 minutes' WHERE uuid = $1`, keyUUID)
	if key, err := store.GetEnvironmentKey(ctx, keyHash); err != nil || key.UUID != keyUUID {
		t.Fatalf("GetEnvironmentKey after expiry = (%q, %v)", key.UUID, err)
	}
	var refreshed time.Time
	if err := database.QueryRowContext(ctx, `SELECT last_used_at FROM environment_keys WHERE uuid = $1`, keyUUID).Scan(&refreshed); err != nil {
		t.Fatal(err)
	}
	if time.Since(refreshed) > 10*time.Second {
		t.Fatalf("expired last_used_at was not refreshed: %v", refreshed)
	}
}
