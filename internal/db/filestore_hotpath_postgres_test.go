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
		ctx:        ctx,
		mapperDB:   mapperDB,
		store:      store,
		orgUUID:    orgUUID,
		wsUUID:     wsUUID,
		wsExtID:    wsExtID,
		userUUID:   userUUID,
		apiKeyUUID: apiKeyUUID,
	}
}

func (f filestoreHotpathFixture) provisionSessionFilesystem(t *testing.T, tag string) (string, string, FilestoreFilesystem) {
	t.Helper()
	sessionUUID := uuid.NewV4().String()
	sessionExtID := "sesn_hot_" + tag + "_" + uuid.NewV4().String()[:8]
	envUUID := uuid.NewV4().String()
	agentUUID := uuid.NewV4().String()
	execMapperFixtureSQL(t, f.ctx, f.mapperDB, `
		INSERT INTO sessions (
			uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid,
			environment_uuid, environment_external_id, agent_uuid, agent_external_id,
			agent_version, agent_snapshot, status
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 1, '{}'::jsonb, 'running')`,
		sessionUUID, sessionExtID, f.orgUUID, f.wsUUID, f.apiKeyUUID,
		envUUID, "env_hot_"+tag, agentUUID, "agent_hot_"+tag)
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
			_, err := fx.store.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
				WorkspaceUUID:              fx.wsUUID,
				FilesystemUUID:             filesystems[idx].UUID,
				Path:                       "/outputs/concurrent.md",
				Blob:                       testFilestoreBlob(fmt.Sprintf("blob-conc-%d", idx), fileSize, "content"),
				OverwriteExisting:          true,
				WorkspaceStorageLimitBytes: quotaLimit,
				Now:                        time.Now().UTC(),
			})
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
	usageBytes, err := fx.store.GetWorkspaceStorageBytes(fx.ctx, fx.wsUUID)
	if err != nil {
		t.Fatalf("GetWorkspaceStorageBytes: %v", err)
	}
	if usageBytes != 200 {
		t.Fatalf("workspace storage bytes = %d, want 200", usageBytes)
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

	smaller, err := fx.store.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
		WorkspaceUUID:              fx.wsUUID,
		FilesystemUUID:             winnerFS.UUID,
		Path:                       "/outputs/concurrent.md",
		Blob:                       testFilestoreBlob("blob-smaller", 40, "small"),
		OverwriteExisting:          true,
		WorkspaceStorageLimitBytes: quotaLimit,
		Now:                        time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("overwrite smaller: %v", err)
	}
	if smaller.Node.SizeBytes == nil || *smaller.Node.SizeBytes != 40 {
		t.Fatalf("overwritten size = %v, want 40", smaller.Node.SizeBytes)
	}
	if got, err := fx.store.GetWorkspaceStorageBytes(fx.ctx, fx.wsUUID); err != nil || got != 140 {
		t.Fatalf("usage after smaller overwrite = (%d, %v), want (140, nil)", got, err)
	}

	if _, err := fx.store.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
		WorkspaceUUID:              fx.wsUUID,
		FilesystemUUID:             winnerFS.UUID,
		Path:                       "/outputs/concurrent.md",
		Blob:                       testFilestoreBlob("blob-too-big", 200, "too-big"),
		OverwriteExisting:          true,
		WorkspaceStorageLimitBytes: quotaLimit,
		Now:                        time.Now().UTC(),
	}); !errors.Is(err, ErrStorageLimitExceeded) {
		t.Fatalf("oversized overwrite error = %v, want ErrStorageLimitExceeded", err)
	}
	if got, err := fx.store.GetWorkspaceStorageBytes(fx.ctx, fx.wsUUID); err != nil || got != 140 {
		t.Fatalf("usage after rejected overwrite = (%d, %v), want (140, nil)", got, err)
	}

	if _, err := fx.store.RemoveFilestoreFile(fx.ctx, RemoveSessionResourceFileInput{
		WorkspaceUUID:  fx.wsUUID,
		FilesystemUUID: winnerFS.UUID,
		Path:           "/outputs/concurrent.md",
		Now:            time.Now().UTC(),
	}); err != nil {
		t.Fatalf("RemoveFilestoreFile: %v", err)
	}
	if got, err := fx.store.GetWorkspaceStorageBytes(fx.ctx, fx.wsUUID); err != nil || got != 100 {
		t.Fatalf("usage after delete = (%d, %v), want (100, nil)", got, err)
	}

	const largeLimit = int64(500) << 30
	if _, err := fx.store.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
		WorkspaceUUID:              fx.wsUUID,
		FilesystemUUID:             winnerFS.UUID,
		Path:                       "/outputs/large-limit.md",
		Blob:                       testFilestoreBlob("blob-large-limit", 25, "large-limit-content"),
		OverwriteExisting:          true,
		WorkspaceStorageLimitBytes: largeLimit,
		Now:                        time.Now().UTC(),
	}); err != nil {
		t.Fatalf("PutFilestoreFile with >int32 limit: %v", err)
	}
	if got, err := fx.store.GetWorkspaceStorageBytes(fx.ctx, fx.wsUUID); err != nil || got != 125 {
		t.Fatalf("usage after >int32 limit write = (%d, %v), want (125, nil)", got, err)
	}
}

func TestPutFilestoreFileParentValidationPostgres(t *testing.T) {
	fx := newFilestoreHotpathFixture(t)
	_, _, fs := fx.provisionSessionFilesystem(t, "parent")

	if _, err := fx.store.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
		WorkspaceUUID:  fx.wsUUID,
		FilesystemUUID: fs.UUID,
		Path:           "/outputs/missing/report.md",
		Blob:           testFilestoreBlob("blob-missing-parent", 12, "hello"),
		Now:            time.Now().UTC(),
	}); !errors.Is(err, ErrFilestoreParentMissing) {
		t.Fatalf("missing nested parent error = %v, want ErrFilestoreParentMissing", err)
	}

	if _, err := fx.store.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
		WorkspaceUUID:  fx.wsUUID,
		FilesystemUUID: fs.UUID,
		Path:           "/outputs/file.md",
		Blob:           testFilestoreBlob("blob-file-parent", 12, "hello"),
		Now:            time.Now().UTC(),
	}); err != nil {
		t.Fatalf("create base file: %v", err)
	}

	if _, err := fx.store.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
		WorkspaceUUID:  fx.wsUUID,
		FilesystemUUID: fs.UUID,
		Path:           "/outputs/file.md/child.md",
		Blob:           testFilestoreBlob("blob-not-dir", 12, "hello"),
		Now:            time.Now().UTC(),
	}); !errors.Is(err, ErrFilestoreNotDirectory) {
		t.Fatalf("file-as-parent error = %v, want ErrFilestoreNotDirectory", err)
	}
}

func TestMoveFilestoreFileSyncsOwnedFilenameAndProtectsReferencedPostgres(t *testing.T) {
	fx := newFilestoreHotpathFixture(t)
	sessionUUID, sessionExtID, fs := fx.provisionSessionFilesystem(t, "move")

	created, err := fx.store.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
		WorkspaceUUID:  fx.wsUUID,
		FilesystemUUID: fs.UUID,
		Path:           "/outputs/draft.md",
		Blob:           testFilestoreBlob("blob-draft", 50, "draft"),
		Now:            time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("create draft.md: %v", err)
	}
	moved, err := fx.store.MoveFilestoreFile(fx.ctx, MoveFilestoreFileInput{
		WorkspaceUUID:   fx.wsUUID,
		FilesystemUUID:  fs.UUID,
		SourcePath:      "/outputs/draft.md",
		DestinationPath: "/outputs/final.md",
		Now:             time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("MoveFilestoreFile owned: %v", err)
	}
	if moved.Node.Path != "/outputs/final.md" || moved.Node.UUID != created.Node.UUID {
		t.Fatalf("moved node = %+v, want path=/outputs/final.md uuid=%s", moved.Node, created.Node.UUID)
	}

	files, err := fx.store.ListFiles(fx.ctx, fx.wsUUID, sessionExtID)
	if err != nil {
		t.Fatalf("ListFiles(session): %v", err)
	}
	if len(files) != 1 || files[0].Filename != "final.md" {
		t.Fatalf("session files after move = %+v, want single file with filename final.md", files)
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
		WorkspaceUUID:   fx.wsUUID,
		FilesystemUUID:  fs.UUID,
		SourcePath:      "/uploads/uploaded.txt",
		DestinationPath: "/uploads/renamed.txt",
		Now:             time.Now().UTC(),
	}); !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("MoveFilestoreFile referenced error = %v, want ErrPreconditionFailed", err)
	}
	refRecord, err := fx.store.GetFileByUUID(fx.ctx, fx.wsUUID, refFileUUID)
	if err != nil {
		t.Fatalf("GetFileByUUID referenced: %v", err)
	}
	if refRecord.Filename != "uploaded.txt" {
		t.Fatalf("referenced filename = %q, want uploaded.txt", refRecord.Filename)
	}
}

func TestResolveFilestoreTokenScopeReturnsMetadataAndRejectsArchivedWorkspacePostgres(t *testing.T) {
	fx := newFilestoreHotpathFixture(t)
	sessionUUID, _, fs := fx.provisionSessionFilesystem(t, "scope")

	scope, err := fx.store.ResolveFilestoreTokenScope(
		fx.ctx,
		fx.orgUUID,
		fx.userUUID,
		fx.wsUUID,
		fx.wsExtID,
		fx.wsExtID,
		fs.ExternalID,
		"",
	)
	if err != nil {
		t.Fatalf("ResolveFilestoreTokenScope active: %v", err)
	}
	if scope.SessionUUID != sessionUUID || scope.FilesystemUUID != fs.UUID {
		t.Fatalf("token scope = %+v, want session=%s fs=%s", scope, sessionUUID, fs.UUID)
	}
	if scope.CreatedByAPIKeyUUID == nil || *scope.CreatedByAPIKeyUUID != fx.apiKeyUUID {
		t.Fatalf("token scope CreatedByAPIKeyUUID = %v, want %s", scope.CreatedByAPIKeyUUID, fx.apiKeyUUID)
	}

	execMapperFixtureSQL(t, fx.ctx, fx.mapperDB, `UPDATE workspaces SET archived_at = now() WHERE uuid = $1`, fx.wsUUID)
	if _, err := fx.store.ResolveFilestoreTokenScope(
		fx.ctx,
		fx.orgUUID,
		fx.userUUID,
		fx.wsUUID,
		fx.wsExtID,
		fx.wsExtID,
		fs.ExternalID,
		"",
	); !errors.Is(err, ErrNotFound) {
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
	found := false
	for rows.Next() {
		var query string
		if scanErr := rows.Scan(&query); scanErr != nil {
			return false, scanErr
		}
		if strings.Contains(strings.ToLower(query), pattern) {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return found, nil
}

func (f filestoreHotpathFixture) waitForBlockedQuery(pattern string) error {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		found, err := f.hasBlockedQuery(pattern)
		if err != nil {
			return err
		}
		if found {
			return nil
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
				if _, err := fx.store.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
					WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, Path: item.path,
					Blob: testFilestoreBlob(item.key, item.size, item.key), OverwriteExisting: true, Now: time.Now().UTC(),
				}); err != nil {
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
					_, mutErr = fx.store.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
						WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, Path: pathB,
						Blob: testFilestoreBlob("objC", 30, "objC"), OverwriteExisting: true, Now: time.Now().UTC(),
					})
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
			if bindErr != nil {
				t.Fatalf("bind error = %v, want nil", bindErr)
			}
			if !errors.Is(mutErr, ErrFileInUse) {
				t.Fatalf("mutation error = %v, want ErrFileInUse", mutErr)
			}
			jobs, err := fx.store.LeaseFilestoreObjectCleanupJobs(fx.ctx, "regression", 10, 10)
			if err != nil {
				t.Fatalf("LeaseFilestoreObjectCleanupJobs: %v", err)
			}
			if len(jobs) != 0 {
				t.Fatalf("leased cleanup jobs = %+v, want 0", jobs)
			}
		})
	}

	t.Run("writer_first_remove_rejects_bind", func(t *testing.T) {
		fx := newFilestoreHotpathFixture(t)
		_, sessionExtID, fs := fx.provisionSessionFilesystem(t, "wfirst_rm")
		if _, err := fx.store.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
			WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, Path: "/outputs/b",
			Blob: testFilestoreBlob("objB", 20, "objB"), OverwriteExisting: true, Now: time.Now().UTC(),
		}); err != nil {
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
				close(ready)
				<-release
				return FilestoreMutationResult{Node: entry}, nil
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
			t.Fatalf("remove mutation error = %v", mutErr)
		}
		if !errors.Is(bindErr, ErrFileReferenceNotFound) {
			t.Fatalf("bind error = %v, want ErrFileReferenceNotFound", bindErr)
		}
	})

	t.Run("writer_first_overwrite_exposes_replacement_to_bind", func(t *testing.T) {
		fx := newFilestoreHotpathFixture(t)
		_, sessionExtID, fs := fx.provisionSessionFilesystem(t, "wfirst_ow")
		if _, err := fx.store.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
			WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, Path: "/outputs/b",
			Blob: testFilestoreBlob("objB", 20, "objB"), OverwriteExisting: true, Now: time.Now().UTC(),
		}); err != nil {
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
				res, err := putFilestoreFileTx(fx.ctx, tx, filesystem, putFilestoreFileTxInput{
					WorkspaceUUID: fx.wsUUID, Path: "/outputs/b",
					Blob: testFilestoreBlob("objC", 30, "objC"), OverwriteExisting: true, Now: time.Now().UTC(),
				})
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
		if mutErr != nil || bindErr != nil {
			t.Fatalf("writer-first overwrite mut=%v bind=%v", mutErr, bindErr)
		}
		mounted, err := fx.store.ListFiles(fx.ctx, fx.wsUUID, input.Session.ExternalID)
		if err != nil || len(mounted) != 1 || mounted[0].S3Key != "objC" {
			t.Fatalf("mounted files = %+v (err=%v), want single file referencing replacement objC", mounted, err)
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
		select {
		case <-in1:
		case <-time.After(3 * time.Second):
			t.Fatal("session 1 did not acquire shared workspace lock")
		}
		select {
		case <-in2:
		case <-time.After(3 * time.Second):
			close(release)
			t.Fatal("session 2 was blocked by session 1 under shared workspace lock")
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
	if _, err := fx.store.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
		WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, Path: "/outputs/b",
		Blob: testFilestoreBlob("objB", 20, "objB"), OverwriteExisting: true, Now: time.Now().UTC(),
	}); err != nil {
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
	if _, err := fx.store.GetSessionResourceFileForFilesystem(fx.ctx, fs, "/outputs/b"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetSessionResourceFileForFilesystem(/outputs/b) after delete = %v, want ErrNotFound", err)
	}
	if _, err := fx.store.GetSessionResourceFileForFilesystem(fx.ctx, fs, "/"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetSessionResourceFileForFilesystem(/) after delete = %v, want ErrNotFound", err)
	}
}

func TestPutFilestoreFileZeroDeltaSkipsWorkspaceStorageLockPostgres(t *testing.T) {
	fx := newFilestoreHotpathFixture(t)
	_, _, fs := fx.provisionSessionFilesystem(t, "zerodelta")

	if _, err := fx.store.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
		WorkspaceUUID:              fx.wsUUID,
		FilesystemUUID:             fs.UUID,
		Path:                       "/outputs/same.txt",
		Blob:                       testFilestoreBlob("zero-seed", 50, "seed"),
		OverwriteExisting:          true,
		WorkspaceStorageLimitBytes: 1024,
		Now:                        time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed same.txt: %v", err)
	}

	readUpdatedAt := func() time.Time {
		t.Helper()
		var updatedAt time.Time
		if err := fx.mapperDB.SQLDB().QueryRowContext(
			fx.ctx,
			"SELECT updated_at FROM workspace_storage_usage WHERE workspace_uuid = $1",
			fx.wsUUID,
		).Scan(&updatedAt); err != nil {
			t.Fatalf("query workspace_storage_usage.updated_at: %v", err)
		}
		return updatedAt
	}
	updatedBefore := readUpdatedAt()
	time.Sleep(15 * time.Millisecond)

	lockHeld := make(chan struct{})
	releaseLock := make(chan struct{})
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
	countedDB := &DB{
		mapperDB: yourbatis.NewDB(
			fx.mapperDB.SQLDB(),
			yourbatis.DialectPostgres,
			yourbatis.WithLogger(yourbatis.LoggerFunc(func(_ context.Context, event yourbatis.Event) {
				mu.Lock()
				statements = append(statements, event.Statement.ID)
				mu.Unlock()
			})),
		),
	}

	zeroCases := []struct {
		name string
		path string
		key  string
		size int64
	}{
		{name: "zero_byte_create", path: "/outputs/empty.txt", key: "zero-empty", size: 0},
		{name: "same_size_overwrite", path: "/outputs/same.txt", key: "zero-same-2", size: 50},
	}
	for _, tc := range zeroCases {
		mu.Lock()
		statements = nil
		mu.Unlock()
		done := make(chan error, 1)
		go func() {
			_, err := countedDB.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
				WorkspaceUUID:              fx.wsUUID,
				FilesystemUUID:             fs.UUID,
				Path:                       tc.path,
				Blob:                       testFilestoreBlob(tc.key, tc.size, tc.key),
				OverwriteExisting:          true,
				WorkspaceStorageLimitBytes: 1024,
				Now:                        time.Now().UTC(),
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
		_, err := fx.store.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
			WorkspaceUUID:              fx.wsUUID,
			FilesystemUUID:             fs.UUID,
			Path:                       "/outputs/grow.txt",
			Blob:                       testFilestoreBlob("zero-grow", 20, "grow"),
			OverwriteExisting:          true,
			WorkspaceStorageLimitBytes: 1024,
			Now:                        time.Now().UTC(),
		})
		growErrCh <- err
	}()

	waitErr := fx.waitForBlockedQuery("workspace_storage_usage")
	close(releaseLock)
	lockErr := <-lockErrCh
	growErr := <-growErrCh
	if waitErr != nil {
		t.Fatalf("positive-delta write did not wait on workspace_storage_usage row lock: %v (lock=%v grow=%v)", waitErr, lockErr, growErr)
	}
	if lockErr != nil || growErr != nil {
		t.Fatalf("lock release results: lockErr=%v growErr=%v", lockErr, growErr)
	}
	if got, err := fx.store.GetWorkspaceStorageBytes(fx.ctx, fx.wsUUID); err != nil || got != 70 {
		t.Fatalf("usage after positive-delta write = (%d, %v), want (70, nil)", got, err)
	}

	if _, err := fx.store.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
		WorkspaceUUID:              fx.wsUUID,
		FilesystemUUID:             fs.UUID,
		Path:                       "/outputs/grow.txt",
		Blob:                       testFilestoreBlob("zero-over-limit", 100, "over-limit"),
		OverwriteExisting:          true,
		WorkspaceStorageLimitBytes: 100,
		Now:                        time.Now().UTC(),
	}); !errors.Is(err, ErrStorageLimitExceeded) {
		t.Fatalf("over-limit positive-delta error = %v, want ErrStorageLimitExceeded", err)
	}
	if got, err := fx.store.GetWorkspaceStorageBytes(fx.ctx, fx.wsUUID); err != nil || got != 70 {
		t.Fatalf("usage after rejected write = (%d, %v), want (70, nil)", got, err)
	}

	if _, err := fx.store.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
		WorkspaceUUID:              fx.wsUUID,
		FilesystemUUID:             fs.UUID,
		Path:                       "/outputs/same.txt",
		Blob:                       testFilestoreBlob("zero-shrink", 20, "shrink"),
		OverwriteExisting:          true,
		WorkspaceStorageLimitBytes: 100,
		Now:                        time.Now().UTC(),
	}); err != nil {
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
		job, err := fx.store.EnqueueFilestoreObjectCleanupJob(fx.ctx, EnqueueFilestoreObjectCleanupJobInput{
			WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, EntryExternalID: "guard-ok",
			Bucket: blob.S3Bucket, Key: blob.S3Key, Reason: "orphan_guard", RunAfter: time.Now().Add(time.Hour),
		})
		if err != nil {
			t.Fatalf("EnqueueFilestoreObjectCleanupJob: %v", err)
		}
		if _, err := fx.store.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
			WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, Path: "/outputs/guard-ok.txt",
			Blob: blob, OverwriteExisting: true, OrphanCleanupJobExternalID: job.ExternalID,
			WorkspaceStorageLimitBytes: 1024, Now: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("PutFilestoreFile: %v", err)
		}
		var status string
		if err := fx.mapperDB.SQLDB().QueryRowContext(
			fx.ctx, "SELECT status FROM jobs WHERE uuid = $1", job.UUID,
		).Scan(&status); err != nil {
			t.Fatalf("query job status: %v", err)
		}
		if status != "canceled" {
			t.Fatalf("orphan guard status = %q, want canceled", status)
		}
	})

	t.Run("rejects_mismatched_key_or_leased_guard", func(t *testing.T) {
		blob := testFilestoreBlob("guard-mismatch", 16, "guard-mismatch")
		otherJob, err := fx.store.EnqueueFilestoreObjectCleanupJob(fx.ctx, EnqueueFilestoreObjectCleanupJobInput{
			WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, EntryExternalID: "other-key",
			Bucket: blob.S3Bucket, Key: "different-key", Reason: "orphan_guard", RunAfter: time.Now().Add(time.Hour),
		})
		if err != nil {
			t.Fatalf("EnqueueFilestoreObjectCleanupJob mismatch: %v", err)
		}
		if _, err := fx.store.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
			WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, Path: "/outputs/guard-mismatch.txt",
			Blob: blob, OverwriteExisting: true, OrphanCleanupJobExternalID: otherJob.ExternalID,
			WorkspaceStorageLimitBytes: 1024, Now: time.Now().UTC(),
		}); !errors.Is(err, ErrFilestoreCleanupJobNotCancelable) {
			t.Fatalf("mismatched guard error = %v, want ErrFilestoreCleanupJobNotCancelable", err)
		}

		leasedBlob := testFilestoreBlob("guard-leased", 16, "guard-leased")
		leasedJob, err := fx.store.EnqueueFilestoreObjectCleanupJob(fx.ctx, EnqueueFilestoreObjectCleanupJobInput{
			WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, EntryExternalID: "leased-key",
			Bucket: leasedBlob.S3Bucket, Key: leasedBlob.S3Key, Reason: "orphan_guard", RunAfter: time.Now().Add(-time.Minute),
		})
		if err != nil {
			t.Fatalf("EnqueueFilestoreObjectCleanupJob leased: %v", err)
		}
		leased, err := fx.store.LeaseFilestoreObjectCleanupJobs(fx.ctx, "test-worker", 10, 10)
		if err != nil || len(leased) == 0 {
			t.Fatalf("LeaseFilestoreObjectCleanupJobs = (%+v, %v)", leased, err)
		}
		if _, err := fx.store.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
			WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, Path: "/outputs/guard-leased.txt",
			Blob: leasedBlob, OverwriteExisting: true, OrphanCleanupJobExternalID: leasedJob.ExternalID,
			WorkspaceStorageLimitBytes: 1024, Now: time.Now().UTC(),
		}); !errors.Is(err, ErrFilestoreCleanupJobNotCancelable) {
			t.Fatalf("leased guard error = %v, want ErrFilestoreCleanupJobNotCancelable", err)
		}
	})

	t.Run("failed_put_leaves_pending_versionless_guard_for_all_versions_cleanup", func(t *testing.T) {
		blob := testFilestoreBlob("guard-failed", 2000, "guard-failed")
		job, err := fx.store.EnqueueFilestoreObjectCleanupJob(fx.ctx, EnqueueFilestoreObjectCleanupJobInput{
			WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, EntryExternalID: "guard-failed",
			Bucket: blob.S3Bucket, Key: blob.S3Key, Reason: "orphan_guard", RunAfter: time.Now().Add(time.Hour),
		})
		if err != nil {
			t.Fatalf("EnqueueFilestoreObjectCleanupJob failed: %v", err)
		}
		if _, err := fx.store.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
			WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, Path: "/outputs/guard-failed.txt",
			Blob: blob, OverwriteExisting: true, OrphanCleanupJobExternalID: job.ExternalID,
			WorkspaceStorageLimitBytes: 100, Now: time.Now().UTC(),
		}); !errors.Is(err, ErrStorageLimitExceeded) {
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
}

func TestPutFilestoreFileMeasuredSQLCountsPostgres(t *testing.T) {
	fx := newFilestoreHotpathFixture(t)
	_, _, fs := fx.provisionSessionFilesystem(t, "sqlcount")
	var statements []string
	countedDB := &DB{
		mapperDB: yourbatis.NewDB(
			fx.mapperDB.SQLDB(),
			yourbatis.DialectPostgres,
			yourbatis.WithLogger(yourbatis.LoggerFunc(func(_ context.Context, event yourbatis.Event) {
				statements = append(statements, event.Statement.ID)
			})),
		),
	}

	steps := []struct {
		name         string
		path         string
		key          string
		size         int64
		wantTotal    int
		wantTx       int
		wantWriteTxs int
		wantNoDelta  bool
		wantErr      error
	}{
		{name: "first_write_usage_row_absent", path: "/outputs/a", key: "k0", size: 1, wantTotal: 12, wantTx: 10, wantWriteTxs: 2},
		{name: "steady_new_file", path: "/outputs/b", key: "k1", size: 2, wantTotal: 9, wantTx: 7, wantWriteTxs: 2},
		{name: "steady_new_zero_byte_file", path: "/outputs/empty", key: "k_zero", size: 0, wantTotal: 8, wantTx: 6, wantWriteTxs: 2, wantNoDelta: true},
		{name: "steady_overwrite_same_size", path: "/outputs/b", key: "k_same", size: 2, wantTotal: 10, wantTx: 8, wantWriteTxs: 2, wantNoDelta: true},
		{name: "steady_overwrite_replace", path: "/outputs/b", key: "k2", size: 3, wantTotal: 11, wantTx: 9, wantWriteTxs: 2},
		{name: "over_quota_replacement", path: "/outputs/b", key: "k3", size: 4, wantTotal: 13, wantTx: 11, wantWriteTxs: 2, wantErr: ErrStorageLimitExceeded},
	}
	for _, step := range steps {
		statements = nil
		writeTxs := 0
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
		writeTxs++
		preTxCount := len(statements)
		_, putErr := countedDB.PutFilestoreFile(fx.ctx, PutFilestoreFileInput{
			WorkspaceUUID: fx.wsUUID, FilesystemUUID: fs.UUID, Path: step.path,
			Blob: blob, OverwriteExisting: true, OrphanCleanupJobExternalID: job.ExternalID,
			WorkspaceStorageLimitBytes: 4, Now: time.Now().UTC(),
		})
		writeTxs++
		if !errors.Is(putErr, step.wantErr) {
			t.Fatalf("%s PutFilestoreFile err = %v, want %v", step.name, putErr, step.wantErr)
		}
		totalCount := len(statements)
		txCount := totalCount - preTxCount
		t.Logf("%s: total=%d tx=%d writeTxs=%d statements=%v", step.name, totalCount, txCount, writeTxs, statements)
		if totalCount != step.wantTotal || txCount != step.wantTx || writeTxs != step.wantWriteTxs {
			t.Fatalf("%s SQL/TX counts = (total %d, tx %d, writeTxs %d), want (%d, %d, %d): %v",
				step.name, totalCount, txCount, writeTxs, step.wantTotal, step.wantTx, step.wantWriteTxs, statements)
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
