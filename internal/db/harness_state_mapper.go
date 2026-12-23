package db

import (
	"context"
	"encoding/json"
	"time"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper HarnessStateMapper -sql ./harness_state_mapper.xml -out ./harness_state_mapper.sqlmap.gen.go -dialect postgres

type harnessStateRow struct {
	TailSeq            int64           `db:"tail_seq"`
	Version            uint64          `db:"version"`
	Metadata           *string         `db:"metadata"`
	PendingUserChoices json.RawMessage `db:"pending_user_choices"`
	TokenAnchor        json.RawMessage `db:"token_anchor"`
}

type harnessLockedStateRow struct {
	TailSeq               int64           `db:"tail_seq"`
	CheckpointSeq         int64           `db:"checkpoint_seq"`
	CompactedThroughSeq   int64           `db:"compacted_through_seq"`
	LatestMessageAt       *time.Time      `db:"latest_message_at"`
	PrunedLatestMessageAt *time.Time      `db:"pruned_latest_message_at"`
	Version               uint64          `db:"version"`
	Metadata              *string         `db:"metadata"`
	PendingUserChoices    json.RawMessage `db:"pending_user_choices"`
	TokenAnchor           json.RawMessage `db:"token_anchor"`
}

type HarnessStateMapper interface {
	FindState(ctx context.Context, key harnessThreadKey) (harnessStateRow, bool, error)
	LockState(ctx context.Context, key harnessThreadKey) (harnessLockedStateRow, error)
	SaveState(ctx context.Context, key harnessThreadKey, state harnessStateRow) error
	DeleteStates(ctx context.Context, scope harnessConversationScope) error
}
