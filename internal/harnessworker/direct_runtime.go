package harnessworker

import (
	"context"
	"errors"
	"net/http"

	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/messages"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"
	"github.com/superduck-ai/open-managed-agents/internal/sessionfanout"
	"github.com/superduck-ai/open-managed-agents/internal/sessions"
	"github.com/superduck-ai/open-managed-agents/internal/webhooks"
)

type DirectRuntimeDeps struct {
	Config          config.Config
	Secrets         *secrets.Service
	SessionEventBus sessionfanout.EventBus
	Webhooks        webhooks.Publisher
}

type modelTurnSession interface {
	Request() *codesessions.ModelRequest
	ApplyFrame(ctx context.Context, frame codesessions.HarnessModelFrame) error
	Abort(ctx context.Context)
}

type modelTurnStarter interface {
	StartModelTurn(ctx context.Context, claim db.HarnessTurnClaim, qualifiedModelID string, compaction bool) (modelTurnSession, error)
}

type codeSessionTurnStarter struct {
	service *codesessions.Service
}

type codeSessionTurnSession struct {
	service *codesessions.Service
	request *codesessions.ModelRequest
}

func (s codeSessionTurnStarter) StartModelTurn(ctx context.Context, claim db.HarnessTurnClaim, qualifiedModelID string, compaction bool) (modelTurnSession, error) {
	req, err := s.service.BeginHarnessModelTurn(ctx, claim, qualifiedModelID, compaction)
	if err != nil {
		return nil, err
	}
	return &codeSessionTurnSession{service: s.service, request: req}, nil
}

func (s codeSessionTurnStarter) PublishHarnessCompactedEvent(ctx context.Context, claim db.HarnessTurnClaim, compactionID string, preCompactionTokens int64) error {
	return s.service.PublishHarnessCompactedEvent(ctx, claim, compactionID, preCompactionTokens)
}

func (s *codeSessionTurnSession) Request() *codesessions.ModelRequest {
	return s.request
}

func (s *codeSessionTurnSession) ApplyFrame(ctx context.Context, frame codesessions.HarnessModelFrame) error {
	return s.service.ApplyHarnessModelFrame(ctx, s.request, frame)
}

func (s *codeSessionTurnSession) Abort(ctx context.Context) {
	s.service.AbortHarnessModelStream(ctx, s.request)
}

type publishOnlyEventBus struct {
	base sessionfanout.EventBus
}

func (b publishOnlyEventBus) Publish(ctx context.Context, sessionID string, envelope sessionfanout.Envelope) error {
	return b.base.Publish(ctx, sessionID, envelope)
}

func (b publishOnlyEventBus) Subscribe(ctx context.Context, sessionID string) error {
	return b.base.Subscribe(ctx, sessionID)
}

func (b publishOnlyEventBus) Unsubscribe(sessionID string) error {
	return b.base.Unsubscribe(sessionID)
}

func (b publishOnlyEventBus) Register(sessionfanout.Handler, sessionfanout.ResetHandler) {}

func (b publishOnlyEventBus) Close() error {
	return nil
}

func (w *Worker) ConfigureDirectRuntime(deps DirectRuntimeDeps) *Worker {
	logger := logging.LoggerOrDefault(w.logger)
	billingCalculator := w.database.BillingCalculator()
	filestoreService := filestore.NewService(deps.Config, w.database, w.database, w.objects)
	codeSessionService := codesessions.NewHarnessService(w.database, logger.With("component", "codesessions")).
		WithBilling(billingCalculator).
		WithWorkerEventState(nil, w.objects).
		WithSessionAttachments(filestoreService, deps.Config.Storage.MaxFileBytes).
		WithSessionSkills(filestoreService)
	if w.queue != nil {
		codeSessionService.
			WithHarnessInputSender(w.queue.InputSender).
			WithHarnessSessionPurger(w.queue.PurgeSession).
			WithHarnessThreadPurger(w.queue.PurgeThread).
			WithHarnessControlPublisher(w.queue.PublishControl).
			WithHarnessToolExecutePublisher(w.queue.PublishToolExecute).
			WithHarnessToolEventPublisher(w.queue.PublishToolEvent).
			WithHarnessBatchReadyPublisher(w.queue.PublishToolBatchReady)
	}
	var fanout sessionfanout.EventBus
	if deps.SessionEventBus != nil {
		fanout = publishOnlyEventBus{base: deps.SessionEventBus}
	}
	var webhookEnqueuer *webhooks.Enqueuer
	if deps.Webhooks != nil {
		webhookEnqueuer = webhooks.NewEnqueuer(w.database, deps.Webhooks, logger.With("component", "webhooks"))
	}
	sessions.NewHandler(
		deps.Config,
		w.database,
		codeSessionService,
		webhookEnqueuer,
		fanout,
		deps.Secrets,
		logger.With("component", "sessions"),
	).WithSessionAttachments(filestoreService)

	w.directModels = messages.NewDirectExecutor(w.database, deps.Secrets, logger.With("component", "messages")).
		WithMetering(billingCalculator).
		WithFileStore(w.objects)
	w.turnStarter = codeSessionTurnStarter{service: codeSessionService}
	return w
}

type directModelRun struct {
	client   *http.Client
	call     *messages.DirectCall
	session  modelTurnSession
	finished bool
}

func (w *Worker) beginDirectCall(claim db.HarnessTurnClaim, config modelConfig, compaction bool) (*directModelRun, error) {
	if w.directModels == nil || w.turnStarter == nil {
		return nil, errors.New("harness direct model runtime is not configured")
	}
	run := &directModelRun{}
	scope := messages.DirectScope{
		OrganizationUUID:        claim.Lease.Ref.OrganizationUUID,
		WorkspaceUUID:           claim.Lease.Ref.WorkspaceUUID,
		PublicSessionUUID:       claim.Lease.Ref.SessionUUID,
		PublicSessionExternalID: claim.CodeSession.SessionExternalID,
		CodeSessionExternalID:   claim.CodeSession.ExternalID,
		SelectedModel:           config.selected,
		OnStart: func(ctx context.Context, qualifiedModelID string) (*codesessions.ModelRequest, error) {
			if run.session != nil {
				return run.session.Request(), nil
			}
			started, err := w.turnStarter.StartModelTurn(ctx, claim, qualifiedModelID, compaction)
			if err != nil {
				return nil, err
			}
			run.session = started
			return started.Request(), nil
		},
	}
	run.client, run.call = w.directModels.NewClient(scope)
	return run, nil
}

func (r *directModelRun) opened() bool {
	return r != nil && r.session != nil && r.call.Started()
}

func (r *directModelRun) facts() (codesessions.HarnessModelFacts, bool) {
	if r == nil || r.call == nil {
		return codesessions.HarnessModelFacts{}, false
	}
	return r.call.Facts()
}

func (r *directModelRun) applyFrame(ctx context.Context, frame codesessions.HarnessModelFrame) error {
	if r == nil || r.session == nil {
		return errors.New("harness model turn session is not active")
	}
	return r.session.ApplyFrame(ctx, frame)
}

func (r *directModelRun) finish(ctx context.Context, final codesessions.HarnessModelFinal) error {
	if r == nil || r.session == nil {
		return errors.New("harness model turn session is not active")
	}
	r.finished = true
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	return r.session.ApplyFrame(finishCtx, codesessions.HarnessModelFrame{
		Type:   codesessions.HarnessModelFinish,
		Result: &final,
	})
}

func (r *directModelRun) closeIfUnfinished(ctx context.Context) {
	if r == nil || r.finished || !r.opened() {
		return
	}
	r.finished = true
	if ctx.Err() != nil {
		r.session.Abort(ctx)
	}
}
