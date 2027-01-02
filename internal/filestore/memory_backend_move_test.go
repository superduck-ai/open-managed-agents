package filestore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

func TestMoveFileLeavesDestinationWhenRenameFails(t *testing.T) {
	t.Parallel()

	objects := map[string][]byte{
		"key-src": []byte("source body"),
	}
	var deletedKeys []string
	blobStore := newInMemoryTestBlobStore(objects, &deletedKeys)
	store := &recordingMemoryStore{
		byPath: map[string]db.Memory{
			"/notes/a.txt": {UUID: "src-uuid", ExternalID: "mem_src", Path: "/notes/a.txt", S3Key: "key-src", CurrentVersionExternalID: "memver_1"},
			"/notes/b.txt": {UUID: "dst-uuid", ExternalID: "mem_dst", Path: "/notes/b.txt", S3Key: "key-dst", CurrentVersionExternalID: "memver_2"},
		},
		mounts: []db.SessionMemoryMount{{
			SessionExternalID:     "sess_1",
			MemoryStoreExternalID: "memstore_1",
			MemoryStoreUUID:       "store-uuid",
			MountPath:             "/mnt/memory/slug",
			Access:                "read_write",
		}},
		updateErr: errors.New("rename failed"),
	}
	backend := &memoryPathBackend{
		memories: store,
		store:    blobStore,
		now:      func() time.Time { return time.Unix(1, 0).UTC() },
	}

	_, apiErr := backend.moveFile(
		context.Background(),
		Principal{WorkspaceUUID: "ws"},
		db.FilestoreFilesystem{UUID: "fs-uuid", ExternalID: "fse_1"},
		copyMoveFileRequest{Source: "/memory/slug/notes/a.txt", Destination: "/memory/slug/notes/b.txt"},
	)
	if apiErr == nil {
		t.Fatal("want rename failure")
	}
	if _, found, err := store.GetMemoryByPath(context.Background(), "ws", "memstore_1", "/notes/b.txt"); err != nil || !found {
		t.Fatal("overwrite move deleted the destination before rename committed")
	}
	if _, found, err := store.GetMemoryByPath(context.Background(), "ws", "memstore_1", "/notes/a.txt"); err != nil || !found {
		t.Fatal("source should remain when rename fails")
	}
	if len(deletedKeys) != 1 || deletedKeys[0] == "key-src" {
		t.Fatalf("failed rename should clean up only staged key, deleted=%v", deletedKeys)
	}
	if _, exists := objects["key-src"]; !exists {
		t.Fatal("failed rename deleted source key")
	}
}

func TestMoveFileCopiesContentToIndependentObjectKey(t *testing.T) {
	t.Parallel()

	objects := map[string][]byte{
		"workspaces/ws/memory_stores/store-uuid/memories/src-uuid/versions/v1/content": []byte("live memory content"),
	}
	var deletedKeys []string
	blobStore := newInMemoryTestBlobStore(objects, &deletedKeys)
	store := &recordingMemoryStore{
		byPath: map[string]db.Memory{
			"/notes/a.txt": {
				UUID:                     "src-uuid",
				ExternalID:               "mem_src",
				Path:                     "/notes/a.txt",
				CurrentVersionExternalID: "memver_v1",
				S3Bucket:                 "filestore-test",
				S3Key:                    "workspaces/ws/memory_stores/store-uuid/memories/src-uuid/versions/v1/content",
			},
		},
		mounts: []db.SessionMemoryMount{{
			SessionExternalID:     "sess_1",
			MemoryStoreExternalID: "memstore_1",
			MemoryStoreUUID:       "store-uuid",
			MountPath:             "/mnt/memory/slug",
			Access:                "read_write",
		}},
	}
	backend := &memoryPathBackend{
		memories: store,
		store:    blobStore,
		now:      func() time.Time { return time.Unix(2, 0).UTC() },
	}

	_, apiErr := backend.moveFile(
		context.Background(),
		Principal{WorkspaceUUID: "ws"},
		db.FilestoreFilesystem{UUID: "fs-uuid", ExternalID: "fse_1"},
		copyMoveFileRequest{Source: "/memory/slug/notes/a.txt", Destination: "/memory/slug/notes/b.txt"},
	)
	if apiErr != nil {
		t.Fatalf("moveFile error = %v", apiErr)
	}
	if !store.lastMove.ContentProvided {
		t.Fatal("moveFile must provide independent copied object content")
	}
	if store.lastMove.S3Key == "" || store.lastMove.S3Key == "workspaces/ws/memory_stores/store-uuid/memories/src-uuid/versions/v1/content" {
		t.Fatalf("moveFile reused source object key %q", store.lastMove.S3Key)
	}
	if store.lastMove.BaseVersionExternalID != "memver_v1" {
		t.Fatalf("BaseVersionExternalID = %q, want memver_v1", store.lastMove.BaseVersionExternalID)
	}
	delete(objects, "workspaces/ws/memory_stores/store-uuid/memories/src-uuid/versions/v1/content")
	if string(objects[store.lastMove.S3Key]) != "live memory content" {
		t.Fatalf("moved object content after v1 deletion = %q", string(objects[store.lastMove.S3Key]))
	}
}

func TestMoveFileRetriesOnConcurrentEditVersionConflict(t *testing.T) {
	t.Parallel()

	objects := map[string][]byte{
		"key-v1": []byte("v1"),
		"key-v2": []byte("v2 updated"),
	}
	var deletedKeys []string
	blobStore := newInMemoryTestBlobStore(objects, &deletedKeys)
	store := &recordingMemoryStore{
		byPath: map[string]db.Memory{
			"/notes/a.txt": {
				UUID:                     "src-uuid",
				ExternalID:               "mem_src",
				Path:                     "/notes/a.txt",
				CurrentVersionExternalID: "memver_v1",
				S3Bucket:                 "filestore-test",
				S3Key:                    "key-v1",
			},
		},
		mounts: []db.SessionMemoryMount{{
			SessionExternalID:     "sess_1",
			MemoryStoreExternalID: "memstore_1",
			MemoryStoreUUID:       "store-uuid",
			MountPath:             "/mnt/memory/slug",
			Access:                "read_write",
		}},
		conflictOnceTo: &db.Memory{
			UUID:                     "src-uuid",
			ExternalID:               "mem_src",
			Path:                     "/notes/a.txt",
			CurrentVersionExternalID: "memver_v2",
			S3Bucket:                 "filestore-test",
			S3Key:                    "key-v2",
		},
	}
	backend := &memoryPathBackend{
		memories: store,
		store:    blobStore,
		now:      func() time.Time { return time.Unix(3, 0).UTC() },
	}

	_, apiErr := backend.moveFile(
		context.Background(),
		Principal{WorkspaceUUID: "ws"},
		db.FilestoreFilesystem{UUID: "fs-uuid", ExternalID: "fse_1"},
		copyMoveFileRequest{Source: "/memory/slug/notes/a.txt", Destination: "/memory/slug/notes/b.txt"},
	)
	if apiErr != nil {
		t.Fatalf("moveFile retry error = %v", apiErr)
	}
	if store.moveCalls != 2 {
		t.Fatalf("moveCalls = %d, want 2", store.moveCalls)
	}
	if len(deletedKeys) != 1 {
		t.Fatalf("expected stale uploaded object to be cleaned up, deleted=%v", deletedKeys)
	}
	if string(objects[store.lastMove.S3Key]) != "v2 updated" {
		t.Fatalf("final moved content = %q, want %q", string(objects[store.lastMove.S3Key]), "v2 updated")
	}
}

func newInMemoryTestBlobStore(objects map[string][]byte, deleted *[]string) storage.ObjectStore {
	return &fakeServiceBlobStore{
		openFn: func(_ context.Context, key string, _ *storage.ByteRange) (storage.Object, error) {
			data, ok := objects[key]
			if !ok {
				return storage.Object{}, storage.ErrNotFound
			}
			return storage.Object{Body: io.NopCloser(bytes.NewReader(data)), Size: int64(len(data))}, nil
		},
		uploadFn: func(_ context.Context, key string, body io.Reader, _ storage.UploadOptions) (storage.UploadResult, error) {
			data, err := io.ReadAll(body)
			if err != nil {
				return storage.UploadResult{}, err
			}
			objects[key] = data
			return storage.UploadResult{}, nil
		},
		deleteFn: func(_ context.Context, key string, _ storage.DeleteOptions) error {
			*deleted = append(*deleted, key)
			delete(objects, key)
			return nil
		},
	}
}

type recordingMemoryStore struct {
	mounts         []db.SessionMemoryMount
	byPath         map[string]db.Memory
	updateErr      error
	lastMove       db.MoveMemoryInput
	moveCalls      int
	conflictOnceTo *db.Memory
}

func (s *recordingMemoryStore) ListSessionMemoryMounts(context.Context, string, string) ([]db.SessionMemoryMount, error) {
	return s.mounts, nil
}

func (s *recordingMemoryStore) GetMemoryByPath(_ context.Context, _, _, path string) (db.Memory, bool, error) {
	record, found := s.byPath[path]
	return record, found, nil
}

func (s *recordingMemoryStore) ListMemoriesPage(context.Context, db.ListMemoriesPageParams) ([]db.Memory, bool, error) {
	panic("unexpected ListMemoriesPage")
}

func (s *recordingMemoryStore) ListMemoriesForDepth(context.Context, db.ListMemoriesPageParams) ([]db.Memory, error) {
	panic("unexpected ListMemoriesForDepth")
}

func (s *recordingMemoryStore) CreateMemory(context.Context, db.Memory, db.MemoryVersion) (db.Memory, error) {
	panic("unexpected CreateMemory")
}

func (s *recordingMemoryStore) UpdateMemory(context.Context, db.UpdateMemoryInput) (db.MemoryMutationResult, error) {
	if s.updateErr != nil {
		return db.MemoryMutationResult{}, s.updateErr
	}
	return db.MemoryMutationResult{}, nil
}

func (s *recordingMemoryStore) MoveMemory(_ context.Context, input db.MoveMemoryInput) (db.MemoryMutationResult, error) {
	s.moveCalls++
	s.lastMove = input
	if s.conflictOnceTo != nil {
		updated := *s.conflictOnceTo
		s.conflictOnceTo = nil
		s.byPath[updated.Path] = updated
		return db.MemoryMutationResult{}, db.ErrVersionConflict
	}
	if s.updateErr != nil {
		return db.MemoryMutationResult{}, s.updateErr
	}
	var current db.Memory
	var sourcePath string
	for path, record := range s.byPath {
		if record.ExternalID == input.SourceMemoryExternalID {
			current = record
			sourcePath = path
			break
		}
	}
	if sourcePath == "" {
		return db.MemoryMutationResult{}, db.ErrNotFound
	}
	delete(s.byPath, sourcePath)
	delete(s.byPath, input.DestinationPath)
	current.Path = input.DestinationPath
	if input.ContentProvided {
		current.S3Bucket = input.S3Bucket
		current.S3Key = input.S3Key
		current.ContentSizeBytes = input.ContentSizeBytes
		current.ContentSHA256 = input.ContentSHA256
	}
	current.CurrentVersionUUID = input.SourceVersionUUID
	current.CurrentVersionExternalID = input.SourceVersionExternalID
	s.byPath[input.DestinationPath] = current
	return db.MemoryMutationResult{Memory: current, VersionCreated: true}, nil
}

func (s *recordingMemoryStore) DeleteMemory(_ context.Context, input db.DeleteMemoryInput) error {
	for path, record := range s.byPath {
		if record.ExternalID == input.MemoryExternalID {
			delete(s.byPath, path)
			return nil
		}
	}
	return db.ErrNotFound
}

func (s *recordingMemoryStore) EnqueueObjectCleanupResourceJob(context.Context, string, string, string, string, string) error {
	panic("unexpected EnqueueObjectCleanupResourceJob")
}
