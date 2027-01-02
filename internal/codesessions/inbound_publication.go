package codesessions

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry"
	"github.com/superduck-ai/open-managed-agents/internal/workerevents"
)

const workerPublicationTimeout = time.Minute

type inboundPublicationBatch struct {
	service           *Service
	events            []preparedInboundEvent
	interruptEventIDs []string
	attempted         []bool
	brainUserInput    bool
}

func (b *inboundPublicationBatch) publish(ctx context.Context) error {
	return b.publishSkipping(ctx, nil)
}

func (b *inboundPublicationBatch) publishSkipping(ctx context.Context, supersededInterrupts map[string]bool) error {
	if len(b.attempted) < len(b.events) {
		b.attempted = make([]bool, len(b.events))
	}
	for i, event := range b.events {
		if i < len(b.interruptEventIDs) && b.interruptEventIDs[i] != "" && supersededInterrupts[b.interruptEventIDs[i]] {
			continue
		}
		b.attempted[i] = true
		err := b.service.publishPreparedInboundEvent(ctx, event)
		if err != nil && b.brainUserInput && event.envelope.EventType == "user" && ctx.Err() == nil {
			err = b.service.publishPreparedInboundEvent(ctx, event)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (b *inboundPublicationBatch) cleanupUnpublished(ctx context.Context) {
	for i, event := range b.events {
		if i < len(b.attempted) && b.attempted[i] {
			continue
		}
		b.service.triggerPayloadCleanupNow(ctx, event.cleanupJobID)
	}
}

var errPendingToolRequestMissing = errors.New("pending tool request missing")

func (s *Service) publishControlResponse(ctx context.Context, codeSessionID string, workerEpoch int64, payload []byte, source, seed, completedToolID string, wake bool, expectedRequest *toolPermissionRequest, inputEventID string) error {
	ctx, cancel := context.WithTimeout(ctx, workerPublicationTimeout)
	defer cancel()
	codeSession, found, err := s.db.GetCodeSession(ctx, codeSessionID)
	if err != nil {
		return err
	}
	if !found {
		return db.ErrNotFound
	}
	if codeSession.Status != "active" {
		return db.ErrInvalidState
	}
	primaryThreadID := ""
	if expectedRequest != nil && codeSession.SessionExternalID != "" {
		primary, primaryFound, lookupErr := s.db.GetPrimarySessionThreadExternalID(ctx, codeSession.WorkspaceUUID, codeSession.SessionExternalID)
		if lookupErr != nil {
			return lookupErr
		}
		if primaryFound {
			primaryThreadID = primary
		}
	}
	prepared, err := s.prepareInboundEvent(ctx, codeSession, payload, source, seed)
	if err != nil {
		return err
	}
	if expectedRequest != nil {
		prepared.envelope.ControlGuard = &workerevents.ControlGuard{
			ToolPublicEventID: expectedRequest.PublicEventID,
			ToolRequestID:     expectedRequest.RequestID,
			ToolUseID:         expectedRequest.ToolUseID,
			ThreadID:          normalizedToolPermissionOwner(expectedRequest.SessionThreadID, primaryThreadID),
			InputEventID:      inputEventID,
		}
	} else if workerEpoch > 0 {
		prepared.envelope.ControlGuard = &workerevents.ControlGuard{WorkerEpoch: workerEpoch}
	}
	batch := &inboundPublicationBatch{service: s, events: []preparedInboundEvent{prepared}}
	defer batch.cleanupUnpublished(ctx)
	options := db.CodeSessionHandoffOptions{CompletedToolID: completedToolID, WakeWithoutInterrupts: wake}
	if inputEventID != "" && source == "tool-confirmation" {
		options.TrackedInputEventIDs = []string{inputEventID}
	}
	validateControl := func(currentCodeSession db.CodeSession) error {
		if expectedRequest != nil {
			current, err := toolPermissionRequestFromMetadata(currentCodeSession.WorkerExternalMetadata, currentCodeSession.ExternalID, expectedRequest.PublicEventID)
			if errors.Is(err, db.ErrNotFound) {
				return errPendingToolRequestMissing
			}
			if err != nil {
				return err
			}
			if !samePendingToolPermissionRequest(*expectedRequest, current, primaryThreadID) {
				return pendingToolRequestChangedError(*expectedRequest)
			}
		} else if workerEpoch > 0 && currentCodeSession.CurrentWorkerEpoch != workerEpoch {
			return db.ErrWorkerEpochMismatch
		}
		return nil
	}
	handleMissingRequest := func(err error) error {
		if errors.Is(err, errPendingToolRequestMissing) && expectedRequest != nil {
			altToolRef := maevents.ToolUseEventID(codeSession.ExternalID, expectedRequest.ToolUseID, expectedRequest.SessionThreadID)
			ownerThreadID := normalizedToolPermissionOwner(expectedRequest.SessionThreadID, primaryThreadID)
			settled, settledErr := s.db.HasSettledToolControlInput(ctx, codeSession.WorkspaceUUID, codeSession.SessionUUID, inputEventID, expectedRequest.PublicEventID, altToolRef, ownerThreadID)
			if settledErr != nil {
				return settledErr
			}
			if settled {
				return nil
			}
			return pendingToolRequestChangedError(*expectedRequest)
		}
		return err
	}
	locked, err := s.handoffActiveCodeSession(ctx, codeSession, options, wake, batch, validateControl)
	if err != nil {
		return handleMissingRequest(err)
	}
	if completedToolID != "" && locked.WorkerStatus == "running" {
		if syncErr := s.syncRunningSessionAfterToolClear(ctx, locked); syncErr != nil {
			return syncErr
		}
	}
	return nil
}

func (s *Service) hasSettledToolControlInput(ctx context.Context, codeSession db.CodeSession, inputEventID, toolRef, explicitOwnerThreadID string) (bool, error) {
	altToolRef := ""
	ownerThreadID := explicitOwnerThreadID
	if toolRef != "" && codeSession.SessionExternalID != "" {
		anchor, err := s.eventPayloads.GetSessionEvent(ctx, codeSession.WorkspaceUUID, codeSession.SessionExternalID, toolRef)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return false, nil
			}
			return false, err
		}
		var meta struct {
			OriginalEventID string `json:"original_event_id"`
			PrimaryEventID  string `json:"primary_event_id"`
			SessionThreadID string `json:"session_thread_id"`
		}
		if json.Unmarshal(anchor.Payload, &meta) == nil {
			if meta.OriginalEventID != "" && meta.OriginalEventID != toolRef {
				altToolRef = meta.OriginalEventID
			} else if meta.PrimaryEventID != "" && meta.PrimaryEventID != toolRef {
				altToolRef = meta.PrimaryEventID
			}
			if ownerThreadID == "" {
				ownerThreadID = meta.SessionThreadID
			}
		}
		if ownerThreadID == "" && anchor.ThreadExternalID != nil {
			ownerThreadID = *anchor.ThreadExternalID
		}
	}
	return s.db.HasSettledToolControlInput(ctx, codeSession.WorkspaceUUID, codeSession.SessionUUID, inputEventID, toolRef, altToolRef, ownerThreadID)
}

func samePendingToolPermissionRequest(expected, current toolPermissionRequest, primaryThreadID string) bool {
	return current.PublicEventID == expected.PublicEventID &&
		current.RequestID == expected.RequestID &&
		current.ToolUseID == expected.ToolUseID &&
		current.EventType == expected.EventType &&
		normalizedToolPermissionOwner(current.SessionThreadID, primaryThreadID) == normalizedToolPermissionOwner(expected.SessionThreadID, primaryThreadID)
}

func normalizedToolPermissionOwner(threadID, primaryThreadID string) string {
	if threadID == "" {
		return primaryThreadID
	}
	return threadID
}

func pendingToolRequestChangedError(expected toolPermissionRequest) error {
	if expected.EventType == "agent.custom_tool_use" {
		return db.ErrSessionInputConflict
	}
	return db.ErrSessionToolUseNotPending
}

func (s *Service) handoffActiveCodeSession(
	ctx context.Context,
	code db.CodeSession,
	options db.CodeSessionHandoffOptions,
	wake bool,
	batch *inboundPublicationBatch,
	validate func(db.CodeSession) error,
) (db.CodeSession, error) {
	if wake && usesBrainClaimTransport(code) {
		options.WorkerTraceParent = new(telemetry.TraceParent(ctx))
	}
	if batch != nil {
		plan, err := s.db.PrepareActiveCodeSessionHandoff(ctx, code.ExternalID, options)
		if err != nil {
			return db.CodeSession{}, err
		}
		if validate != nil {
			if err := validate(plan.CodeSession); err != nil {
				return db.CodeSession{}, err
			}
		}
		if err := batch.publishSkipping(ctx, plan.SupersededInterrupts); err != nil {
			return db.CodeSession{}, err
		}
	}
	locked, woke, err := s.db.CompleteActiveCodeSessionHandoff(ctx, code.ExternalID, options, validate)
	if err != nil {
		if batch != nil && (errors.Is(err, db.ErrNotFound) || errors.Is(err, db.ErrInvalidState)) {
			s.purgeRetiredWorkerEvents(ctx, code.ExternalID)
		}
		return db.CodeSession{}, err
	}
	if woke {
		s.notifyBrainWork(ctx, code.ExternalID)
	}
	return locked, nil
}

func (s *Service) purgeRetiredWorkerEvents(ctx context.Context, codeSessionID string) {
	if s == nil || s.db == nil || codeSessionID == "" {
		return
	}
	lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	current, found, err := s.db.GetCodeSession(lookupCtx, codeSessionID)
	if err != nil {
		s.logger.WarnContext(lookupCtx, "check retired code session before worker event purge", "code_session_id", codeSessionID, "error", err)
		return
	}
	if !found || current.Status == "terminated" {
		s.PurgeWorkerEvents(lookupCtx, []string{codeSessionID})
	}
}

func (s *Service) shouldDiscardWorkerControl(ctx context.Context, codeSession db.CodeSession, epoch int64, envelope workerevents.EnvelopeV1) (bool, error) {
	guard := envelope.ControlGuard
	if guard == nil {
		return false, nil
	}
	if guard.InterruptEventID != "" {
		superseded, err := s.db.IsInterruptSuperseded(ctx, codeSession.WorkspaceUUID, codeSession.SessionUUID, guard.InterruptEventID, guard.ThreadID, guard.BatchMessageIDs)
		if err != nil || superseded {
			return superseded, err
		}
	}
	if guard.WorkerEpoch > 0 && guard.WorkerEpoch != epoch {
		return true, nil
	}
	if guard.ToolPublicEventID != "" {
		current, found, err := s.db.GetCodeSession(ctx, codeSession.ExternalID)
		if err != nil {
			return false, err
		}
		if !found || current.Status != "active" {
			return true, nil
		}
		pendingReq, reqErr := toolPermissionRequestFromMetadata(current.WorkerExternalMetadata, current.ExternalID, guard.ToolPublicEventID)
		if reqErr == nil {
			return pendingReq.RequestID != guard.ToolRequestID, nil
		}
		if !errors.Is(reqErr, db.ErrNotFound) {
			return false, reqErr
		}
		if guard.InputEventID != "" {
			altToolRef := ""
			if guard.ToolUseID != "" {
				altToolRef = maevents.ToolUseEventID(current.ExternalID, guard.ToolUseID, guard.ThreadID)
			}
			settled, settledErr := s.db.HasSettledToolControlInput(ctx, current.WorkspaceUUID, current.SessionUUID, guard.InputEventID, guard.ToolPublicEventID, altToolRef, guard.ThreadID)
			if settledErr != nil || settled {
				return settled, settledErr
			}
		}
	}
	return false, nil
}
