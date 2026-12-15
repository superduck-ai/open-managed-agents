package db

import (
	"context"
	"math/big"
	"slices"
	"time"
	"uuid"

	"github.com/superduck-ai/open-managed-agents/internal/ids"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/yourbatis"
)

type SessionEventChanges struct {
	Replayed                 bool
	InputHandoffCompleted    bool
	HarnessEvaluated         bool
	HarnessActive            bool
	Events                   []SessionEvent
	SettledInputEventIDs     []string
	RetiredCodeSessionIDs    []string
	HarnessControlSignals    []HarnessControlSignal
	DispatchableHarnessTurns []HarnessTurn
}

func (c SessionEventChanges) WorkerInputEvents() []SessionEvent {
	return slices.DeleteFunc(slices.Clone(c.Events), func(event SessionEvent) bool {
		if event.CrossPostedCopy {
			return true
		}
		tracked := event.EventType == "user.message" || event.EventType == "user.tool_confirmation"
		return c.Replayed && tracked && !event.ProcessedAt.IsZero() || event.EventType == "user.interrupt" && slices.Contains(c.SettledInputEventIDs, event.ExternalID)
	})
}

type SessionRemoval struct {
	Session            Session
	SessionRetired     bool
	ArchivedThreadUUID string
	CodeSessionIDs     []string
	StatusEvents       []SessionEvent
}

func prepareSessionRemovalTx(ctx context.Context, executor yourbatis.Executor, workspaceUUID, sessionID string, archive bool, usdPerHour *big.Rat) (SessionRemoval, error) {
	session, err := lockSessionForEvents(ctx, NewSessionMapper(executor), workspaceUUID, sessionID)
	if err != nil {
		return SessionRemoval{}, err
	}
	if (archive || session.ExecutionRuntime == sessioncontract.CloudHarnessRuntime) && session.Status == "running" {
		return SessionRemoval{}, ErrInvalidState
	}
	if session.Status != "running" && session.Status != "rescheduling" && (!archive || session.Status != "idle") {
		return SessionRemoval{}, nil
	}
	codeSessions := NewCodeSessionMapper(executor)
	worker, found, err := codeSessions.LockLatestInputState(ctx, workspaceUUID, session.UUID)
	if err != nil {
		return SessionRemoval{}, err
	}
	var removal SessionRemoval
	if found && session.Status != "idle" && worker.Status != "terminated" && worker.WorkerTurnStarted {
		return SessionRemoval{}, ErrInvalidState
	}
	eventID, err := ids.New("sevt_")
	if err != nil {
		return SessionRemoval{}, err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	result, err := insertSessionEventsTx(ctx, executor, session, []SessionEvent{{
		UUID: uuid.NewV4().String(), ExternalID: eventID, EventType: "session.status_terminated", CreatedAt: now, ProcessedAt: now,
	}}, usdPerHour)
	removal.StatusEvents = result.Events
	return removal, err
}

func (d *DB) retireSessionWorkersTx(ctx context.Context, executor yourbatis.Executor, removal *SessionRemoval) error {
	session := removal.Session
	if err := NewEnvironmentWorkMapper(executor).StopWithoutSandbox(ctx, session.OrganizationUUID, session.WorkspaceUUID, session.UUID); err != nil {
		return err
	}
	ids, err := NewCodeSessionMapper(executor).TerminateBySession(ctx, session.OrganizationUUID, session.WorkspaceUUID, session.UUID)
	if err != nil {
		return err
	}
	removal.CodeSessionIDs = ids
	removal.SessionRetired = true
	return nil
}

func (d *DB) IsSessionRetired(ctx context.Context, organizationUUID, workspaceUUID, sessionUUID string) (bool, error) {
	return NewSessionMapper(d.mapperDB).IsRetired(ctx, organizationUUID, workspaceUUID, sessionUUID)
}
