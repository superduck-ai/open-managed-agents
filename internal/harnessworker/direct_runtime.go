package harnessworker

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/redis/go-redis/v9"
	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/harnesslease"
	"github.com/superduck-ai/open-managed-agents/internal/harnesstranscript"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/messages"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
	"github.com/superduck-ai/open-managed-agents/internal/platformoauth"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/sessionfanout"
	"github.com/superduck-ai/open-managed-agents/internal/sessions"
	"github.com/superduck-ai/open-managed-agents/internal/telemetryexport"
	"github.com/superduck-ai/open-managed-agents/internal/tunnels"
	"github.com/superduck-ai/open-managed-agents/internal/vaults"
	"github.com/superduck-ai/open-managed-agents/internal/webhooks"
	"github.com/superduck-ai/open-managed-agents/internal/webtools"
)

type DirectRuntimeDeps struct {
	ModelCapabilities *modelcaps.Store
	Billing           *billing.Calculator
	Config            config.Config
	Secrets           *secrets.Service
	SessionEventBus   sessionfanout.EventBus
	Webhooks          webhooks.Publisher
	NATSConn          *nats.Conn
	Redis             *redis.Client
	TunnelBroker      *tunnels.Broker
	TraceExporter     *telemetryexport.Exporter
	WebTools          *webtools.Client
}

type harnessDirectRuntime interface {
	HarnessSkillDocuments(ctx context.Context, claim db.HarnessTurnClaim, directory string) ([]codesessions.HarnessSkillDocument, error)
	ResolveHarnessMCPTools(ctx context.Context, claim db.HarnessTurnClaim) (sessioncontract.HarnessMCPToolsResponse, error)
	WaitHarnessToolBatch(ctx context.Context, lease db.HarnessTurnLease, taskUUID, fallbackMessageID string, wait time.Duration) (bool, error)
	CompleteHarnessTool(ctx context.Context, claim db.HarnessTurnClaim) error
}

type modelTurnSession interface {
	CheckRetry(ctx context.Context) error
	Request() *codesessions.ModelRequest
	ApplyFrame(ctx context.Context, frame codesessions.HarnessModelFrame) error
	Abort(ctx context.Context, facts codesessions.HarnessModelFacts)
}

type modelTurnStarter interface {
	StartModelTurn(ctx context.Context, claim db.HarnessTurnClaim, qualifiedModelID string, compaction bool) (modelTurnSession, error)
}

type inStepCompactionTurnStarter interface {
	StartInStepCompaction(ctx context.Context, claim db.HarnessTurnClaim, qualifiedModelID string) (modelTurnSession, error)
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

func (s codeSessionTurnStarter) StartInStepCompaction(ctx context.Context, claim db.HarnessTurnClaim, qualifiedModelID string) (modelTurnSession, error) {
	req, err := s.service.BeginHarnessInStepCompaction(ctx, claim, qualifiedModelID)
	if err != nil {
		return nil, err
	}
	return &codeSessionTurnSession{service: s.service, request: req}, nil
}

type stepFailureSettler interface {
	FailHarnessStep(context.Context, db.HarnessTurnClaim) error
}

func (s codeSessionTurnStarter) FailHarnessStep(ctx context.Context, claim db.HarnessTurnClaim) error {
	return s.service.FailHarnessStep(ctx, claim)
}

type stepRejectionSettler interface {
	RejectHarnessStep(ctx context.Context, claim db.HarnessTurnClaim, reason string) error
}

func (s codeSessionTurnStarter) PublishHarnessCompactedEvent(ctx context.Context, claim db.HarnessTurnClaim, compactionID string, preCompactionTokens int64, summary *db.HarnessStepSummary) error {
	return s.service.PublishHarnessCompactedEvent(ctx, claim, compactionID, preCompactionTokens, summary)
}

func (s codeSessionTurnStarter) RejectHarnessStep(ctx context.Context, claim db.HarnessTurnClaim, reason string) error {
	return s.service.RejectHarnessStep(ctx, claim, reason)
}

func (s *codeSessionTurnSession) CheckRetry(ctx context.Context) error {
	return s.service.CheckHarnessModelRetry(ctx, s.request)
}

func (s *codeSessionTurnSession) Request() *codesessions.ModelRequest {
	return s.request
}

func (s *codeSessionTurnSession) ApplyFrame(ctx context.Context, frame codesessions.HarnessModelFrame) error {
	return s.service.ApplyHarnessModelFrame(ctx, s.request, frame)
}

func (s *codeSessionTurnSession) Abort(ctx context.Context, facts codesessions.HarnessModelFacts) {
	s.service.AbortHarnessModelStream(ctx, s.request, facts)
}

func (w *Worker) ConfigureDirectRuntime(deps DirectRuntimeDeps) *Worker {
	logger := logging.LoggerOrDefault(w.logger)
	w.modelCapabilities = deps.ModelCapabilities
	w.inheritSummaryEffort = deps.Config.EnvironmentRunner.CompactionInheritReasoning
	if w.pressureFailures == nil {
		w.pressureFailures = newPressureFailureCache()
	}
	w.pressureFailures.shared = deps.Redis
	billingCalculator := deps.Billing
	transcriptView := harnesstranscript.NewView(w.database, w.objects)
	filestoreService := filestore.NewService(deps.Config, w.database, w.database, w.objects).WithTranscripts(transcriptView)
	codeSessionService := codesessions.NewHarnessService(w.database, logger.With("component", "codesessions")).
		WithToolCallNotifications(deps.NATSConn).
		WithBilling(billingCalculator).
		WithModelCapabilities(deps.ModelCapabilities).
		WithWorkerEventState(nil, w.objects).
		WithTranscripts(transcriptView).
		WithSessionAttachments(filestoreService, deps.Config.Storage.MaxFileBytes).
		WithSessionSkills(filestoreService)
	if deps.Redis != nil {
		codeSessionService.
			WithCodeSessionCache(codesessions.NewRedisCodeSessionCache(deps.Redis)).
			WithSessionMetaCache(codesessions.NewRedisSessionMetaCache(deps.Redis))
		store := NewRedisAffinityStore(deps.Redis)
		w.WithAffinityStore(store)
		if w.queue != nil {
			w.queue.WithAffinityStore(store)
		}
		w.WithLeaseTracker(harnesslease.NewTracker(deps.Redis, harnesslease.TrackerOptions{
			Logger: logger.With("component", "harness_lease_tracker"),
		}))
		w.WithRecoveryLeader(harnesslease.NewLeaderElector(deps.Redis, harnesslease.LeaderOptions{
			TTL:    harnesslease.DefaultTokenRecoveryLeaderTTL,
			Logger: logger.With("component", "harness_recovery_leader"),
		}))
	}
	if w.queue != nil {
		codeSessionService.
			WithHarnessInputSender(w.queue.InputSender).
			WithHarnessSessionPurger(w.queue.PurgeSession).
			WithHarnessThreadPurger(w.queue.PurgeThread).
			WithHarnessControlPublisher(w.queue.PublishControl).
			WithHarnessControlCapturer(w.queue.RequestCancel).
			WithHarnessToolExecutePublisher(w.queue.PublishToolExecute).
			WithHarnessToolEventPublisher(w.queue.PublishToolEvent).
			WithHarnessBatchReadyPublisher(w.queue.PublishToolBatchReady)
	}
	fanout := sessionfanout.PublishOnly(deps.SessionEventBus)
	var webhookEnqueuer *webhooks.Enqueuer
	if deps.Webhooks != nil {
		webhookEnqueuer = webhooks.NewEnqueuer(w.database, deps.Webhooks, logger.With("component", "webhooks"))
	}
	sessionsHandler := sessions.NewHandler(
		deps.Config,
		w.database,
		codeSessionService,
		webhookEnqueuer,
		fanout,
		deps.Secrets,
		logger.With("component", "sessions"),
	)
	sessionsHandler.WithSessionAttachments(filestoreService)
	w.statusEventPublisher = sessionsHandler.PublishPersistedSessionEvents

	var oauthRefreshLease vaults.OAuthRefreshLease
	if deps.Redis != nil {
		if lease, err := vaults.NewRedisOAuthRefreshLease(deps.Redis); err == nil {
			oauthRefreshLease = lease
		} else {
			logger.Warn("configure oauth refresh lease", "error", err)
		}
	}
	envOAuthProviders := platformoauth.NewResolver(w.database, deps.Secrets, logger.With("component", "env_oauth_providers"))
	codeSessionHandler := codesessions.NewHandler(deps.Config, codeSessionService, nil, logger.With("component", "codesessions")).
		WithEnvOAuthProviders(envOAuthProviders).
		WithVaultSecrets(deps.Secrets, oauthRefreshLease, webhookEnqueuer).
		WithTraceExporter(deps.TraceExporter).
		WithAgentSpans(w.agentSpans).
		WithImageAttachments(w.objects).
		WithWebTools(deps.WebTools)
	if deps.Redis != nil {
		codeSessionHandler.WithSandboxToolHeartbeatCache(codesessions.NewRedisSandboxToolHeartbeatCache(deps.Redis))
	}
	if deps.TunnelBroker != nil {
		codeSessionHandler.WithTunnelInvoker(tunnels.NewIngressHandler(deps.Config.Tunnel, w.database, deps.TunnelBroker, logger.With("component", "tunnel_ingress")))
	}

	w.directModels = messages.NewDirectExecutor(w.database, deps.Secrets, logger.With("component", "messages")).
		WithMetering(billingCalculator).
		WithFileStore(w.objects)
	w.directModels.WithTokenLedger(w.database)
	w.documentService = codeSessionService
	w.turnStarter = codeSessionTurnStarter{service: codeSessionService}
	w.spanPrimary = codeSessionService.HarnessPrimaryThreadID
	w.directRuntime = codeSessionHandler
	return w
}

type directModelRun struct {
	client       *http.Client
	call         *messages.DirectCall
	session      modelTurnSession
	finished     bool
	admissionErr error
}

func (w *Worker) beginDirectCall(claim db.HarnessTurnClaim, config modelConfig, compaction bool) (*directModelRun, error) {
	if w.directModels == nil || w.turnStarter == nil {
		return nil, errors.New("harness direct model runtime is not configured")
	}
	return w.newDirectModelRun(claim, config, func(ctx context.Context, claim db.HarnessTurnClaim, qualifiedModelID string) (modelTurnSession, error) {
		return w.turnStarter.StartModelTurn(ctx, claim, qualifiedModelID, compaction)
	}), nil
}

func (w *Worker) beginInStepCompactionCall(claim db.HarnessTurnClaim, config modelConfig) (*directModelRun, error) {
	if w.directModels == nil || w.turnStarter == nil {
		return nil, errors.New("harness direct model runtime is not configured")
	}
	starter, ok := w.turnStarter.(inStepCompactionTurnStarter)
	if !ok {
		return nil, nil
	}
	return w.newDirectModelRun(claim, config, func(ctx context.Context, claim db.HarnessTurnClaim, qualifiedModelID string) (modelTurnSession, error) {
		return starter.StartInStepCompaction(ctx, claim, qualifiedModelID)
	}), nil
}

func (w *Worker) newDirectModelRun(claim db.HarnessTurnClaim, config modelConfig, start func(context.Context, db.HarnessTurnClaim, string) (modelTurnSession, error)) *directModelRun {
	run := &directModelRun{}
	scope := messages.DirectScope{
		Lease:                   claim.Lease,
		OrganizationUUID:        claim.Lease.Ref.OrganizationUUID,
		WorkspaceUUID:           claim.Lease.Ref.WorkspaceUUID,
		PublicSessionUUID:       claim.Lease.Ref.SessionUUID,
		PublicSessionExternalID: claim.CodeSession.SessionExternalID,
		CodeSessionExternalID:   claim.CodeSession.ExternalID,
		SelectedModel:           config.selected,
		OnStart: func(ctx context.Context, qualifiedModelID string, attempt *db.HarnessLLMAttempt) (*codesessions.ModelRequest, error) {
			if run.admissionErr != nil {
				return nil, run.admissionErr
			}
			if run.session != nil {
				if err := run.session.CheckRetry(ctx); err != nil {
					run.admissionErr = err
					return nil, err
				}
				return run.session.Request(), nil
			}
			first := claim
			first.Lease.LedgerArm = attempt
			started, err := start(ctx, first, qualifiedModelID)
			if err != nil {
				run.admissionErr = err
				return nil, err
			}
			run.session = started
			return started.Request(), nil
		},
	}
	run.client, run.call = w.directModels.NewClient(scope)
	return run
}

func (r *directModelRun) admissionFailure(ctx context.Context) error {
	if !r.opened() || !errors.Is(r.admissionErr, db.ErrSessionBudgetReached) {
		return r.admissionErr
	}
	facts, _ := r.facts()
	if facts.EndedAt.IsZero() {
		facts.EndedAt = time.Now().UTC().Truncate(time.Microsecond)
	}
	if facts.ErrorType == "" {
		facts.ErrorType = "incomplete_response"
	}
	return errors.Join(r.admissionErr, r.finish(ctx, codesessions.HarnessModelFinal{Facts: facts}))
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
		facts, _ := r.facts()
		r.session.Abort(ctx, facts)
	}
}
