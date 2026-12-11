package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/redis/go-redis/v9"
	"github.com/riverqueue/river"
	"github.com/superduck-ai/open-managed-agents/internal/agentspans"
	"github.com/superduck-ai/open-managed-agents/internal/api"
	"github.com/superduck-ai/open-managed-agents/internal/batches"
	"github.com/superduck-ai/open-managed-agents/internal/cleanup"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/deploymentjobs"
	"github.com/superduck-ai/open-managed-agents/internal/deployments"
	"github.com/superduck-ai/open-managed-agents/internal/diagnostics"
	"github.com/superduck-ai/open-managed-agents/internal/environments"
	"github.com/superduck-ai/open-managed-agents/internal/evaluations"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/identities"
	"github.com/superduck-ai/open-managed-agents/internal/invitations"
	"github.com/superduck-ai/open-managed-agents/internal/listeners"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/natsclient"
	"github.com/superduck-ai/open-managed-agents/internal/platformadmin"
	"github.com/superduck-ai/open-managed-agents/internal/platformauth"
	"github.com/superduck-ai/open-managed-agents/internal/platformsession"
	"github.com/superduck-ai/open-managed-agents/internal/porttunnel"
	"github.com/superduck-ai/open-managed-agents/internal/pricing"
	"github.com/superduck-ai/open-managed-agents/internal/redisclient"
	"github.com/superduck-ai/open-managed-agents/internal/riverjobs"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
	"github.com/superduck-ai/open-managed-agents/internal/secretservice"
	"github.com/superduck-ai/open-managed-agents/internal/sessionfanout"
	"github.com/superduck-ai/open-managed-agents/internal/sessionports"
	"github.com/superduck-ai/open-managed-agents/internal/sessions"
	skillsapi "github.com/superduck-ai/open-managed-agents/internal/skills"
	"github.com/superduck-ai/open-managed-agents/internal/statemetrics"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry"
	"github.com/superduck-ai/open-managed-agents/internal/telemetryexport"
	"github.com/superduck-ai/open-managed-agents/internal/transcriptretention"
	"github.com/superduck-ai/open-managed-agents/internal/tunnels"
	"github.com/superduck-ai/open-managed-agents/internal/webhooks"
	"github.com/superduck-ai/open-managed-agents/internal/webtools"
	"github.com/superduck-ai/open-managed-agents/internal/workerevents"
	"github.com/superduck-ai/open-managed-agents/skills"
	"go.opentelemetry.io/otel/trace"
)

func main() {
	logger := slog.New(logging.NewConsoleHandler(os.Stdout, slog.LevelInfo))
	slog.SetDefault(logger)

	if err := run(logger); err != nil {
		os.Exit(1)
	}
}

func run(bootstrap *slog.Logger) (err error) {
	logger := bootstrap
	shutdown := func() {}
	defer func() {
		if err != nil {
			logger.Error("application stopped", "error", err)
		}
		shutdown()
	}()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	telemetryRuntime, err := telemetry.Setup(ctx, cfg.Telemetry, cfg.Env, bootstrap)
	if err != nil {
		return fmt.Errorf("setup telemetry: %w", err)
	}
	shutdown = func() { shutdownTelemetry(telemetryRuntime, bootstrap) }
	level := cfg.Telemetry.Logs.SlogLevel()
	logger = newApplicationLogger(logging.NewConsoleHandler(os.Stdout, level), telemetryRuntime, level)
	slog.SetDefault(logger)

	closeDiagnostics, err := diagnostics.Start(cfg.Server.DiagnosticsAddr, os.Getenv("OMA_DIAGNOSTICS_LISTENER_FD"), logger.With("component", "diagnostics"))
	if err != nil {
		return fmt.Errorf("start diagnostics: %w", err)
	}
	defer func() { _ = closeDiagnostics() }()

	database, err := db.Open(ctx, cfg, logger.With("component", "database"))
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer database.Close()

	if err := initializeDatabase(ctx, cfg, database, logger); err != nil {
		return err
	}
	syncModelPrices(ctx, database, logger)
	redisClient, err := redisclient.Open(ctx, cfg.Redis.URL)
	if err != nil {
		return fmt.Errorf("open redis client: %w", err)
	}
	defer redisClient.Close()
	platformSessions := platformsession.NewRedisStore(redisClient)
	platformAuthProvider := platformauth.New(cfg.Auth, database, redisClient, logger.With("component", "platform_auth"))
	natsConnection, err := natsclient.Open(ctx, cfg.NATS, logger.With("component", "nats"))
	if err != nil {
		return fmt.Errorf("open nats client: %w", err)
	}
	defer drainNATS(natsConnection, logger)
	harnessWiring, err := provisionHarnessServerWiring(ctx, natsConnection, cfg)
	if err != nil {
		return err
	}
	sessionEventBus, err := sessionfanout.NewNATS(ctx, natsConnection, logger.With("component", "session_event_bus"))
	if err != nil {
		return fmt.Errorf("open session event fanout: %w", err)
	}
	defer sessionEventBus.Close()
	workerEventBroker, err := workerevents.NewJetStream(ctx, natsConnection, cfg.NATS.WorkerEventStream)
	if err != nil {
		return fmt.Errorf("open worker event broker: %w", err)
	}
	logger.Info("nats messaging ready", "jetstream", true)

	storageClient, objectStore, err := initializeStorage(ctx, cfg, database, logger)
	if err != nil {
		return err
	}
	tunnelBroker, err := tunnels.NewBroker(ctx, natsConnection, cfg.Tunnel, tunnels.NewPayloadStore(database, objectStore), tunnels.NewRequestBindings(redisClient, cfg.Tunnel.RequestTimeout+cfg.Tunnel.TombstoneTTL))
	if err != nil {
		return fmt.Errorf("open tunnel broker: %w", err)
	}
	defer tunnelBroker.Close()

	sessionPortSettings, sessionPorts, err := startSessionPorts(ctx, cfg, redisClient, natsConnection, logger)
	if err != nil {
		return fmt.Errorf("configure session ports: %w", err)
	}

	workerEventAcks := workerevents.NewRedisAckStore(redisClient)
	// 启动时只构造一套 code-session 签发器，并同时注入 HTTP server 与 environment runner。
	codeRuntime, err := loadCodeRuntime(cfg)
	if err != nil {
		return err
	}
	// Filestore 与 code-session ingress 使用独立的 claims 与验证器；
	// 生产环境可共用同一 Ed25519 私钥文件，但两种 token 绝不互相代用。
	filestoreCredentials, err := filestore.NewTokenCredentials(cfg)
	if err != nil {
		return fmt.Errorf("load filestore credentials: %w", err)
	}
	vaultSecrets, err := secretservice.New(cfg.Vault.MasterKey)
	if err != nil {
		return fmt.Errorf("load vault secrets service: %w", err)
	}
	filestoreService := filestore.NewService(cfg, database, database, objectStore)
	cleanup.NewWorker(database, storageClient, 30*time.Second, logger.With("component", "cleanup")).Start(ctx)
	// 常规资源共享默认 bucket；清理任务通过 client 按各自持久化的 bucket 选择对象存储。
	filestore.NewCleanupWorker(database, storageClient, logger.With("component", "filestore_cleanup")).Start(ctx)
	batches.NewWorker(
		database,
		objectStore,
		cfg.Batch,
		batches.NewHTTPUpstreamClient(database, vaultSecrets, cfg.Batch),
		logger.With("component", "batches"),
	).Start(ctx)
	telemetryExporter, stopTelemetryWorker, err := startTelemetryExport(ctx, natsConnection, database, vaultSecrets, cfg, logger)
	if err != nil {
		return err
	}
	defer stopTelemetryWorker()
	agentSpans, stopAgentSpans := startAgentSpans(database, telemetryExporter, cfg, logger)
	defer stopAgentSpans()
	environmentLogger := logger.With("component", "environment_runner")
	sandboxProvider := e2bruntime.NewProvider(cfg.E2B, cfg.EnvironmentPackages.RegistryHosts()...)
	// runner 与 worker-event 过期处置共享同一个 code-session Service，
	// 过期策略只存在一份实现。
	runnerCodeSessions := codesessions.NewServiceWithCredentials(database, codeRuntime.credentials, environmentLogger).
		WithWorkerEventBroker(workerEventBroker).
		WithHarnessInputSender(harnessWiring.inputSender).
		WithWorkerEventState(workerEventAcks, objectStore).
		WithSessionAttachments(filestoreService, cfg.Storage.MaxFileBytes).
		WithSessionPorts(sessionPortSettings).
		WithAgentSpans(agentSpans)
	codesessions.NewWorkerEventExpiryWorker(runnerCodeSessions, logger.With("component", "worker_event_expiry")).Start(ctx)
	environmentRunner, err := environments.NewRunner(environments.RunnerDependencies{
		DB:              database,
		Provider:        sandboxProvider,
		Config:          cfg,
		CodeSessions:    runnerCodeSessions,
		Skills:          skillsapi.NewRuntimeResolver(database),
		FilestoreTokens: filestoreCredentials,
		Logger:          environmentLogger,
	})
	if err != nil {
		return fmt.Errorf("create environment runner: %w", err)
	}
	stopRunner := environmentRunner.Start(ctx)
	defer stopRunner()
	var sandboxProvisionWorker *environments.SandboxProvisionWorker
	if cfg.EnvironmentRunner.CloudHarness {
		sandboxProvisionWorker = environments.NewSandboxProvisionWorker(
			uuid.NewString(),
			database,
			environmentRunner,
			nil,
			harnessWiring.provisionWatch,
			logger.With("component", "sandbox_provision"),
		)
	}
	webhookQueue, err := webhooks.NewQueue(ctx, natsConnection, cfg.NATS.WebhookStream, cfg.Webhook)
	if err != nil {
		return fmt.Errorf("open webhook queue: %w", err)
	}
	webhookEnqueuer := webhooks.NewEnqueuer(database, webhookQueue, logger.With("component", "webhooks"))
	stopWebhookWorker, err := webhooks.NewWorker(database, webhookQueue, cfg.Webhook, logger.With("component", "webhook_worker")).Start(ctx)
	if err != nil {
		return fmt.Errorf("start webhook worker: %w", err)
	}
	defer stopWebhookWorker()
	workers := river.NewWorkers()
	queues := jobQueues(workers, database, cfg, logger, platformAuthProvider.VerifiedLoginEnabled())
	prebuilds := environments.NewPrebuilds(database, cfg, logger.With("component", "environment_prebuild"))
	prebuilds.Register(workers)
	deploymentStore := deployments.NewStore(database, logger.With("component", "deployments")).
		WithEventPayloadStorage(objectStore).WithWebhooks(webhookEnqueuer)
	deployments.RegisterWorkers(workers, deploymentStore)
	lifecycle := environments.NewSandboxLifecycle(database, sandboxProvider,
		cfg.SandboxLifecycle, logger.With("component", "sandbox_lifecycle"))
	lifecycle.Register(workers)
	transcripts, err := transcriptretention.New(database, objectStore, cfg.TranscriptArchive, logger.With("component", "transcript-archive"))
	if err != nil {
		return fmt.Errorf("create transcript archive service: %w", err)
	}
	transcripts.Register(workers)
	evaluationRunner := evaluations.NewTaskRunner(database, logger.With("component", "evaluation_runner")).
		WithRubricModel(evaluations.NewRubricModel(database, vaultSecrets))
	evaluationJobs := evaluations.NewJobs(evaluationRunner)
	evaluationJobs.Register(workers)
	identities.RegisterWorkers(workers, database, logger.With("component", "identities"))

	jobClient, err := riverjobs.NewClient(database, logger.With("component", "river_jobs"), workers, queues)
	if err != nil {
		return fmt.Errorf("create River client: %w", err)
	}
	if err := configurePeriodicJobs(ctx, jobClient, []periodicJob{
		{"sandbox lifecycle", lifecycle}, {"transcript archive", transcripts}, {"evaluation jobs", evaluationJobs},
	}); err != nil {
		return err
	}
	deploymentStore.Configure(jobClient)
	prebuilds.Configure(jobClient)
	stopReporter, err := startStateMetrics(ctx, cfg, database, natsConnection, logger)
	if err != nil {
		return err
	}
	defer stopReporter()

	apiServer := api.NewServer(api.ServerDeps{
		ToolCallNotifications:           natsConnection,
		ToolCallContext:                 ctx,
		EvaluationRunner:                evaluationRunner,
		SessionPorts:                    sessionPortSettings,
		SessionPortRegistry:             sessionPorts.Registry,
		SessionPortRouter:               sessionPorts.Router,
		InvitationJobs:                  jobClient,
		Prebuilds:                       prebuilds,
		SandboxLifecycle:                lifecycle,
		Config:                          cfg,
		DB:                              database,
		Deployments:                     deploymentStore,
		WebhookEnqueuer:                 webhookEnqueuer,
		TelemetryExporter:               telemetryExporter,
		AgentSpans:                      agentSpans,
		ObjectStore:                     objectStore,
		Logger:                          logger,
		PlatformStore:                   platformSessions,
		PlatformAuth:                    platformAuthProvider,
		CodeSessionCredentials:          codeRuntime.credentials,
		BrainClaims:                     codeRuntime.claims,
		WebTools:                        codeRuntime.web,
		SandboxTimeoutExtender:          sandboxProvider,
		SandboxProvisioner:              environmentRunner,
		CloudHarnessInitializer:         environmentRunner,
		FilestoreCredentials:            filestoreCredentials,
		FilestoreService:                filestoreService,
		VaultSecrets:                    vaultSecrets,
		Redis:                           redisClient,
		SessionEventBus:                 sessionEventBus,
		WorkerEventBroker:               workerEventBroker,
		HarnessInputSender:              harnessWiring.inputSender,
		HarnessSessionPurger:            harnessWiring.sessionPurger,
		HarnessThreadPurger:             harnessWiring.threadPurger,
		HarnessControlPublisher:         harnessWiring.controlPublisher,
		HarnessToolExecutePublisher:     harnessWiring.toolExecutePublisher,
		HarnessToolExecuteConsumer:      harnessWiring.toolExecuteConsumer,
		HarnessToolEventPublisher:       harnessWiring.toolEventPublisher,
		HarnessToolEventConsumer:        harnessWiring.toolEventConsumer,
		HarnessBatchReadyPublisher:      harnessWiring.batchReadyPublisher,
		HarnessSandboxProvisionPub:      harnessWiring.provisionPublisher,
		HarnessSandboxProvisionConsumer: harnessWiring.provisionConsumer,
		HarnessSandboxProvisionRetirer:  environmentRunner.RetireProvisionSandbox,
		SandboxProvisionWorker:          sandboxProvisionWorker,
		TunnelBroker:                    tunnelBroker,
		TunnelPresence:                  tunnels.NewConnectorPresence(redisClient, cfg.Tunnel.PresenceTTL),
		WorkerEventAcks:                 workerEventAcks,
	})
	apiServer.RegisterSessionTitleWorker(workers, jobClient)
	if err := jobClient.Start(ctx); err != nil {
		return fmt.Errorf("start River workers: %w", err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), riverjobs.SoftStopTimeout+5*time.Second)
		defer cancel()
		if err := jobClient.Stop(stopCtx); err != nil {
			logger.Error("stop River workers", "error", err)
		}
	}()

	apiServer.StartChannels(ctx)
	stopChannels := sync.OnceFunc(apiServer.StopChannels)
	defer stopChannels()
	server := &http.Server{
		Addr:              cfg.Server.Addr,
		Handler:           apiServer,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       10 * time.Minute,
		WriteTimeout:      10 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}

	defer sessionPorts.Close()
	return serveHTTP(ctx, server, logger, stopChannels)
}

type periodicJobConfigurer interface {
	Configure(context.Context, *river.Client[*sql.Tx]) error
}

type periodicJob struct {
	name       string
	configurer periodicJobConfigurer
}

func configurePeriodicJobs(ctx context.Context, client *river.Client[*sql.Tx], jobs []periodicJob) error {
	for _, job := range jobs {
		if err := job.configurer.Configure(ctx, client); err != nil {
			return fmt.Errorf("configure %s: %w", job.name, err)
		}
	}
	return nil
}

func jobQueues(workers *river.Workers, database *db.DB, cfg config.Config, logger *slog.Logger, invitationsEnabled bool) map[string]river.QueueConfig {
	queues := map[string]river.QueueConfig{
		environments.PrebuildQueue:         {MaxWorkers: 4},
		deploymentjobs.Queue:               {MaxWorkers: 10},
		environments.SandboxLifecycleQueue: {MaxWorkers: 4},
		transcriptretention.Queue:          {MaxWorkers: 2},
		evaluations.JobQueue:               {MaxWorkers: 4},
		identities.CleanupQueue:            {MaxWorkers: 2},
		sessions.TitleQueue:                {MaxWorkers: 2},
	}
	if invitationsEnabled {
		queues[platformadmin.DeliveryQueue] = river.QueueConfig{MaxWorkers: 4}
		platformadmin.RegisterDeliveryWorker(workers, database, invitations.NewMailer(cfg.Auth, database, logger.With("component", "platform_invitation_mail")))
	}
	return queues
}

type harnessServerWiring struct {
	inputSender          codesessions.HarnessInputSenderFactory
	sessionPurger        func(context.Context, string) error
	threadPurger         func(context.Context, string, string) error
	controlPublisher     func(context.Context, db.HarnessControlSignal) error
	toolExecutePublisher func(context.Context, db.HarnessToolExecution) error
	toolExecuteConsumer  codesessions.HarnessToolExecuteConsumer
	toolEventPublisher   func(context.Context, db.HarnessToolEvent) error
	toolEventConsumer    codesessions.HarnessToolEventConsumer
	batchReadyPublisher  func(string, string, string) error
	provisionPublisher   func(context.Context, db.HarnessSandboxProvision) error
	provisionConsumer    codesessions.HarnessSandboxProvisionConsumer
	provisionWatch       environments.SandboxProvisionControlWatchFunc
}

func provisionHarnessServerWiring(ctx context.Context, conn *nats.Conn, cfg config.Config) (harnessServerWiring, error) {
	if !cfg.EnvironmentRunner.CloudHarness {
		return harnessServerWiring{}, nil
	}
	harnessQueue, err := harnessworker.Provision(ctx, conn, cfg.NATS.WorkerEventStream.Replicas)
	if err != nil {
		return harnessServerWiring{}, fmt.Errorf("configure harness task stream: %w", err)
	}
	return harnessServerWiring{
		inputSender:          harnessQueue.InputSender,
		sessionPurger:        harnessQueue.PurgeSession,
		threadPurger:         harnessQueue.PurgeThread,
		controlPublisher:     harnessQueue.PublishControl,
		toolExecutePublisher: harnessQueue.PublishToolExecute,
		toolExecuteConsumer: func(consumeCtx context.Context, consumeLogger *slog.Logger, handle func(context.Context, db.HarnessToolExecution) codesessions.HarnessToolEventDecision) {
			harnessQueue.ConsumeSandboxToolExecutions(consumeCtx, cfg.EnvironmentRunner.SandboxToolExecuteConcurrency, consumeLogger, handle)
		},
		toolEventPublisher:  harnessQueue.PublishToolEvent,
		toolEventConsumer:   harnessQueue.ConsumeToolEvents,
		batchReadyPublisher: harnessQueue.PublishToolBatchReady,
		provisionPublisher:  harnessQueue.PublishSandboxProvision,
		provisionConsumer: func(consumeCtx context.Context, consumeLogger *slog.Logger, handle func(context.Context, db.HarnessSandboxProvision, func())) {
			harnessQueue.ConsumeSandboxProvisions(consumeCtx, cfg.EnvironmentRunner.SandboxProvisionConcurrency, consumeLogger, handle)
		},
		provisionWatch: func(watchCtx context.Context, sessionUUID string, watchLogger *slog.Logger) (func(context.CancelFunc) bool, func(), error) {
			watcher, watchErr := harnessQueue.WatchControl(watchCtx, sessionUUID, watchLogger)
			if watchErr != nil {
				return nil, nil, watchErr
			}
			return func(cancel context.CancelFunc) bool {
				return watcher.Bind(harnessworker.ControlTarget{SessionUUID: sessionUUID}, cancel)
			}, watcher.Close, nil
		},
	}, nil
}

func serveHTTP(ctx context.Context, server *http.Server, logger *slog.Logger, stopChannels func()) error {
	listener, err := listeners.Open(server.Addr, os.Getenv("OMA_HTTP_LISTENER_FD"))
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer listener.Close()
	server.Handler = httpapi.WithStreamShutdown(ctx, server.Handler)
	errCh := make(chan error, 1)
	go func() {
		logger.Info("claude api server listening", "addr", server.Addr)
		errCh <- server.Serve(listener)
	}()

	select {
	case <-ctx.Done():
		stopChannels()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return shutdownHTTP(shutdownCtx, server)
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve: %w", err)
		}
	}
	return nil
}

func newApplicationLogger(console slog.Handler, telemetryRuntime *telemetry.Runtime, level slog.Level) *slog.Logger {
	var handler slog.Handler = logging.NewContextHandler(console, logContextAttrs)
	if otelHandler := telemetryRuntime.LogHandler(); otelHandler != nil {
		handler = slog.NewMultiHandler(handler, logging.NewContextHandler(logging.NewLevelHandler(otelHandler, level), requestIDAttrs))
	}
	return slog.New(handler)
}

func logContextAttrs(ctx context.Context) []slog.Attr {
	attrs := make([]slog.Attr, 0, 3)
	if spanContext := trace.SpanContextFromContext(ctx); spanContext.IsValid() {
		attrs = append(attrs,
			slog.String("trace_id", spanContext.TraceID().String()),
			slog.String("span_id", spanContext.SpanID().String()),
		)
	}
	return append(attrs, requestIDAttrs(ctx)...)
}

func requestIDAttrs(ctx context.Context) []slog.Attr {
	if requestID := httpapi.RequestID(ctx); requestID != "" {
		return []slog.Attr{slog.String("request_id", requestID)}
	}
	return nil
}

func shutdownTelemetry(telemetryRuntime *telemetry.Runtime, bootstrap *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := telemetryRuntime.Shutdown(ctx); err != nil {
		bootstrap.WarnContext(ctx, "shutdown telemetry", "error", err)
	}
}

func startStateMetrics(ctx context.Context, cfg config.Config, database *db.DB, natsConnection *nats.Conn, logger *slog.Logger) (func(), error) {
	if !cfg.Telemetry.StateMetricsActive() {
		return func() {}, nil
	}
	streams := []string{workerevents.StreamName, webhooks.StreamName, tunnels.CommandStreamName, telemetryexport.StreamName}
	consumers := []statemetrics.ConsumerTarget{{Stream: webhooks.StreamName, Consumer: webhooks.DeliveryConsumerName}}
	if cfg.EnvironmentRunner.CloudHarness {
		streams = append(streams, harnessworker.TurnsStreamName, harnessworker.ResumesStreamName, harnessworker.ToolExecuteStreamName, harnessworker.ToolEventsStreamName)
		for shard := range harnessworker.AffinityShardCount {
			consumers = append(consumers,
				statemetrics.ConsumerTarget{Stream: harnessworker.TurnsStreamName, Consumer: harnessworker.TurnsShardConsumerName(shard)},
				statemetrics.ConsumerTarget{Stream: harnessworker.ResumesStreamName, Consumer: harnessworker.ResumesShardConsumerName(shard)},
			)
		}
		consumers = append(consumers,
			statemetrics.ConsumerTarget{Stream: harnessworker.TurnsStreamName, Consumer: harnessworker.TurnsConsumerName},
			statemetrics.ConsumerTarget{Stream: harnessworker.ResumesStreamName, Consumer: harnessworker.ResumesConsumerName},
			statemetrics.ConsumerTarget{Stream: harnessworker.ToolExecuteStreamName, Consumer: harnessworker.ToolExecuteSandboxConsumerName},
			statemetrics.ConsumerTarget{Stream: harnessworker.ToolEventsStreamName, Consumer: harnessworker.ToolEventsConsumerName},
		)
	}
	reporter, err := statemetrics.New(statemetrics.Dependencies{
		DB: database, NATS: natsConnection, Config: cfg.Telemetry.StateMetrics,
		Streams:   streams,
		Consumers: consumers,
		Logger:    logger.With("component", "state_metrics"),
	})
	if err != nil {
		return nil, fmt.Errorf("create state metrics reporter: %w", err)
	}
	stop, err := reporter.Start(ctx)
	if err != nil {
		return nil, fmt.Errorf("start state metrics reporter: %w", err)
	}
	return stop, nil
}

func initializeStorage(ctx context.Context, cfg config.Config, database *db.DB, logger *slog.Logger) (storage.Client, storage.ObjectStore, error) {
	storageClient, err := storage.New(cfg.Storage)
	if err != nil {
		return nil, nil, fmt.Errorf("create object storage client: %w", err)
	}
	objectStore, err := storageClient.ForBucket(cfg.Storage.S3.Bucket)
	if err != nil {
		return nil, nil, fmt.Errorf("bind object storage bucket: %w", err)
	}
	if err := objectStore.Ensure(ctx); err != nil {
		return nil, nil, fmt.Errorf("ensure object store bucket: %w", err)
	}
	count, err := skillsapi.SyncBundledSkills(ctx, database, objectStore, catalog.Files)
	if err != nil {
		return nil, nil, fmt.Errorf("load bundled skills: %w", err)
	}
	logger.InfoContext(ctx, "bundled skills ready", "count", count)
	return storageClient, objectStore, nil
}

func initializeDatabase(ctx context.Context, cfg config.Config, database *db.DB, logger *slog.Logger) error {
	if cfg.Database.AutoMigrate {
		if err := database.Migrate(ctx); err != nil {
			return fmt.Errorf("migrate database: %w", err)
		}
		if err := riverjobs.Migrate(ctx, database, logger.With("component", "river_jobs")); err != nil {
			return fmt.Errorf("migrate River: %w", err)
		}
	} else {
		logger.Info("database auto migration disabled", "env", cfg.Env)
	}
	if err := database.Seed(ctx, cfg.Bootstrap); err != nil {
		return fmt.Errorf("seed database: %w", err)
	}
	return nil
}

func syncModelPrices(ctx context.Context, database *db.DB, logger *slog.Logger) {
	if err := pricing.Sync(ctx, database); err != nil {
		logger.Warn("sync model prices", "source", "openrouter", "error", err)
	}
	if err := pricing.SyncNarrows(ctx, database); err != nil {
		logger.Warn("sync model prices", "source", "narrows", "error", err)
	}
}

func shutdownHTTP(ctx context.Context, server *http.Server) error {
	if err := server.Shutdown(ctx); err != nil {
		return errors.Join(fmt.Errorf("shutdown server: %w", err), server.Close())
	}
	return nil
}

type codeRuntime struct {
	credentials *codesessions.SessionCredentials
	claims      codesessions.BrainClaimAuthenticator
	web         *webtools.Client
}

func loadCodeRuntime(cfg config.Config) (codeRuntime, error) {
	var runtime codeRuntime
	var err error
	runtime.credentials, err = codesessions.NewSessionCredentials(cfg)
	if err != nil {
		return runtime, fmt.Errorf("load code-session credentials: %w", err)
	}
	runtime.claims, err = codesessions.LoadBrainClaimAuthenticator(cfg.CodeSession.BrainClaimTokenFile)
	if err != nil {
		return runtime, fmt.Errorf("load brain claim token: %w", err)
	}
	runtime.web, err = webtools.Load(cfg.WebTools)
	if err != nil {
		return runtime, fmt.Errorf("load web tools: %w", err)
	}
	return runtime, nil
}

func startTelemetryExport(ctx context.Context, conn *nats.Conn, database *db.DB, opener telemetryexport.Opener, cfg config.Config, logger *slog.Logger) (*telemetryexport.Exporter, func(), error) {
	queue, err := telemetryexport.NewQueue(ctx, conn, cfg.NATS.TelemetryExportStream, cfg.TelemetryExport)
	if err != nil {
		return nil, nil, fmt.Errorf("open telemetry export queue: %w", err)
	}
	stop, err := telemetryexport.NewWorker(database, opener, queue, cfg.TelemetryExport, logger.With("component", "telemetry_export_worker")).Start(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("start telemetry export worker: %w", err)
	}
	return telemetryexport.NewExporter(database, queue), stop, nil
}

func startAgentSpans(database *db.DB, exporter *telemetryexport.Exporter, cfg config.Config, logger *slog.Logger) (*agentspans.Sink, func()) {
	sink := agentspans.NewSink(cfg.Observability, exporter, func(resolveCtx context.Context, orgUUID, wsUUID string) (string, error) {
		ids, err := database.TelemetryWorkspaceExternalIDs(resolveCtx, orgUUID, []string{wsUUID})
		if err != nil {
			return "", err
		}
		return ids[wsUUID], nil
	}, logger.With("component", "agent_spans"))
	if sink == nil {
		return nil, func() {}
	}
	return sink, func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		sink.Close(closeCtx)
	}
}

func drainNATS(connection *nats.Conn, logger *slog.Logger) {
	if err := connection.Drain(); err != nil {
		logger.Warn("drain nats connection", "error", err)
		connection.Close()
	}
}

func startSessionPorts(ctx context.Context, cfg config.Config, redisClient *redis.Client, natsConnection *nats.Conn, logger *slog.Logger) (*sessionports.Settings, porttunnel.Runtime, error) {
	settings, err := sessionports.New(cfg, logger.With("component", "session_port_gateway"))
	if err != nil || !settings.Enabled() {
		return settings, porttunnel.Runtime{}, err
	}
	runtime, err := porttunnel.Start(ctx, porttunnel.Deps{
		Redis:         redisClient,
		NATS:          natsConnection,
		Logger:        logger.With("component", "session_port_tunnel"),
		ForwardLogger: logger.With("component", "session_port_forwarding"),
	}, porttunnel.Options{
		AdvertiseAddr:       cfg.SessionPorts.InternalAdvertiseAddr,
		ListenAddr:          cfg.SessionPorts.InternalListenAddr,
		ForwardKey:          settings.ForwardKey(),
		MaxRequestBodyBytes: cfg.SessionPorts.MaxRequestBodyBytes,
		ResponseIdleTimeout: cfg.SessionPorts.ResponseIdleTimeout,
	})
	return settings, runtime, err
}
