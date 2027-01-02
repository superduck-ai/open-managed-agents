package db

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"time"

	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/yourbatis"
)

type CodeSessionInterruptScope struct {
	EventID   string
	ThreadID  string
	CreatedAt time.Time
}

type CodeSessionHandoffOptions struct {
	CompletedToolID       string
	PrimaryThreadID       string
	Interrupts            []CodeSessionInterruptScope
	BatchMessageIDs       []string
	TrackedInputEventIDs  []string
	WorkerTraceParent     *string
	WakeWithoutInterrupts bool
}

type ActiveCodeSessionHandoffPlan struct {
	CodeSession          CodeSession
	SupersededInterrupts map[string]bool
}

type ManagedAgentActivationTx struct {
	codeSessionMapper  CodeSessionMapper
	sessionMapper      SessionMapper
	sessionEventMapper SessionEventMapper
}

func (d *DB) WithManagedAgentActivationTx(
	ctx context.Context,
	fn func(ManagedAgentActivationTx) error,
) error {
	return d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		return fn(ManagedAgentActivationTx{
			codeSessionMapper:  NewCodeSessionMapper(executor),
			sessionMapper:      NewSessionMapper(executor),
			sessionEventMapper: NewSessionEventMapper(executor),
		})
	})
}

func (d *DB) IsInterruptSuperseded(
	ctx context.Context,
	workspaceUUID string,
	sessionUUID string,
	interruptEventID string,
	threadID string,
	excludeExternalIDs []string,
) (bool, error) {
	if interruptEventID == "" {
		return false, nil
	}
	_, stale, err := NewSessionEventMapper(d.mapperDB).HasNewerTurnAfterInterrupt(
		ctx, workspaceUUID, sessionUUID, interruptEventID, threadID, excludeExternalIDs,
	)
	return stale, err
}

func (d *DB) PrepareActiveCodeSessionHandoff(
	ctx context.Context,
	codeSessionExternalID string,
	options CodeSessionHandoffOptions,
) (ActiveCodeSessionHandoffPlan, error) {
	row, found, err := NewCodeSessionMapper(d.mapperDB).FindByExternalID(ctx, codeSessionExternalID)
	if err != nil {
		return ActiveCodeSessionHandoffPlan{}, err
	}
	if !found {
		return ActiveCodeSessionHandoffPlan{}, ErrNotFound
	}
	if row.Status != "active" {
		return ActiveCodeSessionHandoffPlan{}, ErrInvalidState
	}
	_, superseded, err := filterActiveInterruptsTx(ctx, d.mapperDB, row, options.Interrupts, options.BatchMessageIDs)
	if err != nil {
		return ActiveCodeSessionHandoffPlan{}, err
	}
	return ActiveCodeSessionHandoffPlan{
		CodeSession:          row.session(),
		SupersededInterrupts: superseded,
	}, nil
}

func (d *DB) CompleteActiveCodeSessionHandoff(
	ctx context.Context,
	codeSessionExternalID string,
	options CodeSessionHandoffOptions,
	validate func(CodeSession) error,
) (CodeSession, bool, error) {
	var locked CodeSession
	woke := false
	err := d.withLockedCodeSession(ctx, codeSessionExternalID, func(executor yourbatis.Executor, row codeSessionRow) error {
		if row.Status != "active" {
			return ErrInvalidState
		}
		session := row.session()
		if validate != nil {
			if err := validate(session); err != nil {
				return err
			}
		}
		activeInterrupts, _, err := filterActiveInterruptsTx(ctx, executor, row, options.Interrupts, options.BatchMessageIDs)
		if err != nil {
			return err
		}
		mapper := NewCodeSessionMapper(executor)
		if options.CompletedToolID != "" {
			if err := mapper.ClearToolPermissionRequest(ctx, row.WorkspaceUUID, row.ExternalID, options.CompletedToolID); err != nil {
				return err
			}
		}
		if len(activeInterrupts) > 0 {
			if err := clearInterruptedToolRequestsTx(ctx, mapper, row, options.PrimaryThreadID, activeInterrupts); err != nil {
				return err
			}
		}
		shouldWake := options.WorkerTraceParent != nil && (options.WakeWithoutInterrupts || len(options.Interrupts) == 0 || len(activeInterrupts) > 0)
		if shouldWake && len(activeInterrupts) == 0 && len(options.TrackedInputEventIDs) > 0 {
			unprocessed, err := hasUnprocessedTrackedInputsTx(ctx, executor, row.WorkspaceUUID, row.SessionUUID, options.TrackedInputEventIDs)
			if err != nil {
				return err
			}
			shouldWake = unprocessed
		}
		if shouldWake {
			if err := requestCodeSessionWorker(ctx, executor, row.OrganizationUUID, row.WorkspaceUUID, row.ExternalID, *options.WorkerTraceParent); err != nil {
				return err
			}
			woke = true
		}
		locked = session
		return nil
	})
	return locked, woke, err
}

func hasUnprocessedTrackedInputsTx(ctx context.Context, executor yourbatis.Executor, workspaceUUID, sessionUUID string, trackedIDs []string) (bool, error) {
	uniqueIDs := make([]string, 0, len(trackedIDs))
	for _, id := range trackedIDs {
		if id != "" && !slices.Contains(uniqueIDs, id) {
			uniqueIDs = append(uniqueIDs, id)
		}
	}
	if len(uniqueIDs) == 0 {
		return true, nil
	}
	processedCount, err := NewSessionEventMapper(executor).CountProcessedTrackedInputs(ctx, workspaceUUID, sessionUUID, uniqueIDs)
	if err != nil {
		return false, err
	}
	return processedCount < int64(len(uniqueIDs)), nil
}

func filterActiveInterruptsTx(
	ctx context.Context,
	executor yourbatis.Executor,
	row codeSessionRow,
	interrupts []CodeSessionInterruptScope,
	batchMessageIDs []string,
) ([]CodeSessionInterruptScope, map[string]bool, error) {
	if len(interrupts) == 0 {
		return nil, nil, nil
	}
	eventMapper := NewSessionEventMapper(executor)
	active := make([]CodeSessionInterruptScope, 0, len(interrupts))
	var superseded map[string]bool
	for _, scope := range interrupts {
		if scope.EventID != "" {
			_, stale, err := eventMapper.HasNewerTurnAfterInterrupt(ctx, row.WorkspaceUUID, row.SessionUUID, scope.EventID, scope.ThreadID, batchMessageIDs)
			if err != nil {
				return nil, nil, err
			}
			if stale {
				if superseded == nil {
					superseded = make(map[string]bool)
				}
				superseded[scope.EventID] = true
				continue
			}
		}
		active = append(active, scope)
	}
	return active, superseded, nil
}

func clearInterruptedToolRequestsTx(
	ctx context.Context,
	mapper CodeSessionMapper,
	row codeSessionRow,
	primaryThreadID string,
	interrupts []CodeSessionInterruptScope,
) error {
	metadata := row.WorkerExternalMetadata
	removedRequestIDs := make([]string, 0)
	for _, scope := range interrupts {
		var removed []string
		var err error
		metadata, removed, err = maevents.ClearPendingToolRequestsBefore(metadata, primaryThreadID, scope.ThreadID, scope.CreatedAt)
		if err != nil {
			return err
		}
		removedRequestIDs = append(removedRequestIDs, removed...)
	}
	if len(metadata) == 0 {
		metadata = []byte("{}")
	}
	remaining, err := maevents.PendingToolEventIDs(metadata, primaryThreadID, "")
	if err != nil {
		return err
	}
	clearDetails := len(remaining) == 0 || requiresActionDetailsMatchRemoved(row.WorkerRequiresActionDetails, removedRequestIDs)
	changed := !bytes.Equal(metadata, row.WorkerExternalMetadata)
	hasDetails := len(row.WorkerRequiresActionDetails) > 0 && !rawIsJSONNull(row.WorkerRequiresActionDetails)
	if changed || (clearDetails && hasDetails) {
		if _, err := mapper.UpdateWorkerToolMetadata(ctx, row.WorkspaceUUID, row.ExternalID, metadata, clearDetails); err != nil {
			return err
		}
	}
	return nil
}

func requiresActionDetailsMatchRemoved(raw []byte, removedRequestIDs []string) bool {
	if len(raw) == 0 || rawIsJSONNull(raw) || len(removedRequestIDs) == 0 {
		return false
	}
	var details struct {
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(raw, &details); err != nil {
		return false
	}
	return details.RequestID != "" && slices.Contains(removedRequestIDs, details.RequestID)
}

// ListSessionEventsForActivation returns complete public history in insertion order.
func (tx ManagedAgentActivationTx) ListSessionEventsForActivation(
	ctx context.Context,
	session Session,
) ([]SessionEvent, error) {
	rows, err := tx.sessionEventMapper.ListSessionEventsForActivation(
		ctx,
		session.OrganizationUUID,
		session.WorkspaceUUID,
		session.UUID,
	)
	if err != nil {
		return nil, err
	}
	events := make([]SessionEvent, len(rows))
	for i, row := range rows {
		events[i] = row.event()
	}
	return events, nil
}
