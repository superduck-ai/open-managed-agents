package sessions

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/brainattachments"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/attachment"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/messagemedia"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

func isCloudEnvironment(environment db.Environment) bool {
	var cfg struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(environment.Config, &cfg) == nil && cfg.Type == "cloud"
}

func (h *Handler) executionRuntime(environment db.Environment) string {
	if !h.cfg.EnvironmentRunner.CloudHarness {
		return ""
	}
	if isCloudEnvironment(environment) {
		return sessioncontract.CloudHarnessRuntime
	}
	return ""
}

func (h *Handler) resolveExecutionRuntime(environment db.Environment, raw json.RawMessage) (string, error) {
	requested, err := nullableStringOrMissing(raw, "execution_runtime")
	if err != nil {
		return "", err
	}
	if requested == nil {
		return h.executionRuntime(environment), nil
	}
	switch strings.TrimSpace(*requested) {
	case "":
		return h.executionRuntime(environment), nil
	case sessioncontract.BrainRuntime:
		return "", nil
	case sessioncontract.CloudHarnessRuntime:
		if !h.cfg.EnvironmentRunner.CloudHarness {
			return "", errCloudHarnessDisabled
		}
		if !isCloudEnvironment(environment) {
			return "", errCloudHarnessRequiresCloudEnvironment
		}
		return sessioncontract.CloudHarnessRuntime, nil
	default:
		return "", errInvalidExecutionRuntime
	}
}

func validateHarnessInputs(session db.Session, events []db.SessionEvent) error {
	if session.ExecutionRuntime != sessioncontract.CloudHarnessRuntime {
		return nil
	}
	for _, event := range events {
		var err error
		switch event.EventType {
		case "user.message":
			input, parseErr := sessioncontract.ParseHarnessUserInput(event.Payload)
			if parseErr != nil {
				return parseErr
			}
			if input.HasMedia() {
				if len(event.Payload) > sessioncontract.HarnessImageInputMaxBytes {
					return errors.New("cloud harness accepts image or document input events up to 4 MiB")
				}
			} else if len(event.Payload) > sessioncontract.HarnessInputMaxBytes {
				return errors.New("cloud harness accepts input events up to 512 KiB")
			}
		case "user.interrupt", "user.tool_confirmation":
			if len(event.Payload) > sessioncontract.HarnessInputMaxBytes {
				return errors.New("cloud harness accepts input events up to 512 KiB")
			}
		case "user.custom_tool_result":
			if len(event.Payload) > sessioncontract.HarnessInputMaxBytes {
				return errors.New("cloud harness accepts input events up to 512 KiB")
			}
			_, err = sessioncontract.ParseHarnessChoiceResponse(event.Payload)
		default:
			return errors.New("cloud harness accepts text, image, or document messages, interrupts, tool confirmations, and answers to pending questions")
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) harnessModelSession(ctx context.Context, code db.CodeSession, lease db.HarnessTurnLease, phase db.HarnessModelPhase) (db.Session, error) {
	ref := lease.Ref
	if code.UUID != lease.CodeSessionUUID || code.OrganizationUUID != ref.OrganizationUUID || code.WorkspaceUUID != ref.WorkspaceUUID || code.SessionUUID != ref.SessionUUID || code.SessionExternalID == "" {
		if phase == db.HarnessModelStart && ref.EffectiveThreadUUID() == ref.SessionUUID {
			return db.Session{}, db.ErrWorkerEpochMismatch
		}
		session, found, err := h.db.GetSessionByUUID(ctx, ref.WorkspaceUUID, ref.SessionUUID)
		if err == nil && (!found || session.OrganizationUUID != ref.OrganizationUUID) {
			return db.Session{}, db.ErrNotFound
		}
		return session, err
	}
	return db.Session{UUID: ref.SessionUUID, ExternalID: code.SessionExternalID, OrganizationUUID: ref.OrganizationUUID, WorkspaceUUID: ref.WorkspaceUUID}, nil
}

func (h *Handler) PublishHarnessModelEvents(ctx context.Context, codeSession db.CodeSession, lease db.HarnessTurnLease, phase db.HarnessModelPhase, payloads []json.RawMessage, completion *db.HarnessModelCompletion) error {
	session, err := h.harnessModelSession(ctx, codeSession, lease, phase)
	if err != nil {
		return err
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
	var usageSynced, needsBudgetCheck bool
	if phase == db.HarnessModelEnd && completion != nil {
		committed, err = h.harnessModelCompletion(ctx, lease.Ref, *completion)
		if err != nil {
			return err
		}
		committed.FormatUsage = sessionUsageJSON
		committed.UsageSynced = &usageSynced
		committed.NeedsBudgetCheck = &needsBudgetCheck
	} else if phase == db.HarnessModelThinking && completion != nil && completion.StepSummary != nil {
		committed = completion
	} else if phase == db.HarnessModelDeferRetry || phase == db.HarnessModelTerminalError || phase == db.HarnessModelStepFailure || phase == db.HarnessModelRejected {
		committed = completion
	}
	events, err = h.eventPayloads.PreparePublic(ctx, session.OrganizationUUID, session.WorkspaceUUID, events)
	if err != nil {
		return err
	}
	record := func(ctx context.Context, phase db.HarnessModelPhase, events []db.SessionEvent, committed *db.HarnessModelCompletion) ([]db.SessionEvent, error) {
		return h.db.RecordHarnessModelEvents(ctx, lease, codeSession, phase, events, committed)
	}
	events, exhausted, err := h.commitHarnessModel(ctx, lease.Ref, phase, events, committed, record)
	if err != nil {
		if phase == db.HarnessModelStart && errors.Is(err, db.ErrSessionBudgetReached) && session.BudgetReachedAt == nil {
			return errors.Join(err, h.reconcileSessionBudget(ctx, session.WorkspaceUUID, session.ExternalID))
		}
		return err
	}
	if phase == db.HarnessModelStart {
		if len(events) > 0 {
			h.enqueueWebhooksForSessionEventsAsync(ctx, session.WorkspaceUUID, session.ExternalID, events)
		}
		return nil
	}
	if phase == db.HarnessModelEnd && committed != nil {
		if _, hasTools := committed.Pending.(cloudharness.ToolWork); hasTools {
			h.codeSessions.TriggerHarnessToolExecuteDispatch()
			h.enqueueWebhooksForSessionEvents(ctx, session.WorkspaceUUID, session.ExternalID, events)
			if hasSessionIdleEvent(events) && (!usageSynced || needsBudgetCheck) {
				return h.enforceBudgetAfterEvents(ctx, session.WorkspaceUUID, session.ExternalID, events)
			}
			return nil
		}
	}
	wakeAfterHarnessCommit(h.codeSessions, session, events, false)
	h.enqueueWebhooksForSessionEvents(ctx, session.WorkspaceUUID, session.ExternalID, events)
	if !usageSynced || needsBudgetCheck {
		err = h.enforceBudgetAfterEvents(ctx, session.WorkspaceUUID, session.ExternalID, events)
	}
	if exhausted {
		return errors.Join(errHarnessSettlementExhausted, err)
	}
	return err
}

type harnessCommitWaker interface {
	TriggerHarnessSessionWake(db.HarnessTurnRef)
	TriggerHarnessSessionTurnDispatch(db.HarnessTurnRef)
}

func wakeAfterHarnessCommit(waker harnessCommitWaker, session db.Session, events []db.SessionEvent, dispatched bool) {
	scope := db.HarnessTurnRef{OrganizationUUID: session.OrganizationUUID, WorkspaceUUID: session.WorkspaceUUID, SessionUUID: session.UUID}
	turnReady := false
	for _, event := range events {
		if event.EventType == "session.thread_status_idle" {
			waker.TriggerHarnessSessionWake(scope)
			turnReady = true
			break
		}
		if event.EventType == "session.status_idle" {
			turnReady = true
		}
	}
	if turnReady && !dispatched {
		waker.TriggerHarnessSessionTurnDispatch(scope)
	}
}

func (h *Handler) harnessModelCompletion(ctx context.Context, ref db.HarnessTurnRef, completion db.HarnessModelCompletion) (*db.HarnessModelCompletion, error) {
	if completion.UserInputResolved || completion.CompactionSummary != "" || ref.EffectiveThreadUUID() != ref.SessionUUID {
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
	userBlocks := codesessions.HarnessUserBlocks(inputMessage.Blocks)
	if h.codeSessions != nil {
		var prepErr error
		userBlocks, prepErr = h.codeSessions.PrepareHarnessUserDocuments(ctx, ref, inputMessage.EventExternalID, userBlocks)
		if prepErr != nil {
			return nil, prepErr
		}
	}
	blocks, err := h.externalizeHarnessUserBlocks(ctx, ref, userBlocks)
	if err != nil {
		return nil, err
	}
	completion.UserBlocks = blocks
	return &completion, nil
}

func (h *Handler) commitAndPublishHarnessEvents(ctx context.Context, sessionUUID string, commit func() ([]db.SessionEvent, error)) ([]db.SessionEvent, error) {
	unlock, err := h.eventLocks.lock(ctx, sessionUUID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	events, err := commit()
	if err != nil || len(events) == 0 {
		return events, err
	}
	events, err = h.eventPayloads.RestorePublicPage(ctx, events)
	if err != nil {
		return nil, err
	}
	h.publishSessionEvents(ctx, events)
	return events, nil
}

func (h *Handler) commitAndPublishHarnessEventsAsync(ctx context.Context, sessionUUID string, commit func() ([]db.SessionEvent, error)) ([]db.SessionEvent, error) {
	unlock, err := h.eventLocks.lock(ctx, sessionUUID)
	if err != nil {
		return nil, err
	}
	events, err := commit()
	if err != nil || len(events) == 0 {
		unlock()
		return events, err
	}
	pubCtx := context.WithoutCancel(ctx)
	go func() {
		defer unlock()
		publishCtx, cancel := context.WithTimeout(pubCtx, 5*time.Second)
		defer cancel()
		restored, restoreErr := h.eventPayloads.RestorePublicPage(publishCtx, events)
		if restoreErr != nil {
			if h.logger != nil {
				h.logger.WarnContext(publishCtx, "restore harness model start events for publish", "session_uuid", sessionUUID, "error", restoreErr)
			}
			return
		}
		h.publishSessionEvents(publishCtx, restored)
	}()
	return events, nil
}

func (h *Handler) enqueueWebhooksForSessionEventsAsync(ctx context.Context, workspaceUUID, sessionID string, events []db.SessionEvent) {
	if h.webhooks == nil || len(events) == 0 {
		return
	}
	pubCtx := context.WithoutCancel(ctx)
	go h.enqueueWebhooksForSessionEvents(pubCtx, workspaceUUID, sessionID, events)
}

func (h *Handler) PublishHarnessToolResult(ctx context.Context, codeSession db.CodeSession, lease db.HarnessTurnLease, outcome codesessions.HarnessToolOutcome) error {
	session, events, result, err := h.prepareHarnessToolResult(ctx, codeSession, lease.Ref, outcome)
	if err != nil {
		return err
	}
	published, err := h.commitAndPublishHarnessEvents(ctx, session.UUID, func() ([]db.SessionEvent, error) {
		return h.db.FinishHarnessTool(ctx, session.ExternalID, lease, outcome.ToolUUID(), result, events)
	})
	if err != nil {
		return err
	}
	if len(published) > 0 {
		h.enqueueWebhooksForSessionEvents(ctx, session.WorkspaceUUID, session.ExternalID, published)
	}
	if h.codeSessions != nil {
		h.codeSessions.TriggerHarnessToolExecuteDispatch()
	}
	if len(published) > 0 {
		return h.enforceBudgetAfterEvents(ctx, session.WorkspaceUUID, session.ExternalID, published)
	}
	return nil
}

func (h *Handler) SettleWaitingHarnessTool(ctx context.Context, codeSession db.CodeSession, ref db.HarnessTurnRef, outcome codesessions.HarnessToolOutcome) (db.HarnessToolEventSettlement, error) {
	session, events, result, err := h.prepareHarnessToolResult(ctx, codeSession, ref, outcome)
	if err != nil {
		return db.HarnessToolEventSettlement{}, err
	}
	var settlement db.HarnessToolEventSettlement
	published, err := h.commitAndPublishHarnessEvents(ctx, session.UUID, func() ([]db.SessionEvent, error) {
		var settleErr error
		settlement, settleErr = h.db.SettleWaitingHarnessTool(ctx, session.ExternalID, ref, outcome.ToolUUID(), result, events)
		if settleErr != nil || settlement.Status != db.HarnessToolEventSettled {
			return nil, settleErr
		}
		return settlement.Events, nil
	})
	if err != nil {
		return db.HarnessToolEventSettlement{}, err
	}
	if len(published) > 0 {
		h.enqueueWebhooksForSessionEvents(ctx, session.WorkspaceUUID, session.ExternalID, published)
	}
	if settlement.PromotedExecutions > 0 && h.codeSessions != nil {
		h.codeSessions.TriggerHarnessToolExecuteDispatch()
	} else if settlement.BatchReady && len(published) > 0 {
		if err := h.enforceBudgetAfterEvents(ctx, session.WorkspaceUUID, session.ExternalID, published); err != nil {
			return settlement, err
		}
	}
	return settlement, nil
}

func hasSessionIdleEvent(events []db.SessionEvent) bool {
	return slices.ContainsFunc(events, func(event db.SessionEvent) bool {
		return event.EventType == "session.status_idle"
	})
}

func (h *Handler) prepareHarnessToolResult(ctx context.Context, code db.CodeSession, ref db.HarnessTurnRef, outcome codesessions.HarnessToolOutcome) (db.Session, []db.SessionEvent, sessioncontract.HarnessToolResult, error) {
	result, payload, err := outcome.Project(code.ExternalID)
	if err != nil {
		return db.Session{}, nil, sessioncontract.HarnessToolResult{}, err
	}
	session, events, err := h.prepareHarnessToolResultEvents(ctx, code, ref, payload)
	if err != nil {
		return db.Session{}, nil, sessioncontract.HarnessToolResult{}, err
	}
	result, err = h.externalizeHarnessToolResultMedia(ctx, session, result)
	return session, events, result, err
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

func (h *Handler) PublishHarnessDelegation(ctx context.Context, code db.CodeSession, lease db.HarnessTurnLease, tool db.HarnessTool, delegation db.HarnessDelegation) error {
	published, err := h.commitAndPublishHarnessEvents(ctx, lease.Ref.SessionUUID, func() ([]db.SessionEvent, error) {
		return h.db.StartHarnessSubagent(ctx, lease, code, tool, delegation)
	})
	if err != nil {
		return err
	}
	h.codeSessions.TriggerHarnessSessionTurnDispatch(db.HarnessTurnRef{
		OrganizationUUID: lease.Ref.OrganizationUUID,
		WorkspaceUUID:    lease.Ref.WorkspaceUUID,
		SessionUUID:      lease.Ref.SessionUUID,
	})
	if len(published) > 0 {
		h.enqueueWebhooksForSessionEvents(ctx, code.WorkspaceUUID, code.SessionExternalID, published)
	}
	return nil
}

func (h *Handler) PublishHarnessSubagentInterrupt(ctx context.Context, code db.CodeSession, lease db.HarnessTurnLease, threadExternalID string) error {
	var signal *db.HarnessControlSignal
	published, err := h.commitAndPublishHarnessEvents(ctx, lease.Ref.SessionUUID, func() ([]db.SessionEvent, error) {
		var interruptErr error
		var events []db.SessionEvent
		events, signal, interruptErr = h.db.InterruptHarnessSubagent(ctx, lease, code, threadExternalID)
		return events, interruptErr
	})
	if err != nil {
		return err
	}
	if signal != nil {
		h.codeSessions.PublishSandboxCancellations(ctx, signal.SandboxCancellations)
		h.codeSessions.PublishHarnessControl(ctx, *signal)
	}
	if len(published) > 0 {
		h.enqueueWebhooksForSessionEvents(ctx, code.WorkspaceUUID, code.SessionExternalID, published)
	}
	return nil
}

type externalizedImage struct {
	attachmentSHA256 string
	mediaType        string
	sizeBytes        int64
	width            int
	height           int
	clearData        bool
}

func (h *Handler) externalizeInlineImage(ctx context.Context, scope attachment.Scope, rawData, expectedMediaType string) (externalizedImage, bool, error) {
	decoded, err := base64.StdEncoding.DecodeString(rawData)
	if err != nil || len(decoded) == 0 {
		return externalizedImage{}, false, nil
	}
	if h.imageAttachments.Enabled() {
		stored, err := h.imageAttachments.SaveImage(ctx, scope, attachment.SaveImageInput{
			Data:      decoded,
			MediaType: expectedMediaType,
		})
		if err != nil {
			return externalizedImage{}, false, err
		}
		return externalizedImage{
			attachmentSHA256: stored.Ref.SHA256,
			mediaType:        stored.Ref.MediaType,
			sizeBytes:        stored.Ref.Bytes,
			width:            stored.Ref.Width,
			height:           stored.Ref.Height,
			clearData:        true,
		}, true, nil
	}
	meta, ok := attachment.DetectMetadata(decoded)
	if !ok {
		return externalizedImage{}, false, nil
	}
	mediaType := meta.MediaType
	if expectedMediaType != "" {
		mediaType = expectedMediaType
	}
	return externalizedImage{
		mediaType: mediaType,
		sizeBytes: int64(len(decoded)),
		width:     meta.Width,
		height:    meta.Height,
	}, true, nil
}

func (h *Handler) resolveFileLookup() brainattachments.FileLookup {
	if h.fileLookup != nil {
		return h.fileLookup
	}
	if h.db != nil {
		return h.db
	}
	return nil
}

func (h *Handler) resolveFileObjects() storage.ObjectStore {
	if h.fileObjects != nil {
		return h.fileObjects
	}
	if h.eventPayloads != nil {
		return h.eventPayloads.ObjectStore()
	}
	return nil
}

func (h *Handler) externalizeHarnessUserBlocks(ctx context.Context, ref db.HarnessTurnRef, blocks []cloudharness.UserContentBlock) ([]cloudharness.UserContentBlock, error) {
	if len(blocks) == 0 {
		return blocks, nil
	}
	scope := attachment.Scope{
		OrganizationUUID: ref.OrganizationUUID,
		WorkspaceUUID:    ref.WorkspaceUUID,
		SessionUUID:      ref.SessionUUID,
	}
	files := h.resolveFileLookup()
	objects := h.resolveFileObjects()
	out := slices.Clone(blocks)
	for i, block := range out {
		if block.Type != messagemedia.BlockImage {
			continue
		}
		if block.FileID != "" && block.AttachmentSHA256 == "" {
			normalized, ok, err := brainattachments.NormalizeFileImage(ctx, files, objects, h.imageAttachments, scope, block.FileID, block.MediaType)
			if err != nil {
				return nil, err
			}
			if ok {
				out[i].AttachmentSHA256 = normalized.AttachmentSHA256
				out[i].MediaType = normalized.MediaType
				out[i].SizeBytes = normalized.SizeBytes
				out[i].Width = normalized.Width
				out[i].Height = normalized.Height
				if normalized.AttachmentSHA256 != "" {
					out[i].Data = ""
				}
			}
			continue
		}
		if block.AttachmentSHA256 != "" || block.Data == "" {
			continue
		}
		ext, ok, err := h.externalizeInlineImage(ctx, scope, block.Data, block.MediaType)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		out[i].AttachmentSHA256 = ext.attachmentSHA256
		out[i].MediaType = ext.mediaType
		out[i].SizeBytes = ext.sizeBytes
		out[i].Width = ext.width
		out[i].Height = ext.height
		if ext.clearData {
			out[i].Data = ""
		}
	}
	return out, nil
}

func (h *Handler) externalizeHarnessToolResultMedia(ctx context.Context, session db.Session, result sessioncontract.HarnessToolResult) (sessioncontract.HarnessToolResult, error) {
	if len(result.Media) == 0 {
		return result, nil
	}
	scope := attachment.Scope{
		OrganizationUUID: session.OrganizationUUID,
		WorkspaceUUID:    session.WorkspaceUUID,
		SessionUUID:      session.UUID,
	}
	out := result
	out.Media = slices.Clone(result.Media)
	for i, item := range out.Media {
		if item.AttachmentSHA256 != "" || item.Data == "" {
			continue
		}
		ext, ok, err := h.externalizeInlineImage(ctx, scope, item.Data, item.MediaType)
		if err != nil {
			return sessioncontract.HarnessToolResult{}, err
		}
		if !ok {
			continue
		}
		out.Media[i].AttachmentSHA256 = ext.attachmentSHA256
		out.Media[i].MediaType = ext.mediaType
		out.Media[i].SizeBytes = ext.sizeBytes
		out.Media[i].Width = ext.width
		out.Media[i].Height = ext.height
		if ext.clearData {
			out.Media[i].Data = ""
		}
	}
	return out, nil
}
