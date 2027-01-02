//go:build integration

package db

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/superduck-ai/yourbatis"
)

type filestoreHotpathFixture struct {
	ctx        context.Context
	mapperDB   *yourbatis.DB
	store      *DB
	orgUUID    string
	wsUUID     string
	wsExtID    string
	userUUID   string
	apiKeyUUID string
}

func newFilestoreHotpathFixture(t *testing.T) filestoreHotpathFixture {
	t.Helper()
	databaseURL := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, provider := newIsolatedMigrationTestDatabase(t, databaseURL)
	if _, err := provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	mapperDB := yourbatis.NewDB(database, yourbatis.DialectPostgres)
	store := &DB{mapperDB: mapperDB}

	orgUUID := uuid.NewV4().String()
	wsUUID := uuid.NewV4().String()
	wsExtID := "wrkspc_hot_" + uuid.NewV4().String()[:8]
	userUUID := uuid.NewV4().String()
	apiKeyUUID := uuid.NewV4().String()

	execMapperFixtureSQL(t, ctx, mapperDB, `
		INSERT INTO organizations (uuid, name, settings)
		VALUES ($1, 'Hotpath Org', '{}'::jsonb)`, orgUUID)
	execMapperFixtureSQL(t, ctx, mapperDB, `
		INSERT INTO workspaces (uuid, external_id, organization_uuid, name)
		VALUES ($1, $2, $3, 'Hotpath Workspace')`, wsUUID, wsExtID, orgUUID)
	execMapperFixtureSQL(t, ctx, mapperDB, `
		INSERT INTO users (uuid, external_id, organization_uuid, email, name, role)
		VALUES ($1, $2, $3, $4, 'Hotpath User', 'user')`,
		userUUID, "user_hot_"+uuid.NewV4().String()[:8], orgUUID, "hot-"+uuid.NewV4().String()[:8]+"@example.com")
	execMapperFixtureSQL(t, ctx, mapperDB, `
		INSERT INTO api_keys (uuid, external_id, workspace_uuid, key_hash, status)
		VALUES ($1, $2, $3, $4, 'active')`,
		apiKeyUUID, "apikey_hot_"+uuid.NewV4().String()[:8], wsUUID, "hash_"+uuid.NewV4().String())

	return filestoreHotpathFixture{
		ctx: ctx, mapperDB: mapperDB, store: store,
		orgUUID: orgUUID, wsUUID: wsUUID, wsExtID: wsExtID, userUUID: userUUID, apiKeyUUID: apiKeyUUID,
	}
}

func (f filestoreHotpathFixture) provisionSessionFilesystem(t *testing.T, tag string) (string, string, FilestoreFilesystem) {
	t.Helper()
	sessionUUID := uuid.NewV4().String()
	sessionExtID := "sesn_hot_" + tag + "_" + uuid.NewV4().String()[:8]
	execMapperFixtureSQL(t, f.ctx, f.mapperDB, `
		INSERT INTO sessions (
			uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid,
			environment_uuid, environment_external_id, agent_uuid, agent_external_id,
			agent_version, agent_snapshot, status
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 1, '{}'::jsonb, 'running')`,
		sessionUUID, sessionExtID, f.orgUUID, f.wsUUID, f.apiKeyUUID,
		uuid.NewV4().String(), "env_hot_"+tag, uuid.NewV4().String(), "agent_hot_"+tag)
	fs, _, err := f.store.ProvisionFilestoreFilesystem(f.ctx, ProvisionFilestoreFilesystemInput{
		ExternalID:          "claude_chat_" + tag + "_" + uuid.NewV4().String()[:8],
		OrganizationUUID:    f.orgUUID,
		WorkspaceUUID:       f.wsUUID,
		SessionUUID:         sessionUUID,
		CreatedByAPIKeyUUID: &f.apiKeyUUID,
		Now:                 time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("ProvisionFilestoreFilesystem(%s): %v", tag, err)
	}
	return sessionUUID, sessionExtID, fs
}

func (f filestoreHotpathFixture) putFile(fsUUID, entryPath string, blob FilestoreFileBlob, limit int64, guardExternalID string) (FilestoreMutationResult, error) {
	return f.store.PutFilestoreFile(f.ctx, PutFilestoreFileInput{
		WorkspaceUUID:              f.wsUUID,
		FilesystemUUID:             fsUUID,
		Path:                       entryPath,
		Blob:                       blob,
		OverwriteExisting:          true,
		OrphanCleanupJobExternalID: guardExternalID,
		WorkspaceStorageLimitBytes: limit,
		Now:                        time.Now().UTC(),
	})
}

func (f filestoreHotpathFixture) enqueueGuard(t *testing.T, fsUUID, entryID, bucket, key string, runAfter time.Time) FilestoreObjectCleanupJob {
	t.Helper()
	job, err := f.store.EnqueueFilestoreObjectCleanupJob(f.ctx, EnqueueFilestoreObjectCleanupJobInput{
		WorkspaceUUID: f.wsUUID, FilesystemUUID: fsUUID, EntryExternalID: entryID,
		Bucket: bucket, Key: key, Reason: "orphan_guard", RunAfter: runAfter,
	})
	if err != nil {
		t.Fatalf("EnqueueFilestoreObjectCleanupJob(%s): %v", entryID, err)
	}
	return job
}

func (f filestoreHotpathFixture) jobStatus(t *testing.T, jobUUID string) string {
	t.Helper()
	var status string
	if err := f.mapperDB.SQLDB().QueryRowContext(f.ctx, "SELECT status FROM jobs WHERE uuid = $1", jobUUID).Scan(&status); err != nil {
		t.Fatalf("query job status: %v", err)
	}
	return status
}

func (f filestoreHotpathFixture) countedDB(record func(string)) *DB {
	return &DB{
		mapperDB: yourbatis.NewDB(
			f.mapperDB.SQLDB(),
			yourbatis.DialectPostgres,
			yourbatis.WithLogger(yourbatis.LoggerFunc(func(_ context.Context, event yourbatis.Event) {
				record(event.Statement.ID)
			})),
		),
	}
}

func testFilestoreBlob(key string, size int64, body string) FilestoreFileBlob {
	md5Sum := md5.Sum([]byte(body))
	shaSum := sha256.Sum256([]byte(body))
	return FilestoreFileBlob{
		SizeBytes:             size,
		MediaType:             "text/markdown",
		DetectedMimeType:      "text/markdown",
		Metadata:              []byte(`{"source":"test"}`),
		AuthorizationMetadata: []byte(`{}`),
		Tags:                  []string{"output"},
		Downloadable:          true,
		MD5:                   hex.EncodeToString(md5Sum[:]),
		SHA256:                hex.EncodeToString(shaSum[:]),
		S3Bucket:              "test-bucket",
		S3Key:                 key,
		S3ETag:                "etag-" + key,
		S3VersionID:           "v-" + key,
	}
}

func TestPutFilestoreFileConcurrentMultiSessionQuotaPostgres(t *testing.T) {
	fx := newFilestoreHotpathFixture(t)
	const (
		sessionCount = 6
		fileSize     = int64(100)
		quotaLimit   = int64(250)
	)
	filesystems := make([]FilestoreFilesystem, sessionCount)
	for i := range sessionCount {
		_, _, fs := fx.provisionSessionFilesystem(t, fmt.Sprintf("conc_%d", i))
		filesystems[i] = fs
	}

	start := make(chan struct{})
	results := make(chan error, sessionCount)
	var wg sync.WaitGroup
	for i := range sessionCount {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, err := fx.putFile(filesystems[idx].UUID, "/outputs/concurrent.md", testFilestoreBlob(fmt.Sprintf("blob-conc-%d", idx), fileSize, "content"), quotaLimit, "")
			results <- err
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)

	var succeeded, limitExceeded int
	for err := range results {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, ErrStorageLimitExceeded):
			limitExceeded++
		default:
			t.Fatalf("unexpected concurrent PutFilestoreFile error: %v", err)
		}
	}
	if succeeded != 2 || limitExceeded != 4 {
		t.Fatalf("concurrent quota results: succeeded=%d limitExceeded=%d, want 2 and 4", succeeded, limitExceeded)
	}
	if got, err := fx.store.GetWorkspaceStorageBytes(fx.ctx, fx.wsUUID); err != nil || got != 200 {
		t.Fatalf("workspace storage bytes = (%d, %v), want (200, nil)", got, err)
	}

	var winnerFS FilestoreFilesystem
	for _, fs := range filesystems {
		if _, err := fx.store.GetSessionResourceFileForFilesystem(fx.ctx, fs, "/outputs/concurrent.md"); err == nil {
			winnerFS = fs
			break
		}
	}
	if winnerFS.UUID == "" {
		t.Fatal("could not locate winning filesystem")
	}

	smaller, err := fx.putFile(winnerFS.UUID, "/outputs/concurrent.md", testFilestoreBlob("blob-smaller", 40, "small"), quotaLimit, "")
	if err != nil {
		t.Fatalf("overwrite smaller: %v", err)
	}
	if smaller.Node.SizeBytes == nil || *smaller.Node.SizeBytes != 40 {
		t.Fatalf("overwritten size = %v, want 40", smaller.Node.SizeBytes)
	}
	if got, err := fx.store.GetWorkspaceStorageBytes(fx.ctx, fx.wsUUID); err != nil || got != 140 {
		t.Fatalf("usage after smaller overwrite = (%d, %v), want (140, nil)", got, err)
	}

	if _, err := fx.putFile(winnerFS.UUID, "/outputs/concurrent.md", testFilestoreBlob("blob-too-big", 200, "too-big"), quotaLimit, ""); !errors.Is(err, ErrStorageLimitExceeded) {
		t.Fatalf("oversized overwrite error = %v, want ErrStorageLimitExceeded", err)
	}
	if got, err := fx.store.GetWorkspaceStorageBytes(fx.ctx, fx.wsUUID); err != nil || got != 140 {
		t.Fatalf("usage after rejected overwrite = (%d, %v), want (140, nil)", got, err)
	}

	if _, err := fx.store.RemoveFilestoreFile(fx.ctx, RemoveSessionResourceFileInput{
		WorkspaceUUID: fx.wsUUID, FilesystemUUID: winnerFS.UUID, Path: "/outputs/concurrent.md", Now: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("RemoveFilestoreFile: %v", err)
	}
	if got, err := fx.store.GetWorkspaceStorageBytes(fx.ctx, fx.wsUUID); err != nil || got != 100 {
		t.Fatalf("usage after delete = (%d, %v), want (100, nil)", got, err)
	}

	if _, err := fx.putFile(winnerFS.UUID, "/outputs/large-limit.md", testFilestoreBlob("blob-large-limit", 25, "large-limit-content"), int64(500)<<30, ""); err != nil {
		t.Fatalf("PutFilestoreFile with >int32 limit: %v", err)
	}
	if got, err := fx.store.GetWorkspaceStorageBytes(fx.ctx, fx.wsUUID); err != nil || got != 125 {
		t.Fatalf("usage after >int32 limit write = (%d, %v), want (125, nil)", got, err)
	}
}

func TestPutFilestoreFileParentValidationPostgres(t *testing.T) {
	fx := newFilestoreHotpathFixture(t)
	_, _, fs := fx.provisionSessionFilesystem(t, "parent")

	if _, err := fx.putFile(fs.UUID, "/outputs/missing/report.md", testFilestoreBlob("blob-missing-parent", 12, "hello"), 0, ""); !errors.Is(err, ErrFilestoreParentMissing) {
		t.Fatalf("missing nested parent error = %v, want ErrFilestoreParentMissing", err)
	}
	if _, err := fx.putFile(fs.UUID, "/outputs/file.md", testFilestoreBlob("blob-file-parent", 12, "hello"), 0, ""); err != nil {
		t.Fatalf("create base file: %v", err)
	}
	if _, err := fx.putFile(fs.UUID, "/outputs/file.md/child.md", testFilestoreBlob("blob-not-dir", 12, "hello"), 0, ""); !errors.Is(err, ErrFilestoreNotDirectory) {
		t.Fatalf("file-as-parent error = %v, want ErrFilestoreNotDirectory", err)
	}
}

func TestMoveFilestoreFileSyncsOwnedFilenameAndProtectsReferencedPostgres(t *testing.T) {
	fx := newFilestoreHotpathFixture(t)
	sessionUUID, sessionExtID, fs := fx.provisionSessionFilesystem(t, "move")

	created, err := fx.putFile(fs.UUID, "/outputs/draft.md", testFilestoreBlob("blob-draft", 50, "draft"), 0, "")
	if err != nil {
		t.Fatalf("create draft.md: %v", err)
	}
	moved, err := fx.store.MoveFilestoreFile(fx.ctx, MoveFilestoreFileInput{
		WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, SourcePath: "/outputs/draft.md", DestinationPath: "/outputs/final.md", Now: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("MoveFilestoreFile owned: %v", err)
	}
	if moved.Node.Path != "/outputs/final.md" || moved.Node.UUID != created.Node.UUID {
		t.Fatalf("moved node = %+v, want path=/outputs/final.md uuid=%s", moved.Node, created.Node.UUID)
	}

	files, err := fx.store.ListFiles(fx.ctx, fx.wsUUID, sessionExtID)
	if err != nil || len(files) != 1 || files[0].Filename != "final.md" {
		t.Fatalf("session files after move = (%+v, %v), want single file final.md", files, err)
	}

	srcFileUUID := uuid.NewV4().String()
	refFileUUID := uuid.NewV4().String()
	execMapperFixtureSQL(t, fx.ctx, fx.mapperDB, `
		INSERT INTO files (
			uuid, external_id, workspace_uuid, filename, mime_type, size_bytes,
			sha256, s3_bucket, s3_key, downloadable, created_by_api_key_uuid
		)
		VALUES ($1, $2, $3, 'uploaded.txt', 'text/plain', 10, $4, 'test-bucket', 'uploads/uploaded.txt', false, $5)`,
		srcFileUUID, "file_src_"+uuid.NewV4().String()[:8], fx.wsUUID, fmt.Sprintf("%064x", 1), fx.apiKeyUUID)
	execMapperFixtureSQL(t, fx.ctx, fx.mapperDB, `
		INSERT INTO files (
			uuid, external_id, workspace_uuid, filename, mime_type, size_bytes,
			sha256, s3_bucket, s3_key, downloadable, scope_type, scope_id, created_by_api_key_uuid
		)
		VALUES ($1, $2, $3, 'uploaded.txt', 'text/plain', 10, $4, 'test-bucket', 'uploads/uploaded.txt', false, 'session', $5, $6)`,
		refFileUUID, "file_ref_"+uuid.NewV4().String()[:8], fx.wsUUID, fmt.Sprintf("%064x", 1), sessionExtID, fx.apiKeyUUID)
	execMapperFixtureSQL(t, fx.ctx, fx.mapperDB, `
		INSERT INTO session_resources (
			uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
			resource_type, path, parent_path, mount_path, file_uuid, source_file_uuid, file_ownership
		)
		VALUES ($1, $2, $3, $4, $5, $6, 'file', '/uploads/uploaded.txt', '/uploads', '/uploaded.txt', $7, $8, 'referenced')`,
		uuid.NewV4().String(), "sesrsc_ref_"+uuid.NewV4().String()[:8], fx.orgUUID, fx.wsUUID, sessionUUID, sessionExtID, refFileUUID, srcFileUUID)

	if _, err := fx.store.MoveFilestoreFile(fx.ctx, MoveFilestoreFileInput{
		WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, SourcePath: "/uploads/uploaded.txt", DestinationPath: "/uploads/renamed.txt", Now: time.Now().UTC(),
	}); !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("MoveFilestoreFile referenced error = %v, want ErrPreconditionFailed", err)
	}
	refRecord, err := fx.store.GetFileByUUID(fx.ctx, fx.wsUUID, refFileUUID)
	if err != nil || refRecord.Filename != "uploaded.txt" {
		t.Fatalf("referenced file = (%+v, %v), want filename uploaded.txt", refRecord, err)
	}
}

func TestResolveFilestoreTokenScopeReturnsMetadataAndRejectsArchivedWorkspacePostgres(t *testing.T) {
	fx := newFilestoreHotpathFixture(t)
	sessionUUID, _, fs := fx.provisionSessionFilesystem(t, "scope")

	scope, err := fx.store.ResolveFilestoreTokenScope(fx.ctx, fx.orgUUID, fx.userUUID, fx.wsUUID, fx.wsExtID, fx.wsExtID, fs.ExternalID, "")
	if err != nil {
		t.Fatalf("ResolveFilestoreTokenScope active: %v", err)
	}
	if scope.SessionUUID != sessionUUID || scope.FilesystemUUID != fs.UUID || scope.CreatedByAPIKeyUUID == nil || *scope.CreatedByAPIKeyUUID != fx.apiKeyUUID {
		t.Fatalf("token scope = %+v, want session=%s fs=%s apiKey=%s", scope, sessionUUID, fs.UUID, fx.apiKeyUUID)
	}

	execMapperFixtureSQL(t, fx.ctx, fx.mapperDB, `UPDATE workspaces SET archived_at = now() WHERE uuid = $1`, fx.wsUUID)
	if _, err := fx.store.ResolveFilestoreTokenScope(fx.ctx, fx.orgUUID, fx.userUUID, fx.wsUUID, fx.wsExtID, fx.wsExtID, fs.ExternalID, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ResolveFilestoreTokenScope archived error = %v, want ErrNotFound", err)
	}
}

type hotpathQueryGate struct {
	yourbatis.Executor
	match   string
	ready   chan struct{}
	release chan struct{}
}

func (g *hotpathQueryGate) Query(ctx context.Context, statement yourbatis.Statement, bound yourbatis.BoundSQL) (*sql.Rows, error) {
	if g.match != "" && strings.HasSuffix(statement.ID, g.match) {
		g.match = ""
		close(g.ready)
		select {
		case <-g.release:
		case <-time.After(7 * time.Second):
			return nil, errors.New("hotpath gate timeout")
		}
	}
	return g.Executor.Query(ctx, statement, bound)
}

func (f filestoreHotpathFixture) createSessionInputForFiles(fileIDs ...string) CreateSessionInput {
	now := time.Now().UTC()
	empty := json.RawMessage("{}")
	envUUID := uuid.NewV4().String()
	input := CreateSessionInput{
		Session: Session{
			UUID: uuid.NewV4().String(), ExternalID: "sesn_bind_" + uuid.NewV4().String()[:8],
			OrganizationUUID: f.orgUUID, WorkspaceUUID: f.wsUUID, CreatedByAPIKeyUUID: f.apiKeyUUID,
			EnvironmentUUID: envUUID, EnvironmentExternalID: "env_bind_" + uuid.NewV4().String()[:8],
			AgentUUID: uuid.NewV4().String(), AgentExternalID: "agent_bind_" + uuid.NewV4().String()[:8],
			AgentVersion: 1, AgentSnapshot: empty, Status: "idle",
			Metadata: empty, Budget: empty, Usage: empty, Stats: empty,
			OutcomeEvaluations: json.RawMessage("[]"), CreatedAt: now,
		},
		Thread: SessionThread{
			UUID: uuid.NewV4().String(), ExternalID: "sthr_bind_" + uuid.NewV4().String()[:8],
			OrganizationUUID: f.orgUUID, WorkspaceUUID: f.wsUUID,
			AgentSnapshot: empty, Status: "idle", Usage: empty, Stats: empty, CreatedAt: now,
		},
		Work: EnvironmentWork{
			UUID: uuid.NewV4().String(), ExternalID: "work_bind_" + uuid.NewV4().String()[:8],
			OrganizationUUID: f.orgUUID, WorkspaceUUID: f.wsUUID,
			EnvironmentUUID: envUUID, EnvironmentExternalID: "env_bind_" + uuid.NewV4().String()[:8],
			Metadata: empty, State: "queued", CreatedAt: now,
		},
	}
	for i, id := range fileIDs {
		rid := "sesrsc_" + uuid.NewV4().String()
		mountPath := fmt.Sprintf("/mounted_%d.txt", i)
		input.Resources = append(input.Resources, CreateSessionResourceInput{
			Resource: SessionResource{
				UUID: uuid.NewV4().String(), ExternalID: rid,
				OrganizationUUID: f.orgUUID, WorkspaceUUID: f.wsUUID,
				ResourceType: "file", CreatedAt: now,
			},
			FileMount: &SessionFileMount{
				ResourceExternalID: rid, FileExternalID: id,
				MountPath: mountPath, Path: "/uploads" + mountPath,
			},
		})
	}
	return input
}

func (f filestoreHotpathFixture) hasBlockedQuery(pattern string) (bool, error) {
	rows, err := f.mapperDB.Query(
		f.ctx,
		yourbatis.Statement{ID: "WaitBlockedQuery", Kind: yourbatis.StatementSelect},
		yourbatis.BoundSQL{
			SQL: "SELECT query FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND cardinality(pg_blocking_pids(pid)) > 0",
		},
	)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var query string
		if err := rows.Scan(&query); err != nil {
			return false, err
		}
		if strings.Contains(strings.ToLower(query), pattern) {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (f filestoreHotpathFixture) waitForBlockedQuery(pattern string) error {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		found, err := f.hasBlockedQuery(pattern)
		if err != nil || found {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for blocked query matching %q", pattern)
}

func (f filestoreHotpathFixture) databaseDeadlocks(t *testing.T) int64 {
	t.Helper()
	var count int64
	if err := f.mapperDB.SQLDB().QueryRowContext(
		f.ctx,
		"SELECT deadlocks FROM pg_stat_database WHERE datname = current_database()",
	).Scan(&count); err != nil {
		t.Fatalf("query pg_stat_database.deadlocks: %v", err)
	}
	return count
}

func TestFilestoreMutationsSerializeAgainstConcurrentBindPostgres(t *testing.T) {
	baseFixture := newFilestoreHotpathFixture(t)
	deadlocksBefore := baseFixture.databaseDeadlocks(t)

	for _, mode := range []string{"remove", "overwrite", "move", "copy", "recursive", "expired", "batch"} {
		t.Run("binder_first_"+mode, func(t *testing.T) {
			fx := newFilestoreHotpathFixture(t)
			_, sessionExtID, fs := fx.provisionSessionFilesystem(t, "bind_"+mode)
			pathA, pathB := "/outputs/a", "/outputs/b"
			if mode == "recursive" {
				if _, err := fx.store.MakeFilestoreDirectory(fx.ctx, MakeFilestoreDirectoryInput{
					WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, Path: "/outputs/sub",
				}); err != nil {
					t.Fatalf("MakeFilestoreDirectory: %v", err)
				}
				pathB = "/outputs/sub/b"
			}
			if mode == "expired" {
				if _, err := fx.store.MakeFilestoreDirectory(fx.ctx, MakeFilestoreDirectoryInput{
					WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, Path: "/outputs/src",
				}); err != nil {
					t.Fatalf("MakeFilestoreDirectory: %v", err)
				}
				pathA = "/outputs/src/a"
			}
			for _, item := range []struct {
				path, key string
				size      int64
			}{
				{pathA, "objA", 10},
				{pathB, "objB", 20},
			} {
				if _, err := fx.putFile(fs.UUID, item.path, testFilestoreBlob(item.key, item.size, item.key), 0, ""); err != nil {
					t.Fatalf("seed %s: %v", item.path, err)
				}
			}
			files, err := fx.store.ListFiles(fx.ctx, fx.wsUUID, sessionExtID)
			if err != nil {
				t.Fatalf("ListFiles: %v", err)
			}
			ids := map[string]string{}
			for _, record := range files {
				ids[record.Filename] = record.ExternalID
			}
			if mode == "expired" {
				execMapperFixtureSQL(t, fx.ctx, fx.mapperDB,
					`UPDATE session_resources SET expires_at = now() - interval '1 minute' WHERE workspace_uuid = $1 AND session_uuid = $2 AND path = $3`,
					fx.wsUUID, fs.SessionUUID, pathB,
				)
			}
			bindIDs := []string{ids["b"]}
			if mode == "batch" {
				bindIDs = []string{ids["a"], ids["b"]}
			}
			input := fx.createSessionInputForFiles(bindIDs...)

			ready, release := make(chan struct{}), make(chan struct{})
			bindErrCh, mutErrCh := make(chan error, 1), make(chan error, 1)
			go func() {
				bindErrCh <- fx.mapperDB.Transaction(fx.ctx, func(tx yourbatis.Executor) error {
					_, _, _, _, txErr := insertSessionTx(fx.ctx, &hotpathQueryGate{tx, ".BindSessionFileResource", ready, release}, input)
					return txErr
				})
			}()
			select {
			case <-ready:
			case err := <-bindErrCh:
				t.Fatalf("bind exited early: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for bind gate")
			}

			go func() {
				var mutErr error
				switch mode {
				case "remove":
					_, mutErr = fx.store.RemoveFilestoreFile(fx.ctx, RemoveSessionResourceFileInput{
						WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, Path: pathB, Now: time.Now().UTC(),
					})
				case "overwrite":
					_, mutErr = fx.putFile(fs.UUID, pathB, testFilestoreBlob("objC", 30, "objC"), 0, "")
				case "copy":
					_, mutErr = fx.store.CopyFilestoreFile(fx.ctx, CopyFilestoreFileInput{
						WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, SourcePath: pathA, DestinationPath: pathB,
						DestinationS3Bucket: "test-bucket", DestinationS3Key: "objC", DestinationS3VersionID: "v-objC",
						OverwriteExisting: true, Now: time.Now().UTC(),
					})
				case "recursive":
					_, mutErr = fx.store.RemoveFilestoreDirectory(fx.ctx, RemoveFilestoreDirectoryInput{
						WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, Path: "/outputs/sub", Recursive: true, Now: time.Now().UTC(),
					})
				case "expired":
					_, mutErr = fx.store.MoveFilestoreDirectory(fx.ctx, MoveFilestoreDirectoryInput{
						WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, SourcePath: "/outputs/src", DestinationPath: pathB, Now: time.Now().UTC(),
					})
				default:
					_, mutErr = fx.store.MoveFilestoreFile(fx.ctx, MoveFilestoreFileInput{
						WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, SourcePath: pathA, DestinationPath: pathB,
						OverwriteExisting: true, Now: time.Now().UTC(),
					})
				}
				mutErrCh <- mutErr
			}()

			waitErr := fx.waitForBlockedQuery("pg_advisory_xact_lock_shared")
			close(release)
			bindErr, mutErr := <-bindErrCh, <-mutErrCh
			if waitErr != nil {
				t.Fatalf("mutation did not wait on shared workspace lock: %v (bind=%v mut=%v)", waitErr, bindErr, mutErr)
			}
			if bindErr != nil || !errors.Is(mutErr, ErrFileInUse) {
				t.Fatalf("bindErr=%v mutErr=%v, want (nil, ErrFileInUse)", bindErr, mutErr)
			}
			if jobs, err := fx.store.LeaseFilestoreObjectCleanupJobs(fx.ctx, "regression", 10, 10); err != nil || len(jobs) != 0 {
				t.Fatalf("leased cleanup jobs = (%+v, %v), want 0", jobs, err)
			}
		})
	}

	runWriterFirst := func(t *testing.T, tag string, mutate func(filestoreHotpathFixture, yourbatis.Executor, FilestoreFilesystem) (FilestoreMutationResult, error)) (filestoreHotpathFixture, CreateSessionInput, error) {
		t.Helper()
		fx := newFilestoreHotpathFixture(t)
		_, sessionExtID, fs := fx.provisionSessionFilesystem(t, tag)
		if _, err := fx.putFile(fs.UUID, "/outputs/b", testFilestoreBlob("objB", 20, "objB"), 0, ""); err != nil {
			t.Fatalf("seed b: %v", err)
		}
		files, err := fx.store.ListFiles(fx.ctx, fx.wsUUID, sessionExtID)
		if err != nil || len(files) != 1 {
			t.Fatalf("ListFiles: %+v, %v", files, err)
		}
		input := fx.createSessionInputForFiles(files[0].ExternalID)

		ready, release := make(chan struct{}), make(chan struct{})
		mutErrCh, bindErrCh := make(chan error, 1), make(chan error, 1)
		go func() {
			_, err := withFilestoreNamespaceMutation(fx.ctx, fx.mapperDB, fx.wsUUID, fs.UUID, func(tx yourbatis.Executor, filesystem FilestoreFilesystem) (FilestoreMutationResult, error) {
				res, err := mutate(fx, tx, filesystem)
				close(ready)
				<-release
				return res, err
			})
			mutErrCh <- err
		}()
		<-ready
		go func() {
			_, _, _, _, err := fx.store.CreateSession(fx.ctx, input)
			bindErrCh <- err
		}()
		waitErr := fx.waitForBlockedQuery("pg_advisory_xact_lock(")
		close(release)
		mutErr, bindErr := <-mutErrCh, <-bindErrCh
		if waitErr != nil {
			t.Fatalf("binder did not wait on exclusive workspace lock: %v", waitErr)
		}
		if mutErr != nil {
			t.Fatalf("writer mutation error = %v", mutErr)
		}
		return fx, input, bindErr
	}

	t.Run("writer_first_remove_rejects_bind", func(t *testing.T) {
		_, _, bindErr := runWriterFirst(t, "wfirst_rm", func(fx filestoreHotpathFixture, tx yourbatis.Executor, filesystem FilestoreFilesystem) (FilestoreMutationResult, error) {
			entry, err := getActiveSessionResourceFileForMutation(fx.ctx, tx, filesystem, "/outputs/b")
			if err != nil {
				return FilestoreMutationResult{}, err
			}
			if _, _, err := enqueueOwnedSessionResourceFileCleanupJobTx(fx.ctx, tx, sessionResourceFileCleanupScope{
				WorkspaceUUID: fx.wsUUID, FilesystemUUID: filesystem.UUID,
			}, entry, "remove_file", time.Now().UTC()); err != nil {
				return FilestoreMutationResult{}, err
			}
			if err := retireSessionResourceFileTx(fx.ctx, tx, fx.wsUUID, entry.UUID, time.Now().UTC()); err != nil {
				return FilestoreMutationResult{}, err
			}
			if err := applyWorkspaceStorageDeltaTx(fx.ctx, tx, fx.wsUUID, 0, -entry.OwnedBytes(), 0); err != nil {
				return FilestoreMutationResult{}, err
			}
			return FilestoreMutationResult{Node: entry}, nil
		})
		if !errors.Is(bindErr, ErrFileReferenceNotFound) {
			t.Fatalf("bind error = %v, want ErrFileReferenceNotFound", bindErr)
		}
	})

	t.Run("writer_first_overwrite_exposes_replacement_to_bind", func(t *testing.T) {
		fx, input, bindErr := runWriterFirst(t, "wfirst_ow", func(fx filestoreHotpathFixture, tx yourbatis.Executor, filesystem FilestoreFilesystem) (FilestoreMutationResult, error) {
			return putFilestoreFileTx(fx.ctx, tx, filesystem, putFilestoreFileTxInput{
				WorkspaceUUID: fx.wsUUID, Path: "/outputs/b",
				Blob: testFilestoreBlob("objC", 30, "objC"), OverwriteExisting: true, Now: time.Now().UTC(),
			})
		})
		if bindErr != nil {
			t.Fatalf("writer-first overwrite bind error = %v", bindErr)
		}
		if mounted, err := fx.store.ListFiles(fx.ctx, fx.wsUUID, input.Session.ExternalID); err != nil || len(mounted) != 1 || mounted[0].S3Key != "objC" {
			t.Fatalf("mounted files = (%+v, %v), want single file referencing replacement objC", mounted, err)
		}
	})

	t.Run("shared_lock_allows_concurrent_multi_session_writes", func(t *testing.T) {
		fx := newFilestoreHotpathFixture(t)
		_, _, fs1 := fx.provisionSessionFilesystem(t, "shared1")
		_, _, fs2 := fx.provisionSessionFilesystem(t, "shared2")

		in1, in2, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
		errCh := make(chan error, 2)
		run := func(fs FilestoreFilesystem, entered chan struct{}) {
			_, err := withFilestoreNamespaceMutation(fx.ctx, fx.mapperDB, fx.wsUUID, fs.UUID, func(_ yourbatis.Executor, _ FilestoreFilesystem) (struct{}, error) {
				close(entered)
				<-release
				return struct{}{}, nil
			})
			errCh <- err
		}
		go run(fs1, in1)
		go run(fs2, in2)
		for _, ch := range []chan struct{}{in1, in2} {
			select {
			case <-ch:
			case <-time.After(3 * time.Second):
				close(release)
				t.Fatal("session blocked under shared workspace lock")
			}
		}
		close(release)
		for range 2 {
			if err := <-errCh; err != nil {
				t.Fatalf("concurrent shared lock transaction error: %v", err)
			}
		}
	})

	if deadlocksAfter := baseFixture.databaseDeadlocks(t); deadlocksAfter != deadlocksBefore {
		t.Fatalf("pg_stat_database.deadlocks increased from %d to %d", deadlocksBefore, deadlocksAfter)
	}
}

func TestGetSessionResourceFileForFilesystemRejectsRetiredFilesystemPostgres(t *testing.T) {
	fx := newFilestoreHotpathFixture(t)
	_, sessionExtID, fs := fx.provisionSessionFilesystem(t, "retire")
	if _, err := fx.putFile(fs.UUID, "/outputs/b", testFilestoreBlob("objB", 20, "objB"), 0, ""); err != nil {
		t.Fatalf("seed b: %v", err)
	}
	if _, err := fx.store.GetSessionResourceFileForFilesystem(fx.ctx, fs, "/outputs/b"); err != nil {
		t.Fatalf("active file lookup error = %v", err)
	}
	if _, err := fx.store.GetSessionResourceFileForFilesystem(fx.ctx, fs, "/"); err != nil {
		t.Fatalf("active root lookup error = %v", err)
	}

	execMapperFixtureSQL(t, fx.ctx, fx.mapperDB, `UPDATE sessions SET status = 'idle' WHERE uuid = $1`, fs.SessionUUID)
	if _, err := fx.store.DeleteSession(fx.ctx, fx.wsUUID, sessionExtID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, err := fx.store.GetSessionResourceFile(fx.ctx, fx.wsUUID, fs.UUID, "/outputs/b"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetSessionResourceFile after delete = %v, want ErrNotFound", err)
	}
	for _, entryPath := range []string{"/outputs/b", "/"} {
		if _, err := fx.store.GetSessionResourceFileForFilesystem(fx.ctx, fs, entryPath); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetSessionResourceFileForFilesystem(%s) after delete = %v, want ErrNotFound", entryPath, err)
		}
	}
}

func TestPutFilestoreFileZeroDeltaSkipsWorkspaceStorageLockPostgres(t *testing.T) {
	fx := newFilestoreHotpathFixture(t)
	_, _, fs := fx.provisionSessionFilesystem(t, "zerodelta")
	if _, err := fx.putFile(fs.UUID, "/outputs/same.txt", testFilestoreBlob("zero-seed", 50, "seed"), 1024, ""); err != nil {
		t.Fatalf("seed same.txt: %v", err)
	}

	readUpdatedAt := func() time.Time {
		t.Helper()
		var updatedAt time.Time
		if err := fx.mapperDB.SQLDB().QueryRowContext(
			fx.ctx, "SELECT updated_at FROM workspace_storage_usage WHERE workspace_uuid = $1", fx.wsUUID,
		).Scan(&updatedAt); err != nil {
			t.Fatalf("query workspace_storage_usage.updated_at: %v", err)
		}
		return updatedAt
	}
	updatedBefore := readUpdatedAt()
	time.Sleep(15 * time.Millisecond)

	lockHeld, releaseLock := make(chan struct{}), make(chan struct{})
	lockErrCh := make(chan error, 1)
	go func() {
		lockErrCh <- fx.mapperDB.Transaction(fx.ctx, func(tx yourbatis.Executor) error {
			if _, err := NewWorkspaceStorageUsageMapper(tx).GetWorkspaceStorageUsageForUpdate(fx.ctx, fx.wsUUID); err != nil {
				return err
			}
			close(lockHeld)
			select {
			case <-releaseLock:
				return nil
			case <-time.After(7 * time.Second):
				return errors.New("storage lock holder timed out")
			}
		})
	}()
	select {
	case <-lockHeld:
	case err := <-lockErrCh:
		t.Fatalf("lock holder exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for storage row lock")
	}

	var mu sync.Mutex
	var statements []string
	countedDB := fx.countedDB(func(id string) {
		mu.Lock()
		statements = append(statements, id)
		mu.Unlock()
	})

	for _, tc := range []struct {
		name, path, key string
		size            int64
	}{
		{"zero_byte_create", "/outputs/empty.txt", "zero-empty", 0},
		{"same_size_overwrite", "/outputs/same.txt", "zero-same-2", 50},
	} {
		mu.Lock()
		statements = nil
		mu.Unlock()
		done := make(chan error, 1)
		go func() {
			_, err := countedDB.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
				WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, Path: tc.path,
				Blob: testFilestoreBlob(tc.key, tc.size, tc.key), OverwriteExisting: true,
				WorkspaceStorageLimitBytes: 1024, Now: time.Now().UTC(),
			})
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				close(releaseLock)
				<-lockErrCh
				t.Fatalf("%s PutFilestoreFile error: %v", tc.name, err)
			}
		case <-time.After(3 * time.Second):
			close(releaseLock)
			<-lockErrCh
			t.Fatalf("%s blocked on workspace_storage_usage row lock", tc.name)
		}
		mu.Lock()
		recorded := append([]string(nil), statements...)
		mu.Unlock()
		for _, stmtID := range recorded {
			if stmtID == "WorkspaceStorageUsageMapper.ApplyWorkspaceStorageDelta" ||
				stmtID == "WorkspaceStorageUsageMapper.UpdateWorkspaceStorageUsage" {
				close(releaseLock)
				<-lockErrCh
				t.Fatalf("%s unexpectedly executed %s: %v", tc.name, stmtID, recorded)
			}
		}
	}

	if updatedAfterZero := readUpdatedAt(); !updatedAfterZero.Equal(updatedBefore) {
		close(releaseLock)
		<-lockErrCh
		t.Fatalf("workspace_storage_usage.updated_at changed on 0-delta writes: before=%v after=%v", updatedBefore, updatedAfterZero)
	}

	growErrCh := make(chan error, 1)
	go func() {
		_, err := fx.putFile(fs.UUID, "/outputs/grow.txt", testFilestoreBlob("zero-grow", 20, "grow"), 1024, "")
		growErrCh <- err
	}()
	waitErr := fx.waitForBlockedQuery("workspace_storage_usage")
	close(releaseLock)
	lockErr, growErr := <-lockErrCh, <-growErrCh
	if waitErr != nil || lockErr != nil || growErr != nil {
		t.Fatalf("positive-delta lock check: wait=%v lock=%v grow=%v", waitErr, lockErr, growErr)
	}
	if got, err := fx.store.GetWorkspaceStorageBytes(fx.ctx, fx.wsUUID); err != nil || got != 70 {
		t.Fatalf("usage after positive-delta write = (%d, %v), want (70, nil)", got, err)
	}
	if _, err := fx.putFile(fs.UUID, "/outputs/grow.txt", testFilestoreBlob("zero-over-limit", 100, "over-limit"), 100, ""); !errors.Is(err, ErrStorageLimitExceeded) {
		t.Fatalf("over-limit positive-delta error = %v, want ErrStorageLimitExceeded", err)
	}
	if got, err := fx.store.GetWorkspaceStorageBytes(fx.ctx, fx.wsUUID); err != nil || got != 70 {
		t.Fatalf("usage after rejected write = (%d, %v), want (70, nil)", got, err)
	}
	if _, err := fx.putFile(fs.UUID, "/outputs/same.txt", testFilestoreBlob("zero-shrink", 20, "shrink"), 100, ""); err != nil {
		t.Fatalf("negative-delta overwrite error: %v", err)
	}
	if got, err := fx.store.GetWorkspaceStorageBytes(fx.ctx, fx.wsUUID); err != nil || got != 40 {
		t.Fatalf("usage after negative-delta overwrite = (%d, %v), want (40, nil)", got, err)
	}
}

func TestPutFilestoreFileOrphanGuardCancelAndFailureSafetyPostgres(t *testing.T) {
	fx := newFilestoreHotpathFixture(t)
	_, _, fs := fx.provisionSessionFilesystem(t, "orphanguard")

	t.Run("cancels_versionless_guard_when_blob_has_version_id", func(t *testing.T) {
		blob := testFilestoreBlob("guard-ok", 16, "guard-ok")
		job := fx.enqueueGuard(t, fs.UUID, "guard-ok", blob.S3Bucket, blob.S3Key, time.Now().Add(time.Hour))
		if _, err := fx.putFile(fs.UUID, "/outputs/guard-ok.txt", blob, 1024, job.ExternalID); err != nil {
			t.Fatalf("PutFilestoreFile: %v", err)
		}
		if status := fx.jobStatus(t, job.UUID); status != "canceled" {
			t.Fatalf("orphan guard status = %q, want canceled", status)
		}
	})

	t.Run("rejects_mismatched_key_or_leased_guard", func(t *testing.T) {
		blob := testFilestoreBlob("guard-mismatch", 16, "guard-mismatch")
		otherJob := fx.enqueueGuard(t, fs.UUID, "other-key", blob.S3Bucket, "different-key", time.Now().Add(time.Hour))
		if _, err := fx.putFile(fs.UUID, "/outputs/guard-mismatch.txt", blob, 1024, otherJob.ExternalID); !errors.Is(err, ErrFilestoreCleanupJobNotCancelable) || !IsFilestoreMutationRolledBack(err) {
			t.Fatalf("mismatched guard error = %v, want rolled-back ErrFilestoreCleanupJobNotCancelable", err)
		}

		leasedBlob := testFilestoreBlob("guard-leased", 16, "guard-leased")
		leasedJob := fx.enqueueGuard(t, fs.UUID, "leased-key", leasedBlob.S3Bucket, leasedBlob.S3Key, time.Now().Add(-time.Minute))
		if leased, err := fx.store.LeaseFilestoreObjectCleanupJobs(fx.ctx, "test-worker", 10, 10); err != nil || len(leased) == 0 {
			t.Fatalf("LeaseFilestoreObjectCleanupJobs = (%+v, %v)", leased, err)
		}
		if _, err := fx.putFile(fs.UUID, "/outputs/guard-leased.txt", leasedBlob, 1024, leasedJob.ExternalID); !errors.Is(err, ErrFilestoreCleanupJobNotCancelable) {
			t.Fatalf("leased guard error = %v, want ErrFilestoreCleanupJobNotCancelable", err)
		}
	})

	t.Run("failed_put_leaves_pending_versionless_guard_for_all_versions_cleanup", func(t *testing.T) {
		blob := testFilestoreBlob("guard-failed", 2000, "guard-failed")
		job := fx.enqueueGuard(t, fs.UUID, "guard-failed", blob.S3Bucket, blob.S3Key, time.Now().Add(time.Hour))
		if _, err := fx.putFile(fs.UUID, "/outputs/guard-failed.txt", blob, 100, job.ExternalID); !errors.Is(err, ErrStorageLimitExceeded) {
			t.Fatalf("failed put error = %v, want ErrStorageLimitExceeded", err)
		}
		execMapperFixtureSQL(t, fx.ctx, fx.mapperDB, "UPDATE jobs SET run_after = now() - interval '1 second' WHERE uuid = $1", job.UUID)
		leased, err := fx.store.LeaseFilestoreObjectCleanupJobs(fx.ctx, "orphan-worker", 10, 10)
		if err != nil {
			t.Fatalf("LeaseFilestoreObjectCleanupJobs: %v", err)
		}
		var found bool
		for _, candidate := range leased {
			if candidate.UUID == job.UUID {
				found = true
				if candidate.Key != blob.S3Key || candidate.Bucket != blob.S3Bucket || candidate.VersionID != "" {
					t.Fatalf("leased orphan guard = %+v, want key=%q bucket=%q empty version_id", candidate, blob.S3Key, blob.S3Bucket)
				}
			}
		}
		if !found {
			t.Fatalf("orphan guard job %s was not leased after failed PutFilestoreFile", job.UUID)
		}
	})

	t.Run("rejects_retry_guard_after_partial_cleanup", func(t *testing.T) {
		blob := testFilestoreBlob("guard-retry", 16, "guard-retry")
		job := fx.enqueueGuard(t, fs.UUID, "guard-retry", blob.S3Bucket, blob.S3Key, time.Now().Add(-time.Minute))
		if leased, err := fx.store.LeaseFilestoreObjectCleanupJobs(fx.ctx, "partial-worker", 10, 10); err != nil || len(leased) == 0 {
			t.Fatalf("LeaseFilestoreObjectCleanupJobs = (%+v, %v)", leased, err)
		}
		if err := fx.store.FailLeasedFilestoreObjectCleanupJob(fx.ctx, job.UUID, "partial-worker", "403 deleting old version", time.Minute, 10); err != nil {
			t.Fatalf("FailLeasedFilestoreObjectCleanupJob: %v", err)
		}
		if _, err := fx.putFile(fs.UUID, "/outputs/guard-retry.txt", blob, 1024, job.ExternalID); !errors.Is(err, ErrFilestoreCleanupJobNotCancelable) || !IsFilestoreMutationRolledBack(err) {
			t.Fatalf("retry guard error = %v, want rolled-back ErrFilestoreCleanupJobNotCancelable", err)
		}
		if _, err := fx.store.GetSessionResourceFileForFilesystem(fx.ctx, fs, "/outputs/guard-retry.txt"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("resource after rejected retry guard = %v, want ErrNotFound", err)
		}
		if status := fx.jobStatus(t, job.UUID); status != "retry" {
			t.Fatalf("retry guard status = %q, want retry", status)
		}
	})

	t.Run("rejects_expired_lease_guard_after_worker_crash", func(t *testing.T) {
		blob := testFilestoreBlob("guard-expired-lease", 16, "guard-expired-lease")
		job := fx.enqueueGuard(t, fs.UUID, "guard-expired-lease", blob.S3Bucket, blob.S3Key, time.Now().Add(-time.Minute))
		if leased, err := fx.store.LeaseFilestoreObjectCleanupJobs(fx.ctx, "crashed-worker", 10, 10); err != nil || len(leased) == 0 {
			t.Fatalf("LeaseFilestoreObjectCleanupJobs = (%+v, %v)", leased, err)
		}
		execMapperFixtureSQL(t, fx.ctx, fx.mapperDB, "UPDATE jobs SET locked_until = now() - interval '1 minute' WHERE uuid = $1", job.UUID)
		if _, err := fx.putFile(fs.UUID, "/outputs/guard-expired-lease.txt", blob, 1024, job.ExternalID); !errors.Is(err, ErrFilestoreCleanupJobNotCancelable) {
			t.Fatalf("expired-lease guard error = %v, want ErrFilestoreCleanupJobNotCancelable", err)
		}
		if _, err := fx.store.GetSessionResourceFileForFilesystem(fx.ctx, fs, "/outputs/guard-expired-lease.txt"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("resource after rejected expired-lease guard = %v, want ErrNotFound", err)
		}
	})
}

func TestPutFilestoreFileMeasuredSQLCountsPostgres(t *testing.T) {
	fx := newFilestoreHotpathFixture(t)
	_, _, fs := fx.provisionSessionFilesystem(t, "sqlcount")
	var statements []string
	countedDB := fx.countedDB(func(id string) { statements = append(statements, id) })

	for _, step := range []struct {
		name, path, key   string
		size              int64
		wantTotal, wantTx int
		wantNoDelta       bool
		wantErr           error
	}{
		{"first_write_usage_row_absent", "/outputs/a", "k0", 1, 12, 10, false, nil},
		{"steady_new_file", "/outputs/b", "k1", 2, 9, 7, false, nil},
		{"steady_new_zero_byte_file", "/outputs/empty", "k_zero", 0, 8, 6, true, nil},
		{"steady_overwrite_same_size", "/outputs/b", "k_same", 2, 10, 8, true, nil},
		{"steady_overwrite_replace", "/outputs/b", "k2", 3, 11, 9, false, nil},
		{"over_quota_replacement", "/outputs/b", "k3", 4, 13, 11, false, ErrStorageLimitExceeded},
	} {
		statements = nil
		if _, err := countedDB.ResolveFilestoreTokenScope(fx.ctx, fx.orgUUID, fx.userUUID, fx.wsUUID, fx.wsExtID, fx.wsExtID, fs.ExternalID, ""); err != nil {
			t.Fatalf("%s ResolveFilestoreTokenScope: %v", step.name, err)
		}
		blob := testFilestoreBlob(step.key, step.size, step.key)
		job, err := countedDB.EnqueueFilestoreObjectCleanupJob(fx.ctx, EnqueueFilestoreObjectCleanupJobInput{
			WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, EntryExternalID: "guard",
			Bucket: blob.S3Bucket, Key: blob.S3Key, Reason: "orphan_guard", RunAfter: time.Now().Add(time.Hour),
		})
		if err != nil {
			t.Fatalf("%s EnqueueFilestoreObjectCleanupJob: %v", step.name, err)
		}
		preTxCount := len(statements)
		_, putErr := countedDB.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
			WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, Path: step.path,
			Blob: blob, OverwriteExisting: true, OrphanCleanupJobExternalID: job.ExternalID,
			WorkspaceStorageLimitBytes: 4, Now: time.Now().UTC(),
		})
		if !errors.Is(putErr, step.wantErr) {
			t.Fatalf("%s PutFilestoreFile err = %v, want %v", step.name, putErr, step.wantErr)
		}
		totalCount, txCount := len(statements), len(statements)-preTxCount
		t.Logf("%s: total=%d tx=%d statements=%v", step.name, totalCount, txCount, statements)
		if totalCount != step.wantTotal || txCount != step.wantTx {
			t.Fatalf("%s SQL counts = (total %d, tx %d), want (%d, %d): %v", step.name, totalCount, txCount, step.wantTotal, step.wantTx, statements)
		}
		if step.wantNoDelta {
			for _, stmtID := range statements {
				if stmtID == "WorkspaceStorageUsageMapper.ApplyWorkspaceStorageDelta" {
					t.Fatalf("%s unexpectedly called ApplyWorkspaceStorageDelta: %v", step.name, statements)
				}
			}
		}
	}
}
