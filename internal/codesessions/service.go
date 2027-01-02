package codesessions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/eventpayload"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/sandboxruntime"
	"github.com/superduck-ai/open-managed-agents/internal/sessionports"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry"
	"github.com/superduck-ai/open-managed-agents/internal/workerevents"
)

// Service 封装会被 sessions、environment runner 与 code-session HTTP handler 共同复用的业务能力。
// 它不持有 HTTP 鉴权、代理连接或日志状态，因而可以安全地注入非 HTTP 调用方。
type Service struct {
	skillReader            SessionSkillReader
	sandboxProvisioner     SandboxProvisioner
	eventPayloads          *eventpayload.Store
	db                     *db.DB
	credentials            *SessionCredentials
	logger                 *slog.Logger
	sink                   PublicEventSink
	sandboxTimeoutExtender SandboxTimeoutExtender
	sandboxTimeout         time.Duration
	workerEvents           workerevents.Broker
	workerEventAcks        workerevents.AckStore
	workerEventObjects     storage.ObjectStore
	billing                *billing.Calculator
	modelCapabilities      *modelcaps.Store
	attachments            SessionAttachmentStore
	attachmentFiles        sessionAttachmentFiles
	attachmentHTTP         *http.Client
	attachmentMaxBytes     int64
	sessionPorts           *sessionports.Settings
	brainClaimSem          chan struct{}
	envOAuthProviderPolicy EnvOAuthProviderPolicy
	toolOAuthAvailable     func(context.Context, db.CodeSession) bool
}

func (s *Service) PurgeWorkerEvents(ctx context.Context, codeSessionIDs []string) {
	if s == nil || len(codeSessionIDs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	s.purgeWorkerEvents(ctx, codeSessionIDs)
}

func (s *Service) purgeWorkerEvents(ctx context.Context, codeSessionIDs []string) {
	for _, codeSessionID := range codeSessionIDs {
		if err := s.workerEvents.PurgeSession(ctx, codeSessionID); err != nil {
			s.logger.WarnContext(ctx, "purge retired worker events", "code_session_id", codeSessionID, "error", err)
		}
		if ctx.Err() != nil {
			return
		}
	}
}

func (s *Service) reclaimClosedSubscription(codeSession db.CodeSession) {
	if codeSession.SessionUUID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	retired, err := s.db.IsSessionRetired(ctx, codeSession.OrganizationUUID, codeSession.WorkspaceUUID, codeSession.SessionUUID)
	if err != nil {
		s.logger.WarnContext(ctx, "check closed worker session", "code_session_id", codeSession.ExternalID, "error", err)
		return
	}
	if retired {
		s.purgeWorkerEvents(ctx, []string{codeSession.ExternalID})
	}
}

func NewServiceWithCredentials(database *db.DB, credentials *SessionCredentials, logger *slog.Logger) *Service {
	// 显式注入避免 Service 在同一进程中各自生成临时 Ed25519 密钥。
	if credentials == nil {
		panic("codesessions: session credentials are required")
	}
	logger = logging.LoggerOrDefault(logger)
	broker := workerevents.NewMemory()
	return &Service{
		eventPayloads:   eventpayload.New(database, nil),
		attachmentFiles: database,
		attachmentHTTP:  newMessageImageHTTPClient(),
		db:              database, credentials: credentials, logger: logger,
		workerEvents: broker, workerEventAcks: workerevents.NewMemoryAcknowledgementStore(),
		brainClaimSem: make(chan struct{}, brainClaimMaxConcurrentDB),
	}
}

// WithWorkerEventBroker wires the live transport copy of durable inbound events.
func (s *Service) WithWorkerEventBroker(broker workerevents.Broker) *Service {
	if s != nil && broker != nil {
		s.workerEvents = broker
	}
	return s
}

func (s *Service) WithWorkerEventState(acks workerevents.AckStore, objects storage.ObjectStore) *Service {
	if s == nil {
		return s
	}
	if acks != nil {
		s.workerEventAcks = acks
	}
	s.workerEventObjects = objects
	s.eventPayloads = eventpayload.New(s.db, objects)
	return s
}

// WithSandboxTimeoutExtender wires the provider lifecycle operation used to
// resume a paused sandbox when new public Session events are queued.
func (s *Service) WithSandboxTimeoutExtender(extender SandboxTimeoutExtender, timeout time.Duration) *Service {
	if s == nil {
		return s
	}
	s.sandboxTimeoutExtender = extender
	s.sandboxTimeout = timeout
	return s
}

func (s *Service) WithModelCapabilities(capabilities *modelcaps.Store) *Service {
	if s == nil {
		return s
	}
	s.modelCapabilities = capabilities
	return s
}

// WithBilling wires the model list-price calculator used to write the
// billing payload on synthesized span.model_request_end events.
func (s *Service) WithBilling(calculator *billing.Calculator) *Service {
	if s == nil {
		return s
	}
	s.billing = calculator
	return s
}

// Billing exposes the model list-price calculator for budget validation.
func (s *Service) Billing() *billing.Calculator {
	if s == nil {
		return nil
	}
	return s.billing
}

func (s *Service) QueuePublicSessionEvents(ctx context.Context, session db.Session, events []db.SessionEvent) error {
	return s.QueuePublicSessionEventsWithBatchMessages(ctx, session, events, unprocessedBatchMessageIDs(events))
}

func isReplayToolControlEvent(eventType string) bool {
	return eventType == "user.tool_confirmation" || eventType == "user.custom_tool_result" || eventType == "user.tool_result"
}

func unprocessedBatchMessageIDs(events []db.SessionEvent) []string {
	ids := make([]string, 0, len(events))
	for _, event := range events {
		if event.EventType == "user.message" && event.ExternalID != "" && event.ProcessedAt.IsZero() {
			ids = append(ids, event.ExternalID)
		}
	}
	return ids
}

func (s *Service) QueueSessionInputChanges(ctx context.Context, session db.Session, changes db.SessionEventChanges) error {
	return QueueSessionInputChangesWith(ctx, session, changes, s.QueuePublicSessionEventsWithBatchMessages)
}

func QueueSessionInputChangesWith(
	ctx context.Context,
	session db.Session,
	changes db.SessionEventChanges,
	enqueue func(context.Context, db.Session, []db.SessionEvent, []string) error,
) error {
	events := changes.WorkerInputEvents()
	batchMessageIDs := unprocessedBatchMessageIDs(events)
	if !changes.Replayed {
		return enqueue(ctx, session, events, batchMessageIDs)
	}
	for i := 0; i < len(events); {
		event := events[i]
		if isReplayToolControlEvent(event.EventType) {
			err := enqueue(ctx, session, []db.SessionEvent{event}, batchMessageIDs)
			if err != nil && !errors.Is(err, db.ErrSessionToolUseNotPending) && !errors.Is(err, db.ErrSessionInputConflict) {
				return err
			}
			i++
			continue
		}
		end := i + 1
		for end < len(events) && !isReplayToolControlEvent(events[end].EventType) {
			end++
		}
		if err := enqueue(ctx, session, events[i:end], batchMessageIDs); err != nil {
			return err
		}
		i = end
	}
	return nil
}

func (s *Service) QueuePublicSessionEventsWithBatchMessages(ctx context.Context, session db.Session, events []db.SessionEvent, batchMessageIDs []string) error {
	if s == nil || len(events) == 0 {
		return nil
	}
	codeSession, err := s.db.GetCodeSessionBySessionExternalID(ctx, session.WorkspaceUUID, session.ExternalID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil
		}
		return err
	}
	if codeSession.Status != "active" {
		return nil
	}
	payloads := make([]queuedPublicPayload, 0, len(events))
	queued := false
	for _, event := range events {
		if !maevents.IsPublicWorkerInputEvent(event.EventType) {
			continue
		}
		handled := false
		var controlErr error
		switch event.EventType {
		case "user.tool_confirmation":
			handled, controlErr = s.queueControlResponseForToolConfirmation(ctx, codeSession, event)
		case "user.custom_tool_result":
			handled, controlErr = s.queueControlResponseForCustomToolResult(ctx, codeSession, event)
		case "user.tool_result":
			handled, controlErr = s.queueControlResponseForSelfHostedToolResult(ctx, codeSession, event)
		}
		if controlErr != nil {
			return controlErr
		}
		if handled {
			queued = true
			continue
		}
		payload, err := s.publicWorkerPayload(ctx, codeSession, event)
		if err != nil {
			return fmt.Errorf("convert public session event %s: %w", event.ExternalID, err)
		}
		interruptEventID := ""
		if event.EventType == "user.interrupt" {
			interruptEventID = event.ExternalID
		}
		payloads = append(payloads, queuedPublicPayload{
			payload:          payload,
			createdAt:        event.CreatedAt,
			interruptEventID: interruptEventID,
			stableSeed:       publicSessionEventStableSeed(event),
		})
	}
	if len(payloads) == 0 && !queued {
		return nil
	}
	if len(payloads) > 0 {
		s.observeInputWorkerAvailability(ctx, codeSession, len(payloads), time.Now())
		if err := s.queuePublicPayloads(ctx, codeSession, payloads, batchMessageIDs); err != nil {
			return err
		}
	}
	return s.resumeSandboxForCodeSession(ctx, codeSession)
}

func (s *Service) resumeSandboxForCodeSession(ctx context.Context, codeSession db.CodeSession) error {
	ctx, span := telemetry.Start(ctx, "oma.sandbox.resume", telemetry.AttrCodeSessionID.String(codeSession.ExternalID), telemetry.AttrSessionID.String(codeSession.SessionExternalID))
	outcome, err := s.resumeSandbox(ctx, codeSession)
	if err != nil {
		outcome = telemetry.OutcomeError
	}
	span.SetAttributes(telemetry.AttrOutcome.String(outcome))
	telemetry.SetErrorStatus(span, err)
	span.End()
	return err
}

func (s *Service) resumeSandbox(ctx context.Context, codeSession db.CodeSession) (string, error) {
	if s.sandboxTimeoutExtender == nil {
		return "disabled", nil
	}
	if usesBrainClaimTransport(codeSession) {
		return "brain_claim", nil
	}

	external, err := s.selfHostedCodeSession(ctx, codeSession.ExternalID)
	if err != nil {
		return "", err
	}
	if external {
		return "self_hosted", nil
	}

	sandbox, err := s.db.GetResumableEnvironmentSandboxForCodeSession(ctx, codeSession.ExternalID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			scheduled, err := s.db.ScheduleEnvironmentSandboxRecoveryForCodeSession(ctx, codeSession.ExternalID, "", nil, telemetry.TraceParent(ctx))
			if err == nil && !scheduled {
				return "no_sandbox", nil
			}
			return "recovery_requested", err
		}
		return "", err
	}
	if sandbox.ProviderSandboxID == nil || *sandbox.ProviderSandboxID == "" {
		return "no_provider_id", nil
	}
	providerSandboxID := *sandbox.ProviderSandboxID
	err = s.sandboxTimeoutExtender.SetTimeout(ctx, providerSandboxID, s.sandboxTimeout)
	if err == nil {
		_, err = s.db.ResumeCodeSessionWorkerLeaseForSandbox(
			ctx,
			codeSession.OrganizationUUID,
			codeSession.WorkspaceUUID,
			codeSession.ExternalID,
			providerSandboxID,
			codeSessionWorkerLeaseTTL,
		)
		return "extended", err
	}
	if !errors.Is(err, sandboxruntime.ErrSandboxNotFound) {
		return "", err
	}
	scheduled, scheduleErr := s.db.ScheduleEnvironmentSandboxRecoveryForCodeSession(
		ctx,
		codeSession.ExternalID,
		providerSandboxID,
		err,
		telemetry.TraceParent(ctx),
	)
	if scheduleErr != nil {
		return "", fmt.Errorf("schedule replacement sandbox: %w", scheduleErr)
	}
	if scheduled {
		s.logger.InfoContext(
			ctx,
			"managed agent sandbox recovery scheduled",
			"code_session_id", codeSession.ExternalID,
			"provider_sandbox_id", providerSandboxID,
		)
	}
	return "recovery_scheduled", nil
}

type queuedPublicPayload struct {
	payload          json.RawMessage
	createdAt        time.Time
	interruptEventID string
	stableSeed       string
}

func (s *Service) QueueRawPublicSessionEvents(ctx context.Context, codeSession db.CodeSession, payloads []json.RawMessage) error {
	queued := make([]queuedPublicPayload, len(payloads))
	for i, payload := range payloads {
		queued[i] = queuedPublicPayload{payload: payload}
	}
	return s.queuePublicPayloads(ctx, codeSession, queued, nil)
}

func (s *Service) queuePublicPayloads(ctx context.Context, codeSession db.CodeSession, payloads []queuedPublicPayload, batchMessageIDs []string) error {
	if s == nil || len(payloads) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, workerPublicationTimeout)
	defer cancel()
	batch := &inboundPublicationBatch{service: s, interruptEventIDs: make([]string, 0, len(payloads))}
	defer batch.cleanupUnpublished(ctx)
	claimTransport := usesBrainClaimTransport(codeSession)
	wake := false
	wakeWithoutInterrupts := false
	rawInterrupts := make([]db.CodeSessionInterruptScope, 0)
	for _, item := range payloads {
		prepared, err := s.prepareInboundEvent(ctx, codeSession, item.payload, "public-session", item.stableSeed)
		if err != nil {
			return err
		}
		batch.events = append(batch.events, prepared)
		batch.interruptEventIDs = append(batch.interruptEventIDs, item.interruptEventID)
		if prepared.envelope.EventType == "user" && claimTransport {
			batch.brainUserInput = true
			wake = true
			wakeWithoutInterrupts = true
		}
		if prepared.envelope.EventType == "control_request" {
			if control, decodeErr := decodeWorkerControlRequestPayload(item.payload); decodeErr == nil && control.Request.Subtype == "interrupt" {
				rawInterrupts = append(rawInterrupts, db.CodeSessionInterruptScope{EventID: item.interruptEventID, ThreadID: control.SessionThreadID, CreatedAt: item.createdAt})
				if claimTransport {
					wake = true
				}
			}
		}
	}
	options := db.CodeSessionHandoffOptions{
		BatchMessageIDs:       batchMessageIDs,
		WakeWithoutInterrupts: wakeWithoutInterrupts,
	}
	if len(rawInterrupts) > 0 {
		primaryThreadID, err := s.resolvePrimaryThreadIDForInterrupt(ctx, codeSession)
		if err != nil {
			return err
		}
		options.PrimaryThreadID = primaryThreadID
		options.Interrupts = normalizeInterruptScopes(rawInterrupts, codeSession.ExternalID, primaryThreadID)
	}
	return s.publishInboundHandoff(ctx, codeSession, options, wake, func(_ db.CodeSession, superseded map[string]bool) error {
		return batch.publishSkipping(ctx, superseded)
	})
}

func (s *Service) resolvePrimaryThreadIDForInterrupt(ctx context.Context, codeSession db.CodeSession) (string, error) {
	if codeSession.SessionExternalID == "" {
		return "", nil
	}
	primary, found, err := s.db.GetPrimarySessionThreadExternalID(ctx, codeSession.WorkspaceUUID, codeSession.SessionExternalID)
	if err != nil {
		return "", err
	}
	if !found {
		return "", db.ErrNotFound
	}
	return primary, nil
}

func normalizeInterruptScopes(rawScopes []db.CodeSessionInterruptScope, codeSessionID, primaryThreadID string) []db.CodeSessionInterruptScope {
	scopes := make([]db.CodeSessionInterruptScope, 0, len(rawScopes))
	byThread := make(map[string]int, len(rawScopes))
	for _, item := range rawScopes {
		threadID := item.ThreadID
		if threadID == codeSessionID {
			threadID = primaryThreadID
		}
		if item.EventID != "" {
			scopes = append(scopes, db.CodeSessionInterruptScope{EventID: item.EventID, ThreadID: threadID, CreatedAt: item.CreatedAt})
			continue
		}
		if idx, exists := byThread[threadID]; exists {
			if item.CreatedAt.IsZero() || (!scopes[idx].CreatedAt.IsZero() && item.CreatedAt.After(scopes[idx].CreatedAt)) {
				scopes[idx].CreatedAt = item.CreatedAt
			}
			continue
		}
		byThread[threadID] = len(scopes)
		scopes = append(scopes, db.CodeSessionInterruptScope{ThreadID: threadID, CreatedAt: item.CreatedAt})
	}
	return scopes
}

func (s *Service) AppendWorkerEvent(ctx context.Context, route CodeSessionStreamRoute, raw json.RawMessage) error {
	if s == nil {
		return nil
	}
	codeSessionID := route.CodeSessionID
	prepared, err := prepareWorkerOutputEvent(codeSessionID, workerOutputEvent{Payload: raw}, time.Now().UTC())
	if err != nil {
		return err
	}
	if _, keepAlive := prepared.(preparedKeepAliveAction); keepAlive {
		return s.db.TouchCodeSessionWorkerActivity(ctx, codeSessionID)
	}
	return s.applyWorkerOutputEvents(ctx, route, 0, []preparedWorkerOutputEvent{prepared})
}

func (s *Service) AppendWorkerEventForEpoch(ctx context.Context, route CodeSessionStreamRoute, workerEpoch int64, raw json.RawMessage) error {
	if s == nil {
		return nil
	}
	codeSessionID := route.CodeSessionID
	prepared, err := prepareWorkerOutputEvent(codeSessionID, workerOutputEvent{Payload: raw}, time.Now().UTC())
	if err != nil {
		return err
	}
	if err := s.db.TouchCodeSessionWorkerActivityForEpoch(ctx, codeSessionID, workerEpoch); err != nil {
		return err
	}
	return s.applyWorkerOutputEvents(ctx, route, workerEpoch, []preparedWorkerOutputEvent{prepared})
}

func (s *Service) AppendWorkerOutputEventsForEpoch(ctx context.Context, route CodeSessionStreamRoute, workerEpoch int64, events []workerOutputEvent) error {
	if s == nil || len(events) == 0 {
		return nil
	}
	codeSessionID := route.CodeSessionID
	if codeSessionID == "" {
		return ErrProtocol
	}
	if workerEpoch <= 0 {
		return db.ErrWorkerEpochMismatch
	}
	now := time.Now().UTC()
	prepared, eventTypes, err := prepareWorkerOutputEvents(codeSessionID, events, now)
	annotateWorkerEventBatch(ctx, len(events), eventTypes)
	if err != nil {
		return err
	}
	if err := s.db.TouchCodeSessionWorkerActivityForEpoch(ctx, codeSessionID, workerEpoch); err != nil {
		return err
	}
	return s.applyWorkerOutputEvents(ctx, route, workerEpoch, prepared)
}

// preparedWorkerOutputEvent is implemented by each prepared worker output
// variant to keep the apply path type-safe.
type preparedWorkerOutputEvent interface {
	implPreparedWorkerOutputEvent()
}

type preparedNoopAction struct{}

type preparedKeepAliveAction struct{}

type preparedStreamAction struct {
	payload json.RawMessage
}

type preparedControlAction struct {
	request  workerControlRequestPayload
	metadata EventMetadata
}

type preparedPublicAction struct {
	payloads []json.RawMessage
}

func (preparedNoopAction) implPreparedWorkerOutputEvent()      {}
func (preparedKeepAliveAction) implPreparedWorkerOutputEvent() {}
func (preparedStreamAction) implPreparedWorkerOutputEvent()    {}
func (preparedControlAction) implPreparedWorkerOutputEvent()   {}
func (preparedPublicAction) implPreparedWorkerOutputEvent()    {}

func prepareWorkerOutputEvents(codeSessionID string, events []workerOutputEvent, now time.Time) ([]preparedWorkerOutputEvent, []string, error) {
	prepared := make([]preparedWorkerOutputEvent, 0, len(events))
	eventTypes := make([]string, 0, len(events))
	for i, event := range events {
		header, err := decodeWorkerPayloadHeader(event.Payload)
		if err == nil {
			eventTypes = append(eventTypes, header.Type)
		}
		var output preparedWorkerOutputEvent
		if err == nil {
			output, err = prepareDecodedWorkerOutputEvent(codeSessionID, header, event, now)
		}
		if err != nil {
			return nil, eventTypes, fmt.Errorf("%w: events[%d]: %v", ErrProtocol, i, err)
		}
		prepared = append(prepared, output)
	}
	return prepared, eventTypes, nil
}

func prepareWorkerOutputEvent(codeSessionID string, input workerOutputEvent, now time.Time) (preparedWorkerOutputEvent, error) {
	header, err := decodeWorkerPayloadHeader(input.Payload)
	if err != nil {
		return nil, err
	}
	return prepareDecodedWorkerOutputEvent(codeSessionID, header, input, now)
}

func prepareDecodedWorkerOutputEvent(codeSessionID string, header workerPayloadHeader, input workerOutputEvent, now time.Time) (preparedWorkerOutputEvent, error) {
	if codeSessionID == "" {
		return nil, ErrProtocol
	}
	if header.Type == "keep_alive" {
		return preparedKeepAliveAction{}, nil
	}
	payload, err := normalizeWorkerOutboundPayload(codeSessionID, input.Payload, now)
	if err != nil {
		return nil, err
	}
	meta, err := BuildEventMetadata(codeSessionID, "outbound", payload)
	if err != nil {
		return nil, err
	}
	if header.Type == "control_request" {
		prepared, err := prepareWorkerControlAction(payload, meta)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid control_request payload", ErrProtocol)
		}
		return prepared, nil
	}
	if input.Ephemeral {
		if meta.EventType == "stream_event" || maevents.IsStreamDelta(meta.EventType) {
			return preparedStreamAction{payload: payload}, nil
		}
		return preparedNoopAction{}, nil
	}
	if !isPublicWorkerOutputEvent(meta.EventType) {
		return preparedNoopAction{}, nil
	}
	publicPayloads, ok, err := publicPayloadsFromWorkerEvent(codeSessionID, transientWorkerEvent(meta, now), payload)
	if err != nil {
		return nil, err
	}
	if !ok {
		return preparedNoopAction{}, nil
	}

	return preparedPublicAction{payloads: publicPayloads}, nil
}

func prepareWorkerControlAction(payload json.RawMessage, meta EventMetadata) (preparedWorkerOutputEvent, error) {
	controlRequest, err := decodeWorkerControlRequestPayload(payload)
	if err != nil {
		return nil, errors.New("payload is an invalid control_request")
	}
	if controlRequest.Request.Subtype != "can_use_tool" && controlRequest.Request.Subtype != "request_oauth" {
		return preparedNoopAction{}, nil
	}
	return preparedControlAction{
		request:  controlRequest,
		metadata: meta,
	}, nil
}

func (s *Service) applyWorkerOutputEvents(ctx context.Context, route CodeSessionStreamRoute, workerEpoch int64, workerOutputEvents []preparedWorkerOutputEvent) error {
	for _, workerOutputEvent := range workerOutputEvents {
		if stream, ok := workerOutputEvent.(preparedStreamAction); ok {
			// Publish previews independently so an ingress batch cannot become one
			// oversized broker message or cause unrelated previews to fail together.
			s.publishWorkerStreamPayload(ctx, route, workerEpoch, stream.payload)
			continue
		}
		if err := s.applyNonStreamWorkerOutputEvent(ctx, route.CodeSessionID, workerEpoch, workerOutputEvent); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) applyNonStreamWorkerOutputEvent(ctx context.Context, codeSessionID string, workerEpoch int64, workerOutputEvent preparedWorkerOutputEvent) error {
	switch prepared := workerOutputEvent.(type) {
	case preparedNoopAction:
		return nil
	case preparedKeepAliveAction:
		return nil
	case preparedControlAction:
		return s.handleToolPermissionRequest(ctx, codeSessionID, workerEpoch, &prepared.request, prepared.metadata)
	case preparedPublicAction:
		return s.publishWorkerPublicPayloadsForEpoch(ctx, codeSessionID, workerEpoch, prepared.payloads)
	default:
		return fmt.Errorf("unsupported non-stream worker output event %T", workerOutputEvent)
	}
}

func (s *Service) publishWorkerStreamPayload(ctx context.Context, route CodeSessionStreamRoute, workerEpoch int64, payload json.RawMessage) {
	if len(payload) == 0 || s.sink == nil {
		return
	}
	if err := s.sink.PublishCodeSessionStreamEvent(ctx, route, workerEpoch, payload); err != nil {
		s.logger.WarnContext(ctx, "publish worker stream preview", "code_session_id", route.CodeSessionID, "worker_epoch", workerEpoch, "error", err)
	}
}

func transientWorkerEvent(meta EventMetadata, createdAt time.Time) db.CodeSessionEvent {
	return db.CodeSessionEvent{
		EventType:      meta.EventType,
		EventSubtype:   meta.EventSubtype,
		PayloadUUID:    meta.PayloadUUID,
		RequestID:      meta.RequestID,
		Payload:        meta.Payload,
		PayloadHash:    meta.PayloadHash,
		IdempotencyKey: meta.IdempotencyKey,
		CreatedAt:      createdAt,
	}
}

func (s *Service) prepareInitializeEvent(
	ctx context.Context,
	codeSession db.CodeSession,
	configRaw json.RawMessage,
	now time.Time,
) (preparedInboundEvent, error) {
	configObject := rawObject(configRaw)
	requestID := "initialize_" + strings.TrimPrefix(codeSession.ExternalID, "cse_")
	request := map[string]any{
		"subtype": "initialize",
	}
	if systemPrompt := strings.TrimSpace(stringField(configObject, "system_prompt")); systemPrompt != "" {
		request["systemPrompt"] = systemPrompt
	}
	if appendSystemPrompt := strings.TrimSpace(stringField(configObject, "append_system_prompt")); appendSystemPrompt != "" {
		request["appendSystemPrompt"] = appendSystemPrompt
	}
	payload, err := marshalRaw(map[string]any{
		"type":       "control_request",
		"uuid":       controlResponseUUID(codeSession.ExternalID, "initialize"),
		"session_id": codeSession.ExternalID,
		"created_at": formatTime(now),
		"timestamp":  formatTime(now),
		"request_id": requestID,
		"request":    request,
	})
	if err != nil {
		return preparedInboundEvent{}, err
	}
	return s.prepareInboundEvent(ctx, codeSession, payload, "internal", "initialize")
}

func (s *Service) publishPreparedInboundEvent(ctx context.Context, prepared preparedInboundEvent) error {
	if err := s.workerEvents.Publish(ctx, prepared.messageID, prepared.envelope); err != nil {
		// A failed PubAck is ambiguous: JetStream may already have persisted the
		// event. Keep any referenced object until logical expiry so a redelivery
		// can still load its offloaded payload, and let the caller retry with the
		// same message ID.
		return workerEventUnavailable(err)
	}
	return nil
}

func (s *Service) publishWorkerPublicPayloadsForEpoch(ctx context.Context, codeSessionID string, workerEpoch int64, payloads []json.RawMessage) error {
	if len(payloads) == 0 {
		return nil
	}
	codeSession, found, err := s.db.GetCodeSession(ctx, codeSessionID)
	if err != nil {
		return err
	}
	if !found {
		return db.ErrNotFound
	}
	if err := s.publishPublicPayloadsForCodeSessionEpoch(ctx, codeSession, workerEpoch, payloads); err != nil {
		return err
	}
	if !usesBrainClaimTransport(codeSession) {
		if err := s.publishSubagentInternalEvents(ctx, codeSession); err != nil {
			s.logger.ErrorContext(ctx, "publish subagent internal events", "code_session_id", codeSessionID, "error", err)
		}
	}
	return nil
}

func (s *Service) publishPublicPayloads(ctx context.Context, codeSessionID string, payloads []json.RawMessage) error {
	if len(payloads) == 0 {
		return nil
	}
	codeSession, found, err := s.db.GetCodeSession(ctx, codeSessionID)
	if err != nil {
		return err
	}
	if !found {
		return db.ErrNotFound
	}
	return s.publishPublicPayloadsForCodeSessionEpoch(ctx, codeSession, 0, payloads)
}

func (s *Service) publishPublicPayloadsForCodeSessionEpoch(ctx context.Context, codeSession db.CodeSession, workerEpoch int64, payloads []json.RawMessage) error {
	if s.sink == nil {
		return nil
	}
	enriched, err := s.enrichSubagentLifecycle(ctx, codeSession, payloads)
	if err != nil {
		return err
	}
	if workerEpoch > 0 {
		return s.sink.PublishCodeSessionEventsForEpoch(ctx, codeSession, workerEpoch, enriched)
	}
	return s.sink.PublishCodeSessionEvents(ctx, codeSession, enriched)
}

func (s *Service) publishSubagentInternalEvents(ctx context.Context, codeSession db.CodeSession) error {
	if usesBrainClaimTransport(codeSession) {
		return nil
	}
	threadByAgent, err := s.subagentThreadMappings(ctx, codeSession)
	if err != nil || len(threadByAgent) == 0 {
		return err
	}
	payloads := make([]json.RawMessage, 0, 32)
	afterSequence := int64(0)
	for {
		events, hasMore, err := s.eventPayloads.ListCodeSessionInternalEventsPage(ctx, db.ListCodeSessionInternalEventsPageParams{
			WorkspaceUUID:         codeSession.WorkspaceUUID,
			CodeSessionUUID:       codeSession.UUID,
			CodeSessionExternalID: codeSession.ExternalID,
			Subagents:             true,
			AfterSequence:         afterSequence,
			Limit:                 internalEventsPageSize,
		})
		if err != nil {
			return err
		}
		for _, event := range events {
			if event.AgentID == nil {
				continue
			}
			threadID := threadByAgent[strings.TrimSpace(*event.AgentID)]
			if threadID == "" {
				continue
			}
			eventPayloads, err := publicPayloadsFromInternalSubagentEvent(codeSession.ExternalID, event, threadID)
			if err != nil {
				return err
			}
			payloads = append(payloads, eventPayloads...)
		}
		if len(events) > 0 {
			afterSequence = events[len(events)-1].SequenceNum
		}
		if !hasMore {
			break
		}
	}
	if len(payloads) == 0 {
		return nil
	}
	return s.publishPublicPayloads(ctx, codeSession.ExternalID, payloads)
}

func (s *Service) PublishSubagentInternalEvents(ctx context.Context, codeSession db.CodeSession) error {
	if s == nil {
		return nil
	}
	return s.publishSubagentInternalEvents(ctx, codeSession)
}

func isPublicWorkerOutputEvent(eventType string) bool {
	return maevents.IsWorkerOutputEvent(eventType) || maevents.IsStreamDelta(eventType)
}

func rawObject(raw json.RawMessage) map[string]any {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return map[string]any{}
	}
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return map[string]any{}
	}
	return object
}

func requestIDString(requestID *string) string {
	if requestID == nil {
		return ""
	}
	return strings.TrimSpace(*requestID)
}

func stablePublicEventID(codeSessionID, seed string) string {
	sum := sha256.Sum256([]byte(codeSessionID + "\x00public\x00" + seed))
	return "sevt_" + hex.EncodeToString(sum[:16])
}

func derivedPrimarySessionEventID(codeSessionID, eventID, eventType string) string {
	sum := sha256.Sum256([]byte(codeSessionID + "\x00" + eventID + "\x00" + eventType + "\x00primary"))
	return "sevt_" + hex.EncodeToString(sum[:16])
}

func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// EventPayloadStore shares durable event storage with the public session handler.
func (s *Service) EventPayloadStore() *eventpayload.Store { return s.eventPayloads }
