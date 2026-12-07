package codesessions

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func HarnessUserBlocks(blocks []sessioncontract.HarnessUserContentBlock) []cloudharness.UserContentBlock {
	if len(blocks) == 0 {
		return nil
	}
	converted := make([]cloudharness.UserContentBlock, len(blocks))
	for i, block := range blocks {
		converted[i] = cloudharness.UserContentBlock{
			Type:       block.Type,
			Text:       block.Text,
			SourceType: block.SourceType,
			MediaType:  block.MediaType,
			Data:       block.Data,
			FileID:     block.FileID,
			URL:        block.URL,
		}
	}
	return converted
}

type HarnessInputSenderFactory func(db.Session) cloudharness.InputSender

func signalWake(ch chan struct{}) {
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (s *Service) TriggerHarnessWake() {
	if s == nil {
		return
	}
	signalWake(s.harnessWake)
}

func (s *Service) TriggerHarnessTurnDispatch() {
	if s == nil {
		return
	}
	signalWake(s.harnessTurnWake)
}

func (s *Service) TriggerHarnessToolExecuteDispatch() {
	if s == nil {
		return
	}
	signalWake(s.harnessToolExecuteWake)
}

func (s *Service) WithHarnessInputSender(factory HarnessInputSenderFactory) *Service {
	s.harnessInputs = factory
	return s
}

func (s *Service) WithHarnessSessionPurger(purge func(context.Context, string) error) *Service {
	s.harnessSessionPurger = purge
	return s
}

func (s *Service) WithHarnessThreadPurger(purge func(context.Context, string, string) error) *Service {
	s.harnessThreadPurger = purge
	return s
}

func (s *Service) WithHarnessControlPublisher(publish func(context.Context, db.HarnessControlSignal) error) *Service {
	s.harnessControlPublisher = publish
	return s
}

func (s *Service) WithHarnessToolExecutePublisher(publish func(context.Context, db.HarnessToolExecution) error) *Service {
	s.harnessToolExecutePublisher = publish
	return s
}

func (s *Service) WithHarnessToolExecuteConsumer(consume HarnessToolExecuteConsumer) *Service {
	s.harnessToolExecuteConsumer = consume
	return s
}

func (s *Service) WithHarnessToolEventPublisher(publish func(context.Context, db.HarnessToolEvent) error) *Service {
	s.harnessToolEventPublisher = publish
	return s
}

func (s *Service) WithHarnessToolEventConsumer(consume HarnessToolEventConsumer) *Service {
	s.harnessToolEventConsumer = consume
	return s
}

func (s *Service) WithHarnessBatchReadyPublisher(publish func(string, string, string) error) *Service {
	s.harnessBatchReadyPublisher = publish
	return s
}

func (s *Service) PublishHarnessControl(ctx context.Context, signal db.HarnessControlSignal) {
	if s == nil || s.harnessControlPublisher == nil || signal.SessionUUID == "" || signal.Action == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.harnessControlPublisher(ctx, signal); err != nil {
		s.logger.WarnContext(ctx, "publish harness control signal",
			"session_uuid", signal.SessionUUID,
			"thread_uuid", signal.ThreadUUID,
			"turn_id", signal.TurnUUID,
			"root_turn_id", signal.RootTurnUUID,
			"control_action", signal.Action,
			"control_reason", signal.Reason,
			"error", err,
		)
	}
}

func (s *Service) PurgeHarnessSession(ctx context.Context, sessionUUID string) {
	if s == nil || s.harnessSessionPurger == nil || sessionUUID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.harnessSessionPurger(ctx, sessionUUID); err != nil {
		s.logger.WarnContext(ctx, "purge harness session subjects", "session_uuid", sessionUUID, "error", err)
	}
}

func (s *Service) PurgeHarnessThread(ctx context.Context, sessionUUID, threadUUID string) {
	if s == nil || s.harnessThreadPurger == nil || sessionUUID == "" || threadUUID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.harnessThreadPurger(ctx, sessionUUID, threadUUID); err != nil {
		s.logger.WarnContext(ctx, "purge harness thread subjects", "session_uuid", sessionUUID, "thread_uuid", threadUUID, "error", err)
	}
}

func (h *Handler) RunHarnessTurnMaintenance(ctx context.Context) {
	if h.service.harnessInputs == nil {
		return
	}
	h.runHarnessTurnMaintenance(ctx, time.Second, h.publishReadyHarnessResumes, h.publishDispatchableHarnessTurns)
}

func (h *Handler) runHarnessTurnMaintenance(ctx context.Context, interval time.Duration, publishReady, publishDispatchable func(context.Context) error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var resumeWake, turnWake, toolExecuteWake chan struct{}
	if h.service != nil {
		resumeWake = h.service.harnessWake
		turnWake = h.service.harnessTurnWake
		toolExecuteWake = h.service.harnessToolExecuteWake
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-resumeWake:
			if err := publishReady(ctx); err != nil {
				h.logger.WarnContext(ctx, "harness resume publication failed", "error", err)
			}
		case <-turnWake:
			if err := publishDispatchable(ctx); err != nil {
				h.logger.WarnContext(ctx, "harness turn publication failed", "error", err)
			}
		case <-toolExecuteWake:
			if err := h.publishDispatchableHarnessToolExecutions(ctx); err != nil {
				h.logger.WarnContext(ctx, "harness tool execute publication failed", "error", err)
			}
		case <-ticker.C:
			if err := errors.Join(
				publishReady(ctx),
				publishDispatchable(ctx),
				h.publishDispatchableHarnessToolExecutions(ctx),
				h.replayUnsettledHarnessToolEvents(ctx),
			); err != nil {
				h.logger.WarnContext(ctx, "harness turn publication failed", "error", err)
			}
		}
	}
}

func (h *Handler) publishReadyHarnessResumes(ctx context.Context) error {
	inputs, err := h.db.ListReadyHarnessInputs(ctx, 64)
	if err != nil {
		return err
	}
	var publishErr error
	for _, input := range inputs {
		if err := h.publishHarnessWake(ctx, input); err != nil {
			publishErr = errors.Join(publishErr, err)
		}
		if ctx.Err() != nil {
			break
		}
	}
	return publishErr
}

func (h *Handler) publishHarnessWake(ctx context.Context, input db.HarnessWake) error {
	var content cloudharness.Input
	switch input.Kind {
	case db.HarnessChoiceResponse:
		content = cloudharness.ChoiceResponse{}
	case db.HarnessToolResult:
		content = cloudharness.ToolResultReady{}
	case db.HarnessSubagentResult:
		content = cloudharness.SubagentResultReady{}
	default:
		return db.ErrInvalidState
	}
	ref := input.Turn
	session := db.Session{UUID: ref.SessionUUID, WorkspaceUUID: ref.WorkspaceUUID, OrganizationUUID: ref.OrganizationUUID}
	message := cloudharness.InputMessage{GroupID: cloudharness.ThreadID(ref.EffectiveThreadUUID()), Content: content}
	if err := h.service.harnessInputs(session).SendToInputQueue(ctx, message, input.InputUUID); err != nil {
		return err
	}
	return h.db.MarkHarnessInputPublished(ctx, input)
}

func (s *Service) publishHarnessTurns(ctx context.Context, session db.Session, events []db.SessionEvent) error {
	resumed := slices.ContainsFunc(events, func(event db.SessionEvent) bool {
		return event.EventType == "session.status_running" || event.EventType == "session.thread_status_running"
	})
	for _, event := range events {
		switch event.EventType {
		case "user.custom_tool_result", "user.tool_confirmation":
			if !resumed {
				continue
			}
			if s.harnessInputs == nil {
				return workerEventUnavailable(errors.New("harness input sender is unavailable"))
			}
			threadUUID, err := s.harnessChoiceThreadUUID(ctx, session, event, events)
			if err != nil {
				return err
			}
			message := cloudharness.InputMessage{GroupID: cloudharness.ThreadID(threadUUID), Content: cloudharness.ChoiceResponse{}}
			if err := s.harnessInputs(session).SendToInputQueue(ctx, message, event.UUID); err != nil {
				return workerEventUnavailable(err)
			}
			s.TriggerHarnessToolExecuteDispatch()
		case "user.message":
			ref := db.HarnessTurnRef{
				UUID:             event.UUID,
				SessionUUID:      session.UUID,
				ThreadUUID:       session.UUID,
				OrganizationUUID: session.OrganizationUUID,
				WorkspaceUUID:    session.WorkspaceUUID,
			}
			turn, found, err := s.db.FindDispatchableHarnessTurn(ctx, ref)
			if err != nil {
				return err
			}
			if found && turn.PendingPublication() {
				if err := s.publishHarnessTurn(ctx, turn, s.db.MarkHarnessTurnPublished); err != nil {
					return workerEventUnavailable(err)
				}
			}
		}
	}
	return nil
}

func (s *Service) harnessChoiceThreadUUID(ctx context.Context, session db.Session, event db.SessionEvent, batch []db.SessionEvent) (string, error) {
	if event.TargetThreadUUID != "" {
		return event.TargetThreadUUID, nil
	}
	if s.db == nil {
		return session.UUID, nil
	}
	if event.ThreadExternalID != nil && *event.ThreadExternalID != "" {
		thread, err := s.db.GetSessionThread(ctx, session.WorkspaceUUID, session.ExternalID, *event.ThreadExternalID)
		if err != nil {
			return "", err
		}
		if thread.ParentThreadUUID != nil {
			return thread.UUID, nil
		}
	}
	for _, candidate := range batch {
		if candidate.EventType != "session.thread_status_running" {
			continue
		}
		threadID := candidate.StatusThreadID
		if threadID == "" && len(candidate.Payload) > 0 {
			var status struct {
				SessionThreadID string `json:"session_thread_id"`
			}
			if json.Unmarshal(candidate.Payload, &status) == nil {
				threadID = status.SessionThreadID
			}
		}
		if threadID == "" {
			continue
		}
		thread, err := s.db.GetSessionThread(ctx, session.WorkspaceUUID, session.ExternalID, threadID)
		if err != nil {
			return "", err
		}
		if thread.ParentThreadUUID != nil {
			return thread.UUID, nil
		}
	}
	return session.UUID, nil
}

func (h *Handler) publishDispatchableHarnessTurns(ctx context.Context) error {
	turns, err := h.db.ListDispatchableHarnessTurns(ctx, 64)
	if err != nil {
		return err
	}
	var publishErr error
	for _, turn := range turns {
		publishErr = errors.Join(publishErr, h.service.publishHarnessTurn(ctx, turn, h.db.MarkHarnessTurnPublished))
		if ctx.Err() != nil {
			break
		}
	}
	return publishErr
}

func (s *Service) publishHarnessTurn(ctx context.Context, turn db.HarnessTurn, markPublished func(context.Context, db.HarnessTurnRef) error) error {
	if s.harnessInputs == nil {
		return errors.New("harness input sender is unavailable")
	}
	message, err := s.eventPayloads.RestoreHarnessTurn(ctx, turn)
	if err != nil {
		return err
	}
	ref := turn.Ref
	session := db.Session{UUID: ref.SessionUUID, WorkspaceUUID: ref.WorkspaceUUID, OrganizationUUID: ref.OrganizationUUID}
	inputMessage := cloudharness.InputMessage{
		GroupID:  cloudharness.ThreadID(ref.EffectiveThreadUUID()),
		Content:  cloudharness.UserMessage{Text: message.Text, Blocks: HarnessUserBlocks(message.Blocks)},
		Metadata: message.Metadata,
	}
	if err := s.harnessInputs(session).SendToInputQueue(ctx, inputMessage, ref.UUID); err != nil {
		return err
	}
	return markPublished(ctx, ref)
}
