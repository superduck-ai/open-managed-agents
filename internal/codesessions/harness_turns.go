package codesessions

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnesslease"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func HarnessUserBlocks(blocks []sessioncontract.HarnessUserContentBlock) []cloudharness.UserContentBlock {
	if len(blocks) == 0 {
		return nil
	}
	converted := make([]cloudharness.UserContentBlock, len(blocks))
	for i, block := range blocks {
		converted[i] = cloudharness.UserContentBlock{
			Type:              block.Type,
			Text:              block.Text,
			SourceType:        block.SourceType,
			MediaType:         block.MediaType,
			Data:              block.Data,
			FileID:            block.FileID,
			URL:               block.URL,
			Title:             block.Title,
			Context:           block.Context,
			AttachmentFileID:  block.AttachmentFileID,
			SandboxPath:       block.SandboxPath,
			UnavailableReason: block.UnavailableReason,
			AttachmentSHA256:  block.AttachmentSHA256,
			SizeBytes:         block.SizeBytes,
			Width:             block.Width,
			Height:            block.Height,
		}
	}
	return converted
}

type HarnessInputSenderFactory func(db.Session) cloudharness.InputSender

type routedHarnessInputSender interface {
	SendToInputQueueWithRoute(ctx context.Context, message cloudharness.InputMessage, dedupID string, allowDirect bool) (bool, error)
}

func sendHarnessInput(ctx context.Context, sender cloudharness.InputSender, message cloudharness.InputMessage, dedupID string, allowDirect bool) (bool, error) {
	if routed, ok := sender.(routedHarnessInputSender); ok {
		return routed.SendToInputQueueWithRoute(ctx, message, dedupID, allowDirect)
	}
	return false, sender.SendToInputQueue(ctx, message, dedupID)
}

func signalWake(ch chan struct{}) {
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

type outboxGate struct {
	mu      sync.Mutex
	running bool
	pending bool
}

func (g *outboxGate) trigger(run func()) {
	g.mu.Lock()
	if g.running {
		g.pending = true
		g.mu.Unlock()
		return
	}
	g.running = true
	g.mu.Unlock()
	go g.drain(run)
}

func (g *outboxGate) drain(run func()) {
	finished := false
	defer func() {
		if !finished {
			g.mu.Lock()
			g.running = false
			g.pending = false
			g.mu.Unlock()
		}
	}()
	for {
		run()
		g.mu.Lock()
		if !g.pending {
			g.running = false
			finished = true
			g.mu.Unlock()
			return
		}
		g.pending = false
		g.mu.Unlock()
	}
}

type resumeWakeScopeKey struct{}

func withResumeWakeScope(ctx context.Context, scope db.HarnessTurnRef) context.Context {
	return context.WithValue(ctx, resumeWakeScopeKey{}, scope)
}

func resumeWakeScope(ctx context.Context) *db.HarnessTurnRef {
	scope, ok := ctx.Value(resumeWakeScopeKey{}).(db.HarnessTurnRef)
	if !ok {
		return nil
	}
	return &scope
}

func (s *Service) TriggerHarnessSessionWake(scope db.HarnessTurnRef) {
	if s == nil {
		return
	}
	if s.immediateHarnessOutbox {
		go s.runImmediateOutboxStep("harness resume publication failed", func(ctx context.Context) error {
			return s.publishReadyHarnessResumesWithRoute(withResumeWakeScope(ctx, scope), true)
		})
		return
	}
	signalWake(s.harnessWake)
}

func (s *Service) TriggerHarnessWake() {
	if s == nil {
		return
	}
	if s.immediateHarnessOutbox {
		s.resumeOutbox.trigger(func() {
			s.runImmediateOutboxStep("harness resume publication failed", func(ctx context.Context) error {
				return s.publishReadyHarnessResumesWithRoute(ctx, true)
			})
		})
		return
	}
	signalWake(s.harnessWake)
}

func (s *Service) TriggerHarnessSessionTurnDispatch(scope db.HarnessTurnRef) {
	s.triggerHarnessTurnDispatch(&scope)
}

func (s *Service) TriggerHarnessTurnDispatch() {
	s.triggerHarnessTurnDispatch(nil)
}

func (s *Service) triggerHarnessTurnDispatch(scope *db.HarnessTurnRef) {
	if s == nil {
		return
	}
	if s.immediateHarnessOutbox {
		if scope == nil {
			s.turnOutbox.trigger(func() {
				s.runImmediateOutboxStep("harness turn publication failed", func(ctx context.Context) error {
					return s.publishDispatchableHarnessTurnsWithRoute(ctx, true, nil)
				})
			})
			return
		}
		go s.runImmediateOutboxStep("harness turn publication failed", func(ctx context.Context) error {
			return s.publishDispatchableHarnessTurnsWithRoute(ctx, true, scope)
		})
		return
	}
	signalWake(s.harnessTurnWake)
}

func (s *Service) TriggerHarnessToolExecuteDispatch() {
	if s == nil {
		return
	}
	if s.immediateHarnessOutbox {
		s.toolExecuteOutbox.trigger(func() {
			s.runImmediateOutboxStep("harness tool execute publication failed", s.publishDispatchableHarnessToolExecutions)
		})
		return
	}
	signalWake(s.harnessToolExecuteWake)
}

func (s *Service) runImmediateOutboxStep(message string, step func(context.Context) error) {
	ctx, cancel := context.WithTimeout(context.Background(), workerPublicationTimeout)
	defer cancel()
	if err := step(ctx); err != nil && s.logger != nil {
		s.logger.WarnContext(ctx, message, "error", err)
	}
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

func (s *Service) WithHarnessControlCapturer(capture func(context.Context, db.HarnessControlSignal) (*db.HarnessInterruptedPreview, error)) *Service {
	s.harnessControlCapturer = capture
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

func (s *Service) WithSandboxProvisionTimeout(timeout time.Duration) *Service {
	s.sandboxProvisionTimeout = timeout
	return s
}

func (s *Service) WithHarnessSandboxProvisionPublisher(publish func(context.Context, db.HarnessSandboxProvision) error) *Service {
	s.harnessProvisionPublisher = publish
	return s
}

func (s *Service) WithHarnessSandboxProvisionConsumer(consume HarnessSandboxProvisionConsumer) *Service {
	s.harnessProvisionConsumer = consume
	return s
}

func (s *Service) WithHarnessSandboxProvisionHandler(handle func(context.Context, db.HarnessSandboxProvision, func())) *Service {
	s.harnessProvisionHandler = handle
	return s
}

func (s *Service) WithHarnessSandboxProvisionRetirer(retire func(context.Context, string, string, string, string) error) *Service {
	s.harnessProvisionRetirer = retire
	return s
}

func (s *Service) CaptureHarnessInterruptPreview(ctx context.Context, session db.Session, threadUUID string) *db.HarnessInterruptedPreview {
	if s == nil || s.harnessControlCapturer == nil || session.UUID == "" {
		return nil
	}
	preview, err := s.harnessControlCapturer(ctx, db.HarnessControlSignal{
		Action:      db.HarnessControlActionCancel,
		Reason:      db.HarnessControlReasonUserInterrupt,
		SessionUUID: session.UUID,
		ThreadUUID:  threadUUID,
	})
	if err != nil {
		s.logger.WarnContext(ctx, "capture harness interrupt preview",
			"session_uuid", session.UUID,
			"thread_uuid", threadUUID,
			"error", err,
		)
		return nil
	}
	return preview
}

func (s *Service) PublishHarnessControl(ctx context.Context, signal db.HarnessControlSignal) {
	if s == nil {
		return
	}
	if len(signal.InterruptedTurns) > 0 {
		s.emitHarnessInterruptedTurnSpans(ctx, signal.InterruptedTurns)
	}
	if s.harnessControlPublisher == nil || signal.SessionUUID == "" || signal.Action == "" {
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

type harnessPubGroup struct {
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	inFlight int
}

type harnessChoiceDispatch struct {
	eventUUID  string
	threadUUID string
}

func (s *Service) startHarnessAsync(sessionUUID string, fn func(context.Context)) {
	if s == nil || sessionUUID == "" {
		return
	}
	s.harnessPubMu.Lock()
	if s.harnessPubs == nil {
		s.harnessPubs = make(map[string]*harnessPubGroup)
	}
	group := s.harnessPubs[sessionUUID]
	if group == nil {
		pubCtx, cancel := context.WithCancel(context.Background())
		group = &harnessPubGroup{
			ctx:    pubCtx,
			cancel: cancel,
			done:   make(chan struct{}),
		}
		s.harnessPubs[sessionUUID] = group
	}
	group.inFlight++
	s.harnessPubMu.Unlock()

	go func() {
		defer s.finishHarnessAsync(sessionUUID, group)
		fn(group.ctx)
	}()
}

func (s *Service) finishHarnessAsync(sessionUUID string, group *harnessPubGroup) {
	s.harnessPubMu.Lock()
	group.inFlight--
	if group.inFlight == 0 {
		group.cancel()
		close(group.done)
		if s.harnessPubs[sessionUUID] == group {
			delete(s.harnessPubs, sessionUUID)
		}
	}
	s.harnessPubMu.Unlock()
}

func (s *Service) drainHarnessAsync(ctx context.Context, sessionUUID string, cancelInFlight bool) {
	if s == nil || sessionUUID == "" {
		return
	}
	s.harnessPubMu.Lock()
	group := s.harnessPubs[sessionUUID]
	if group != nil && cancelInFlight {
		delete(s.harnessPubs, sessionUUID)
		group.cancel()
	}
	s.harnessPubMu.Unlock()
	if group == nil {
		return
	}
	select {
	case <-group.done:
	case <-ctx.Done():
	}
}

func (s *Service) PurgeHarnessSession(ctx context.Context, sessionUUID string) {
	if s == nil || sessionUUID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	s.drainHarnessAsync(ctx, sessionUUID, true)
	if s.harnessSessionPurger == nil {
		return
	}
	if err := s.harnessSessionPurger(ctx, sessionUUID); err != nil {
		s.logger.WarnContext(ctx, "purge harness session subjects", "session_uuid", sessionUUID, "error", err)
	}
}

func (s *Service) PurgeHarnessThread(ctx context.Context, sessionUUID, threadUUID string) {
	if s == nil || sessionUUID == "" || threadUUID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	s.drainHarnessAsync(ctx, sessionUUID, false)
	if s.harnessThreadPurger == nil {
		return
	}
	if err := s.harnessThreadPurger(ctx, sessionUUID, threadUUID); err != nil {
		s.logger.WarnContext(ctx, "purge harness thread subjects", "session_uuid", sessionUUID, "thread_uuid", threadUUID, "error", err)
	}
}

func (s *Service) DispatchHarnessInputChanges(ctx context.Context, session db.Session, changes db.SessionEventChanges) error {
	if s == nil {
		return nil
	}
	if !changes.HarnessEvaluated {
		return s.QueuePublicSessionEvents(ctx, session, changes.WorkerInputEvents())
	}
	if !changes.HarnessActive {
		return nil
	}
	events := changes.WorkerInputEvents()
	resumed := slices.ContainsFunc(events, func(event db.SessionEvent) bool {
		return event.EventType == "session.status_running" || event.EventType == "session.thread_status_running"
	})
	var choices []harnessChoiceDispatch
	if resumed {
		for _, event := range events {
			if event.EventType == "user.custom_tool_result" || event.EventType == "user.tool_confirmation" {
				choices = append(choices, harnessChoiceDispatch{
					eventUUID:  event.UUID,
					threadUUID: cmp.Or(event.TargetThreadUUID, session.UUID),
				})
			}
		}
	}
	turns := make([]db.HarnessTurn, 0, len(changes.DispatchableHarnessTurns))
	for _, turn := range changes.DispatchableHarnessTurns {
		if turn.PendingPublication() {
			turns = append(turns, turn)
		}
	}
	if len(turns) == 0 && len(choices) == 0 {
		return nil
	}
	if s.harnessInputs == nil {
		return workerEventUnavailable(errors.New("harness input sender is unavailable"))
	}
	s.startHarnessAsync(session.UUID, func(pubCtx context.Context) {
		dispatchCtx, cancel := context.WithTimeout(pubCtx, workerPublicationTimeout)
		defer cancel()
		s.publishAsyncHarnessBatch(dispatchCtx, session, choices, turns)
	})
	return nil
}

func (s *Service) publishAsyncHarnessBatch(
	ctx context.Context,
	session db.Session,
	choices []harnessChoiceDispatch,
	turns []db.HarnessTurn,
) {
	for _, choice := range choices {
		if ctx.Err() != nil {
			return
		}
		if err := s.publishChoiceWake(ctx, session, choice.threadUUID, choice.eventUUID); err != nil {
			if ctx.Err() == nil {
				s.logger.WarnContext(ctx, "async harness choice publication deferred to outbox",
					"session_uuid", session.UUID, "event_uuid", choice.eventUUID, "error", err)
			}
			continue
		}
		s.TriggerHarnessToolExecuteDispatch()
	}
	markPublished := func(context.Context, db.HarnessTurnRef) error { return nil }
	if s.db != nil {
		markPublished = s.db.MarkHarnessTurnPublished
	}
	for _, turn := range turns {
		if ctx.Err() != nil {
			return
		}
		if err := s.publishHarnessTurnWithRoute(ctx, turn, true, markPublished); err != nil && ctx.Err() == nil {
			s.logger.WarnContext(ctx, "async harness turn publication deferred to outbox",
				"session_uuid", session.UUID, "turn_id", turn.Ref.UUID, "error", err)
		}
	}
}

func (h *Handler) RunHarnessTurnMaintenance(ctx context.Context) {
	if h.service.harnessInputs == nil {
		return
	}
	h.runHarnessTurnMaintenance(ctx, time.Second, h.publishReadyHarnessResumes, h.publishDispatchableHarnessTurns)
}

func (h *Handler) RunHarnessToolWorkerMaintenance(ctx context.Context) {
	if h == nil || h.service == nil {
		return
	}
	h.runHarnessToolWorkerMaintenance(ctx, time.Second)
}

func (h *Handler) tryLeadHarnessMaintenance(ctx context.Context, role string) bool {
	if h == nil || h.service == nil || h.service.harnessMaintenanceLeader == nil {
		return true
	}
	ok, err := h.service.harnessMaintenanceLeader.TryLead(ctx, role)
	if err != nil {
		if ctx.Err() == nil && h.logger != nil {
			h.logger.WarnContext(ctx, "harness maintenance leader check failed", "role", role, "error", err)
		}
		return true
	}
	return ok
}

func (h *Handler) releaseHarnessMaintenanceLeader(role string) {
	if h == nil || h.service == nil || h.service.harnessMaintenanceLeader == nil {
		return
	}
	h.service.harnessMaintenanceLeader.Release(context.Background(), role)
}

func (h *Handler) runToolWorkerMaintenanceTick(ctx context.Context) {
	if !h.tryLeadHarnessMaintenance(ctx, harnesslease.RoleToolMaintenance) {
		return
	}
	if err := errors.Join(h.maintainHarnessMCPToolCalls(ctx), h.maintainHarnessSandboxProvisions(ctx)); err != nil && h.logger != nil {
		h.logger.WarnContext(ctx, "harness tool worker maintenance failed", "error", err)
	}
}

func (h *Handler) runTurnMaintenanceTick(ctx context.Context, publishReady, publishDispatchable func(context.Context) error) {
	var errs []error
	if h.tryLeadHarnessMaintenance(ctx, harnesslease.RoleResumeOutbox) {
		if h.service != nil && h.service.db != nil {
			_, err := h.service.db.RepairPendingHarnessWakes(ctx, harnessRecoveryBatchSize)
			errs = append(errs, err)
		}
		errs = append(errs, publishReady(ctx))
	}
	if h.tryLeadHarnessMaintenance(ctx, harnesslease.RoleTurnOutbox) {
		errs = append(errs, publishDispatchable(ctx), h.replayUnsettledHarnessToolEvents(ctx))
	}
	if h.service != nil && h.service.harnessToolExecutePublisher != nil && h.tryLeadHarnessMaintenance(ctx, harnesslease.RoleToolExecuteOutbox) {
		errs = append(errs, h.publishDispatchableHarnessToolExecutions(ctx))
	}
	if err := errors.Join(errs...); err != nil && h.logger != nil {
		h.logger.WarnContext(ctx, "harness turn publication failed", "error", err)
	}
}

func (h *Handler) runHarnessToolWorkerMaintenance(ctx context.Context, interval time.Duration) {
	defer h.releaseHarnessMaintenanceLeader(harnesslease.RoleToolMaintenance)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	resumeWake := h.service.harnessWake
	toolExecuteWake := h.service.harnessToolExecuteWake
	for {
		select {
		case <-ctx.Done():
			return
		case <-resumeWake:
			if err := h.publishReadyHarnessResumesWithRoute(ctx, true); err != nil {
				h.logger.WarnContext(ctx, "harness resume publication failed", "error", err)
			}
		case <-toolExecuteWake:
			if err := h.publishDispatchableHarnessToolExecutions(ctx); err != nil {
				h.logger.WarnContext(ctx, "harness tool execute publication failed", "error", err)
			}
		case <-ticker.C:
			h.runToolWorkerMaintenanceTick(ctx)
		}
	}
}

func (h *Handler) runHarnessTurnMaintenance(ctx context.Context, interval time.Duration, publishReady, publishDispatchable func(context.Context) error) {
	h.runHarnessTurnMaintenanceLoop(ctx, interval, h.recoverExpiredHarnessTurnsCount, publishReady, publishDispatchable)
}

func (h *Handler) runHarnessTurnMaintenanceLoop(
	ctx context.Context,
	interval time.Duration,
	recoverExpired func(context.Context) (int, error),
	publishReady func(context.Context) error,
	publishDispatchable func(context.Context) error,
) {
	defer func() {
		h.releaseHarnessMaintenanceLeader(harnesslease.RoleTurnOutbox)
		h.releaseHarnessMaintenanceLeader(harnesslease.RoleResumeOutbox)
		h.releaseHarnessMaintenanceLeader(harnesslease.RoleToolExecuteOutbox)
	}()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	sweeperWake := make(chan struct{}, 1)
	var sweeperWG sync.WaitGroup
	sweeperWG.Go(func() {
		if h.service != nil && h.service.harnessLeaseSweeper != nil {
			h.runRedisHarnessExpiredTurnSweeper(ctx, interval, h.service.harnessLeaseSweeper, func() {
				signalWake(sweeperWake)
			})
			return
		}
		h.runHarnessExpiredTurnSweeper(ctx, interval, recoverExpired, func() {
			signalWake(sweeperWake)
		})
	})
	defer sweeperWG.Wait()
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
		case <-sweeperWake:
			if err := publishReady(ctx); err != nil && h.logger != nil {
				h.logger.WarnContext(ctx, "harness resume publication failed", "error", err)
			}
		case <-resumeWake:
			if err := publishReady(ctx); err != nil && h.logger != nil {
				h.logger.WarnContext(ctx, "harness resume publication failed", "error", err)
			}
		case <-turnWake:
			if err := publishDispatchable(ctx); err != nil && h.logger != nil {
				h.logger.WarnContext(ctx, "harness turn publication failed", "error", err)
			}
		case <-toolExecuteWake:
			if err := h.publishDispatchableHarnessToolExecutions(ctx); err != nil && h.logger != nil {
				h.logger.WarnContext(ctx, "harness tool execute publication failed", "error", err)
			}
		case <-ticker.C:
			h.runTurnMaintenanceTick(ctx, publishReady, publishDispatchable)
		}
	}
}

func (h *Handler) runHarnessExpiredTurnSweeper(
	ctx context.Context,
	interval time.Duration,
	recoverExpired func(context.Context) (int, error),
	onRecovered func(),
) {
	if recoverExpired == nil {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			recovered, err := recoverExpired(ctx)
			if recovered > 0 && onRecovered != nil {
				onRecovered()
			}
			if err != nil && ctx.Err() == nil && h.logger != nil {
				h.logger.WarnContext(ctx, "harness expired turn sweep failed", "error", err)
			}
		}
	}
}

const (
	harnessRecoveryBatchSize      = 64
	harnessRecoveryMaxBatchesTick = 8
)

func (h *Handler) recoverExpiredHarnessTurns(ctx context.Context) error {
	_, err := h.recoverExpiredHarnessTurnsCount(ctx)
	return err
}

func (h *Handler) recoverExpiredHarnessTurnsCount(ctx context.Context) (int, error) {
	if h == nil || h.service == nil || h.service.db == nil {
		return 0, nil
	}
	total := 0
	var sweepErr error
	var eventBatches []db.HarnessRecoveredSessionEvents
	for range harnessRecoveryMaxBatchesTick {
		if ctx.Err() != nil {
			break
		}
		recovered, batches, err := h.service.db.RecoverExpiredHarnessTurnsWithEvents(ctx, harnessRecoveryBatchSize)
		if err != nil {
			sweepErr = err
			break
		}
		total += recovered
		eventBatches = append(eventBatches, batches...)
		if recovered < harnessRecoveryBatchSize {
			break
		}
	}
	if publisher, ok := h.service.sink.(PersistedEventPublisher); ok {
		for _, batch := range eventBatches {
			publisher.PublishPersistedSessionEvents(ctx, batch.WorkspaceUUID, batch.SessionExternalID, batch.Events)
		}
	}
	if total > 0 && h.logger != nil {
		h.logger.InfoContext(ctx, "harness expired running turns recovered", "count", total)
	}
	return total, sweepErr
}

func (h *Handler) publishReadyHarnessResumes(ctx context.Context) error {
	return h.publishReadyHarnessResumesWithRoute(ctx, false)
}

func (h *Handler) publishReadyHarnessResumesWithRoute(ctx context.Context, allowDirect bool) error {
	if h == nil || h.service == nil {
		return nil
	}
	return h.service.publishReadyHarnessResumesWithRoute(ctx, allowDirect)
}

func (s *Service) publishReadyHarnessResumesWithRoute(ctx context.Context, allowDirect bool) error {
	if s == nil || s.db == nil || s.harnessInputs == nil {
		return nil
	}
	if allowDirect {
		if scope := resumeWakeScope(ctx); scope != nil {
			inputs, err := s.db.ListSessionReadyHarnessInputs(ctx, *scope, harnessRecoveryBatchSize)
			if err != nil {
				return err
			}
			_, err = s.publishWakeBatch(ctx, inputs, true)
			return err
		}
		return s.scanReadyHarnessResumes(ctx, &s.directResumeScanMu, &s.directResumeScan, true)
	}
	return s.scanReadyHarnessResumes(ctx, &s.resumeScanMu, &s.resumeScan, false)
}

func (s *Service) scanReadyHarnessResumes(ctx context.Context, mu *sync.Mutex, scan *db.HarnessDispatchScan, allowDirect bool) error {
	if !mu.TryLock() {
		return nil
	}
	defer mu.Unlock()
	var publishErr error
	for range harnessRecoveryMaxBatchesTick {
		if ctx.Err() != nil {
			break
		}
		inputs, err := s.db.NextReadyHarnessInputs(ctx, harnessRecoveryBatchSize, scan)
		if err != nil {
			return errors.Join(publishErr, err)
		}
		published, err := s.publishWakeBatch(ctx, inputs, allowDirect)
		publishErr = errors.Join(publishErr, err)
		if !scan.More() || published == 0 {
			break
		}
	}
	return publishErr
}

func (s *Service) publishWakeBatch(ctx context.Context, inputs []db.HarnessWake, allowDirect bool) (int, error) {
	var publishErr error
	var deferred, published []db.HarnessWake
	for _, input := range inputs {
		if ctx.Err() != nil {
			break
		}
		directAccepted, err := s.sendHarnessWakeMessage(ctx, input, allowDirect)
		if err != nil {
			publishErr = errors.Join(publishErr, err)
			continue
		}
		if directAccepted {
			deferred = append(deferred, input)
		} else {
			published = append(published, input)
		}
	}
	if s.db != nil {
		if len(deferred) > 0 {
			if err := s.db.DeferHarnessInputsFallbackBatch(ctx, deferred); err != nil {
				publishErr = errors.Join(publishErr, err)
			}
		}
		if len(published) > 0 {
			if err := s.db.MarkHarnessInputsPublishedBatch(ctx, published); err != nil {
				publishErr = errors.Join(publishErr, err)
			}
		}
	}
	return len(deferred) + len(published), publishErr
}

func (s *Service) sendHarnessWakeMessage(ctx context.Context, input db.HarnessWake, allowDirect bool) (bool, error) {
	var content cloudharness.Input
	switch input.Kind {
	case db.HarnessChoiceResponse:
		content = cloudharness.ChoiceResponse{}
	case db.HarnessToolResult:
		content = cloudharness.ToolResultReady{}
	case db.HarnessSubagentResult:
		content = cloudharness.SubagentResultReady{}
	case db.HarnessBudgetResumed:
		content = cloudharness.BudgetResumed{}
	case db.HarnessTurnRecovery:
		content = cloudharness.TurnRecovery{}
	default:
		return false, db.ErrInvalidState
	}
	ref := input.Turn
	session := db.Session{UUID: ref.SessionUUID, WorkspaceUUID: ref.WorkspaceUUID, OrganizationUUID: ref.OrganizationUUID}
	message := cloudharness.InputMessage{GroupID: cloudharness.ThreadID(ref.EffectiveThreadUUID()), Content: content}
	return sendHarnessInput(ctx, s.harnessInputs(session), message, input.InputUUID, allowDirect)
}

func (s *Service) publishHarnessWake(ctx context.Context, input db.HarnessWake, allowDirect bool) error {
	directAccepted, err := s.sendHarnessWakeMessage(ctx, input, allowDirect)
	if err != nil {
		return err
	}
	if s.db == nil {
		return nil
	}
	if directAccepted {
		return s.db.DeferHarnessInputFallback(ctx, input)
	}
	return s.db.MarkHarnessInputPublished(ctx, input)
}

func (s *Service) publishChoiceWake(ctx context.Context, session db.Session, threadUUID, eventUUID string) error {
	return s.publishHarnessWake(ctx, db.HarnessWake{
		Turn: db.HarnessTurnRef{
			OrganizationUUID: session.OrganizationUUID,
			WorkspaceUUID:    session.WorkspaceUUID,
			SessionUUID:      session.UUID,
			ThreadUUID:       threadUUID,
		},
		InputUUID: eventUUID,
		Kind:      db.HarnessChoiceResponse,
	}, true)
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
			if err := s.publishChoiceWake(ctx, session, threadUUID, event.UUID); err != nil {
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
				if err := s.publishHarnessTurnWithRoute(ctx, turn, true, s.db.MarkHarnessTurnPublished); err != nil {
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
	if h == nil || h.service == nil {
		return nil
	}
	return h.service.publishDispatchableHarnessTurnsWithRoute(ctx, false, nil)
}

func (s *Service) publishDispatchableHarnessTurnsWithRoute(ctx context.Context, allowDirect bool, scope *db.HarnessTurnRef) error {
	if s == nil || s.db == nil || s.harnessInputs == nil {
		return nil
	}
	var (
		turns []db.HarnessTurn
		err   error
	)
	if scope != nil {
		turns, err = s.db.ListSessionDispatchableHarnessTurns(ctx, *scope, harnessRecoveryBatchSize)
	} else if allowDirect {
		turns, err = s.db.ListDispatchableHarnessTurns(ctx, harnessRecoveryBatchSize)
	} else {
		if !s.turnScanMu.TryLock() {
			return nil
		}
		defer s.turnScanMu.Unlock()
		turns, err = s.db.NextDispatchableHarnessTurns(ctx, harnessRecoveryBatchSize, time.Now().Add(-2*time.Second), &s.turnScan)
	}
	if err != nil {
		return err
	}
	var publishErr error
	toMark := make([]db.HarnessTurnRef, 0, len(turns))
	for _, turn := range turns {
		publishErr = errors.Join(publishErr, s.publishHarnessTurnWithRoute(ctx, turn, allowDirect, func(_ context.Context, ref db.HarnessTurnRef) error {
			toMark = append(toMark, ref)
			return nil
		}))
		if ctx.Err() != nil {
			break
		}
	}
	if len(toMark) > 0 {
		publishErr = errors.Join(publishErr, s.db.MarkHarnessTurnsPublishedBatch(ctx, toMark))
	}
	return publishErr
}

func (s *Service) publishHarnessTurn(ctx context.Context, turn db.HarnessTurn, markPublished func(context.Context, db.HarnessTurnRef) error) error {
	return s.publishHarnessTurnWithRoute(ctx, turn, true, markPublished)
}

func (s *Service) publishHarnessTurnWithRoute(ctx context.Context, turn db.HarnessTurn, allowDirect bool, markPublished func(context.Context, db.HarnessTurnRef) error) error {
	if s.harnessInputs == nil {
		return errors.New("harness input sender is unavailable")
	}
	message := turn.Message
	if s.eventPayloads != nil {
		var err error
		message, err = s.eventPayloads.RestoreHarnessTurn(ctx, turn)
		if err != nil {
			return err
		}
	}
	preparedBlocks, changed, err := s.PrepareHarnessTurnDocuments(ctx, turn.Ref, message.EventExternalID, message.Blocks)
	if err != nil {
		return err
	}
	if changed {
		message.Blocks = preparedBlocks
	}
	restoredText := turn.Message.NeedsRestore() && !message.NeedsRestore() && len(message.Blocks) == 0 && message.Text != ""
	if s.db != nil && (changed || restoredText) {
		if err := s.db.UpdateHarnessTurnInputMessage(ctx, turn.Ref, message); err != nil {
			return err
		}
	}
	ref := turn.Ref
	session := db.Session{UUID: ref.SessionUUID, WorkspaceUUID: ref.WorkspaceUUID, OrganizationUUID: ref.OrganizationUUID}
	inputMessage := cloudharness.InputMessage{
		GroupID:  cloudharness.ThreadID(ref.EffectiveThreadUUID()),
		Content:  cloudharness.NewUserMessage(message.Text, HarnessUserBlocks(message.Blocks)),
		Metadata: message.Metadata,
	}
	directAccepted, err := sendHarnessInput(ctx, s.harnessInputs(session), inputMessage, ref.UUID, allowDirect)
	if err != nil {
		return err
	}
	if directAccepted {
		return nil
	}
	return markPublished(ctx, ref)
}
