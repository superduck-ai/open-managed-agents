package db

import (
	"context"
	"time"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper HarnessTurnMapper -sql ./harness_turn_mapper.xml -out ./harness_turn_mapper.sqlmap.gen.go -dialect postgres

type harnessTurnInsertParams struct {
	Ref                HarnessTurnRef
	ParentTurnUUID     *string
	DelegationToolUUID *string
	InputMessage       string
	CreatedAt          time.Time
}

type harnessTurnQueueRow struct {
	Position           int64      `db:"position"`
	Ceiling            int64      `db:"ceiling"`
	TurnUUID           string     `db:"turn_uuid"`
	SessionUUID        string     `db:"session_uuid"`
	ThreadUUID         string     `db:"thread_uuid"`
	OrganizationUUID   string     `db:"organization_uuid"`
	WorkspaceUUID      string     `db:"workspace_uuid"`
	ParentTurnUUID     *string    `db:"parent_turn_uuid"`
	DelegationToolUUID *string    `db:"delegation_tool_uuid"`
	InputMessage       []byte     `db:"input_message"`
	State              string     `db:"state"`
	PublishedAt        *time.Time `db:"published_at"`
}

type harnessSessionTurnRow struct {
	TurnUUID           string     `db:"turn_uuid"`
	SessionUUID        string     `db:"session_uuid"`
	ThreadUUID         string     `db:"thread_uuid"`
	ParentTurnUUID     *string    `db:"parent_turn_uuid"`
	DelegationToolUUID *string    `db:"delegation_tool_uuid"`
	InputMessage       []byte     `db:"input_message"`
	State              string     `db:"state"`
	PublishedAt        *time.Time `db:"published_at"`
}

type harnessTurnBatchParams struct {
	SessionUUIDs []string
	ThreadUUIDs  []string
	TurnUUIDs    []string
}

type harnessTurnInsertResult struct {
	Dispatchable bool `db:"dispatchable"`
	HasPriorTurn bool `db:"has_prior_turn"`
}

type HarnessTurnMapper interface {
	Insert(ctx context.Context, params harnessTurnInsertParams) error
	InsertChecked(ctx context.Context, params harnessTurnInsertParams, limit int) (harnessTurnInsertResult, bool, error)
	CountQueuedForSession(ctx context.Context, sessionUUID string, limit int) (int, error)
	Find(ctx context.Context, ref HarnessTurnRef) (harnessSessionTurnRow, bool, error)
	FindFirstPending(ctx context.Context, ref HarnessTurnRef) (string, bool, error)
	FindDispatchable(ctx context.Context, ref HarnessTurnRef) (harnessSessionTurnRow, bool, error)
	ListDispatchable(ctx context.Context, after int64, through *int64, createdBefore *time.Time, scope *HarnessTurnRef, limit int) ([]harnessTurnQueueRow, error)
	ListDispatchableForSession(ctx context.Context, ref HarnessTurnRef) ([]harnessSessionTurnRow, error)
	ListQueuedChildren(ctx context.Context, sessionUUID string) ([]harnessSessionTurnRow, error)
	MarkPublished(ctx context.Context, ref HarnessTurnRef) error
	MarkPublishedBatch(ctx context.Context, params harnessTurnBatchParams) error
	UpdateInputMessage(ctx context.Context, ref HarnessTurnRef, inputMessage, state string) (int64, error)
	SetQueuedState(ctx context.Context, ref HarnessTurnRef, state string) (int64, error)
	Delete(ctx context.Context, ref HarnessTurnRef) error
	DeleteQueued(ctx context.Context, ref HarnessTurnRef) (int64, error)
	DeleteByThread(ctx context.Context, sessionUUID, threadUUID string) error
	DeleteBySession(ctx context.Context, ref HarnessTurnRef) error
}
