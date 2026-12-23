//go:build integration

package harnesstranscript

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

type fakeSegmentStore struct {
	mu      sync.Mutex
	bucket  string
	blobs   map[string][]byte
	uploads int
	failPut error
	failGet error
}

func (f *fakeSegmentStore) Ensure(context.Context) error { return nil }
func (f *fakeSegmentStore) Name() string                 { return f.bucket }

func (f *fakeSegmentStore) Upload(_ context.Context, key string, body io.Reader, _ storage.UploadOptions) (storage.UploadResult, error) {
	data, err := io.ReadAll(body)
	if err != nil {
		return storage.UploadResult{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failPut != nil {
		return storage.UploadResult{}, f.failPut
	}
	if f.blobs == nil {
		f.blobs = make(map[string][]byte)
	}
	f.blobs[key] = data
	f.uploads++
	return storage.UploadResult{Size: int64(len(data))}, nil
}

func (f *fakeSegmentStore) Open(_ context.Context, key string, _ *storage.ByteRange) (storage.Object, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failGet != nil {
		return storage.Object{}, f.failGet
	}
	data, ok := f.blobs[key]
	if !ok {
		return storage.Object{}, storage.ErrNotFound
	}
	return storage.Object{Body: io.NopCloser(bytes.NewReader(data)), Size: int64(len(data))}, nil
}

func (f *fakeSegmentStore) Copy(context.Context, string, string) (storage.CopyResult, error) {
	return storage.CopyResult{}, nil
}

func (f *fakeSegmentStore) Delete(context.Context, string, storage.DeleteOptions) error {
	return nil
}

func openIsolatedServiceDB(t *testing.T) (context.Context, *db.DB, *pgxpool.Pool, string) {
	t.Helper()
	raw := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if raw == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	schema := "ht_seg_" + strings.ReplaceAll(time.Now().UTC().Format("20060102150405.000000000"), ".", "")
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	cfg := config.Config{Database: config.DatabaseConfig{URL: parsed.String(), MaxConns: 8}}
	database, err := db.OpenExisting(ctx, cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
		t.Fatal(err)
	}
	if err := database.Migrate(ctx); err != nil {
		database.Close()
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
		t.Fatal(err)
	}
	poolCfg, err := pgxpool.ParseConfig(parsed.String())
	if err != nil {
		database.Close()
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
		t.Fatal(err)
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		database.Close()
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		database.Close()
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})
	return ctx, database, pool, schema
}

func seedSessionEntries(t *testing.T, ctx context.Context, database *db.DB, pool *pgxpool.Pool, count int) (string, string) {
	t.Helper()
	org := uuid.NewString()
	ws := uuid.NewString()
	sessionUUID := uuid.NewString()
	if _, err := pool.Exec(ctx, `
		INSERT INTO sessions (
			uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid,
			environment_uuid, environment_external_id, agent_uuid, agent_external_id,
			agent_version, agent_snapshot, status
		) VALUES ($1, $2, $3, $4, $5, $6, 'env_ht', $7, 'agent_ht', 1, '{}', 'running')`,
		sessionUUID, "sesn_"+sessionUUID[:8], org, ws, uuid.NewString(), uuid.NewString(), uuid.NewString(),
	); err != nil {
		t.Fatal(err)
	}
	conv := database.HarnessConversation(db.HarnessTurnLease{Ref: db.HarnessTurnRef{
		OrganizationUUID: org, WorkspaceUUID: ws, SessionUUID: sessionUUID,
	}})
	msgs := make([]cloudharness.MessageWithID, count)
	for i := range count {
		msgs[i] = cloudharness.MessageWithID{
			ID:      fmt.Sprintf("msg-%d", i+1),
			Message: cloudharness.UserMessage{Text: fmt.Sprintf("body-%d", i+1)},
		}
	}
	if err := conv.AppendMessages(ctx, cloudharness.ThreadID(sessionUUID), msgs); err != nil {
		t.Fatal(err)
	}
	return sessionUUID, sessionUUID
}

func testPolicy() config.HarnessTranscriptConfig {
	return config.HarnessTranscriptConfig{
		Enabled:               true,
		TargetSegmentEntries:  3,
		TargetSegmentRawBytes: 4194304,
		IdleSealAfter:         24 * time.Hour,
		OwnerTTL:              5 * time.Minute,
		MaxSegmentsPerJob:     20,
		PruneMinAge:           168 * time.Hour,
		PruneBatchRows:        500,
		PruneMaxRowsPerJob:    50000,
	}
}

func TestSealExportAndRecoveryPostgres(t *testing.T) {
	ctx, database, pool, _ := openIsolatedServiceDB(t)
	objects := &fakeSegmentStore{bucket: "oma-test"}
	sessionUUID, threadUUID := seedSessionEntries(t, ctx, database, pool, 7)

	svc, err := New(database, objects, testPolicy(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.SealThread(ctx, sessionUUID, threadUUID); err != nil {
		t.Fatalf("seal thread: %v", err)
	}
	th, found, err := database.FindHarnessTranscriptThread(ctx, sessionUUID, threadUUID)
	if err != nil || !found || th.SealedThroughSeq != 6 || th.TailSeq != 7 {
		t.Fatalf("thread = (%+v, %t, %v), want sealed=6 tail=7", th, found, err)
	}
	wantAll, err := database.ListHarnessTranscriptEntries(ctx, sessionUUID, threadUUID, 0, 7, 100)
	if err != nil {
		t.Fatal(err)
	}
	var wantBuf bytes.Buffer
	for _, entry := range wantAll {
		line, err := EncodeRecord(entry)
		if err != nil {
			t.Fatal(err)
		}
		wantBuf.Write(line)
	}
	var gotBuf bytes.Buffer
	if err := svc.ExportThread(ctx, sessionUUID, threadUUID, &gotBuf); err != nil {
		t.Fatalf("export thread: %v", err)
	}
	if !bytes.Equal(wantBuf.Bytes(), gotBuf.Bytes()) {
		t.Fatalf("export mismatch:\nwant=%q\ngot=%q", wantBuf.String(), gotBuf.String())
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	var canceledBuf bytes.Buffer
	if err := svc.ExportThread(canceledCtx, sessionUUID, threadUUID, &canceledBuf); !errors.Is(err, context.Canceled) || canceledBuf.Len() != 0 {
		t.Fatalf("canceled export = (len=%d, err=%v), want (0, context.Canceled)", canceledBuf.Len(), err)
	}

	if _, err := pool.Exec(ctx, `UPDATE harness_thread_hierarchy SET latest_message_at = now() - interval '25 hours' WHERE session_uuid = $1 AND thread_uuid = $2`, sessionUUID, threadUUID); err != nil {
		t.Fatal(err)
	}
	if err := svc.SealThread(ctx, sessionUUID, threadUUID); err != nil {
		t.Fatal(err)
	}
	th, _, err = database.FindHarnessTranscriptThread(ctx, sessionUUID, threadUUID)
	if err != nil || th.SealedThroughSeq != 7 {
		t.Fatalf("idle seal = (%+v, %v), want sealed=7", th, err)
	}

	s2, t2 := seedSessionEntries(t, ctx, database, pool, 3)
	objects.failPut = errors.New("simulated network failure")
	if err := svc.SealThread(ctx, s2, t2); err == nil {
		t.Fatal("expected upload failure")
	}
	objects.failPut = nil
	pending, hasPending, err := database.FindPendingHarnessSegment(ctx, s2, t2)
	if err != nil || !hasPending {
		t.Fatalf("pending missing after failed upload: %+v %t %v", pending, hasPending, err)
	}
	source, err := database.ListHarnessTranscriptEntries(ctx, s2, t2, 0, 3, 10)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := Encode(source)
	if err != nil {
		t.Fatal(err)
	}
	objects.blobs[pending.ObjectKey] = encoded.Body
	if _, err := pool.Exec(ctx, `UPDATE harness_transcript_segments SET owner_expires_at = now() - interval '1 second' WHERE uuid = $1`, pending.UUID); err != nil {
		t.Fatal(err)
	}
	uploadsBefore := objects.uploads
	if err := svc.SealThread(ctx, s2, t2); err != nil {
		t.Fatalf("resume valid object: %v", err)
	}
	if objects.uploads != uploadsBefore {
		t.Fatalf("expected resume to reuse existing object without re-uploading")
	}

	s3, t3 := seedSessionEntries(t, ctx, database, pool, 3)
	objects.failPut = errors.New("upload fail 3")
	if err := svc.SealThread(ctx, s3, t3); err == nil {
		t.Fatal("expected upload failure 3")
	}
	objects.failPut = nil
	p3, _, err := database.FindPendingHarnessSegment(ctx, s3, t3)
	if err != nil {
		t.Fatal(err)
	}
	objects.blobs[p3.ObjectKey] = []byte("corrupt")
	if _, err := pool.Exec(ctx, `UPDATE harness_transcript_segments SET owner_expires_at = now() - interval '1 second' WHERE uuid = $1`, p3.UUID); err != nil {
		t.Fatal(err)
	}
	objects.failGet = errors.New("transient s3 error")
	if err := svc.SealThread(ctx, s3, t3); err == nil {
		t.Fatal("expected transient read error")
	}
	objects.failGet = nil
	stillPending, found, err := database.FindPendingHarnessSegment(ctx, s3, t3)
	if err != nil || !found || stillPending.UUID != p3.UUID {
		t.Fatalf("transient error must not abandon pending segment: (%+v, %t, %v)", stillPending, found, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE harness_transcript_segments SET owner_expires_at = now() - interval '1 second' WHERE uuid = $1`, p3.UUID); err != nil {
		t.Fatal(err)
	}
	if err := svc.SealThread(ctx, s3, t3); err != nil {
		t.Fatalf("abandon corrupt and rebuild: %v", err)
	}
	var oldState string
	if err := pool.QueryRow(ctx, `SELECT state FROM harness_transcript_segments WHERE uuid = $1`, p3.UUID).Scan(&oldState); err != nil || oldState != "deleting" {
		t.Fatalf("corrupt segment state = (%q, %v), want deleting", oldState, err)
	}
	th3, _, err := database.FindHarnessTranscriptThread(ctx, s3, t3)
	if err != nil || th3.SealedThroughSeq != 3 {
		t.Fatalf("rebuilt thread = (%+v, %v), want sealed=3", th3, err)
	}
}

func TestByteBudgetSegmentPlanningPostgres(t *testing.T) {
	ctx, database, pool, _ := openIsolatedServiceDB(t)
	objects := &fakeSegmentStore{bucket: "oma-test"}
	policy := testPolicy()
	policy.TargetSegmentEntries = 100
	policy.TargetSegmentRawBytes = 2500
	svc, err := New(database, objects, policy, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	org := uuid.NewString()
	ws := uuid.NewString()
	sessionUUID := uuid.NewString()
	if _, err := pool.Exec(ctx, `
		INSERT INTO sessions (
			uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid,
			environment_uuid, environment_external_id, agent_uuid, agent_external_id,
			agent_version, agent_snapshot, status
		) VALUES ($1, $2, $3, $4, $5, $6, 'env_ht', $7, 'agent_ht', 1, '{}', 'running')`,
		sessionUUID, "sesn_"+sessionUUID[:8], org, ws, uuid.NewString(), uuid.NewString(), uuid.NewString(),
	); err != nil {
		t.Fatal(err)
	}
	conv := database.HarnessConversation(db.HarnessTurnLease{Ref: db.HarnessTurnRef{
		OrganizationUUID: org, WorkspaceUUID: ws, SessionUUID: sessionUUID,
	}})
	msgs := []cloudharness.MessageWithID{
		{ID: "small-1", Message: cloudharness.UserMessage{Text: strings.Repeat("a", 200)}},
		{ID: "small-2", Message: cloudharness.UserMessage{Text: strings.Repeat("b", 200)}},
		{ID: "big-3", Message: cloudharness.UserMessage{Text: strings.Repeat("c", 2000)}},
		{ID: "small-4", Message: cloudharness.UserMessage{Text: strings.Repeat("d", 200)}},
	}
	if err := conv.AppendMessages(ctx, cloudharness.ThreadID(sessionUUID), msgs); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE harness_thread_hierarchy SET latest_message_at = now() - interval '25 hours' WHERE session_uuid = $1 AND thread_uuid = $1`, sessionUUID); err != nil {
		t.Fatal(err)
	}
	if err := svc.SealThread(ctx, sessionUUID, sessionUUID); err != nil {
		t.Fatal(err)
	}
	var ranges [][3]int64
	rows, err := pool.Query(ctx, `SELECT from_seq, to_seq, raw_bytes FROM harness_transcript_segments WHERE session_uuid = $1 ORDER BY from_seq`, sessionUUID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var r [3]int64
		if err := rows.Scan(&r[0], &r[1], &r[2]); err != nil {
			t.Fatal(err)
		}
		ranges = append(ranges, r)
	}
	if len(ranges) != 3 {
		t.Fatalf("expected 3 segments (small-1+2, big-3, small-4), got %v", ranges)
	}
	if ranges[0][0] != 1 || ranges[0][1] != 2 || ranges[1][0] != 3 || ranges[1][1] != 3 || ranges[2][0] != 4 || ranges[2][1] != 4 {
		t.Fatalf("unexpected segment ranges: %v", ranges)
	}
	if ranges[0][2] > int64(policy.TargetSegmentRawBytes) || ranges[2][2] > int64(policy.TargetSegmentRawBytes) {
		t.Fatalf("small segments exceeded byte target: %v", ranges)
	}

	escOrg := uuid.NewString()
	escWS := uuid.NewString()
	escSession := uuid.NewString()
	if _, err := pool.Exec(ctx, `
		INSERT INTO sessions (
			uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid,
			environment_uuid, environment_external_id, agent_uuid, agent_external_id,
			agent_version, agent_snapshot, status
		) VALUES ($1, $2, $3, $4, $5, $6, 'env_ht', $7, 'agent_ht', 1, '{}', 'running')`,
		escSession, "sesn_"+escSession[:8], escOrg, escWS, uuid.NewString(), uuid.NewString(), uuid.NewString(),
	); err != nil {
		t.Fatal(err)
	}
	escConv := database.HarnessConversation(db.HarnessTurnLease{Ref: db.HarnessTurnRef{
		OrganizationUUID: escOrg, WorkspaceUUID: escWS, SessionUUID: escSession,
	}})
	escText := strings.Repeat(`"\`+"\n"+`<>&`, 60)
	escMsgs := make([]cloudharness.MessageWithID, 6)
	for i := range escMsgs {
		escMsgs[i] = cloudharness.MessageWithID{ID: fmt.Sprintf("esc-%d", i+1), Message: cloudharness.UserMessage{Text: escText}}
	}
	if err := escConv.AppendMessages(ctx, cloudharness.ThreadID(escSession), escMsgs); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE harness_thread_hierarchy SET latest_message_at = now() - interval '25 hours' WHERE session_uuid = $1 AND thread_uuid = $1`, escSession); err != nil {
		t.Fatal(err)
	}
	if err := svc.SealThread(ctx, escSession, escSession); err != nil {
		t.Fatal(err)
	}
	escRows, err := pool.Query(ctx, `SELECT entry_count, raw_bytes FROM harness_transcript_segments WHERE session_uuid = $1 ORDER BY from_seq`, escSession)
	if err != nil {
		t.Fatal(err)
	}
	defer escRows.Close()
	escSegs := 0
	for escRows.Next() {
		var count int
		var raw int64
		if err := escRows.Scan(&count, &raw); err != nil {
			t.Fatal(err)
		}
		escSegs++
		if count > 1 && raw > int64(policy.TargetSegmentRawBytes) {
			t.Fatalf("high-escape multi-entry segment exceeded target: count=%d raw=%d target=%d", count, raw, policy.TargetSegmentRawBytes)
		}
	}
	if escSegs < 2 {
		t.Fatalf("expected high-escape entries to split across segments, got %d", escSegs)
	}
}

func TestSweepTargetsRotateAndRecoverPendingPostgres(t *testing.T) {
	ctx, database, pool, _ := openIsolatedServiceDB(t)
	objects := &fakeSegmentStore{bucket: "oma-test"}
	svc, err := New(database, objects, testPolicy(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	var threadIDs []string
	for range 4 {
		s, _ := seedSessionEntries(t, ctx, database, pool, 3)
		threadIDs = append(threadIDs, s)
	}
	slices.Sort(threadIDs)

	sPending, tPending := seedSessionEntries(t, ctx, database, pool, 1)
	thPending, _, err := database.FindHarnessTranscriptThread(ctx, sPending, tPending)
	if err != nil {
		t.Fatal(err)
	}
	tok := uuid.NewString()
	seg := db.HarnessTranscriptSegment{
		UUID: uuid.NewString(), OrganizationUUID: thPending.OrganizationUUID, WorkspaceUUID: thPending.WorkspaceUUID,
		SessionUUID: sPending, ThreadUUID: tPending, FromSeq: 1, ToSeq: 1, EntryCount: 1,
		Codec: Codec, Bucket: "oma-test", ObjectKey: "expired-pending", SizeBytes: 10, RawBytes: 20, SHA256: "abc",
		OwnerToken: &tok,
	}
	if err := database.RegisterHarnessSegment(ctx, seg, 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE harness_transcript_segments SET owner_expires_at = now() - interval '1 second' WHERE uuid = $1`, seg.UUID); err != nil {
		t.Fatal(err)
	}

	got1, err := svc.sweepTargets(ctx, threadIDs[1], 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	want1 := []sealArgs{
		{SessionUUID: sPending, ThreadUUID: tPending},
		{SessionUUID: threadIDs[2], ThreadUUID: threadIDs[2]},
		{SessionUUID: threadIDs[3], ThreadUUID: threadIDs[3]},
	}
	if !slices.Equal(got1, want1) {
		t.Fatalf("sweepTargets(t1) = %+v, want %+v", got1, want1)
	}

	got2, err := svc.sweepTargets(ctx, threadIDs[3], 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	want2 := []sealArgs{
		{SessionUUID: sPending, ThreadUUID: tPending},
		{SessionUUID: threadIDs[0], ThreadUUID: threadIDs[0]},
		{SessionUUID: threadIDs[1], ThreadUUID: threadIDs[1]},
	}
	if !slices.Equal(got2, want2) {
		t.Fatalf("sweepTargets(t3) = %+v, want %+v", got2, want2)
	}
}

func TestLargeSingleEntrySealsByActualEncodingPostgres(t *testing.T) {
	ctx, database, pool, _ := openIsolatedServiceDB(t)
	objects := &fakeSegmentStore{bucket: "oma-test"}
	policy := testPolicy()
	policy.TargetSegmentEntries = 1
	svc, err := New(database, objects, policy, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	org := uuid.NewString()
	ws := uuid.NewString()
	sessionUUID := uuid.NewString()
	if _, err := pool.Exec(ctx, `
		INSERT INTO sessions (
			uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid,
			environment_uuid, environment_external_id, agent_uuid, agent_external_id,
			agent_version, agent_snapshot, status
		) VALUES ($1, $2, $3, $4, $5, $6, 'env_ht', $7, 'agent_ht', 1, '{}', 'running')`,
		sessionUUID, "sesn_"+sessionUUID[:8], org, ws, uuid.NewString(), uuid.NewString(), uuid.NewString(),
	); err != nil {
		t.Fatal(err)
	}
	conv := database.HarnessConversation(db.HarnessTurnLease{Ref: db.HarnessTurnRef{
		OrganizationUUID: org, WorkspaceUUID: ws, SessionUUID: sessionUUID,
	}})
	if err := conv.AppendMessages(ctx, cloudharness.ThreadID(sessionUUID), []cloudharness.MessageWithID{
		{ID: "small-1", Message: cloudharness.UserMessage{Text: "x"}},
		{ID: "big-2", Message: cloudharness.UserMessage{Text: strings.Repeat("a", 35<<20)}},
		{ID: "small-3", Message: cloudharness.UserMessage{Text: "y"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE harness_thread_hierarchy SET latest_message_at = now() - interval '25 hours' WHERE session_uuid = $1 AND thread_uuid = $1`, sessionUUID); err != nil {
		t.Fatal(err)
	}
	if err := svc.SealThread(ctx, sessionUUID, sessionUUID); err != nil {
		t.Fatalf("SealThread failed: %v", err)
	}
	th, found, err := database.FindHarnessTranscriptThread(ctx, sessionUUID, sessionUUID)
	if err != nil || !found || th.SealedThroughSeq != 3 {
		t.Fatalf("thread = (%+v, %t, %v), want sealed=3", th, found, err)
	}
	var entryCount int
	if err := pool.QueryRow(ctx, `SELECT entry_count FROM harness_transcript_segments WHERE session_uuid = $1 AND from_seq = 2`, sessionUUID).Scan(&entryCount); err != nil || entryCount != 1 {
		t.Fatalf("big-2 segment entry_count = (%d, %v), want 1", entryCount, err)
	}
	var buf bytes.Buffer
	if err := svc.ExportThread(ctx, sessionUUID, sessionUUID, &buf); err != nil {
		t.Fatalf("ExportThread failed: %v", err)
	}
	if got := bytes.Count(buf.Bytes(), []byte("\n")); got != 3 {
		t.Fatalf("exported line count = %d, want 3", got)
	}
}

func TestNullLatestMessageThreadIdleSealsByLastEntryPostgres(t *testing.T) {
	ctx, database, pool, _ := openIsolatedServiceDB(t)
	objects := &fakeSegmentStore{bucket: "oma-test"}
	policy := testPolicy()
	policy.TargetSegmentEntries = 1000
	policy.IdleSealAfter = time.Millisecond
	svc, err := New(database, objects, policy, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	sNull, tNull := seedSessionEntries(t, ctx, database, pool, 2)
	if _, err := pool.Exec(ctx, `UPDATE harness_thread_hierarchy SET latest_message_at = NULL WHERE session_uuid = $1 AND thread_uuid = $2`, sNull, tNull); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if err := svc.SealThread(ctx, sNull, tNull); err != nil {
		t.Fatalf("SealThread(null) failed: %v", err)
	}
	th, found, err := database.FindHarnessTranscriptThread(ctx, sNull, tNull)
	if err != nil || !found || th.SealedThroughSeq != 2 {
		t.Fatalf("thread = (%+v, %t, %v), want sealed=2", th, found, err)
	}
}

func TestInsertManyBatchedPostgres(t *testing.T) {
	ctx, database, pool, schema := openIsolatedServiceDB(t)
	migrator, err := rivermigrate.New(riverdatabasesql.New(database.SQLDB()), &rivermigrate.Config{
		Schema: schema,
		Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		t.Fatal(err)
	}
	client, err := river.NewClient(riverdatabasesql.New(database.SQLDB()), &river.Config{
		Schema: schema,
		Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	const uniqueCount = 250
	targets := make([]sealArgs, 0, uniqueCount+10)
	for range uniqueCount {
		id := uuid.NewString()
		targets = append(targets, sealArgs{SessionUUID: id, ThreadUUID: id})
	}
	targets = append(targets, targets[:10]...)
	if err := insertManyBatched(ctx, client, targets, sweepInsertBatchSize); err != nil {
		t.Fatalf("insertManyBatched: %v", err)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM river_job WHERE kind = 'harness_transcript_seal' AND queue = $1`, Queue).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != uniqueCount {
		t.Fatalf("inserted river jobs = %d, want %d", count, uniqueCount)
	}
}
