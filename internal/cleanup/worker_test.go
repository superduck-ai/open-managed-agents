package cleanup

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

type fakeCleanupStore struct {
	eventPayloadErr       error
	transcriptCalls       int
	brainImageCalls       int
	leaseCalls            int
	leasedJobs            [][]db.ObjectCleanupJob
	completedJobUUIDs     []string
	failedJobUUIDs        []string
	eventPayloadCallCount int
}

func (s *fakeCleanupStore) ScheduleEventPayloadCleanup(context.Context, int) error {
	s.eventPayloadCallCount++
	return s.eventPayloadErr
}

func (s *fakeCleanupStore) ScheduleTranscriptArchiveCleanup(context.Context, int) error {
	s.transcriptCalls++
	return nil
}

func (s *fakeCleanupStore) ScheduleBrainImageAttachmentCleanup(context.Context, int) error {
	s.brainImageCalls++
	return nil
}

func (s *fakeCleanupStore) LeaseObjectCleanupJobs(context.Context, string, int) ([]db.ObjectCleanupJob, error) {
	idx := s.leaseCalls
	s.leaseCalls++
	if idx < len(s.leasedJobs) {
		return s.leasedJobs[idx], nil
	}
	return nil, nil
}

func (s *fakeCleanupStore) FailObjectCleanupJob(_ context.Context, jobUUID string, _ int, _ string, _ time.Duration, _ int) error {
	s.failedJobUUIDs = append(s.failedJobUUIDs, jobUUID)
	return nil
}

func (s *fakeCleanupStore) CompleteObjectCleanupJob(_ context.Context, jobUUID string, _ string) error {
	s.completedJobUUIDs = append(s.completedJobUUIDs, jobUUID)
	return nil
}

type fakeStorageClient struct {
	storage.ObjectStore
	deletedKeys []string
}

func (c *fakeStorageClient) ForBucket(string) (storage.ObjectStore, error) {
	return c, nil
}

func (c *fakeStorageClient) Delete(_ context.Context, key string, _ storage.DeleteOptions) error {
	c.deletedKeys = append(c.deletedKeys, key)
	return nil
}

func TestCleanupWorkerIsolatesRepeatedStageOneTimeouts(t *testing.T) {
	stageOneTimeout := errors.New("ERROR: canceling statement due to statement timeout (SQLSTATE 57014)")
	store := &fakeCleanupStore{
		eventPayloadErr: stageOneTimeout,
		leasedJobs: [][]db.ObjectCleanupJob{
			{{UUID: "job-1", ExternalID: "job_ext_1", Bucket: "test-bucket", Key: "obj/1.json", ResourceType: "event_payload"}},
			{{UUID: "job-2", ExternalID: "job_ext_2", Bucket: "test-bucket", Key: "obj/2.json", ResourceType: "transcript_archive"}},
		},
	}
	storageClient := &fakeStorageClient{}
	worker := newWorker(store, storageClient, time.Second, nil)

	for tick := 1; tick <= 2; tick++ {
		err := worker.RunOnce(t.Context(), "cleanup-test")
		if !errors.Is(err, stageOneTimeout) {
			t.Fatalf("tick %d error = %v, want joined stage-1 timeout", tick, err)
		}
	}

	if store.eventPayloadCallCount != 2 || store.transcriptCalls != 2 || store.brainImageCalls != 2 || store.leaseCalls != 2 {
		t.Fatalf("stage counts = (event=%d transcript=%d brainImage=%d lease=%d), want 2 each",
			store.eventPayloadCallCount, store.transcriptCalls, store.brainImageCalls, store.leaseCalls)
	}
	if len(store.completedJobUUIDs) != 2 || store.completedJobUUIDs[0] != "job-1" || store.completedJobUUIDs[1] != "job-2" {
		t.Fatalf("completed jobs = %v, want [job-1 job-2]", store.completedJobUUIDs)
	}
	if len(storageClient.deletedKeys) != 2 || storageClient.deletedKeys[0] != "obj/1.json" || storageClient.deletedKeys[1] != "obj/2.json" {
		t.Fatalf("deleted keys = %v, want [obj/1.json obj/2.json]", storageClient.deletedKeys)
	}
}
