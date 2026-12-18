package db

import (
	"context"
	"encoding/json"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

const (
	harnessTurnQueued  = "queued"
	harnessTurnClaimed = "claimed"
)

type HarnessTurnMessage struct {
	EventExternalID string                                    `json:"event_external_id,omitempty"`
	Text            string                                    `json:"text,omitempty"`
	Blocks          []sessioncontract.HarnessUserContentBlock `json:"blocks,omitempty"`
	Metadata        json.RawMessage                           `json:"metadata,omitempty"`
	PayloadBlobUUID *string                                   `json:"payload_blob_uuid,omitempty"`
	LegacyEvent     json.RawMessage                           `json:"legacy_event,omitempty"`
	TraceParent     string                                    `json:"trace_parent,omitempty"`
	TraceState      string                                    `json:"trace_state,omitempty"`
}

type HarnessTurn struct {
	Ref         HarnessTurnRef
	Message     HarnessTurnMessage
	State       string
	PublishedAt *time.Time
}

func (t HarnessTurn) PendingPublication() bool {
	return t.State == harnessTurnQueued && t.PublishedAt == nil
}

func harnessTurnRef(session Session, turnUUID string) HarnessTurnRef {
	return HarnessTurnRef{
		UUID:             turnUUID,
		OrganizationUUID: session.OrganizationUUID,
		WorkspaceUUID:    session.WorkspaceUUID,
		SessionUUID:      session.UUID,
		ThreadUUID:       session.UUID,
	}
}

func enqueueHarnessTurnTx(ctx context.Context, mapper HarnessTurnMapper, session Session, event SessionEvent) error {
	if session.ExecutionRuntime != sessioncontract.CloudHarnessRuntime || event.EventType != "user.message" {
		return nil
	}
	message := HarnessTurnMessage{EventExternalID: event.ExternalID, PayloadBlobUUID: event.PayloadBlobUUID}
	if event.TraceParent != nil {
		message.TraceParent = *event.TraceParent
	}
	if event.TraceState != nil {
		message.TraceState = *event.TraceState
	}
	if event.PayloadBlobUUID == nil {
		input, err := sessioncontract.ParseHarnessUserInput(event.Payload)
		if err != nil {
			return err
		}
		message.Text, message.Blocks, message.Metadata = input.Text, input.Blocks, input.Metadata
	}
	raw, err := json.Marshal(message)
	if err != nil {
		return err
	}
	return insertHarnessTurnCheckedTx(ctx, mapper, harnessTurnInsertParams{
		Ref:          harnessTurnRef(session, event.UUID),
		InputMessage: string(raw),
		CreatedAt:    event.CreatedAt,
	})
}

func insertHarnessTurnCheckedTx(ctx context.Context, mapper HarnessTurnMapper, params harnessTurnInsertParams) error {
	queued, err := mapper.CountQueuedForSession(ctx, params.Ref.SessionUUID, sessioncontract.HarnessMaxQueuedTurnsPerSession)
	if err != nil {
		return err
	}
	if queued >= sessioncontract.HarnessMaxQueuedTurnsPerSession {
		return ErrHarnessTurnQueueFull
	}
	return mapper.Insert(ctx, params)
}

func (r harnessTurnQueueRow) turn() (HarnessTurn, error) {
	turn := HarnessTurn{
		Ref: HarnessTurnRef{
			UUID:             r.TurnUUID,
			SessionUUID:      r.SessionUUID,
			ThreadUUID:       r.ThreadUUID,
			OrganizationUUID: r.OrganizationUUID,
			WorkspaceUUID:    r.WorkspaceUUID,
		},
		State:       r.State,
		PublishedAt: r.PublishedAt,
	}
	err := json.Unmarshal(r.InputMessage, &turn.Message)
	return turn, err
}

func (r harnessSessionTurnRow) turn(scope HarnessTurnRef) (HarnessTurn, error) {
	turn := HarnessTurn{
		Ref: HarnessTurnRef{
			UUID:             r.TurnUUID,
			SessionUUID:      r.SessionUUID,
			ThreadUUID:       r.ThreadUUID,
			OrganizationUUID: scope.OrganizationUUID,
			WorkspaceUUID:    scope.WorkspaceUUID,
		},
		State:       r.State,
		PublishedAt: r.PublishedAt,
	}
	err := json.Unmarshal(r.InputMessage, &turn.Message)
	return turn, err
}

func decodeHarnessTurns(rows []harnessTurnQueueRow, err error) ([]HarnessTurn, error) {
	if err != nil {
		return nil, err
	}
	turns := make([]HarnessTurn, len(rows))
	for i, row := range rows {
		turns[i], err = row.turn()
		if err != nil {
			return nil, err
		}
	}
	return turns, nil
}

func decodeHarnessSessionTurns(scope HarnessTurnRef, rows []harnessSessionTurnRow, err error) ([]HarnessTurn, error) {
	if err != nil {
		return nil, err
	}
	turns := make([]HarnessTurn, len(rows))
	for i, row := range rows {
		turns[i], err = row.turn(scope)
		if err != nil {
			return nil, err
		}
	}
	return turns, nil
}

func (d *DB) FindHarnessTurn(ctx context.Context, ref HarnessTurnRef) (HarnessTurn, bool, error) {
	ref = ref.normalized()
	row, found, err := NewHarnessTurnMapper(d.mapperDB).Find(ctx, ref)
	if err != nil || !found {
		return HarnessTurn{}, found, err
	}
	turn, err := row.turn(ref)
	return turn, true, err
}

func (d *DB) FindDispatchableHarnessTurn(ctx context.Context, ref HarnessTurnRef) (HarnessTurn, bool, error) {
	ref = ref.normalized()
	row, found, err := NewHarnessTurnMapper(d.mapperDB).FindDispatchable(ctx, ref)
	if err != nil || !found {
		return HarnessTurn{}, found, err
	}
	turn, err := row.turn(ref)
	return turn, true, err
}

func (d *DB) ListDispatchableHarnessTurns(ctx context.Context, limit int) ([]HarnessTurn, error) {
	return decodeHarnessTurns(NewHarnessTurnMapper(d.mapperDB).ListDispatchable(ctx, 0, nil, nil, nil, limit))
}

func (d *DB) ListSessionDispatchableHarnessTurns(ctx context.Context, scope HarnessTurnRef, limit int) ([]HarnessTurn, error) {
	return decodeHarnessTurns(NewHarnessTurnMapper(d.mapperDB).ListDispatchable(ctx, 0, nil, nil, &scope, limit))
}

func (d *DB) NextDispatchableHarnessTurns(ctx context.Context, limit int, createdBefore time.Time, scan *HarnessDispatchScan) ([]HarnessTurn, error) {
	rows, err := NewHarnessTurnMapper(d.mapperDB).ListDispatchable(ctx, scan.after, scan.through, &createdBefore, nil, limit)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		*scan = HarnessDispatchScan{}
		return nil, nil
	}
	last := rows[len(rows)-1]
	scan.advance(last.Position, last.Ceiling, len(rows) == limit)
	return decodeHarnessTurns(rows, nil)
}

func (d *DB) MarkHarnessTurnPublished(ctx context.Context, ref HarnessTurnRef) error {
	return NewHarnessTurnMapper(d.mapperDB).MarkPublished(ctx, ref.normalized())
}

func (d *DB) UpdateHarnessTurnInputMessage(ctx context.Context, ref HarnessTurnRef, message HarnessTurnMessage) error {
	raw, err := json.Marshal(message)
	if err != nil {
		return err
	}
	return NewHarnessTurnMapper(d.mapperDB).UpdateInputMessage(ctx, ref.normalized(), string(raw))
}
