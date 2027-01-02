//go:build integration || e2e || e2b_integration

package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

type controlledVersionedStore struct {
	mu              sync.Mutex
	bucket          string
	versions        map[string]map[string][]byte
	failDeleteVer   map[string]error
	failNextDeletes int
	onBeforeUpload  func(key string)
	onBeforeCopy    func(destinationKey string)
}

func newControlledVersionedStore(bucket string) *controlledVersionedStore {
	return &controlledVersionedStore{
		bucket:        bucket,
		versions:      make(map[string]map[string][]byte),
		failDeleteVer: make(map[string]error),
	}
}

func (s *controlledVersionedStore) ForBucket(name string) (storage.ObjectStore, error) {
	if name != s.bucket {
		return nil, storage.ErrNotFound
	}
	return s, nil
}

func (s *controlledVersionedStore) Ensure(context.Context) error { return nil }
func (s *controlledVersionedStore) Name() string                 { return s.bucket }

func (s *controlledVersionedStore) Upload(_ context.Context, key string, body io.Reader, _ storage.UploadOptions) (storage.UploadResult, error) {
	data, err := io.ReadAll(body)
	if err != nil {
		return storage.UploadResult{}, err
	}
	s.mu.Lock()
	hook := s.onBeforeUpload
	s.mu.Unlock()
	if hook != nil {
		hook(key)
	}
	s.putVersion(key, "v1", data)
	return storage.UploadResult{Size: int64(len(data)), ETag: "etag-v1", VersionID: "v1"}, nil
}

func (s *controlledVersionedStore) Open(_ context.Context, key string, _ *storage.ByteRange) (storage.Object, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, data := range s.versions[key] {
		return storage.Object{Body: io.NopCloser(bytes.NewReader(data)), Size: int64(len(data))}, nil
	}
	return storage.Object{}, storage.ErrNotFound
}

func (s *controlledVersionedStore) Copy(_ context.Context, sourceKey, destinationKey string) (storage.CopyResult, error) {
	s.mu.Lock()
	hook := s.onBeforeCopy
	var srcData []byte
	for _, data := range s.versions[sourceKey] {
		srcData = append([]byte(nil), data...)
		break
	}
	s.mu.Unlock()
	if srcData == nil {
		return storage.CopyResult{}, storage.ErrNotFound
	}
	if hook != nil {
		hook(destinationKey)
	}
	s.putVersion(destinationKey, "v1", srcData)
	return storage.CopyResult{ETag: "etag-copy-v1", VersionID: "v1"}, nil
}

func (s *controlledVersionedStore) Delete(_ context.Context, key string, opts storage.DeleteOptions) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failNextDeletes > 0 {
		s.failNextDeletes--
		return errors.New("transient s3 delete error")
	}
	keyVersions := s.versions[key]
	if len(keyVersions) == 0 {
		return storage.ErrNotFound
	}
	targets := []string{opts.VersionID}
	if opts.VersionID == "" {
		targets = make([]string, 0, len(keyVersions))
		for versionID := range keyVersions {
			targets = append(targets, versionID)
		}
	}
	var errs []error
	for _, versionID := range targets {
		if err := s.failDeleteVer[versionID]; err != nil {
			errs = append(errs, err)
			continue
		}
		delete(keyVersions, versionID)
	}
	if len(keyVersions) == 0 {
		delete(s.versions, key)
	}
	return errors.Join(errs...)
}

func (s *controlledVersionedStore) putVersion(key, versionID string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.versions[key] == nil {
		s.versions[key] = make(map[string][]byte)
	}
	s.versions[key][versionID] = append([]byte(nil), data...)
}

func (s *controlledVersionedStore) versionCount(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.versions[key])
}

func (s *controlledVersionedStore) totalObjects() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for _, vers := range s.versions {
		total += len(vers)
	}
	return total
}

type filestoreB17TestContext struct {
	app               *testApp
	store             *controlledVersionedStore
	service           *filestore.Service
	handler           *filestore.Handler
	worker            *filestore.CleanupWorker
	filesystem        db.FilestoreFilesystem
	principal         filestore.Principal
	sessionExternalID string
}

func newFilestoreB17TestContext(t *testing.T, bucket string) filestoreB17TestContext {
	t.Helper()
	store := newControlledVersionedStore(bucket)
	app := newTestAppWithStore(t, nil, store)
	t.Cleanup(app.close)
	_, _, orgUUID, wsUUID, _, _, _, _, _, apiKeyUUID := seedFilestoreLookupScope(t, app)
	session, _, _, _, err := app.db.CreateSession(context.Background(), filestoreSessionCreateInput(orgUUID, wsUUID, apiKeyUUID))
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	cleanupFilestoreSession(t, app, wsUUID, session.ExternalID)
	fs, err := app.db.GetFilestoreFilesystemBySession(context.Background(), wsUUID, session.ExternalID)
	if err != nil {
		t.Fatalf("GetFilestoreFilesystemBySession: %v", err)
	}
	service := filestore.NewService(app.cfg, app.db, app.db, store)
	return filestoreB17TestContext{
		app: app, store: store, service: service,
		handler:    filestore.NewHandler(app.cfg, service, nil),
		worker:     filestore.NewCleanupWorker(app.db, store, nil),
		filesystem: fs, sessionExternalID: session.ExternalID,
		principal: filestore.Principal{
			OrganizationUUID: orgUUID, WorkspaceUUID: wsUUID,
			FilesystemUUID: fs.UUID, FilesystemExternalID: fs.ExternalID,
			SessionUUID: fs.SessionUUID, CodeSessionUUID: fs.CodeSessionUUID,
			CreatedByAPIKeyUUID: fs.CreatedByAPIKeyUUID,
			FilesystemCreatedAt: fs.CreatedAt, FilesystemUpdatedAt: fs.UpdatedAt,
		},
	}
}

func (c filestoreB17TestContext) createFile(t *testing.T, entryPath, body string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	paramsJSON, _ := json.Marshal(map[string]any{
		"filesystemId": c.principal.FilesystemExternalID, "path": entryPath,
		"mediaType": "text/plain", "overwriteExisting": true,
	})
	pw, err := mw.CreateFormField("params")
	if err != nil {
		t.Fatalf("CreateFormField: %v", err)
	}
	_, _ = pw.Write(paramsJSON)
	fw, err := mw.CreateFormFile("file", "payload.txt")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	_, _ = fw.Write([]byte(body))
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/createFile", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req = req.WithContext(filestore.WithPrincipal(req.Context(), c.principal))
	rec := httptest.NewRecorder()
	c.handler.ServeHTTP(rec, req)
	return rec
}

func (c filestoreB17TestContext) copyFile(t *testing.T, source, destination string) *httptest.ResponseRecorder {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{
		"filesystemId": c.principal.FilesystemExternalID,
		"source":       source, "destination": destination, "overwriteExisting": true,
	})
	req := httptest.NewRequest(http.MethodPost, "/copyFile", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(filestore.WithPrincipal(req.Context(), c.principal))
	rec := httptest.NewRecorder()
	c.handler.ServeHTTP(rec, req)
	return rec
}

func (c filestoreB17TestContext) runGuardBeforePublish(t *testing.T, key string) {
	t.Helper()
	ctx := context.Background()
	if _, err := c.app.pool.Exec(ctx, `
		update jobs set run_after = now() - interval '1 second'
		where type = 'filestore_object_cleanup' and payload->>'key' = $1
	`, key); err != nil {
		t.Fatalf("backdate guard run_after: %v", err)
	}
	if err := c.worker.RunCleanupOnce(ctx, "early-guard-worker"); err != nil {
		t.Fatalf("RunCleanupOnce before publish: %v", err)
	}
	var status string
	if err := c.app.pool.QueryRow(ctx, `
		select status from jobs
		where type = 'filestore_object_cleanup' and payload->>'key' = $1
		order by created_at desc limit 1
	`, key).Scan(&status); err != nil || status != "completed" {
		t.Fatalf("early guard status = (%q, %v), want completed", status, err)
	}
}

func TestFilestorePartialCleanupRetryRejectsDelayedCommit(t *testing.T) {
	ctx := context.Background()
	tc := newFilestoreB17TestContext(t, "filestore-b17-race1")

	stagedKey := "workspaces/" + tc.principal.WorkspaceUUID + "/filestores/" + tc.filesystem.UUID + "/blobs/partial-race-key"
	tc.store.versions[stagedKey] = map[string][]byte{"v-new": []byte("new-bytes"), "v-old": []byte("old-bytes")}
	tc.store.failDeleteVer["v-old"] = errors.New("403 forbidden deleting old version")

	job, err := tc.app.db.EnqueueFilestoreObjectCleanupJob(ctx, db.EnqueueFilestoreObjectCleanupJobInput{
		WorkspaceUUID: tc.principal.WorkspaceUUID, FilesystemUUID: tc.filesystem.UUID,
		EntryExternalID: "partial-race-key", Bucket: tc.store.Name(), Key: stagedKey,
		Reason: "orphan_guard", RunAfter: time.Now().UTC().Add(-time.Minute),
	})
	if err != nil {
		t.Fatalf("EnqueueFilestoreObjectCleanupJob: %v", err)
	}
	if err := tc.worker.RunCleanupOnce(ctx, "race1-worker"); err != nil {
		t.Fatalf("RunCleanupOnce partial delete: %v", err)
	}
	if _, ok := tc.store.versions[stagedKey]["v-new"]; ok || tc.store.versionCount(stagedKey) != 1 {
		t.Fatalf("expected only v-old remaining after partial delete, got %d versions", tc.store.versionCount(stagedKey))
	}

	blob := workspaceStorageBlob(9, nil)
	blob.S3Bucket, blob.S3Key, blob.S3VersionID = tc.store.Name(), stagedKey, "v-new"
	if _, err := tc.app.db.PutFilestoreFile(ctx, db.PutFilestoreFileInput{
		WorkspaceUUID: tc.principal.WorkspaceUUID, FilesystemUUID: tc.filesystem.UUID,
		Path: "/outputs/partial.txt", Blob: blob, OverwriteExisting: true,
		OrphanCleanupJobExternalID: job.ExternalID, Now: time.Now().UTC(),
	}); !errors.Is(err, db.ErrFilestoreCleanupJobNotCancelable) {
		t.Fatalf("PutFilestoreFile after partial cleanup = %v, want ErrFilestoreCleanupJobNotCancelable", err)
	}
	if _, err := tc.app.db.GetSessionResourceFileForFilesystem(ctx, tc.filesystem, "/outputs/partial.txt"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("resource after rejected put = %v, want ErrNotFound", err)
	}

	var status string
	if err := tc.app.pool.QueryRow(ctx, `select status from jobs where uuid = $1`, job.UUID).Scan(&status); err != nil || status != "retry" {
		t.Fatalf("job status after rejected put = (%q, %v), want retry", status, err)
	}

	delete(tc.store.failDeleteVer, "v-old")
	if _, err := tc.app.pool.Exec(ctx, `update jobs set run_after = now() - interval '1 second' where uuid = $1`, job.UUID); err != nil {
		t.Fatalf("advance retry run_after: %v", err)
	}
	if err := tc.worker.RunCleanupOnce(ctx, "race1-worker-2"); err != nil {
		t.Fatalf("RunCleanupOnce retry completion: %v", err)
	}
	if tc.store.versionCount(stagedKey) != 0 {
		t.Fatalf("versions remaining after retry completion = %d, want 0", tc.store.versionCount(stagedKey))
	}
	if err := tc.app.pool.QueryRow(ctx, `select status from jobs where uuid = $1`, job.UUID).Scan(&status); err != nil || status != "completed" {
		t.Fatalf("final job status = (%q, %v), want completed", status, err)
	}
}

func TestFilestoreLateWriteAfterCompletedGuardReclaimsOrphan(t *testing.T) {
	ctx := context.Background()

	t.Run("create_file_immediate_delete", func(t *testing.T) {
		tc := newFilestoreB17TestContext(t, "filestore-b17-race2-create")
		var stagedKey string
		tc.store.onBeforeUpload = func(key string) {
			stagedKey = key
			tc.runGuardBeforePublish(t, key)
		}
		if rec := tc.createFile(t, "/outputs/late.txt", "late-create"); rec.Code == http.StatusOK {
			t.Fatalf("CreateFile status = %d, want error", rec.Code)
		}
		if stagedKey == "" || tc.store.versionCount(stagedKey) != 0 {
			t.Fatalf("late uploaded object %q leaked (%d versions)", stagedKey, tc.store.versionCount(stagedKey))
		}
	})

	t.Run("create_file_delete_failure_enqueues_recovery", func(t *testing.T) {
		tc := newFilestoreB17TestContext(t, "filestore-b17-race2-recovery")
		var stagedKey string
		tc.store.onBeforeUpload = func(key string) {
			stagedKey = key
			tc.runGuardBeforePublish(t, key)
			tc.store.mu.Lock()
			tc.store.failNextDeletes = 1
			tc.store.mu.Unlock()
		}
		if rec := tc.createFile(t, "/outputs/late-recover.txt", "late-recover"); rec.Code == http.StatusOK {
			t.Fatalf("CreateFile status = %d, want error", rec.Code)
		}
		if tc.store.versionCount(stagedKey) != 1 {
			t.Fatalf("expected object %q present after failed immediate delete, got %d", stagedKey, tc.store.versionCount(stagedKey))
		}
		var pendingRecovery int
		if err := tc.app.pool.QueryRow(ctx, `
			select count(*) from jobs
			where type = 'filestore_object_cleanup' and payload->>'key' = $1 and status = 'pending'
		`, stagedKey).Scan(&pendingRecovery); err != nil || pendingRecovery != 1 {
			t.Fatalf("pending recovery jobs for %q = (%d, %v), want 1", stagedKey, pendingRecovery, err)
		}
		if _, err := tc.app.pool.Exec(ctx, `
			update jobs set run_after = now() - interval '1 second'
			where type = 'filestore_object_cleanup' and payload->>'key' = $1 and status = 'pending'
		`, stagedKey); err != nil {
			t.Fatalf("backdate recovery job: %v", err)
		}
		if err := tc.worker.RunCleanupOnce(ctx, "recovery-worker"); err != nil {
			t.Fatalf("RunCleanupOnce recovery: %v", err)
		}
		if tc.store.versionCount(stagedKey) != 0 {
			t.Fatalf("late uploaded object %q still present after recovery worker (%d versions)", stagedKey, tc.store.versionCount(stagedKey))
		}
	})

	t.Run("copy_file_immediate_delete", func(t *testing.T) {
		tc := newFilestoreB17TestContext(t, "filestore-b17-race2-copy")
		if seedRec := tc.createFile(t, "/outputs/src.txt", "source-body"); seedRec.Code != http.StatusOK {
			t.Fatalf("seed CreateFile status = %d body = %s", seedRec.Code, seedRec.Body.String())
		}
		var destKey string
		tc.store.onBeforeCopy = func(key string) {
			destKey = key
			tc.runGuardBeforePublish(t, key)
		}
		if rec := tc.copyFile(t, "/outputs/src.txt", "/outputs/copied.txt"); rec.Code == http.StatusOK {
			t.Fatalf("CopyFile status = %d, want error", rec.Code)
		}
		if destKey == "" || tc.store.versionCount(destKey) != 0 || tc.store.totalObjects() != 1 {
			t.Fatalf("copy cleanup state: key=%q destVersions=%d total=%d", destKey, tc.store.versionCount(destKey), tc.store.totalObjects())
		}
	})

	t.Run("session_attachment_immediate_delete", func(t *testing.T) {
		tc := newFilestoreB17TestContext(t, "filestore-b17-race2-attach")
		var stagedKey string
		tc.store.onBeforeUpload = func(key string) {
			stagedKey = key
			tc.runGuardBeforePublish(t, key)
		}
		err := tc.service.PutSessionAttachment(ctx, filestore.SessionAttachmentTarget{
			WorkspaceUUID: tc.principal.WorkspaceUUID, SessionExternalID: tc.sessionExternalID,
			Path: "/uploads/message_attachments/sevt_late/0.png",
		}, "image/png", strings.NewReader("png-bytes"))
		if !errors.Is(err, db.ErrFilestoreCleanupJobNotCancelable) {
			t.Fatalf("PutSessionAttachment error = %v, want ErrFilestoreCleanupJobNotCancelable", err)
		}
		if stagedKey == "" || tc.store.versionCount(stagedKey) != 0 {
			t.Fatalf("late attachment object %q leaked (%d versions)", stagedKey, tc.store.versionCount(stagedKey))
		}
	})

	t.Run("session_attachment_existing_path_before_cancel_reclaims_orphan", func(t *testing.T) {
		tc := newFilestoreB17TestContext(t, "filestore-b17-race2-dup-attach")
		target := filestore.SessionAttachmentTarget{
			WorkspaceUUID: tc.principal.WorkspaceUUID, SessionExternalID: tc.sessionExternalID,
			Path: "/uploads/message_attachments/sevt_dup/0.png",
		}
		if err := tc.service.PutSessionAttachment(ctx, target, "image/png", strings.NewReader("first")); err != nil {
			t.Fatalf("initial PutSessionAttachment: %v", err)
		}
		var dupKey string
		tc.store.onBeforeUpload = func(key string) {
			dupKey = key
			tc.runGuardBeforePublish(t, key)
		}
		if err := tc.service.PutSessionAttachment(ctx, target, "image/png", strings.NewReader("duplicate")); err != nil {
			t.Fatalf("duplicate PutSessionAttachment error = %v, want nil", err)
		}
		if dupKey == "" || tc.store.versionCount(dupKey) != 0 || tc.store.totalObjects() != 1 {
			t.Fatalf("duplicate attachment state: key=%q dupVersions=%d total=%d", dupKey, tc.store.versionCount(dupKey), tc.store.totalObjects())
		}
	})
}
