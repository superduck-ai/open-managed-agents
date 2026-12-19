//go:build integration

package harnesstranscript

import (
	"bytes"
	"context"
	"log/slog"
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
	var pruned int64
	if err := pool.QueryRow(ctx, `SELECT pruned_through_seq FROM harness_thread_hierarchy WHERE session_uuid = $1 AND thread_uuid = $2`, sessionUUID, threadUUID).Scan(&pruned); err != nil || pruned != 0 {
		t.Fatalf("fresh entries must not prune: seq=%d err=%v", pruned, err)
	}

	future := time.Now().UTC().Add(8 * 24 * time.Hour)
	svc.now = func() time.Time { return future }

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
	if err := pool.QueryRow(ctx, `SELECT pruned_through_seq FROM harness_thread_hierarchy WHERE session_uuid = $1 AND thread_uuid = $2`, sessionUUID, threadUUID).Scan(&pruned); err != nil || pruned != 0 {
		t.Fatalf("dry run must not prune: seq=%d err=%v", pruned, err)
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
	if err := pool.QueryRow(ctx, `SELECT pruned_through_seq FROM harness_thread_hierarchy WHERE session_uuid = $1 AND thread_uuid = $2`, sessionUUID, threadUUID).Scan(&pruned); err != nil || pruned != 0 {
		t.Fatalf("corrupted verification must not prune: seq=%d err=%v", pruned, err)
	}
	objects.blobs[firstKey] = savedBlob

	if err := svc.PruneThread(ctx, sessionUUID, threadUUID); err != nil {
		t.Fatalf("prune thread: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT pruned_through_seq FROM harness_thread_hierarchy WHERE session_uuid = $1 AND thread_uuid = $2`, sessionUUID, threadUUID).Scan(&pruned); err != nil || pruned != 4 {
		t.Fatalf("pruned_through_seq = (%d, %v), want 4", pruned, err)
	}
	after := exportEntries(t, svc, ctx, sessionUUID, threadUUID)
	if !bytes.Equal(baseline, after) {
		t.Fatalf("export after prune differs from baseline")
	}
}
