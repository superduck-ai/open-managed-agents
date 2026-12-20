package db

import (
	"context"
	"time"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper HarnessTranscriptSegmentMapper -sql ./harness_transcript_segment_mapper.xml -out ./harness_transcript_segment_mapper.sqlmap.gen.go -dialect postgres

type harnessTranscriptThreadRow struct {
	OrganizationUUID string     `db:"organization_uuid"`
	WorkspaceUUID    string     `db:"workspace_uuid"`
	SessionUUID      string     `db:"session_uuid"`
	ThreadUUID       string     `db:"thread_uuid"`
	TailSeq          int64      `db:"tail_seq"`
	SealedThroughSeq int64      `db:"sealed_through_seq"`
	IdleSince        *time.Time `db:"idle_since"`
}

type harnessTranscriptWatermarkLockRow struct {
	TailSeq          int64 `db:"tail_seq"`
	SealedThroughSeq int64 `db:"sealed_through_seq"`
}

type harnessTranscriptEntryRow struct {
	Seq       int64     `db:"entry_seq"`
	ID        string    `db:"entry_id"`
	Kind      string    `db:"entry_kind"`
	TurnUUID  *string   `db:"turn_uuid"`
	CreatedAt time.Time `db:"created_at"`
	Data      string    `db:"entry_data"`
}

type harnessTranscriptSegmentRow struct {
	UUID             string     `db:"uuid"`
	OrganizationUUID string     `db:"organization_uuid"`
	WorkspaceUUID    string     `db:"workspace_uuid"`
	SessionUUID      string     `db:"session_uuid"`
	ThreadUUID       string     `db:"thread_uuid"`
	FromSeq          int64      `db:"from_seq"`
	ToSeq            int64      `db:"to_seq"`
	EntryCount       int        `db:"entry_count"`
	Codec            string     `db:"codec"`
	Bucket           string     `db:"bucket"`
	ObjectKey        string     `db:"object_key"`
	SizeBytes        int64      `db:"size_bytes"`
	RawBytes         int64      `db:"raw_bytes"`
	SHA256           string     `db:"sha256"`
	State            string     `db:"state"`
	OwnerToken       *string    `db:"owner_token"`
	OwnerExpiresAt   *time.Time `db:"owner_expires_at"`
}

type harnessSegmentRangeRow struct {
	FromSeq int64 `db:"from_seq"`
	ToSeq   int64 `db:"to_seq"`
}

type harnessTranscriptEntrySizeRow struct {
	EntrySeq  int64 `db:"entry_seq"`
	DataBytes int64 `db:"data_bytes"`
}

type harnessPendingThreadRow struct {
	SessionUUID string `db:"session_uuid"`
	ThreadUUID  string `db:"thread_uuid"`
}

type harnessSegmentCleanupRow struct {
	UUID          string `db:"uuid"`
	WorkspaceUUID string `db:"workspace_uuid"`
	Bucket        string `db:"bucket"`
	ObjectKey     string `db:"object_key"`
	Requeued      bool   `db:"requeued"`
}

type harnessPruneStateRow struct {
	PrunedThroughSeq    int64 `db:"pruned_through_seq"`
	SealedThroughSeq    int64 `db:"sealed_through_seq"`
	CompactedThroughSeq int64 `db:"compacted_through_seq"`
	TailSeq             int64 `db:"tail_seq"`
	Idle                bool  `db:"idle"`
}

type harnessPruneLockRow struct {
	PrunedThroughSeq    int64 `db:"pruned_through_seq"`
	SealedThroughSeq    int64 `db:"sealed_through_seq"`
	CompactedThroughSeq int64 `db:"compacted_through_seq"`
	TailSeq             int64 `db:"tail_seq"`
}

type harnessEntryTimeRow struct {
	Seq       int64     `db:"entry_seq"`
	CreatedAt time.Time `db:"created_at"`
}

type harnessIdleRow struct {
	Idle bool `db:"idle"`
}

type HarnessTranscriptSegmentMapper interface {
	BeginRepeatableReadOnly(ctx context.Context) error
	ListSealCandidates(ctx context.Context, afterThreadUUID, throughThreadUUID *string, minEntries int64, idleBefore time.Time, limit int) ([]harnessTranscriptThreadRow, error)
	FindThread(ctx context.Context, sessionUUID, threadUUID string) (harnessTranscriptThreadRow, bool, error)
	LockThreadWatermarks(ctx context.Context, sessionUUID, threadUUID string) (harnessTranscriptWatermarkLockRow, bool, error)
	IsSessionActive(ctx context.Context, sessionUUID string) (bool, error)
	ListEntrySizes(ctx context.Context, sessionUUID, threadUUID string, afterSeq, upToSeq int64, limit int) ([]harnessTranscriptEntrySizeRow, error)
	ListEntriesRange(ctx context.Context, sessionUUID, threadUUID string, afterSeq, upToSeq int64, limit int) ([]harnessTranscriptEntryRow, error)
	ListExpiredPendingSegments(ctx context.Context, limit int) ([]harnessPendingThreadRow, error)
	FindPendingSegment(ctx context.Context, sessionUUID, threadUUID string) (harnessTranscriptSegmentRow, bool, error)
	ListAttachedSegmentsUpTo(ctx context.Context, sessionUUID, threadUUID string, upToSeq int64) ([]harnessTranscriptSegmentRow, error)
	ListAttachedSegmentsOverlapping(ctx context.Context, sessionUUID, threadUUID string, fromSeq, toSeq int64) ([]harnessTranscriptSegmentRow, error)
	InsertPendingSegment(ctx context.Context, seg HarnessTranscriptSegment, ownerToken string, ttlSeconds int64) error
	AttachPendingSegment(ctx context.Context, sessionUUID, threadUUID, segmentUUID, ownerToken string, expectedFromSeq int64) ([]harnessSegmentRangeRow, error)
	AdvanceSealedThroughSeq(ctx context.Context, sessionUUID, threadUUID string, fromSeq, toSeq int64) (int64, error)
	TakeOverPendingSegment(ctx context.Context, segmentUUID, newToken string, ownerTTLSeconds int64) ([]harnessTranscriptSegmentRow, error)
	AbandonPendingSegment(ctx context.Context, segmentUUID, ownerToken string, graceSeconds int64) (int64, error)
	MarkSessionSegmentsDeleting(ctx context.Context, sessionUUID string, graceSeconds int64) error
	ClaimCleanupSegments(ctx context.Context, limit int) ([]harnessSegmentCleanupRow, error)
	DeleteCompletedSegment(ctx context.Context, jobUUID string) error
	ListPruneCandidates(ctx context.Context, afterThreadUUID, throughThreadUUID *string, olderBefore time.Time, limit int) ([]harnessPendingThreadRow, error)
	FindPruneState(ctx context.Context, sessionUUID, threadUUID string) (harnessPruneStateRow, bool, error)
	ListEntryTimes(ctx context.Context, sessionUUID, threadUUID string, afterSeq, upToSeq int64, limit int) ([]harnessEntryTimeRow, error)
	BeginPrune(ctx context.Context) error
	AllowHistoryPrune(ctx context.Context) error
	FindLatestVisibleMessageInRange(ctx context.Context, sessionUUID, threadUUID string, fromSeq, toSeq int64) (harnessMessageTimeRow, bool, error)
	DeletePrunableEntries(ctx context.Context, sessionUUID, threadUUID string, fromSeq, toSeq int64) (int64, error)
	LockThreadExecutionIdle(ctx context.Context, sessionUUID, threadUUID string) (harnessIdleRow, bool, error)
	LockPruneWatermarks(ctx context.Context, sessionUUID, threadUUID string) (harnessPruneLockRow, bool, error)
	CountAttachedCoverage(ctx context.Context, sessionUUID, threadUUID string, fromSeq, toSeq int64) ([]harnessSegmentRangeRow, error)
	AdvancePrunedThroughSeq(ctx context.Context, sessionUUID, threadUUID string, fromSeq, toSeq int64, latest *time.Time) (int64, error)
}
