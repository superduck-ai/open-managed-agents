//go:build integration

package db

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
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
