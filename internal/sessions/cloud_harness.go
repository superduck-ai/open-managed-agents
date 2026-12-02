package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func (h *Handler) executionRuntime(environment db.Environment) string {
	if !h.cfg.EnvironmentRunner.CloudHarness {
		return ""
	}
	var cfg struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(environment.Config, &cfg) == nil && cfg.Type == "cloud" {
		return sessioncontract.CloudHarnessRuntime
	}
	return ""
}

func validateHarnessInputs(session db.Session, events []db.SessionEvent) error {
	if session.ExecutionRuntime != sessioncontract.CloudHarnessRuntime {
		return nil
	}
	for _, event := range events {
		if len(event.Payload) > sessioncontract.HarnessInputMaxBytes {
			return errors.New("cloud harness accepts input events up to 512 KiB")
		}
		var err error
		switch event.EventType {
		case "user.message":
			_, err = sessioncontract.ParseHarnessUserInput(event.Payload)
		case "user.interrupt", "user.tool_confirmation":
			continue
		case "user.custom_tool_result":
			_, err = sessioncontract.ParseHarnessChoiceResponse(event.Payload)
		default:
			return errors.New("cloud harness accepts text messages, interrupts, tool confirmations, and answers to pending questions")
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) PublishHarnessModelEvents(ctx context.Context, codeSession db.CodeSession, lease db.HarnessTurnLease, phase db.HarnessModelPhase, payloads []json.RawMessage, completion *db.HarnessModelCompletion) error {
	session, found, err := h.db.GetSessionByUUID(ctx, lease.Ref.WorkspaceUUID, lease.Ref.SessionUUID)
	if err != nil {
		return err
	}
	if !found || session.OrganizationUUID != lease.Ref.OrganizationUUID {
		return db.ErrNotFound
	}
	var events []db.SessionEvent
	now := time.Now().UTC()
	for _, raw := range payloads {
		batch, err := h.sessionEventsFromCodeSessionPayload(ctx, session, codeSession.ExternalID, raw, now)
		if err != nil {
			return err
		}
		events = append(events, batch...)
	}
	var committed *db.HarnessModelCompletion
	if phase == db.HarnessModelEnd && completion != nil {
		committed, err = h.harnessModelCompletion(ctx, lease.Ref, *completion)
		if err != nil {
			return err
		}
	}
	events, err = h.eventPayloads.PreparePublic(ctx, session.OrganizationUUID, session.WorkspaceUUID, events)
	if err != nil {
		return err
	}
	events, err = h.db.RecordHarnessModelEvents(ctx, lease, codeSession, phase, events, committed)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(events, func(event db.SessionEvent) bool { return event.EventType == "session.status_idle" }) {
		h.codeSessions.TriggerHarnessTurnDispatch()
	}
	if slices.ContainsFunc(events, func(event db.SessionEvent) bool { return event.EventType == "session.thread_status_idle" }) {
		h.codeSessions.TriggerHarnessWake()
		h.codeSessions.TriggerHarnessTurnDispatch()
	}
	events, err = h.eventPayloads.RestorePublicPage(ctx, events)
	if err != nil {
		return err
	}
	h.publishSessionEvents(ctx, events)
	h.enqueueWebhooksForSessionEvents(ctx, session.WorkspaceUUID, session.ExternalID, events)
	return h.enforceBudgetAfterEvents(ctx, session.WorkspaceUUID, session.ExternalID, events)
}

func (h *Handler) harnessModelCompletion(ctx context.Context, ref db.HarnessTurnRef, completion db.HarnessModelCompletion) (*db.HarnessModelCompletion, error) {
	if completion.CompactionSummary != "" {
		return &completion, nil
	}
	task, _, err := h.db.HarnessTurnTask(ctx, ref)
	if err != nil || task.Kind != "" {
		return &completion, err
	}
	turn, found, err := h.db.FindHarnessTurn(ctx, ref)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, db.ErrNotFound
	}
	inputMessage, err := h.eventPayloads.RestoreHarnessTurn(ctx, turn)
	if err != nil {
		return nil, err
	}
	completion.UserText = inputMessage.Text
	return &completion, nil
}

func (h *Handler) PublishHarnessToolResult(ctx context.Context, codeSession db.CodeSession, lease db.HarnessTurnLease, taskUUID string, result sessioncontract.HarnessToolResult, payload json.RawMessage) error {
	session, events, err := h.prepareHarnessToolResultEvents(ctx, codeSession, lease.Ref, payload)
	if err != nil {
		return err
	}
	events, err = h.db.FinishHarnessTool(ctx, session.ExternalID, lease, taskUUID, result, events)
	if err != nil {
		return err
	}
	return h.fanoutHarnessToolResultEvents(ctx, session, events)
}

func (h *Handler) SettleWaitingHarnessTool(ctx context.Context, codeSession db.CodeSession, ref db.HarnessTurnRef, toolUUID string, result sessioncontract.HarnessToolResult, payload json.RawMessage) (db.HarnessToolEventSettlement, error) {
	session, events, err := h.prepareHarnessToolResultEvents(ctx, codeSession, ref, payload)
	if err != nil {
		return db.HarnessToolEventSettlement{}, err
	}
	settlement, err := h.db.SettleWaitingHarnessTool(ctx, session.ExternalID, ref, toolUUID, result, events)
	if err != nil {
		return db.HarnessToolEventSettlement{}, err
	}
	if settlement.Status == db.HarnessToolEventSettled {
		if err := h.fanoutHarnessToolResultEvents(ctx, session, settlement.Events); err != nil {
			return db.HarnessToolEventSettlement{}, err
		}
	}
	return settlement, nil
}

func (h *Handler) prepareHarnessToolResultEvents(ctx context.Context, codeSession db.CodeSession, ref db.HarnessTurnRef, payload json.RawMessage) (db.Session, []db.SessionEvent, error) {
	session, found, err := h.db.GetSessionByUUID(ctx, ref.WorkspaceUUID, ref.SessionUUID)
	if err != nil {
		return db.Session{}, nil, err
	}
	if !found || session.OrganizationUUID != ref.OrganizationUUID {
		return db.Session{}, nil, db.ErrNotFound
	}
	var events []db.SessionEvent
	if len(payload) > 0 {
		events, err = h.sessionEventsFromCodeSessionPayload(ctx, session, codeSession.ExternalID, payload, time.Now().UTC())
		if err != nil {
			return db.Session{}, nil, err
		}
		events, err = h.eventPayloads.PreparePublic(ctx, session.OrganizationUUID, session.WorkspaceUUID, events)
		if err != nil {
			return db.Session{}, nil, err
		}
	}
	return session, events, nil
}

func (h *Handler) fanoutHarnessToolResultEvents(ctx context.Context, session db.Session, events []db.SessionEvent) error {
	if len(events) == 0 {
		return nil
	}
	events, err := h.eventPayloads.RestorePublicPage(ctx, events)
	if err != nil {
		return err
	}
	h.publishSessionEvents(ctx, events)
	h.enqueueWebhooksForSessionEvents(ctx, session.WorkspaceUUID, session.ExternalID, events)
	return nil
}

func (h *Handler) PublishHarnessDelegation(ctx context.Context, code db.CodeSession, lease db.HarnessTurnLease, tool db.HarnessTool, delegation db.HarnessDelegation) error {
	events, err := h.db.StartHarnessSubagent(ctx, lease, code, tool, delegation)
	if err != nil {
		return err
	}
	h.codeSessions.TriggerHarnessTurnDispatch()
	events, err = h.eventPayloads.RestorePublicPage(ctx, events)
	if err != nil {
		return err
	}
	h.publishSessionEvents(ctx, events)
	h.enqueueWebhooksForSessionEvents(ctx, code.WorkspaceUUID, code.SessionExternalID, events)
	return nil
}
