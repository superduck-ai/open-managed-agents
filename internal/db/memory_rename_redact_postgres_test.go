//go:build integration

package db

import (
	"os"
	"testing"
	"time"
	"uuid"

	"github.com/superduck-ai/yourbatis"
)

func TestMemoryRenameAndRedactPreservesLiveContentPostgres(t *testing.T) {
	databaseURL := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, provider := newIsolatedMigrationTestDatabase(t, databaseURL)
	if _, err := provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	storeDB := &DB{mapperDB: yourbatis.NewDB(database, yourbatis.DialectPostgres)}

	orgUUID := uuid.NewV4().String()
	workspaceUUID := uuid.NewV4().String()
	storeUUID := uuid.NewV4().String()
	storeID := "memstore_rename_redact"
	now := time.Now().UTC().Truncate(time.Microsecond)
	actor := MemoryActor{Type: MemoryActorTypeSession, SessionID: "sess_test"}

	if _, err := storeDB.CreateMemoryStore(ctx, MemoryStore{
		UUID:             storeUUID,
		ExternalID:       storeID,
		OrganizationUUID: orgUUID,
		WorkspaceUUID:    workspaceUUID,
		Name:             "rename-redact",
		Metadata:         []byte(`{}`),
		CreatedAt:        now,
	}); err != nil {
		t.Fatal(err)
	}

	size := int64(12)
	sha := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	bucket := "test-bucket"
	createFixture := func(memID, verID, path string) (string, string) {
		t.Helper()
		memUUID := uuid.NewV4().String()
		verUUID := uuid.NewV4().String()
		key := MemoryContentObjectKey(workspaceUUID, storeUUID, memUUID, verUUID)
		if _, err := storeDB.CreateMemory(ctx, Memory{
			UUID: memUUID, ExternalID: memID, OrganizationUUID: orgUUID, WorkspaceUUID: workspaceUUID,
			MemoryStoreExternalID: storeID, Path: path, ContentSizeBytes: size, ContentSHA256: sha,
			S3Bucket: bucket, S3Key: key, CreatedAt: now, UpdatedAt: now,
		}, MemoryVersion{
			UUID: verUUID, ExternalID: verID, Operation: "created", Path: &path,
			ContentSizeBytes: &size, ContentSHA256: &sha, S3Bucket: &bucket, S3Key: &key, CreatedBy: actor, CreatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		return memUUID, key
	}

	memID, v1ID := "mem_live", "memver_v1"
	_, k1 := createFixture(memID, v1ID, "/notes/a.txt")

	v2ID := "memver_v2"
	if _, err := storeDB.MoveMemory(ctx, MoveMemoryInput{
		WorkspaceUUID: workspaceUUID, MemoryStoreExternalID: storeID, SourceMemoryExternalID: memID,
		DestinationPath: "/notes/b.txt", SourceVersionUUID: uuid.NewV4().String(), SourceVersionExternalID: v2ID,
		DestinationDeleteVersionUUID: uuid.NewV4().String(), DestinationDeleteVersionExternalID: "memver_del_1",
		Actor: actor, Now: now.Add(time.Second),
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := storeDB.MoveMemory(ctx, MoveMemoryInput{
		WorkspaceUUID: workspaceUUID, MemoryStoreExternalID: storeID, SourceMemoryExternalID: memID,
		DestinationPath: "/notes/c.txt", SourceVersionUUID: uuid.NewV4().String(), SourceVersionExternalID: "memver_v3",
		DestinationDeleteVersionUUID: uuid.NewV4().String(), DestinationDeleteVersionExternalID: "memver_del_2",
		Actor: actor, Now: now.Add(2 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}

	for idx, verID := range []string{v1ID, v2ID} {
		redacted, ref, err := storeDB.RedactMemoryVersion(ctx, workspaceUUID, storeID, verID, actor, now.Add(time.Duration(idx+3)*time.Second))
		if err != nil {
			t.Fatalf("redact %s: %v", verID, err)
		}
		if redacted.RedactedAt == nil {
			t.Fatalf("%s should be marked redacted", verID)
		}
		if ref != nil {
			t.Fatalf("redacting aliased ancestor %s scheduled live key %q for deletion", verID, ref.Key)
		}
	}

	jobs, err := storeDB.LeaseObjectCleanupJobs(ctx, "test-worker", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 0 {
		t.Fatalf("expected zero cleanup jobs for live aliased key, got %+v", jobs)
	}

	head, err := storeDB.GetMemory(ctx, workspaceUUID, storeID, memID)
	if err != nil || head.Path != "/notes/c.txt" || head.S3Key != k1 {
		t.Fatalf("head = %+v, err = %v", head, err)
	}
	if referenced, err := storeDB.IsMemoryObjectReferenced(ctx, workspaceUUID, bucket, k1); err != nil || !referenced {
		t.Fatalf("IsMemoryObjectReferenced(live aliased key) = %v, %v; want true, nil", referenced, err)
	}

	indepID, iv1ID := "mem_indep", "memver_indep_v1"
	indepUUID, ik1 := createFixture(indepID, iv1ID, "/notes/indep-a.txt")
	iv2UUID := uuid.NewV4().String()
	ik2 := MemoryContentObjectKey(workspaceUUID, storeUUID, indepUUID, iv2UUID)
	if _, err := storeDB.MoveMemory(ctx, MoveMemoryInput{
		WorkspaceUUID: workspaceUUID, MemoryStoreExternalID: storeID, SourceMemoryExternalID: indepID,
		DestinationPath: "/notes/indep-b.txt", SourceVersionUUID: iv2UUID, SourceVersionExternalID: "memver_indep_v2",
		ContentProvided: true, ContentSizeBytes: size, ContentSHA256: sha, S3Bucket: bucket, S3Key: ik2,
		BaseVersionExternalID: iv1ID, DestinationDeleteVersionUUID: uuid.NewV4().String(),
		DestinationDeleteVersionExternalID: "memver_del_3", Actor: actor, Now: now.Add(5 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	_, indepRef, err := storeDB.RedactMemoryVersion(ctx, workspaceUUID, storeID, iv1ID, actor, now.Add(6*time.Second))
	if err != nil {
		t.Fatalf("redact independent v1: %v", err)
	}
	if indepRef == nil || indepRef.Key != ik1 {
		t.Fatalf("independent ancestor redact ref = %+v, want key %q", indepRef, ik1)
	}
	if referencedOld, err := storeDB.IsMemoryObjectReferenced(ctx, workspaceUUID, bucket, ik1); err != nil || referencedOld {
		t.Fatalf("IsMemoryObjectReferenced(redacted independent key) = %v, %v; want false, nil", referencedOld, err)
	}
	if referencedNew, err := storeDB.IsMemoryObjectReferenced(ctx, workspaceUUID, bucket, ik2); err != nil || !referencedNew {
		t.Fatalf("IsMemoryObjectReferenced(live independent key) = %v, %v; want true, nil", referencedNew, err)
	}
}
