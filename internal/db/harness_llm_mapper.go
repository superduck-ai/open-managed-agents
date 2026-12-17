package db

import (
	"context"
	"encoding/json"
	"time"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper HarnessLLMMapper -sql ./harness_llm_mapper.xml -out ./harness_llm_mapper.sqlmap.gen.go -dialect postgres

type tokenSessionRow struct {
	UUID             string     `db:"uuid"`
	OrganizationUUID string     `db:"organization_uuid"`
	Status           string     `db:"status"`
	Runtime          string     `db:"execution_runtime"`
	ArchivedAt       *time.Time `db:"archived_at"`
	Budget           []byte     `db:"budget"`
	BudgetReachedAt  *time.Time `db:"budget_reached_at"`
	BudgetRemovedAt  *time.Time `db:"budget_removed_at"`
	Usage            []byte     `db:"usage"`
}

type tokenAttemptRow struct {
	Price json.RawMessage `db:"price_snapshot"`
	Usage json.RawMessage `db:"token_usage"`
	State string          `db:"token_state"`
}

type tokenSettlement struct {
	FirstPrice              json.RawMessage
	State, Outcome, Pricing string
	Cost                    *string
	Usage                   json.RawMessage
	Input, Output           *int64
}

type costRollupRow struct {
	Count    int64  `db:"attempts"`
	Amount   string `db:"amount"`
	Searches int64  `db:"web_search_requests"`
	Model    string `db:"model_base"`
	Tool     string `db:"tool_base"`
	Delta    string `db:"model_delta"`
}

type tokenSessionKey struct {
	WorkspaceUUID string `db:"workspace_uuid"`
	SessionID     string `db:"session_external_id"`
}
type tokenCandidate struct {
	Locked        bool   `db:"locked"`
	WorkspaceUUID string `db:"workspace_uuid"`
	SessionUUID   string `db:"session_uuid"`
	SessionID     string `db:"session_external_id"`
}

type tokenRecoveryRow struct {
	UUID       string          `db:"uuid"`
	ThreadUUID string          `db:"thread_uuid"`
	StartID    string          `db:"start_event_id"`
	EventID    string          `db:"settlement_event_id"`
	Model      string          `db:"model"`
	Price      json.RawMessage `db:"price_snapshot"`
	Usage      json.RawMessage `db:"token_usage"`
	Observed   time.Time       `db:"observed_at"`
	State      string          `db:"token_state"`
}
type recoveryWrite struct {
	OrganizationUUID string
	WorkspaceUUID    string
	SessionUUID      string
	ThreadUUID       string
	Entries          json.RawMessage
}

type HarnessLLMMapper interface {
	BeginRecovery(ctx context.Context) error
	UndoRecovery(ctx context.Context) error
	ReleaseRecovery(ctx context.Context) error
	RotateRecovery(ctx context.Context, workspaceUUID, sessionUUID, attemptUUID string) (int64, error)
	WriteRecovery(ctx context.Context, batch recoveryWrite) (int64, error)
	LockTokenSession(ctx context.Context, workspaceUUID, sessionID string) (tokenSessionRow, bool, error)
	TryLockTokenSession(ctx context.Context, workspaceUUID, sessionID string) (tokenSessionRow, bool, error)
	ListRecovery(ctx context.Context, after *tokenCandidate, limit int, probe bool) ([]tokenCandidate, error)
	LockRecovery(ctx context.Context, workspaceUUID, sessionUUID string, limit int, skipBusy bool) ([]tokenRecoveryRow, error)
	CorrectEvent(ctx context.Context, event SessionEvent) (int64, error)
	CorrectRecord(ctx context.Context, record UsageRecord) (int64, error)
	Arm(ctx context.Context, a HarnessLLMAttempt, price json.RawMessage) (int64, error)
	LockAttempt(ctx context.Context, a HarnessLLMAttempt) (tokenAttemptRow, bool, error)
	ReplayBusy(ctx context.Context, a HarnessLLMAttempt) (bool, error)
	Observe(ctx context.Context, a HarnessLLMAttempt, e tokenSettlement) (int64, error)
	LockCosts(ctx context.Context, workspaceUUID, sessionUUID string) (costRollupRow, error)
	SaveCosts(ctx context.Context, workspaceUUID, sessionUUID, model, tool string, searches int64) error
}
