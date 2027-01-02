package db

import (
	"context"
	"time"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper SessionInputRequestMapper -sql ./session_input_request_mapper.xml -out ./session_input_request_mapper.sqlmap.gen.go -dialect postgres

type sessionInputRequestRow struct {
	Fingerprint          string `db:"fingerprint"`
	EventIDs             string `db:"event_ids"`
	SettledInputEventIDs string `db:"settled_input_event_ids"`
	HandoffCompleted     bool   `db:"handoff_completed"`
}

type pendingSessionInputRequestRow struct {
	ID                   int64  `db:"id"`
	OrganizationUUID     string `db:"organization_uuid"`
	WorkspaceUUID        string `db:"workspace_uuid"`
	SessionUUID          string `db:"session_uuid"`
	SessionExternalID    string `db:"session_external_id"`
	RequestKey           string `db:"request_key"`
	Fingerprint          string `db:"fingerprint"`
	EventIDs             string `db:"event_ids"`
	SettledInputEventIDs string `db:"settled_input_event_ids"`
	AttemptCount         int    `db:"attempt_count"`
}

type SessionInputRequestMapper interface {
	Find(ctx context.Context, session Session, request SessionInputRequest) (sessionInputRequestRow, bool, error)
	Insert(ctx context.Context, session Session, request SessionInputRequest, row sessionInputRequestRow) error
	CompleteHandoff(ctx context.Context, session Session, request SessionInputRequest) (int64, error)
	CompleteHandoffByID(ctx context.Context, id int64) (int64, error)
	CompletePendingBySession(ctx context.Context, organizationUUID, workspaceUUID, sessionUUID string) error
	CompletePendingCoveredByEvents(ctx context.Context, organizationUUID, workspaceUUID, sessionUUID, eventIDsJSON string) error
	SettleInterruptedPendingBySession(ctx context.Context, organizationUUID, workspaceUUID, sessionUUID string) error
	ClaimPendingHandoffs(ctx context.Context, now, graceCutoff, claimUntil time.Time, limit int) ([]pendingSessionInputRequestRow, error)
	RecordHandoffFailure(ctx context.Context, id int64, nextAttemptAt time.Time) error
}
