package db

import (
	"context"
	"encoding/json"
	"time"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper HarnessConversationMapper -sql ./harness_conversation_mapper.xml -out ./harness_conversation_mapper.sqlmap.gen.go -dialect postgres

type harnessConversationScope struct {
	OrganizationUUID string
	WorkspaceUUID    string
	SessionUUID      string
}

type harnessThreadKey struct {
	Scope harnessConversationScope
	UUID  string
}

type harnessConversationThread struct {
	ThreadUUID            string     `db:"thread_uuid"`
	RootThreadUUID        string     `db:"root_thread_uuid"`
	ParentThreadUUID      *string    `db:"parent_thread_uuid"`
	SpawnEntrySeq         *int64     `db:"spawn_entry_seq"`
	SpawnToolCallID       *string    `db:"spawn_tool_call_id"`
	Closed                bool       `db:"closed"`
	Compaction            bool       `db:"is_compaction"`
	TailSeq               int64      `db:"tail_seq"`
	CheckpointSeq         int64      `db:"checkpoint_seq"`
	CompactedThroughSeq   int64      `db:"compacted_through_seq"`
	PrunedThroughSeq      int64      `db:"pruned_through_seq"`
	LatestMessageAt       *time.Time `db:"latest_message_at"`
	PrunedLatestMessageAt *time.Time `db:"pruned_latest_message_at"`
}

type harnessWatermarkRow struct {
	TailSeq             int64           `db:"tail_seq"`
	CheckpointSeq       int64           `db:"checkpoint_seq"`
	CompactedThroughSeq int64           `db:"compacted_through_seq"`
	LatestMessageAt     *time.Time      `db:"latest_message_at"`
	ServerNow           *time.Time      `db:"server_now"`
	TokenAnchor         json.RawMessage `db:"token_anchor"`
}

type harnessWatermarkUpdateParams struct {
	TailSeq             int64
	CheckpointSeq       int64
	CompactedThroughSeq int64
	LatestMessageAt     *time.Time
	SetLatestMessageNow bool
}

type harnessSequencedEntryRow struct {
	EntrySeq  int64     `db:"entry_seq"`
	EntryID   string    `db:"entry_id"`
	EntryKind string    `db:"entry_kind"`
	TurnUUID  *string   `db:"turn_uuid"`
	EntryData string    `db:"entry_data"`
	CreatedAt time.Time `db:"created_at"`
}

type harnessMessageTimeRow struct {
	CreatedAt time.Time `db:"created_at"`
}

type HarnessConversationMapper interface {
	EnsureRoot(ctx context.Context, key harnessThreadKey) (int64, error)
	FindThread(ctx context.Context, key harnessThreadKey) (harnessConversationThread, bool, error)
	FindWatermark(ctx context.Context, key harnessThreadKey) (harnessWatermarkRow, bool, error)
	LockThread(ctx context.Context, key harnessThreadKey) (harnessConversationThread, error)
	InsertThread(ctx context.Context, key harnessThreadKey, thread harnessConversationThread) error
	LoadEntriesRange(ctx context.Context, key harnessThreadKey, afterSeq, upToSeq *int64) ([]harnessSequencedEntryRow, error)
	FindEntryByID(ctx context.Context, key harnessThreadKey, entryID string) (harnessSequencedEntryRow, bool, error)
	HasEntryID(ctx context.Context, key harnessThreadKey, entryID string) (bool, error)
	HasInvalidMessageID(ctx context.Context, key harnessThreadKey, entryIDs []string) (bool, error)
	FindRequestHeader(ctx context.Context, key harnessThreadKey) (string, bool, error)
	FindLatestCheckpoint(ctx context.Context, key harnessThreadKey) (harnessSequencedEntryRow, bool, error)
	ListCheckpointsDesc(ctx context.Context, key harnessThreadKey) ([]harnessSequencedEntryRow, error)
	FindVisibleMessageByID(ctx context.Context, key harnessThreadKey, entryID string) (string, bool, error)
	HasVisibleMessageID(ctx context.Context, key harnessThreadKey, entryID string) (bool, error)
	ListTurnMessages(ctx context.Context, key harnessThreadKey, turnUUID string) ([]string, error)
	SaveTransition(ctx context.Context, key harnessThreadKey, watermark harnessWatermarkUpdateParams, state harnessStateRow) error
	AppendInterruptedTransition(ctx context.Context, key harnessThreadKey, turnUUID *string, entryIDs, kinds, data []string, baseSeq int64, controls bool, latestMessageAt *time.Time, state harnessStateRow) (int64, error)
	AppendEntries(ctx context.Context, key harnessThreadKey, turnUUID *string, entryIDs, kinds, data []string, baseSeq int64, controls bool) (int64, error)
	UpdateWatermarks(ctx context.Context, key harnessThreadKey, params harnessWatermarkUpdateParams) error
	FindLatestVisibleMessageAt(ctx context.Context, key harnessThreadKey) (harnessMessageTimeRow, bool, error)
	AllowSessionHistoryDelete(ctx context.Context) error
	DeleteHistory(ctx context.Context, scope harnessConversationScope) error
	DeleteThreads(ctx context.Context, scope harnessConversationScope) error
}
