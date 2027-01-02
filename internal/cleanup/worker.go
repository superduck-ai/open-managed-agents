package cleanup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

const (
	defaultBatchSize   = 10
	defaultMaxAttempts = 10
)

type cleanupStore interface {
	ScheduleEventPayloadCleanup(ctx context.Context, limit int) error
	ScheduleTranscriptArchiveCleanup(ctx context.Context, limit int) error
	ScheduleBrainImageAttachmentCleanup(ctx context.Context, limit int) error
	LeaseObjectCleanupJobs(ctx context.Context, workerID string, limit int) ([]db.ObjectCleanupJob, error)
	FailObjectCleanupJob(ctx context.Context, jobUUID string, attempts int, message string, delay time.Duration, maxAttempts int) error
	CompleteObjectCleanupJob(ctx context.Context, jobUUID string, resourceType string) error
}

type Worker struct {
	database cleanupStore
	client   storage.Client
	interval time.Duration
	logger   *slog.Logger
}

func NewWorker(database *db.DB, client storage.Client, interval time.Duration, logger *slog.Logger) *Worker {
	var store cleanupStore
	if database != nil {
		store = database
	}
	return newWorker(store, client, interval, logger)
}

func newWorker(database cleanupStore, client storage.Client, interval time.Duration, logger *slog.Logger) *Worker {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	return &Worker{
		database: database,
		client:   client,
		interval: interval,
		logger:   logging.LoggerOrDefault(logger),
	}
}

func (w *Worker) Start(ctx context.Context) {
	if w == nil || w.database == nil || w.client == nil {
		return
	}
	workerID := fmt.Sprintf("object-cleanup-%d", os.Getpid())
	go func() {
		ticker := time.NewTicker(w.interval)
		defer ticker.Stop()

		for {
			if err := w.RunOnce(ctx, workerID); err != nil {
				w.logger.ErrorContext(ctx, "object cleanup worker", "error", err)
			}

			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (w *Worker) RunOnce(ctx context.Context, workerID string) error {
	var errs []error
	if err := w.database.ScheduleEventPayloadCleanup(ctx, defaultBatchSize); err != nil {
		errs = append(errs, fmt.Errorf("schedule event payload cleanup: %w", err))
	}
	if err := w.database.ScheduleTranscriptArchiveCleanup(ctx, defaultBatchSize); err != nil {
		errs = append(errs, fmt.Errorf("schedule transcript archive cleanup: %w", err))
	}
	if err := w.database.ScheduleBrainImageAttachmentCleanup(ctx, defaultBatchSize); err != nil {
		errs = append(errs, fmt.Errorf("schedule brain image attachment cleanup: %w", err))
	}
	jobs, err := w.database.LeaseObjectCleanupJobs(ctx, workerID, defaultBatchSize)
	if err != nil {
		errs = append(errs, fmt.Errorf("lease object cleanup jobs: %w", err))
		return errors.Join(errs...)
	}
	for _, job := range jobs {
		store, storeErr := w.client.ForBucket(job.Bucket)
		if storeErr != nil {
			if err := w.database.FailObjectCleanupJob(ctx, job.UUID, job.Attempts, storeErr.Error(), time.Hour, defaultMaxAttempts); err != nil {
				errs = append(errs, fmt.Errorf("mark cleanup job %s failed: %w", job.ExternalID, err))
			}
			continue
		}

		if err := store.Delete(ctx, job.Key, storage.DeleteOptions{AllVersions: job.ResourceType == "brain_image_attachment" || job.ResourceType == "memory_version" || job.ResourceType == "event_payload" || job.ResourceType == "transcript_archive" || job.ResourceType == "tunnel_payload"}); err != nil {
			delay := retryDelay(job.Attempts + 1)
			if markErr := w.database.FailObjectCleanupJob(ctx, job.UUID, job.Attempts, err.Error(), delay, defaultMaxAttempts); markErr != nil {
				errs = append(errs, fmt.Errorf("mark cleanup job %s retry: %w", job.ExternalID, markErr))
			}
			continue
		}
		if err := w.database.CompleteObjectCleanupJob(ctx, job.UUID, job.ResourceType); err != nil {
			errs = append(errs, fmt.Errorf("complete cleanup job %s: %w", job.ExternalID, err))
		}
	}
	return errors.Join(errs...)
}

func retryDelay(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	if attempts > 6 {
		attempts = 6
	}
	return time.Duration(attempts*attempts) * time.Minute
}
