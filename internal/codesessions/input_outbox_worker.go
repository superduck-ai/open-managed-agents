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
	workerInputOutboxInterval = 5 * time.Second
	workerInputOutboxGrace    = 5 * time.Second
	workerInputOutboxBatch    = 64
)

type WorkerInputOutboxWorker struct {
	service   *Service
	logger    *slog.Logger
	interval  time.Duration
	grace     time.Duration
	batchSize int
	now       func() time.Time
	queue     func(context.Context, db.Session, []db.SessionEvent, []string) error
}

func NewWorkerInputOutboxWorker(service *Service, logger *slog.Logger) *WorkerInputOutboxWorker {
	var queue func(context.Context, db.Session, []db.SessionEvent, []string) error
	if service != nil {
		queue = service.QueuePublicSessionEventsWithBatchMessages
	}
	return &WorkerInputOutboxWorker{
		service:   service,
		logger:    logging.LoggerOrDefault(logger),
		interval:  workerInputOutboxInterval,
		grace:     workerInputOutboxGrace,
		batchSize: workerInputOutboxBatch,
		now:       time.Now,
		queue:     queue,
	}
}

func (w *WorkerInputOutboxWorker) WithGrace(grace time.Duration) *WorkerInputOutboxWorker {
	if w != nil && grace >= 0 {
		w.grace = grace
	}
	return w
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
	if w == nil || w.service == nil || w.service.db == nil || w.queue == nil {
		return nil
	}
	cutoff := w.now().UTC().Add(-w.grace)
	handled := make(map[string]struct{})
	var errs []error
	if err := w.sweepPendingRequests(ctx, cutoff, handled); err != nil {
		errs = append(errs, err)
	}
	if err := w.sweepPendingEvents(ctx, cutoff, handled); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (w *WorkerInputOutboxWorker) sweepPendingRequests(ctx context.Context, cutoff time.Time, handled map[string]struct{}) error {
	pending, err := w.service.db.ListPendingSessionInputRequests(ctx, cutoff, w.batchSize)
	if err != nil {
		return fmt.Errorf("list pending session input requests: %w", err)
	}
	var errs []error
	for _, item := range pending {
		events := item.Changes.WorkerInputEvents()
		if len(events) > 0 {
			restored, restoreErr := w.service.eventPayloads.RestorePublicPage(ctx, events)
			if restoreErr != nil {
				errs = append(errs, fmt.Errorf("restore pending input request %s: %w", item.Session.ExternalID, restoreErr))
				continue
			}
			if err := w.publishReplayBatch(ctx, item.Session, restored); err != nil {
				errs = append(errs, fmt.Errorf("publish pending input request %s: %w", item.Session.ExternalID, err))
				continue
			}
			for _, event := range restored {
				handled[event.ExternalID] = struct{}{}
			}
		}
		if err := w.service.db.CompleteSessionInputRequestHandoff(ctx, item.Session, item.Request); err != nil && !errors.Is(err, db.ErrNotFound) {
			errs = append(errs, fmt.Errorf("complete pending input request %s: %w", item.Session.ExternalID, err))
		}
	}
	return errors.Join(errs...)
}

func (w *WorkerInputOutboxWorker) sweepPendingEvents(ctx context.Context, cutoff time.Time, handled map[string]struct{}) error {
	events, err := w.service.db.ListPendingWorkerInputEvents(ctx, cutoff, w.batchSize)
	if err != nil {
		return fmt.Errorf("list pending worker input events: %w", err)
	}
	type sessionKey struct {
		workspaceUUID     string
		sessionExternalID string
	}
	var order []sessionKey
	grouped := make(map[sessionKey][]db.SessionEvent)
	for _, event := range events {
		if _, seen := handled[event.ExternalID]; seen {
			continue
		}
		handled[event.ExternalID] = struct{}{}
		key := sessionKey{workspaceUUID: event.WorkspaceUUID, sessionExternalID: event.SessionExternalID}
		if _, exists := grouped[key]; !exists {
			order = append(order, key)
		}
		grouped[key] = append(grouped[key], event)
	}
	var errs []error
	for _, key := range order {
		group := grouped[key]
		restored, restoreErr := w.service.eventPayloads.RestorePublicPage(ctx, group)
		if restoreErr != nil {
			errs = append(errs, fmt.Errorf("restore pending worker inputs %s: %w", key.sessionExternalID, restoreErr))
			continue
		}
		first := restored[0]
		session := db.Session{
			UUID:             first.SessionUUID,
			ExternalID:       first.SessionExternalID,
			OrganizationUUID: first.OrganizationUUID,
			WorkspaceUUID:    first.WorkspaceUUID,
		}
		if err := w.publishReplayBatch(ctx, session, restored); err != nil {
			errs = append(errs, fmt.Errorf("publish pending worker inputs %s: %w", key.sessionExternalID, err))
		}
	}
	return errors.Join(errs...)
}

func (w *WorkerInputOutboxWorker) publishReplayBatch(ctx context.Context, session db.Session, events []db.SessionEvent) error {
	batchMessageIDs := make([]string, 0, len(events))
	for _, event := range events {
		if event.EventType == "user.message" && event.ExternalID != "" && event.ProcessedAt.IsZero() {
			batchMessageIDs = append(batchMessageIDs, event.ExternalID)
		}
	}
	for i := 0; i < len(events); {
		event := events[i]
		if isOutboxToolControlEvent(event.EventType) {
			err := w.queue(ctx, session, []db.SessionEvent{event}, batchMessageIDs)
			if err != nil && !errors.Is(err, db.ErrSessionToolUseNotPending) && !errors.Is(err, db.ErrSessionInputConflict) {
				return err
			}
			i++
			continue
		}
		end := i + 1
		for end < len(events) && !isOutboxToolControlEvent(events[end].EventType) {
			end++
		}
		if err := w.queue(ctx, session, events[i:end], batchMessageIDs); err != nil {
			return err
		}
		i = end
	}
	return nil
}

func isOutboxToolControlEvent(eventType string) bool {
	return eventType == "user.tool_confirmation" || eventType == "user.custom_tool_result" || eventType == "user.tool_result"
}
