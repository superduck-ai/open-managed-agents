package db

import (
	"context"
	"time"

	"github.com/superduck-ai/yourbatis"
)

const (
	defaultEventPayloadCleanupScanLimit = 256
	eventPayloadCleanupBatchTimeout     = 5 * time.Second
)

type EventPayloadCleanupCursor struct {
	UpdatedAt time.Time
	UUID      string
}

type EventPayloadCleanupBatchResult struct {
	Scanned      int
	Claimed      int
	NextCursor   *EventPayloadCleanupCursor
	Done         bool
	LockAcquired bool
}

// EventPayloadBlob describes immutable event bytes stored outside PostgreSQL.
// Each upload gets its own UUID; attachment and cleanup serialize on that row.
type EventPayloadBlob struct {
	UUID             string
	ExternalID       string
	OrganizationUUID string
	WorkspaceUUID    string
	Bucket           string
	Key              string
	Size             int64
	SHA256           string
}

func (d *DB) RegisterEventPayloadBlob(ctx context.Context, blob EventPayloadBlob) error {
	return NewEventPayloadBlobMapper(d.mapperDB).Insert(ctx, blob)
}

func (d *DB) GetEventPayloadBlob(ctx context.Context, workspaceUUID, blobUUID string) (EventPayloadBlob, error) {
	row, err := NewEventPayloadBlobMapper(d.mapperDB).Find(ctx, workspaceUUID, blobUUID)
	return EventPayloadBlob(row), mapNoRows(err)
}

func attachEventPayloadBlob(ctx context.Context, executor yourbatis.Executor, workspaceUUID string, blobUUID *string) error {
	if blobUUID == nil {
		return nil
	}
	rows, err := NewEventPayloadBlobMapper(executor).Attach(ctx, workspaceUUID, *blobUUID)
	if err != nil {
		return err
	}
	if rows != 1 {
		return ErrInvalidState
	}
	return nil
}

func (d *DB) ScheduleEventPayloadCleanup(ctx context.Context, limit int) error {
	if limit <= 0 {
		return nil
	}
	var cursor *EventPayloadCleanupCursor
	remaining := limit
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		result, err := d.ScheduleEventPayloadCleanupBatch(ctx, cursor, defaultEventPayloadCleanupScanLimit, remaining)
		if err != nil {
			return err
		}
		if !result.LockAcquired || result.Done {
			return nil
		}
		remaining -= result.Claimed
		cursor = result.NextCursor
		if cursor == nil {
			return nil
		}
	}
	return nil
}

func (d *DB) ScheduleEventPayloadCleanupBatch(
	ctx context.Context,
	cursor *EventPayloadCleanupCursor,
	scanLimit, claimLimit int,
) (EventPayloadCleanupBatchResult, error) {
	if claimLimit <= 0 {
		return EventPayloadCleanupBatchResult{Done: true}, nil
	}
	if scanLimit <= 0 {
		scanLimit = defaultEventPayloadCleanupScanLimit
	}
	batchCtx, cancel := context.WithTimeout(ctx, eventPayloadCleanupBatchTimeout)
	defer cancel()
	var result EventPayloadCleanupBatchResult
	err := d.mapperDB.Transaction(batchCtx, func(executor yourbatis.Executor) error {
		mapper := NewEventPayloadBlobMapper(executor)
		locked, err := mapper.TryLockCleanup(batchCtx)
		if err != nil {
			return err
		}
		if !locked {
			result = EventPayloadCleanupBatchResult{LockAcquired: false, Done: true}
			return nil
		}
		result.LockAcquired = true
		var afterUpdatedAt *time.Time
		var afterUUID *string
		if cursor != nil {
			updatedAt := cursor.UpdatedAt
			uuid := cursor.UUID
			afterUpdatedAt = &updatedAt
			afterUUID = &uuid
		}
		window, err := mapper.ListCleanupWindow(batchCtx, afterUpdatedAt, afterUUID, scanLimit)
		if err != nil {
			return err
		}
		result.Scanned = len(window)
		if len(window) == 0 {
			result.Done = true
			return nil
		}
		candidateUUIDs := make([]string, len(window))
		for i, row := range window {
			candidateUUIDs[i] = row.UUID
		}
		blobs, err := mapper.ClaimCleanup(batchCtx, candidateUUIDs, claimLimit)
		if err != nil {
			return err
		}
		jobs := NewObjectCleanupJobMapper(executor)
		for _, blob := range blobs {
			payload, err := objectCleanupJobPayload(blob.Bucket, blob.Key, "event_payload", blob.ExternalID)
			if err != nil {
				return err
			}
			if err := jobs.EnqueueObjectCleanupJob(batchCtx, blob.WorkspaceUUID, payload); err != nil {
				return err
			}
		}
		result.Claimed = len(blobs)
		result.NextCursor, result.Done = nextEventPayloadCleanupCursor(window, blobs, scanLimit, claimLimit)
		return nil
	})
	return result, err
}

func nextEventPayloadCleanupCursor(
	window []eventPayloadBlobCleanupWindowRow,
	claimed []eventPayloadBlobRow,
	scanLimit, claimLimit int,
) (*EventPayloadCleanupCursor, bool) {
	if len(window) == 0 {
		return nil, true
	}
	if len(claimed) >= claimLimit && len(claimed) > 0 {
		claimedSet := make(map[string]struct{}, len(claimed))
		for _, blob := range claimed {
			claimedSet[blob.UUID] = struct{}{}
		}
		for i := len(window) - 1; i >= 0; i-- {
			if _, ok := claimedSet[window[i].UUID]; ok {
				if i == len(window)-1 && len(window) < scanLimit {
					return nil, true
				}
				return &EventPayloadCleanupCursor{
					UpdatedAt: window[i].UpdatedAt,
					UUID:      window[i].UUID,
				}, false
			}
		}
	}
	if len(window) < scanLimit {
		return nil, true
	}
	last := window[len(window)-1]
	return &EventPayloadCleanupCursor{
		UpdatedAt: last.UpdatedAt,
		UUID:      last.UUID,
	}, false
}
