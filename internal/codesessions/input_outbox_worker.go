package codesessions

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
)

const (
	workerInputOutboxInterval   = time.Second
	workerInputOutboxGrace      = time.Second
	workerInputOutboxClaimLease = 15 * time.Second
	workerInputOutboxMaxBackoff = 30 * time.Second
	workerInputOutboxBatch      = 64
)

type WorkerInputOutboxWorker struct {
	service   *Service
	logger    *slog.Logger
	interval  time.Duration
	grace     time.Duration
	lease     time.Duration
	batchSize int
	now       func() time.Time
}

func NewWorkerInputOutboxWorker(service *Service, logger *slog.Logger) *WorkerInputOutboxWorker {
	return &WorkerInputOutboxWorker{
		service:   service,
		logger:    logging.LoggerOrDefault(logger),
		interval:  workerInputOutboxInterval,
		grace:     workerInputOutboxGrace,
		lease:     workerInputOutboxClaimLease,
		batchSize: workerInputOutboxBatch,
		now:       time.Now,
	}
}

func (w *WorkerInputOutboxWorker) Start(ctx context.Context) {
	if w == nil || w.service == nil || w.service.db == nil || w.service.workerEvents == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(w.interval)
		defer ticker.Stop()
		for {
			if err := w.RunOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
				w.logger.ErrorContext(ctx, "sweep pending worker input outbox", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (w *WorkerInputOutboxWorker) RunOnce(ctx context.Context) error {
	if w == nil || w.service == nil || w.service.db == nil {
		return nil
	}
	now := w.now().UTC()
	graceCutoff := now.Add(-w.grace)
	claimUntil := now.Add(w.lease)
	pending, err := w.service.db.ClaimPendingSessionInputRequests(ctx, now, graceCutoff, claimUntil, w.batchSize)
	if err != nil {
		return fmt.Errorf("claim pending session input requests: %w", err)
	}
	var errs []error
	for _, item := range pending {
		if item.MissingEvents {
			w.logger.WarnContext(ctx, "pending session input request missing referenced events", "session_id", item.Session.ExternalID, "request_id", item.ID, "remaining_events", len(item.Changes.Events))
		}
		if err := w.processPendingItem(ctx, now, item); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (w *WorkerInputOutboxWorker) processPendingItem(ctx context.Context, now time.Time, item db.PendingSessionInputRequest) error {
	events := item.Changes.WorkerInputEvents()
	if len(events) > 0 {
		restored, err := w.service.eventPayloads.RestorePublicPage(ctx, events)
		if err != nil {
			w.recordFailure(ctx, item, now)
			return fmt.Errorf("restore pending input request %s: %w", item.Session.ExternalID, err)
		}
		changes := item.Changes
		changes.Events = restored
		if err := w.service.QueueSessionInputChanges(ctx, item.Session, changes); err != nil {
			w.recordFailure(ctx, item, now)
			return fmt.Errorf("publish pending input request %s: %w", item.Session.ExternalID, err)
		}
	}
	if err := w.service.db.CompleteSessionInputRequestHandoffByID(ctx, item.ID); err != nil {
		return fmt.Errorf("complete pending input request %s: %w", item.Session.ExternalID, err)
	}
	return nil
}

func (w *WorkerInputOutboxWorker) recordFailure(ctx context.Context, item db.PendingSessionInputRequest, now time.Time) {
	nextAttempt := now.Add(outboxRetryBackoff(item.AttemptCount))
	if err := w.service.db.RecordSessionInputHandoffFailure(ctx, item.ID, nextAttempt); err != nil {
		w.logger.WarnContext(ctx, "record pending input handoff failure", "session_id", item.Session.ExternalID, "request_id", item.ID, "error", err)
	}
}

func outboxRetryBackoff(attemptCount int) time.Duration {
	if attemptCount < 0 {
		attemptCount = 0
	}
	if attemptCount > 5 {
		return workerInputOutboxMaxBackoff
	}
	delay := time.Second << attemptCount
	if delay > workerInputOutboxMaxBackoff {
		return workerInputOutboxMaxBackoff
	}
	return delay
}
