package cleanup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

const (
	defaultBatchSize              = 10
	defaultMaxAttempts            = 10
	defaultDBStepTimeout          = 15 * time.Second
	eventPayloadScanBatchSize     = 256
	maxEventPayloadBatchesPerTick = 16
)

// Worker owns the object cleanup loop and its stable dependencies.
type Worker struct {
	database           *db.DB
	client             storage.Client
	interval           time.Duration
	logger             *slog.Logger
	cursorMu           sync.Mutex
	eventPayloadCursor *db.EventPayloadCleanupCursor
}

// NewWorker constructs an object cleanup worker.
func NewWorker(database *db.DB, client storage.Client, interval time.Duration, logger *slog.Logger) *Worker {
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

// Start launches the object cleanup loop.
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

// RunOnce leases and processes one batch of object cleanup jobs.
func (w *Worker) RunOnce(ctx context.Context, workerID string) error {
	if err := w.scheduleEventPayloadCleanup(ctx); err != nil {
		return err
	}
	if err := runWithDBStepTimeout(ctx, func(stepCtx context.Context) error {
		return w.database.ScheduleTranscriptArchiveCleanup(stepCtx, defaultBatchSize)
	}); err != nil {
		return err
	}
	if err := runWithDBStepTimeout(ctx, func(stepCtx context.Context) error {
		return w.database.ScheduleBrainImageAttachmentCleanup(stepCtx, defaultBatchSize)
	}); err != nil {
		return err
	}
	var jobs []db.ObjectCleanupJob
	if err := runWithDBStepTimeout(ctx, func(stepCtx context.Context) error {
		var leaseErr error
		jobs, leaseErr = w.database.LeaseObjectCleanupJobs(stepCtx, workerID, defaultBatchSize)
		return leaseErr
	}); err != nil {
		return err
	}
	var errs []error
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

func (w *Worker) scheduleEventPayloadCleanup(ctx context.Context) error {
	w.cursorMu.Lock()
	cursor := w.eventPayloadCursor
	w.cursorMu.Unlock()
	remaining := defaultBatchSize
	for range maxEventPayloadBatchesPerTick {
		if remaining <= 0 || ctx.Err() != nil {
			break
		}
		result, err := w.database.ScheduleEventPayloadCleanupBatch(ctx, cursor, eventPayloadScanBatchSize, remaining)
		if err != nil {
			return err
		}
		if !result.LockAcquired {
			return nil
		}
		remaining -= result.Claimed
		if result.Done {
			cursor = nil
			break
		}
		cursor = result.NextCursor
	}
	w.cursorMu.Lock()
	w.eventPayloadCursor = cursor
	w.cursorMu.Unlock()
	return nil
}

func runWithDBStepTimeout(ctx context.Context, fn func(context.Context) error) error {
	stepCtx, cancel := context.WithTimeout(ctx, defaultDBStepTimeout)
	defer cancel()
	return fn(stepCtx)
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
