//go:build integration

package db

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestSessionInputIndexMigration(t *testing.T) {
	databaseURL := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, provider := newIsolatedMigrationTestDatabase(t, databaseURL)
	if _, err := provider.UpTo(ctx, 64); err != nil {
		t.Fatal(err)
	}
	assertMigrationColumnExists(t, ctx, database, "code_sessions", "worker_turn_started", true)
	assertMigrationColumnNullable(t, ctx, database, "session_events", "processed_at", "YES")
	var exists bool
	if err := database.QueryRowContext(ctx, `SELECT to_regclass('session_events_processed_order_idx') IS NOT NULL`).Scan(&exists); err != nil || exists {
		t.Fatalf("state migration must not create the index: exists=%t err=%v", exists, err)
	}

	// A writer makes the concurrent build wait after creating an invalid index.
	writer, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, `UPDATE session_events SET processed_at = processed_at WHERE false`); err != nil {
		t.Fatal(err)
	}
	blocked, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := provider.UpTo(blocked, 65); err == nil || blocked.Err() == nil {
		t.Fatalf("expected index build to time out waiting for the writer: %v", err)
	}
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	var valid bool
	if err := database.QueryRowContext(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid = 'session_events_processed_order_idx'::regclass`).Scan(&valid); err != nil || valid {
		t.Fatalf("interrupted build must leave an invalid index: valid=%t err=%v", valid, err)
	}
	if _, err := provider.UpTo(ctx, 65); err != nil {
		t.Fatalf("retry interrupted index migration: %v", err)
	}
	if err := database.QueryRowContext(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid = 'session_events_processed_order_idx'::regclass`).Scan(&valid); err != nil || !valid {
		t.Fatalf("retry must create a valid index: valid=%t err=%v", valid, err)
	}
	if _, err := provider.Down(ctx); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRowContext(ctx, `SELECT to_regclass('session_events_processed_order_idx') IS NOT NULL`).Scan(&exists); err != nil || exists {
		t.Fatalf("index migration rollback: exists=%t err=%v", exists, err)
	}
	assertMigrationColumnExists(t, ctx, database, "code_sessions", "worker_turn_started", true)
	assertMigrationColumnNullable(t, ctx, database, "session_events", "processed_at", "YES")

	// Earlier PR revisions already created this index in migration 64.
	if _, err := database.ExecContext(ctx, `CREATE INDEX session_events_processed_order_idx ON session_events (workspace_uuid, session_external_id, processed_at, id) WHERE deleted_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(ctx, 65); err != nil {
		t.Fatalf("upgrade with the earlier PR index: %v", err)
	}
}

func TestSessionInputMigrationRefusesLossyRollback(t *testing.T) {
	databaseURL := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, provider := newIsolatedMigrationTestDatabase(t, databaseURL)
	if _, err := provider.UpTo(ctx, 64); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(ctx, `INSERT INTO session_events(external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,event_type,payload,processed_at)
      VALUES ('sevt_queued',gen_random_uuid(),gen_random_uuid(),gen_random_uuid(),'session_test','user.message','{}',NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Down(ctx); err == nil {
		t.Fatal("rollback silently processed queued input")
	}
	var queued bool
	if err := database.QueryRowContext(ctx, `SELECT processed_at IS NULL FROM session_events WHERE external_id='sevt_queued'`).Scan(&queued); err != nil || !queued {
		t.Fatalf("queued input lost: queued=%t err=%v", queued, err)
	}
	assertMigrationColumnExists(t, ctx, database, "code_sessions", "worker_turn_started", true)
	// After normal processing drains the queue, rollback and re-up are safe.
	if _, err := database.ExecContext(ctx, `UPDATE session_events SET processed_at=now()`); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Down(ctx); err != nil {
		t.Fatal(err)
	}
	assertMigrationColumnNullable(t, ctx, database, "session_events", "processed_at", "NO")
	if _, err := provider.UpTo(ctx, 64); err != nil {
		t.Fatal(err)
	}
}

func TestSessionInputClaimExhaustionMigration(t *testing.T) {
	url := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, provider := newIsolatedMigrationTestDatabase(t, url)
	if _, err := provider.UpTo(ctx, 186); err != nil {
		t.Fatal(err)
	}
	assertMigrationColumnExists(t, ctx, database, "session_events", "claim_exhausted", false)
	if _, err := database.ExecContext(ctx, `INSERT INTO session_events
		(external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, thread_uuid, thread_external_id, event_type, payload, processed_at)
		VALUES ('sevt_pending', gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), 'session_test', gen_random_uuid(), 'primary', 'user.message', '{}', NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(ctx, 187); err != nil {
		t.Fatal(err)
	}
	var pending bool
	if err := database.QueryRowContext(ctx, `SELECT processed_at IS NULL AND NOT claim_exhausted FROM session_events WHERE external_id = 'sevt_pending'`).Scan(&pending); err != nil || !pending {
		t.Fatalf("existing input no longer pending: %v", err)
	}
	if _, err := provider.Down(ctx); err != nil {
		t.Fatal(err)
	}
	assertMigrationColumnExists(t, ctx, database, "session_events", "claim_exhausted", false)
	assertMigrationColumnExists(t, ctx, database, "channel_reply_deliveries", "reply_to", true)
}

func TestSessionInputClaimExhaustionMigrationFrom175(t *testing.T) {
	url := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, provider := newIsolatedMigrationTestDatabase(t, url)
	if _, err := provider.UpTo(ctx, 174); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(ctx, `
		ALTER TABLE session_events ADD COLUMN claim_exhausted boolean NOT NULL DEFAULT false;
		INSERT INTO goose_db_version (version_id, is_applied) VALUES (175, true);
		INSERT INTO session_events
			(external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, thread_uuid, thread_external_id, event_type, payload, processed_at, claim_exhausted)
			VALUES ('sevt_exhausted', gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), 'session_test', gen_random_uuid(), 'primary', 'user.message', '{}', NULL, true)`); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(ctx, 187); err != nil {
		t.Fatal(err)
	}
	assertMigrationColumnExists(t, ctx, database, "channel_reply_deliveries", "reply_to", true)
	var exhausted bool
	if err := database.QueryRowContext(ctx, `SELECT processed_at IS NULL AND claim_exhausted FROM session_events WHERE external_id = 'sevt_exhausted'`).Scan(&exhausted); err != nil || !exhausted {
		t.Fatalf("existing exhaustion marker lost: %v", err)
	}
}

func TestControlClaimIndexesMigration(t *testing.T) {
	url := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, provider := newIsolatedMigrationTestDatabase(t, url)
	if _, err := provider.UpTo(ctx, 189); err != nil {
		t.Fatal(err)
	}
	indexes := []string{"session_events_control_reply_lookup_idx", "session_events_interrupt_lookup_idx"}
	for _, idx := range indexes {
		var exists bool
		if err := database.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, idx).Scan(&exists); err != nil || exists {
			t.Fatalf("migration 189 must not create %s: exists=%t err=%v", idx, exists, err)
		}
	}

	writer, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, `UPDATE session_events SET processed_at = processed_at WHERE false`); err != nil {
		t.Fatal(err)
	}
	blocked, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := provider.UpTo(blocked, 190); err == nil || blocked.Err() == nil {
		t.Fatalf("expected concurrent index build to time out waiting for writer: %v", err)
	}
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	var valid bool
	if err := database.QueryRowContext(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid = 'session_events_control_reply_lookup_idx'::regclass`).Scan(&valid); err != nil || valid {
		t.Fatalf("interrupted build must leave an invalid index: valid=%t err=%v", valid, err)
	}
	if _, err := provider.UpTo(ctx, 190); err != nil {
		t.Fatalf("retry interrupted control claim indexes migration: %v", err)
	}
	for _, idx := range indexes {
		if err := database.QueryRowContext(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid = ($1::text)::regclass`, idx).Scan(&valid); err != nil || !valid {
			t.Fatalf("retry must create valid index %s: valid=%t err=%v", idx, valid, err)
		}
	}
	if _, err := provider.Down(ctx); err != nil {
		t.Fatal(err)
	}
	for _, idx := range indexes {
		var exists bool
		if err := database.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, idx).Scan(&exists); err != nil || exists {
			t.Fatalf("down migration must drop %s: exists=%t err=%v", idx, exists, err)
		}
	}
}
