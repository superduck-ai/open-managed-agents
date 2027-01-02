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

	memUUID := uuid.NewV4().String()
	memID := "mem_live"
	v1UUID := uuid.NewV4().String()
	v1ID := "memver_v1"
	pathA := "/notes/a.txt"
	size := int64(12)
	sha := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	bucket := "test-bucket"
	k1 := MemoryContentObjectKey(workspaceUUID, storeUUID, memUUID, v1UUID)

	if _, err := storeDB.CreateMemory(ctx, Memory{
		UUID:                  memUUID,
		ExternalID:            memID,
		OrganizationUUID:      orgUUID,
		WorkspaceUUID:         workspaceUUID,
		MemoryStoreExternalID: storeID,
		Path:                  pathA,
		ContentSizeBytes:      size,
		ContentSHA256:         sha,
		S3Bucket:              bucket,
		S3Key:                 k1,
		CreatedAt:             now,
		UpdatedAt:             now,
	}, MemoryVersion{
		UUID:             v1UUID,
		ExternalID:       v1ID,
		Operation:        "created",
		Path:             &pathA,
		ContentSizeBytes: &size,
		ContentSHA256:    &sha,
		S3Bucket:         &bucket,
		S3Key:            &k1,
		CreatedBy:        actor,
		CreatedAt:        now,
	}); err != nil {
		t.Fatal(err)
	}

	v2UUID := uuid.NewV4().String()
	v2ID := "memver_v2"
	if _, err := storeDB.MoveMemory(ctx, MoveMemoryInput{
		WorkspaceUUID:                      workspaceUUID,
		MemoryStoreExternalID:              storeID,
		SourceMemoryExternalID:             memID,
		DestinationPath:                    "/notes/b.txt",
		SourceVersionUUID:                  v2UUID,
		SourceVersionExternalID:            v2ID,
		DestinationDeleteVersionUUID:       uuid.NewV4().String(),
		DestinationDeleteVersionExternalID: "memver_del_1",
		Actor:                              actor,
		Now:                                now.Add(time.Second),
	}); err != nil {
		t.Fatal(err)
	}

	v3UUID := uuid.NewV4().String()
	v3ID := "memver_v3"
	if _, err := storeDB.MoveMemory(ctx, MoveMemoryInput{
		WorkspaceUUID:                      workspaceUUID,
		MemoryStoreExternalID:              storeID,
		SourceMemoryExternalID:             memID,
		DestinationPath:                    "/notes/c.txt",
		SourceVersionUUID:                  v3UUID,
		SourceVersionExternalID:            v3ID,
		DestinationDeleteVersionUUID:       uuid.NewV4().String(),
		DestinationDeleteVersionExternalID: "memver_del_2",
		Actor:                              actor,
		Now:                                now.Add(2 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}

	redactedV1, ref1, err := storeDB.RedactMemoryVersion(ctx, workspaceUUID, storeID, v1ID, actor, now.Add(3*time.Second))
	if err != nil {
		t.Fatalf("redact v1: %v", err)
	}
	if redactedV1.RedactedAt == nil {
		t.Fatal("v1 should be marked redacted")
	}
	if ref1 != nil {
		t.Fatalf("redacting aliased ancestor v1 scheduled live key %q for deletion", ref1.Key)
	}

	redactedV2, ref2, err := storeDB.RedactMemoryVersion(ctx, workspaceUUID, storeID, v2ID, actor, now.Add(4*time.Second))
	if err != nil {
		t.Fatalf("redact v2: %v", err)
	}
	if redactedV2.RedactedAt == nil {
		t.Fatal("v2 should be marked redacted")
	}
	if ref2 != nil {
		t.Fatalf("redacting aliased ancestor v2 scheduled live key %q for deletion", ref2.Key)
	}

	jobs, err := storeDB.LeaseObjectCleanupJobs(ctx, "test-worker", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 0 {
		t.Fatalf("expected zero cleanup jobs for live aliased key, got %+v", jobs)
	}

	head, err := storeDB.GetMemory(ctx, workspaceUUID, storeID, memID)
	if err != nil {
		t.Fatal(err)
	}
	if head.Path != "/notes/c.txt" || head.S3Key != k1 {
		t.Fatalf("head = %+v", head)
	}
	referenced, err := storeDB.IsMemoryObjectReferenced(ctx, workspaceUUID, bucket, k1)
	if err != nil || !referenced {
		t.Fatalf("IsMemoryObjectReferenced(live aliased key) = %v, %v; want true, nil", referenced, err)
	}

	indepUUID := uuid.NewV4().String()
	indepID := "mem_indep"
	iv1UUID := uuid.NewV4().String()
	iv1ID := "memver_indep_v1"
	ik1 := MemoryContentObjectKey(workspaceUUID, storeUUID, indepUUID, iv1UUID)
	indepPath := "/notes/indep-a.txt"
	if _, err := storeDB.CreateMemory(ctx, Memory{
		UUID:                  indepUUID,
		ExternalID:            indepID,
		OrganizationUUID:      orgUUID,
		WorkspaceUUID:         workspaceUUID,
		MemoryStoreExternalID: storeID,
		Path:                  indepPath,
		ContentSizeBytes:      size,
		ContentSHA256:         sha,
		S3Bucket:              bucket,
		S3Key:                 ik1,
		CreatedAt:             now,
		UpdatedAt:             now,
	}, MemoryVersion{
		UUID:             iv1UUID,
		ExternalID:       iv1ID,
		Operation:        "created",
		Path:             &indepPath,
		ContentSizeBytes: &size,
		ContentSHA256:    &sha,
		S3Bucket:         &bucket,
		S3Key:            &ik1,
		CreatedBy:        actor,
		CreatedAt:        now,
	}); err != nil {
		t.Fatal(err)
	}
	iv2UUID := uuid.NewV4().String()
	iv2ID := "memver_indep_v2"
	ik2 := MemoryContentObjectKey(workspaceUUID, storeUUID, indepUUID, iv2UUID)
	if _, err := storeDB.MoveMemory(ctx, MoveMemoryInput{
		WorkspaceUUID:                      workspaceUUID,
		MemoryStoreExternalID:              storeID,
		SourceMemoryExternalID:             indepID,
		DestinationPath:                    "/notes/indep-b.txt",
		SourceVersionUUID:                  iv2UUID,
		SourceVersionExternalID:            iv2ID,
		ContentProvided:                    true,
		ContentSizeBytes:                   size,
		ContentSHA256:                      sha,
		S3Bucket:                           bucket,
		S3Key:                              ik2,
		BaseVersionExternalID:              iv1ID,
		DestinationDeleteVersionUUID:       uuid.NewV4().String(),
		DestinationDeleteVersionExternalID: "memver_del_3",
		Actor:                              actor,
		Now:                                now.Add(5 * time.Second),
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
	referencedOld, err := storeDB.IsMemoryObjectReferenced(ctx, workspaceUUID, bucket, ik1)
	if err != nil || referencedOld {
		t.Fatalf("IsMemoryObjectReferenced(redacted independent key) = %v, %v; want false, nil", referencedOld, err)
	}
	referencedNew, err := storeDB.IsMemoryObjectReferenced(ctx, workspaceUUID, bucket, ik2)
	if err != nil || !referencedNew {
		t.Fatalf("IsMemoryObjectReferenced(live independent key) = %v, %v; want true, nil", referencedNew, err)
	}
}
