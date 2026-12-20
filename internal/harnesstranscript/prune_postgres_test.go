//go:build integration

package harnesstranscript

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func exportEntries(t *testing.T, svc *Service, ctx context.Context, sessionUUID, threadUUID string) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := svc.ExportThread(ctx, sessionUUID, threadUUID, &buf); err != nil {
		t.Fatalf("export thread: %v", err)
	}
	return buf.Bytes()
}

func readPrunedThrough(t *testing.T, ctx context.Context, database *db.DB, sessionUUID, threadUUID string) int64 {
	t.Helper()
	state, found, err := database.FindHarnessPruneState(ctx, sessionUUID, threadUUID)
	if err != nil || !found {
		t.Fatalf("FindHarnessPruneState = (%+v, %t, %v)", state, found, err)
	}
	return state.PrunedThroughSeq
}

func TestPruneThreadPostgres(t *testing.T) {
	ctx, database, pool, _ := openIsolatedServiceDB(t)
	objects := &fakeSegmentStore{bucket: "oma-test"}
	policy := testPolicy()
	policy.PruneEnabled = true
	policy.TargetSegmentEntries = 3
	policy.PruneBatchRows = 2

	svc, err := New(database, objects, policy, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	sessionUUID, threadUUID := seedSessionEntries(t, ctx, database, pool, 6)
	var org, ws string
	if err := pool.QueryRow(ctx, `SELECT organization_uuid, workspace_uuid FROM sessions WHERE uuid = $1`, sessionUUID).Scan(&org, &ws); err != nil {
		t.Fatal(err)
	}
	conv := database.HarnessConversation(db.HarnessTurnLease{Ref: db.HarnessTurnRef{
		OrganizationUUID: org, WorkspaceUUID: ws, SessionUUID: sessionUUID,
	}})
	if err := svc.SealThread(ctx, sessionUUID, threadUUID); err != nil {
		t.Fatal(err)
	}
	if err := conv.SaveCompactionSummary(ctx, cloudharness.ThreadID(threadUUID), "summary", 4); err != nil {
		t.Fatal(err)
	}
	baseline := exportEntries(t, svc, ctx, sessionUUID, threadUUID)

	if err := svc.PruneThread(ctx, sessionUUID, threadUUID); err != nil {
		t.Fatal(err)
	}
	if pruned := readPrunedThrough(t, ctx, database, sessionUUID, threadUUID); pruned != 0 {
		t.Fatalf("fresh entries must not prune: seq=%d", pruned)
	}

	future := time.Now().UTC().Add(8 * 24 * time.Hour)
	svc.now = func() time.Time { return future }

	disabledPolicy := policy
	disabledPolicy.PruneEnabled = false
	disabledPolicy.DryRun = false
	disabledSvc, err := New(database, objects, disabledPolicy, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	disabledSvc.now = func() time.Time { return future }
	if err := disabledSvc.PruneThread(ctx, sessionUUID, threadUUID); err != nil {
		t.Fatal(err)
	}
	if pruned := readPrunedThrough(t, ctx, database, sessionUUID, threadUUID); pruned != 0 {
		t.Fatalf("disabled prune must be a no-op: seq=%d", pruned)
	}

	dryPolicy := policy
	dryPolicy.DryRun = true
	drySvc, err := New(database, objects, dryPolicy, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	drySvc.now = func() time.Time { return future }
	if err := drySvc.PruneThread(ctx, sessionUUID, threadUUID); err != nil {
		t.Fatal(err)
	}
	if pruned := readPrunedThrough(t, ctx, database, sessionUUID, threadUUID); pruned != 0 {
		t.Fatalf("dry run must not prune: seq=%d", pruned)
	}

	var firstKey string
	if err := pool.QueryRow(ctx, `SELECT object_key FROM harness_transcript_segments WHERE session_uuid = $1 AND from_seq = 1 AND state = 'attached'`, sessionUUID).Scan(&firstKey); err != nil {
		t.Fatal(err)
	}
	savedBlob := objects.blobs[firstKey]
	objects.blobs[firstKey] = []byte("corrupted")
	if err := svc.PruneThread(ctx, sessionUUID, threadUUID); err == nil {
		t.Fatal("expected prune verification error on corrupted object")
	}
	if pruned := readPrunedThrough(t, ctx, database, sessionUUID, threadUUID); pruned != 0 {
		t.Fatalf("corrupted verification must not prune: seq=%d", pruned)
	}
	objects.blobs[firstKey] = savedBlob

	if err := svc.PruneThread(ctx, sessionUUID, threadUUID); err != nil {
		t.Fatalf("prune thread: %v", err)
	}
	if pruned := readPrunedThrough(t, ctx, database, sessionUUID, threadUUID); pruned != 4 {
		t.Fatalf("pruned_through_seq = %d, want 4", pruned)
	}
	after := exportEntries(t, svc, ctx, sessionUUID, threadUUID)
	if !bytes.Equal(baseline, after) {
		t.Fatalf("export after prune differs from baseline")
	}
}

func TestPruneThreadWindowedBudgetAndResumePostgres(t *testing.T) {
	ctx, database, pool, _ := openIsolatedServiceDB(t)
	objects := &fakeSegmentStore{bucket: "oma-test"}
	policy := testPolicy()
	policy.PruneEnabled = true
	policy.TargetSegmentEntries = 3
	policy.PruneBatchRows = 2

	svc, err := New(database, objects, policy, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	sessionUUID, threadUUID := seedSessionEntries(t, ctx, database, pool, 6)
	var org, ws string
	if err := pool.QueryRow(ctx, `SELECT organization_uuid, workspace_uuid FROM sessions WHERE uuid = $1`, sessionUUID).Scan(&org, &ws); err != nil {
		t.Fatal(err)
	}
	conv := database.HarnessConversation(db.HarnessTurnLease{Ref: db.HarnessTurnRef{
		OrganizationUUID: org, WorkspaceUUID: ws, SessionUUID: sessionUUID,
	}})
	if err := svc.SealThread(ctx, sessionUUID, threadUUID); err != nil {
		t.Fatal(err)
	}
	if err := conv.SaveCompactionSummary(ctx, cloudharness.ThreadID(threadUUID), "summary", 5); err != nil {
		t.Fatal(err)
	}
	baseline := exportEntries(t, svc, ctx, sessionUUID, threadUUID)

	svc.now = func() time.Time { return time.Now().UTC().Add(8 * 24 * time.Hour) }
	svc.maxPruneSegments = 1

	if err := svc.PruneThread(ctx, sessionUUID, threadUUID); err != nil {
		t.Fatalf("first windowed prune: %v", err)
	}
	if pruned := readPrunedThrough(t, ctx, database, sessionUUID, threadUUID); pruned != 3 {
		t.Fatalf("after first window pruned_through_seq = %d, want 3", pruned)
	}
	if err := svc.PruneThread(ctx, sessionUUID, threadUUID); err != nil {
		t.Fatalf("second windowed prune: %v", err)
	}
	if pruned := readPrunedThrough(t, ctx, database, sessionUUID, threadUUID); pruned != 5 {
		t.Fatalf("after second window pruned_through_seq = %d, want 5", pruned)
	}
	after := exportEntries(t, svc, ctx, sessionUUID, threadUUID)
	if !bytes.Equal(baseline, after) {
		t.Fatalf("export after windowed prune differs from baseline")
	}
}

func TestPruneThreadConcurrentExportAndDeletePostgres(t *testing.T) {
	ctx, database, pool, _ := openIsolatedServiceDB(t)
	objects := &fakeSegmentStore{bucket: "oma-test"}
	policy := testPolicy()
	policy.PruneEnabled = true
	policy.TargetSegmentEntries = 3
	policy.PruneBatchRows = 2

	svc, err := New(database, objects, policy, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	svc.now = func() time.Time { return time.Now().UTC().Add(8 * 24 * time.Hour) }

	seedCompact := func(entries int) (string, string, string, string) {
		sessionUUID, threadUUID := seedSessionEntries(t, ctx, database, pool, entries)
		var org, ws, extID string
		if err := pool.QueryRow(ctx, `SELECT organization_uuid, workspace_uuid, external_id FROM sessions WHERE uuid = $1`, sessionUUID).Scan(&org, &ws, &extID); err != nil {
			t.Fatal(err)
		}
		conv := database.HarnessConversation(db.HarnessTurnLease{Ref: db.HarnessTurnRef{
			OrganizationUUID: org, WorkspaceUUID: ws, SessionUUID: sessionUUID,
		}})
		if err := svc.SealThread(ctx, sessionUUID, threadUUID); err != nil {
			t.Fatal(err)
		}
		if err := conv.SaveCompactionSummary(ctx, cloudharness.ThreadID(threadUUID), "summary", int64(entries-2)); err != nil {
			t.Fatal(err)
		}
		return sessionUUID, threadUUID, ws, extID
	}

	exportSession, exportThread, _, _ := seedCompact(12)
	baseline := exportEntries(t, svc, ctx, exportSession, exportThread)

	var wg sync.WaitGroup
	var pruneErr, exportErr error
	var exported bytes.Buffer
	wg.Add(2)
	go func() {
		defer wg.Done()
		pruneErr = svc.PruneThread(ctx, exportSession, exportThread)
	}()
	go func() {
		defer wg.Done()
		exportErr = svc.ExportThread(ctx, exportSession, exportThread, &exported)
	}()
	wg.Wait()
	if pruneErr != nil {
		t.Fatalf("concurrent prune: %v", pruneErr)
	}
	if exportErr != nil {
		t.Fatalf("concurrent export: %v", exportErr)
	}
	if !bytes.Equal(baseline, exported.Bytes()) {
		t.Fatalf("concurrent export differs from baseline")
	}

	delSession, delThread, delWS, delExt := seedCompact(12)
	if _, err := pool.Exec(ctx, `UPDATE sessions SET status = 'idle', execution_runtime = 'cloud_harness' WHERE uuid = $1`, delSession); err != nil {
		t.Fatal(err)
	}
	var delErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		pruneErr = svc.PruneThread(ctx, delSession, delThread)
	}()
	go func() {
		defer wg.Done()
		_, delErr = database.DeleteSession(ctx, delWS, delExt)
	}()
	wg.Wait()
	if delErr != nil {
		t.Fatalf("concurrent delete session: %v", delErr)
	}
	if pruneErr != nil && !errors.Is(pruneErr, db.ErrNotFound) && !errors.Is(pruneErr, ErrIntegrity) {
		t.Fatalf("unexpected concurrent prune error: %v", pruneErr)
	}
	var deletedAt *time.Time
	if err := pool.QueryRow(ctx, `SELECT deleted_at FROM sessions WHERE uuid = $1`, delSession).Scan(&deletedAt); err != nil || deletedAt == nil {
		t.Fatalf("session must be deleted: deleted_at=%v err=%v", deletedAt, err)
	}
}
