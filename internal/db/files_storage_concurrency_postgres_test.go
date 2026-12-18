//go:build integration

package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/superduck-ai/yourbatis"
)

func newFilesStorageConcurrencyTestStore(t *testing.T, maxConns int32) (context.Context, *sql.DB, *DB) {
	t.Helper()
	databaseURL := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx := context.Background()
	adminPool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatalf("open administration database: %v", err)
	}
	schema := "files_concurrency_" + strings.ReplaceAll(time.Now().UTC().Format("20060102150405.000000000"), ".", "")
	if _, err := adminPool.Exec(ctx, "create schema "+schema); err != nil {
		adminPool.Close()
		t.Fatalf("create isolated schema: %v", err)
	}
	poolCfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		_, _ = adminPool.Exec(ctx, "drop schema "+schema+" cascade")
		adminPool.Close()
		t.Fatalf("parse database URL: %v", err)
	}
	poolCfg.ConnConfig.RuntimeParams["search_path"] = schema
	if maxConns > 0 {
		poolCfg.MaxConns = maxConns
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		_, _ = adminPool.Exec(ctx, "drop schema "+schema+" cascade")
		adminPool.Close()
		t.Fatalf("open isolated pool: %v", err)
	}
	standardDB := stdlib.OpenDBFromPool(pool)
	if _, err := newMigrationTestProvider(t, standardDB).Up(ctx); err != nil {
		_ = standardDB.Close()
		pool.Close()
		_, _ = adminPool.Exec(ctx, "drop schema "+schema+" cascade")
		adminPool.Close()
		t.Fatalf("migrate isolated schema: %v", err)
	}
	mapperDB := yourbatis.NewDB(standardDB, yourbatis.DialectPostgres)
	store := &DB{pool: pool, mapperDB: mapperDB}
	t.Cleanup(func() {
		store.Close()
		_, _ = adminPool.Exec(context.Background(), "drop schema "+schema+" cascade")
		adminPool.Close()
	})
	return ctx, standardDB, store
}

func makeTestFileRecord(workspaceUUID string, sizeBytes int64) FileRecord {
	fileUUID := uuid.NewV4().String()
	suffix := strings.ReplaceAll(fileUUID, "-", "")
	return FileRecord{
		UUID:                fileUUID,
		ExternalID:          "file_" + suffix,
		WorkspaceUUID:       workspaceUUID,
		Filename:            "payload.bin",
		MimeType:            "application/octet-stream",
		SizeBytes:           sizeBytes,
		SHA256:              strings.Repeat("a", 64),
		S3Bucket:            "files",
		S3Key:               "workspaces/" + workspaceUUID + "/files/" + fileUUID + "/payload.bin",
		Downloadable:        false,
		CreatedByAPIKeyUUID: uuid.NewV4().String(),
		CreatedAt:           time.Now().UTC(),
	}
}

func TestFilesStorageConcurrencyPostgres(t *testing.T) {
	t.Run("fresh workspace quota rejection and concurrent limit enforcement", func(t *testing.T) {
		ctx, database, store := newFilesStorageConcurrencyTestStore(t, 16)
		workspaceUUID := uuid.NewV4().String()

		over := makeTestFileRecord(workspaceUUID, 11)
		err := store.CreateFileIfWithinLimit(ctx, over, 10)
		if !errors.Is(err, ErrStorageLimitExceeded) {
			t.Fatalf("over-limit first write error = %v, want ErrStorageLimitExceeded", err)
		}
		var usageRows int
		if err := database.QueryRowContext(ctx, `SELECT count(*) FROM workspace_storage_usage WHERE workspace_uuid = $1`, workspaceUUID).Scan(&usageRows); err != nil {
			t.Fatal(err)
		}
		if usageRows != 0 {
			t.Fatalf("workspace_storage_usage rows = %d, want 0", usageRows)
		}

		const writers = 12
		const fileSize = int64(3)
		const limit = int64(10)
		start := make(chan struct{})
		errs := make(chan error, writers)
		for range writers {
			record := makeTestFileRecord(workspaceUUID, fileSize)
			go func() {
				<-start
				errs <- store.CreateFileIfWithinLimit(ctx, record, limit)
			}()
		}
		close(start)

		var succeeded, rejected int
		for range writers {
			err := <-errs
			switch {
			case err == nil:
				succeeded++
			case errors.Is(err, ErrStorageLimitExceeded):
				rejected++
			default:
				t.Fatalf("concurrent CreateFileIfWithinLimit error = %v", err)
			}
		}
		if succeeded != 3 || rejected != writers-3 {
			t.Fatalf("concurrent results = (%d succeeded, %d rejected), want (3, %d)", succeeded, rejected, writers-3)
		}
		used, err := store.WorkspaceStorageBytes(ctx, workspaceUUID)
		if err != nil || used != 9 {
			t.Fatalf("WorkspaceStorageBytes = (%d, %v), want (9, nil)", used, err)
		}
	})

	t.Run("duplicate external_id checks quota first and rolls back reserved bytes", func(t *testing.T) {
		ctx, _, store := newFilesStorageConcurrencyTestStore(t, 8)
		workspaceUUID := uuid.NewV4().String()
		initial := makeTestFileRecord(workspaceUUID, 4)
		if err := store.CreateFileIfWithinLimit(ctx, initial, 100); err != nil {
			t.Fatalf("create initial file: %v", err)
		}

		overQuotaDup := makeTestFileRecord(workspaceUUID, 7)
		overQuotaDup.ExternalID = initial.ExternalID
		if err := store.CreateFileIfWithinLimit(ctx, overQuotaDup, 10); !errors.Is(err, ErrStorageLimitExceeded) {
			t.Fatalf("over-quota duplicate error = %v, want ErrStorageLimitExceeded", err)
		}
		if used, err := store.WorkspaceStorageBytes(ctx, workspaceUUID); err != nil || used != 4 {
			t.Fatalf("usage after over-quota duplicate = (%d, %v), want (4, nil)", used, err)
		}

		withinQuotaDup := makeTestFileRecord(workspaceUUID, 7)
		withinQuotaDup.ExternalID = initial.ExternalID
		if err := store.CreateFileIfWithinLimit(ctx, withinQuotaDup, 100); err == nil {
			t.Fatal("duplicate external_id create error = nil, want unique violation")
		}
		if used, err := store.WorkspaceStorageBytes(ctx, workspaceUUID); err != nil || used != 4 {
			t.Fatalf("usage after rolled back duplicate = (%d, %v), want (4, nil)", used, err)
		}
	})

	t.Run("soft delete blocks concurrent mount FOR SHARE race and double delete", func(t *testing.T) {
		ctx, database, store := newFilesStorageConcurrencyTestStore(t, 8)
		seedClaimCodeSession(t, ctx, database, 1, "claim", "running")
		sessionUUID := "53000000-0000-0000-0001-000000000001"

		file := makeTestFileRecord(claimTestWorkspace, 17)
		if err := store.CreateFileIfWithinLimit(ctx, file, 100); err != nil {
			t.Fatalf("create file: %v", err)
		}

		shareAcquired := make(chan struct{})
		mountDone := make(chan error, 1)
		deleteDone := make(chan error, 1)

		go func() {
			mountDone <- store.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
				fileMapper := NewFileMapper(executor)
				if _, err := fileMapper.GetFileForShare(ctx, claimTestWorkspace, file.ExternalID); err != nil {
					return err
				}
				close(shareAcquired)
				time.Sleep(80 * time.Millisecond)
				now := time.Now().UTC()
				resourceUUID := uuid.NewV4().String()
				resourceExternalID := "sesrsc_" + strings.ReplaceAll(uuid.NewV4().String(), "-", "")
				resourceMapper := NewSessionResourceMapper(executor)
				if _, err := resourceMapper.Insert(ctx, sessionResourceWriteParams{
					UUID:              resourceUUID,
					ExternalID:        resourceExternalID,
					OrganizationUUID:  claimTestOrganization,
					WorkspaceUUID:     claimTestWorkspace,
					SessionExternalID: "sesn_claim_1",
					ResourceType:      SessionResourceTypeFile,
					MountPath:         nullableString("/mnt/session/uploads/ref.bin"),
					CreatedAt:         now,
				}); err != nil {
					return err
				}
				_, err := resourceMapper.BindSessionFileResource(ctx, sessionFileResourceBindingParams{
					SourceFileUUID: file.UUID,
					FileUUID:       uuid.NewV4().String(),
					FileExternalID: "file_" + strings.ReplaceAll(uuid.NewV4().String(), "-", ""),
					EntryPath:      "/uploads/ref.bin",
					ParentPath:     "/uploads",
					MountPath:      "/mnt/session/uploads/ref.bin",
					UpdatedAt:      now,
					ResourceUUID:   resourceUUID,
					WorkspaceUUID:  claimTestWorkspace,
					SessionUUID:    sessionUUID,
				})
				return err
			})
		}()

		<-shareAcquired
		go func() {
			_, err := store.SoftDeleteFile(ctx, claimTestWorkspace, file.ExternalID)
			deleteDone <- err
		}()

		if err := <-mountDone; err != nil {
			t.Fatalf("mount transaction error = %v", err)
		}
		if err := <-deleteDone; !errors.Is(err, ErrFileInUse) {
			t.Fatalf("concurrent SoftDeleteFile error = %v, want ErrFileInUse", err)
		}
		if _, err := store.GetFile(ctx, claimTestWorkspace, file.ExternalID); err != nil {
			t.Fatalf("file became invisible after ErrFileInUse: %v", err)
		}
		if used, err := store.WorkspaceStorageBytes(ctx, claimTestWorkspace); err != nil || used != 17 {
			t.Fatalf("usage after ErrFileInUse = (%d, %v), want (17, nil)", used, err)
		}

		unreferenced := makeTestFileRecord(claimTestWorkspace, 23)
		if err := store.CreateFileIfWithinLimit(ctx, unreferenced, 100); err != nil {
			t.Fatalf("create unreferenced file: %v", err)
		}
		start := make(chan struct{})
		type deleteOutcome struct {
			record FileRecord
			err    error
		}
		outcomes := make(chan deleteOutcome, 2)
		for range 2 {
			go func() {
				<-start
				rec, err := store.SoftDeleteFile(ctx, claimTestWorkspace, unreferenced.ExternalID)
				outcomes <- deleteOutcome{record: rec, err: err}
			}()
		}
		close(start)

		var deletedOK, notFound int
		for range 2 {
			out := <-outcomes
			switch {
			case out.err == nil:
				deletedOK++
				if out.record.S3Key != unreferenced.S3Key || out.record.SizeBytes != unreferenced.SizeBytes {
					t.Fatalf("SoftDeleteFile returned %+v, want key=%s size=%d", out.record, unreferenced.S3Key, unreferenced.SizeBytes)
				}
			case errors.Is(out.err, ErrNotFound):
				notFound++
			default:
				t.Fatalf("double delete unexpected error = %v", out.err)
			}
		}
		if deletedOK != 1 || notFound != 1 {
			t.Fatalf("double delete outcomes = (%d ok, %d not found), want (1, 1)", deletedOK, notFound)
		}
		if used, err := store.WorkspaceStorageBytes(ctx, claimTestWorkspace); err != nil || used != 17 {
			t.Fatalf("usage after double delete = (%d, %v), want (17, nil)", used, err)
		}
	})

	t.Run("reconcile stays consistent with concurrent file mutations", func(t *testing.T) {
		ctx, database, store := newFilesStorageConcurrencyTestStore(t, 16)
		workspaceUUID := uuid.NewV4().String()

		for range 5 {
			if err := store.CreateFileIfWithinLimit(ctx, makeTestFileRecord(workspaceUUID, 10), 10000); err != nil {
				t.Fatalf("seed file: %v", err)
			}
		}
		if _, err := database.ExecContext(ctx, `UPDATE workspace_storage_usage SET files_bytes = 1 WHERE workspace_uuid = $1`, workspaceUUID); err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		errs := make(chan error, 21)
		start := make(chan struct{})
		for range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				rec := makeTestFileRecord(workspaceUUID, 10)
				if err := store.CreateFileIfWithinLimit(ctx, rec, 10000); err != nil {
					errs <- err
					return
				}
				if _, err := store.SoftDeleteFile(ctx, workspaceUUID, rec.ExternalID); err != nil {
					errs <- err
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := store.ReconcileWorkspaceStorageUsage(ctx, workspaceUUID)
			errs <- err
		}()
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent reconcile error = %v", err)
			}
		}
		reconciled, err := store.ReconcileWorkspaceStorageUsage(ctx, workspaceUUID)
		if err != nil || reconciled != 50 {
			t.Fatalf("final ReconcileWorkspaceStorageUsage = (%d, %v), want (50, nil)", reconciled, err)
		}
		if used, err := store.WorkspaceStorageBytes(ctx, workspaceUUID); err != nil || used != 50 {
			t.Fatalf("final WorkspaceStorageBytes = (%d, %v), want (50, nil)", used, err)
		}
	})

	t.Run("high write concurrency does not starve reads on small pgxpool", func(t *testing.T) {
		ctx, _, store := newFilesStorageConcurrencyTestStore(t, 8)
		workspaceUUID := uuid.NewV4().String()

		readTarget := makeTestFileRecord(workspaceUUID, 64)
		if err := store.CreateFileIfWithinLimit(ctx, readTarget, 1024*1024); err != nil {
			t.Fatalf("seed read target: %v", err)
		}

		const writers = 32
		const iterations = 4
		var wg sync.WaitGroup
		var writeErrs atomic.Int64
		var readErrs atomic.Int64
		var maxReadLatency atomic.Int64
		stopReads := make(chan struct{})

		for i := range writers {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				for iter := range iterations {
					rec := makeTestFileRecord(workspaceUUID, 128)
					rec.Filename = fmt.Sprintf("w-%d-%d.bin", worker, iter)
					if err := store.CreateFileIfWithinLimit(ctx, rec, 1024*1024); err != nil {
						writeErrs.Add(1)
						return
					}
					if _, err := store.SoftDeleteFile(ctx, workspaceUUID, rec.ExternalID); err != nil {
						writeErrs.Add(1)
						return
					}
				}
			}(i)
		}

		var readersWG sync.WaitGroup
		for range 4 {
			readersWG.Add(1)
			go func() {
				defer readersWG.Done()
				for {
					select {
					case <-stopReads:
						return
					default:
					}
					readCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
					started := time.Now()
					_, err := store.GetFile(readCtx, workspaceUUID, readTarget.ExternalID)
					elapsed := time.Since(started)
					cancel()
					if err != nil {
						readErrs.Add(1)
					}
					for {
						prev := maxReadLatency.Load()
						if elapsed.Nanoseconds() <= prev || maxReadLatency.CompareAndSwap(prev, elapsed.Nanoseconds()) {
							break
						}
					}
					time.Sleep(2 * time.Millisecond)
				}
			}()
		}

		wg.Wait()
		close(stopReads)
		readersWG.Wait()

		if got := writeErrs.Load(); got != 0 {
			t.Fatalf("write errors = %d, want 0", got)
		}
		if got := readErrs.Load(); got != 0 {
			t.Fatalf("read timeouts/errors = %d, want 0 (max read latency = %v)", got, time.Duration(maxReadLatency.Load()))
		}
		if used, err := store.WorkspaceStorageBytes(ctx, workspaceUUID); err != nil || used != 64 {
			t.Fatalf("WorkspaceStorageBytes = (%d, %v), want (64, nil)", used, err)
		}
	})

	t.Run("handles 64-bit limits above int32 max across create and delta paths", func(t *testing.T) {
		ctx, _, store := newFilesStorageConcurrencyTestStore(t, 8)
		workspaceUUID := uuid.NewV4().String()
		const largeLimit int64 = 500 * 1024 * 1024 * 1024

		rec := makeTestFileRecord(workspaceUUID, 4096)
		if err := store.CreateFileIfWithinLimit(ctx, rec, largeLimit); err != nil {
			t.Fatalf("CreateFileIfWithinLimit with 500 GiB limit: %v", err)
		}
		if err := store.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
			return applyWorkspaceStorageDeltaTx(ctx, executor, workspaceUUID, 0, 8192, largeLimit)
		}); err != nil {
			t.Fatalf("applyWorkspaceStorageDeltaTx reserve with 500 GiB limit: %v", err)
		}
		if err := store.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
			return applyWorkspaceStorageDeltaTx(ctx, executor, workspaceUUID, 0, -4096, largeLimit)
		}); err != nil {
			t.Fatalf("applyWorkspaceStorageDeltaTx release with 500 GiB limit: %v", err)
		}
		if used, err := store.WorkspaceStorageBytes(ctx, workspaceUUID); err != nil || used != 8192 {
			t.Fatalf("WorkspaceStorageBytes = (%d, %v), want (8192, nil)", used, err)
		}
	})
}
