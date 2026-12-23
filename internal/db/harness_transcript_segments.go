package db

import (
	"context"
	"time"

	"github.com/superduck-ai/yourbatis"
)

const HarnessSegmentDeleteGrace = time.Hour

const harnessSegmentResourceType = "harness_transcript_segment"

type HarnessTranscriptThread struct {
	OrganizationUUID string
	WorkspaceUUID    string
	SessionUUID      string
	ThreadUUID       string
	TailSeq          int64
	SealedThroughSeq int64
	IdleSince        *time.Time
}

type HarnessTranscriptThreadRef struct {
	SessionUUID string
	ThreadUUID  string
}

type HarnessTranscriptEntrySize struct {
	Seq       int64
	DataBytes int64
}

type HarnessTranscriptEntry struct {
	Seq       int64
	ID        string
	Kind      string
	TurnUUID  *string
	CreatedAt time.Time
	Data      string
}

type HarnessTranscriptSegment struct {
	UUID             string
	OrganizationUUID string
	WorkspaceUUID    string
	SessionUUID      string
	ThreadUUID       string
	FromSeq          int64
	ToSeq            int64
	EntryCount       int
	Codec            string
	Bucket           string
	ObjectKey        string
	SizeBytes        int64
	RawBytes         int64
	SHA256           string
	State            string
	OwnerToken       *string
	OwnerExpiresAt   *time.Time
}

type HarnessTranscriptSnapshot struct {
	SealedThroughSeq int64
	TailSeq          int64
	Segments         []HarnessTranscriptSegment
}

type HarnessPruneState struct {
	PrunedThroughSeq    int64
	SealedThroughSeq    int64
	CompactedThroughSeq int64
	TailSeq             int64
	Idle                bool
}

type HarnessTranscriptEntryTime struct {
	Seq       int64
	CreatedAt time.Time
}

func durationSeconds(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	secs := int64(d / time.Second)
	if d%time.Second != 0 {
		secs++
	}
	return secs
}

func (d *DB) ListHarnessSealCandidates(ctx context.Context, afterThreadUUID, throughThreadUUID *string, minEntries int64, idleBefore time.Time, limit int) ([]HarnessTranscriptThreadRef, error) {
	rows, err := NewHarnessTranscriptSegmentMapper(d.mapperDB).ListSealCandidates(ctx, afterThreadUUID, throughThreadUUID, minEntries, idleBefore, limit)
	if err != nil {
		return nil, err
	}
	out := make([]HarnessTranscriptThreadRef, len(rows))
	for i, row := range rows {
		out[i] = HarnessTranscriptThreadRef(row)
	}
	return out, nil
}

func (d *DB) ListExpiredPendingHarnessThreads(ctx context.Context, limit int) ([]HarnessTranscriptThreadRef, error) {
	rows, err := NewHarnessTranscriptSegmentMapper(d.mapperDB).ListExpiredPendingSegments(ctx, limit)
	if err != nil {
		return nil, err
	}
	out := make([]HarnessTranscriptThreadRef, len(rows))
	for i, row := range rows {
		out[i] = HarnessTranscriptThreadRef(row)
	}
	return out, nil
}

func (d *DB) ListHarnessTranscriptEntrySizes(ctx context.Context, sessionUUID, threadUUID string, afterSeq, upToSeq int64, limit int) ([]HarnessTranscriptEntrySize, error) {
	rows, err := NewHarnessTranscriptSegmentMapper(d.mapperDB).ListEntrySizes(ctx, sessionUUID, threadUUID, afterSeq, upToSeq, limit)
	if err != nil {
		return nil, err
	}
	out := make([]HarnessTranscriptEntrySize, len(rows))
	for i, row := range rows {
		out[i] = HarnessTranscriptEntrySize{Seq: row.EntrySeq, DataBytes: row.DataBytes}
	}
	return out, nil
}

func (d *DB) FindHarnessTranscriptThread(ctx context.Context, sessionUUID, threadUUID string) (HarnessTranscriptThread, bool, error) {
	row, found, err := NewHarnessTranscriptSegmentMapper(d.mapperDB).FindThread(ctx, sessionUUID, threadUUID)
	if err != nil || !found {
		return HarnessTranscriptThread{}, false, err
	}
	return HarnessTranscriptThread(row), true, nil
}

func (d *DB) ListHarnessTranscriptEntries(ctx context.Context, sessionUUID, threadUUID string, afterSeq, upToSeq int64, limit int) ([]HarnessTranscriptEntry, error) {
	rows, err := NewHarnessTranscriptSegmentMapper(d.mapperDB).ListEntriesRange(ctx, sessionUUID, threadUUID, afterSeq, upToSeq, limit)
	if err != nil {
		return nil, err
	}
	out := make([]HarnessTranscriptEntry, len(rows))
	for i, row := range rows {
		out[i] = HarnessTranscriptEntry(row)
	}
	return out, nil
}

func (d *DB) FindPendingHarnessSegment(ctx context.Context, sessionUUID, threadUUID string) (HarnessTranscriptSegment, bool, error) {
	row, found, err := NewHarnessTranscriptSegmentMapper(d.mapperDB).FindPendingSegment(ctx, sessionUUID, threadUUID)
	if err != nil || !found {
		return HarnessTranscriptSegment{}, false, err
	}
	return HarnessTranscriptSegment(row), true, nil
}

func (d *DB) RegisterHarnessSegment(ctx context.Context, seg HarnessTranscriptSegment, ownerTTL time.Duration) error {
	if seg.OwnerToken == nil || *seg.OwnerToken == "" || seg.FromSeq <= 0 || seg.ToSeq < seg.FromSeq {
		return ErrHarnessSegmentConflict
	}
	return d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewHarnessTranscriptSegmentMapper(executor)
		locked, found, err := mapper.LockThreadWatermarks(ctx, seg.SessionUUID, seg.ThreadUUID)
		if err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		active, err := mapper.IsSessionActive(ctx, seg.SessionUUID)
		if err != nil {
			return err
		}
		if !active {
			return ErrNotFound
		}
		if seg.FromSeq != locked.SealedThroughSeq+1 || seg.ToSeq > locked.TailSeq {
			return ErrHarnessSegmentConflict
		}
		err = mapper.InsertPendingSegment(ctx, seg, *seg.OwnerToken, durationSeconds(ownerTTL))
		if isUniqueViolation(err) {
			return ErrHarnessSegmentConflict
		}
		return err
	})
}

func (d *DB) AttachHarnessSegment(ctx context.Context, sessionUUID, threadUUID, segmentUUID, ownerToken string) error {
	return d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewHarnessTranscriptSegmentMapper(executor)
		locked, found, err := mapper.LockThreadWatermarks(ctx, sessionUUID, threadUUID)
		if err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		attachedRows, err := mapper.AttachPendingSegment(ctx, sessionUUID, threadUUID, segmentUUID, ownerToken, locked.SealedThroughSeq+1)
		if err != nil {
			return err
		}
		if len(attachedRows) != 1 {
			return ErrHarnessSegmentOwnership
		}
		attached := attachedRows[0]
		rows, err := mapper.AdvanceSealedThroughSeq(ctx, sessionUUID, threadUUID, attached.FromSeq, attached.ToSeq)
		if err != nil {
			return err
		}
		if rows != 1 {
			return ErrHarnessSegmentOwnership
		}
		return nil
	})
}

func (d *DB) TakeOverHarnessSegment(ctx context.Context, segmentUUID, newToken string, ownerTTL time.Duration) (HarnessTranscriptSegment, bool, error) {
	rows, err := NewHarnessTranscriptSegmentMapper(d.mapperDB).TakeOverPendingSegment(ctx, segmentUUID, newToken, durationSeconds(ownerTTL))
	if err != nil || len(rows) != 1 {
		return HarnessTranscriptSegment{}, false, err
	}
	return HarnessTranscriptSegment(rows[0]), true, nil
}

func (d *DB) AbandonHarnessSegment(ctx context.Context, segmentUUID, ownerToken string) error {
	rows, err := NewHarnessTranscriptSegmentMapper(d.mapperDB).AbandonPendingSegment(ctx, segmentUUID, ownerToken, durationSeconds(HarnessSegmentDeleteGrace))
	if err != nil {
		return err
	}
	if rows != 1 {
		return ErrHarnessSegmentOwnership
	}
	return nil
}

func markSessionHarnessSegmentsDeleting(ctx context.Context, executor yourbatis.Executor, sessionUUID string) error {
	return NewHarnessTranscriptSegmentMapper(executor).MarkSessionSegmentsDeleting(ctx, sessionUUID, durationSeconds(HarnessSegmentDeleteGrace))
}

func boundedBatchEnd(sizes []harnessTranscriptEntrySizeRow, budget int64) int64 {
	var total int64
	end := sizes[0].EntrySeq
	for i, item := range sizes {
		if i > 0 && budget > 0 && total+item.DataBytes > budget {
			break
		}
		total += item.DataBytes
		end = item.EntrySeq
	}
	return end
}

func (d *DB) LoadHarnessTranscriptSnapshot(ctx context.Context, sessionUUID, threadUUID string, batchBytes int64, visitTail func(HarnessTranscriptEntry) error) (HarnessTranscriptSnapshot, error) {
	const sizeBatch = 1000
	var snapshot HarnessTranscriptSnapshot
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewHarnessTranscriptSegmentMapper(executor)
		if err := mapper.BeginRepeatableReadOnly(ctx); err != nil {
			return err
		}
		thread, found, err := mapper.FindThread(ctx, sessionUUID, threadUUID)
		if err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		snapshot.SealedThroughSeq = thread.SealedThroughSeq
		snapshot.TailSeq = thread.TailSeq
		if thread.SealedThroughSeq > 0 {
			segRows, err := mapper.ListAttachedSegmentsUpTo(ctx, sessionUUID, threadUUID, thread.SealedThroughSeq)
			if err != nil {
				return err
			}
			snapshot.Segments = make([]HarnessTranscriptSegment, len(segRows))
			for i, row := range segRows {
				snapshot.Segments[i] = HarnessTranscriptSegment(row)
			}
		}
		after := thread.SealedThroughSeq
		for after < thread.TailSeq {
			sizes, err := mapper.ListEntrySizes(ctx, sessionUUID, threadUUID, after, thread.TailSeq, sizeBatch)
			if err != nil {
				return err
			}
			if len(sizes) == 0 {
				break
			}
			end := boundedBatchEnd(sizes, batchBytes)
			rows, err := mapper.ListEntriesRange(ctx, sessionUUID, threadUUID, after, end, int(end-after))
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				break
			}
			for _, row := range rows {
				if visitTail != nil {
					if err := visitTail(HarnessTranscriptEntry(row)); err != nil {
						return err
					}
				}
			}
			after = rows[len(rows)-1].Seq
		}
		return nil
	})
	if err != nil {
		return HarnessTranscriptSnapshot{}, err
	}
	return snapshot, nil
}

func (d *DB) ScheduleHarnessSegmentCleanup(ctx context.Context, limit int) (int, error) {
	requeued := 0
	err := d.mapperDB.Transaction(ctx, func(tx yourbatis.Executor) error {
		rows, err := NewHarnessTranscriptSegmentMapper(tx).ClaimCleanupSegments(ctx, limit)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.Requeued {
				requeued++
			}
			payload, err := objectCleanupJobPayload(row.Bucket, row.ObjectKey, harnessSegmentResourceType, row.UUID)
			if err != nil {
				return err
			}
			if err := NewObjectCleanupJobMapper(tx).EnqueueObjectCleanupJob(ctx, row.WorkspaceUUID, payload); err != nil {
				return err
			}
		}
		return nil
	})
	return requeued, err
}

func (d *DB) ListHarnessPruneCandidates(ctx context.Context, afterThreadUUID, throughThreadUUID *string, olderBefore time.Time, limit int) ([]HarnessTranscriptThreadRef, error) {
	rows, err := NewHarnessTranscriptSegmentMapper(d.mapperDB).ListPruneCandidates(ctx, afterThreadUUID, throughThreadUUID, olderBefore, limit)
	if err != nil {
		return nil, err
	}
	out := make([]HarnessTranscriptThreadRef, len(rows))
	for i, row := range rows {
		out[i] = HarnessTranscriptThreadRef(row)
	}
	return out, nil
}

func (d *DB) FindHarnessPruneState(ctx context.Context, sessionUUID, threadUUID string) (HarnessPruneState, bool, error) {
	row, found, err := NewHarnessTranscriptSegmentMapper(d.mapperDB).FindPruneState(ctx, sessionUUID, threadUUID)
	if err != nil || !found {
		return HarnessPruneState{}, false, err
	}
	return HarnessPruneState(row), true, nil
}

func (d *DB) ListHarnessEntryTimes(ctx context.Context, sessionUUID, threadUUID string, afterSeq, upToSeq int64, limit int) ([]HarnessTranscriptEntryTime, error) {
	rows, err := NewHarnessTranscriptSegmentMapper(d.mapperDB).ListEntryTimes(ctx, sessionUUID, threadUUID, afterSeq, upToSeq, limit)
	if err != nil {
		return nil, err
	}
	out := make([]HarnessTranscriptEntryTime, len(rows))
	for i, row := range rows {
		out[i] = HarnessTranscriptEntryTime(row)
	}
	return out, nil
}

func (d *DB) ListAttachedHarnessSegmentsOverlapping(ctx context.Context, sessionUUID, threadUUID string, fromSeq, toSeq int64) ([]HarnessTranscriptSegment, error) {
	rows, err := NewHarnessTranscriptSegmentMapper(d.mapperDB).ListAttachedSegmentsOverlapping(ctx, sessionUUID, threadUUID, fromSeq, toSeq)
	if err != nil {
		return nil, err
	}
	out := make([]HarnessTranscriptSegment, len(rows))
	for i, row := range rows {
		out[i] = HarnessTranscriptSegment(row)
	}
	return out, nil
}

func coversRange(ranges []harnessSegmentRangeRow, fromSeq, toSeq int64) bool {
	if len(ranges) == 0 || ranges[0].FromSeq > fromSeq {
		return false
	}
	covered := ranges[0].ToSeq
	for _, r := range ranges[1:] {
		if r.FromSeq > covered+1 {
			return false
		}
		if r.ToSeq > covered {
			covered = r.ToSeq
		}
	}
	return covered >= toSeq
}

func (d *DB) PruneHarnessEntries(ctx context.Context, sessionUUID, threadUUID string, fromSeq, toSeq int64) error {
	if fromSeq <= 0 || toSeq < fromSeq {
		return ErrHarnessPruneBlocked
	}
	wantRows := toSeq - fromSeq + 1
	return d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewHarnessTranscriptSegmentMapper(executor)
		if err := mapper.BeginPrune(ctx); err != nil {
			return err
		}
		if err := mapper.AllowHistoryPrune(ctx); err != nil {
			return err
		}
		latestRow, hasLatest, err := mapper.FindLatestVisibleMessageInRange(ctx, sessionUUID, threadUUID, fromSeq, toSeq)
		if err != nil {
			return err
		}
		var latest *time.Time
		if hasLatest {
			ts := latestRow.CreatedAt
			latest = &ts
		}
		deleted, err := mapper.DeletePrunableEntries(ctx, sessionUUID, threadUUID, fromSeq, toSeq)
		if err != nil {
			return err
		}
		if deleted != wantRows {
			return ErrHarnessPruneBlocked
		}
		idleRow, hasState, err := mapper.LockThreadExecutionIdle(ctx, sessionUUID, threadUUID)
		if err != nil {
			return err
		}
		if hasState && !idleRow.Idle {
			return ErrHarnessPruneBlocked
		}
		wm, found, err := mapper.LockPruneWatermarks(ctx, sessionUUID, threadUUID)
		if err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		if wm.PrunedThroughSeq != fromSeq-1 || toSeq > min(wm.SealedThroughSeq, wm.CompactedThroughSeq) {
			return ErrHarnessPruneBlocked
		}
		coverage, err := mapper.CountAttachedCoverage(ctx, sessionUUID, threadUUID, fromSeq, toSeq)
		if err != nil {
			return err
		}
		if !coversRange(coverage, fromSeq, toSeq) {
			return ErrHarnessPruneBlocked
		}
		updated, err := mapper.AdvancePrunedThroughSeq(ctx, sessionUUID, threadUUID, fromSeq, toSeq, latest)
		if err != nil {
			return err
		}
		if updated != 1 {
			return ErrHarnessPruneBlocked
		}
		return nil
	})
}

func IsHarnessPruneContention(err error) bool {
	pgErr, ok := postgresError(err)
	return ok && (pgErr.Code == "55P03" || pgErr.Code == "40P01" || pgErr.Code == "40001")
}
