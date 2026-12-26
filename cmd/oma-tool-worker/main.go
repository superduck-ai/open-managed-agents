package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/redis/go-redis/v9"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/environments"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/harnesslease"
	"github.com/superduck-ai/open-managed-agents/internal/harnesstranscript"
	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/mcpworker"
	"github.com/superduck-ai/open-managed-agents/internal/natsclient"
	"github.com/superduck-ai/open-managed-agents/internal/pricing"
	"github.com/superduck-ai/open-managed-agents/internal/redisclient"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
	"github.com/superduck-ai/open-managed-agents/internal/secretservice"
	"github.com/superduck-ai/open-managed-agents/internal/sessionfanout"
	"github.com/superduck-ai/open-managed-agents/internal/sessions"
	skillsapi "github.com/superduck-ai/open-managed-agents/internal/skills"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry"
	"github.com/superduck-ai/open-managed-agents/internal/webhooks"
)

type toolWorkerFlags struct {
	apiURL       string
	drainTimeout time.Duration
	instance     int
	workerID     string
	stateFile    string
}

func main() {
	logger := slog.New(logging.NewConsoleHandler(os.Stderr, slog.LevelInfo))
	slog.SetDefault(logger)
	if err := run(logger); err != nil {
		logger.Error("tool worker stopped", "error", err)
		os.Exit(1)
	}
}

func parseFlags() (toolWorkerFlags, error) {
	apiURL := flag.String("api-url", os.Getenv("OMA_API_URL"), "OMA API base URL")
	drainTimeout := flag.Duration("drain-timeout", 20*time.Second, "Deadline for draining in-flight MCP tool calls on shutdown")
	instance := flag.Int("instance", 0, "Optional worker replica index")
	workerID := flag.String("worker-id", os.Getenv("OMA_TOOL_WORKER_ID"), "Optional stable tool worker identifier")
	stateFile := flag.String("state-file", "", "Optional runtime state JSON file path")
	flag.Parse()
	baseURL, err := llmproviders.ValidateBaseURL(strings.TrimSpace(*apiURL))
	if err != nil {
		return toolWorkerFlags{}, fmt.Errorf("configure OMA API URL: %w", err)
	}
	if *drainTimeout <= 0 {
		return toolWorkerFlags{}, errors.New("drain-timeout must be positive")
	}
	if *instance < 0 {
		return toolWorkerFlags{}, errors.New("instance must be non-negative")
	}
	return toolWorkerFlags{
		apiURL:       baseURL,
		drainTimeout: *drainTimeout,
		instance:     *instance,
		workerID:     strings.TrimSpace(*workerID),
		stateFile:    strings.TrimSpace(*stateFile),
	}, nil
}

func run(logger *slog.Logger) error {
	flags, err := parseFlags()
	if err != nil {
		return err
	}
	tracker := harnessworker.NewStatusTracker(flags.stateFile, os.Getpid(), flags.instance)
	tracker.MarkStarting()
	defer tracker.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if !cfg.EnvironmentRunner.CloudHarness {
		return errors.New("environment_runner.cloud_harness must be enabled for oma-tool-worker")
	}
	workerToken, err := readWorkerToken(cfg.CodeSession.BrainClaimTokenFile)
	if err != nil {
		return err
	}
	telCfg := cfg.Telemetry
	if telCfg.ServiceName == "" || telCfg.ServiceName == "oma-server" {
		telCfg.ServiceName = "oma-tool-worker"
	}
	telemetryRuntime, err := telemetry.Setup(ctx, telCfg, cfg.Env, logger)
	if err != nil {
		return fmt.Errorf("setup telemetry: %w", err)
	}
	defer shutdownTelemetry(telemetryRuntime, logger)

	database, err := db.OpenExisting(ctx, cfg, logger.With("component", "database"))
	if err != nil {
		return err
	}
	defer database.Close()

	connection, err := natsclient.Open(ctx, cfg.NATS, logger.With("component", "nats"))
	if err != nil {
		return err
	}
	defer connection.Close()

	queue, err := harnessworker.BindToolWorker(ctx, connection)
	if err != nil {
		return fmt.Errorf("bind tool worker queue: %w", err)
	}
	var redisClient *redis.Client
	if cfg.Redis.URL != "" {
		openedRedis, redisErr := redisclient.Open(ctx, cfg.Redis.URL)
		if redisErr != nil {
			logger.WarnContext(ctx, "open redis client for harness affinity failed; continuing without direct dispatch", "error", redisErr)
		} else {
			redisClient = openedRedis
			defer redisClient.Close()
			queue.WithAffinityStore(harnessworker.NewRedisAffinityStore(redisClient))
		}
	}
	workerID := resolveToolWorkerID(flags.workerID, flags.instance)
	workerUUID := uuid.NewString()
	toolHandler, filestoreService, cleanup, err := buildSandboxToolRuntime(ctx, cfg, database, connection, redisClient, queue, workerUUID, logger)
	if err != nil {
		return err
	}
	defer cleanup()

	mcpRunner := mcpworker.New(database, queue, mcpworker.Options{
		WorkerUUID:    workerUUID,
		APIURL:        flags.apiURL,
		WorkerToken:   workerToken,
		TunnelConfig:  cfg.Tunnel,
		DrainTimeout:  flags.drainTimeout,
		Attachments:   filestoreService,
		StatusTracker: tracker,
		Logger:        logger.With("component", "mcp_worker", "worker_id", workerID, "pid", os.Getpid()),
	})
	tracker.MarkReady(workerID, mcpRunner.WorkerUUID())
	logger.InfoContext(ctx, "tool worker ready", "worker_id", workerID, "worker_uuid", workerUUID)

	var wg sync.WaitGroup
	wg.Go(func() {
		if err := mcpRunner.Serve(ctx); err != nil && ctx.Err() == nil {
			logger.WarnContext(ctx, "mcp worker loop exited", "error", err)
		}
	})
	wg.Go(func() {
		toolHandler.RunHarnessToolExecuteConsumer(ctx)
	})
	wg.Go(func() {
		toolHandler.RunHarnessSandboxProvisionConsumer(ctx)
	})
	wg.Go(func() {
		toolHandler.RunHarnessToolWorkerMaintenance(ctx)
	})
	wg.Wait()
	return nil
}

func buildSandboxToolRuntime(
	ctx context.Context,
	cfg config.Config,
	database *db.DB,
	connection *nats.Conn,
	redisClient *redis.Client,
	queue *harnessworker.Queue,
	workerUUID string,
	logger *slog.Logger,
) (*codesessions.Handler, *filestore.Service, func(), error) {
	storageClient, err := storage.New(cfg.Storage)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("create object storage client: %w", err)
	}
	objectStore, err := storageClient.ForBucket(cfg.Storage.S3.Bucket)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("bind object storage bucket: %w", err)
	}
	vaultSecrets, err := secretservice.New(cfg.Vault.MasterKey)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("load vault secrets service: %w", err)
	}
	sessionEventBus, err := sessionfanout.NewNATS(ctx, connection, logger.With("component", "session_event_bus"))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("open session event fanout: %w", err)
	}
	cleanup := func() {
		_ = sessionEventBus.Close()
	}
	webhookQueue, err := webhooks.NewQueue(ctx, connection, cfg.NATS.WebhookStream, cfg.Webhook)
	if err != nil {
		cleanup()
		return nil, nil, nil, fmt.Errorf("open webhook queue: %w", err)
	}
	codeCredentials, err := codesessions.NewSessionCredentials(cfg)
	if err != nil {
		cleanup()
		return nil, nil, nil, fmt.Errorf("load code-session credentials: %w", err)
	}
	filestoreCredentials, err := filestore.NewTokenCredentials(cfg)
	if err != nil {
		cleanup()
		return nil, nil, nil, fmt.Errorf("load filestore credentials: %w", err)
	}
	transcriptView := harnesstranscript.NewView(database, objectStore)
	filestoreService := filestore.NewService(cfg, database, database, objectStore).WithTranscripts(transcriptView)
	sandboxProvider := e2bruntime.NewProvider(cfg.E2B, cfg.EnvironmentPackages.RegistryHosts()...)
	environmentLogger := logger.With("component", "environment_runner")
	runnerCodeSessions := codesessions.NewServiceWithCredentials(database, codeCredentials, environmentLogger).
		WithHarnessInputSender(queue.InputSender).
		WithWorkerEventState(nil, objectStore).
		WithTranscripts(transcriptView).
		WithSessionAttachments(filestoreService, cfg.Storage.MaxFileBytes)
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
		cleanup()
		return nil, nil, nil, fmt.Errorf("create environment runner: %w", err)
	}
	provisionWatch := func(watchCtx context.Context, sessionUUID string, watchLogger *slog.Logger) (func(context.CancelFunc) bool, func(), error) {
		watcher, watchErr := queue.WatchControl(watchCtx, sessionUUID, watchLogger)
		if watchErr != nil {
			return nil, nil, watchErr
		}
		return func(cancel context.CancelFunc) bool {
			return watcher.Bind(harnessworker.ControlTarget{SessionUUID: sessionUUID}, cancel)
		}, watcher.Close, nil
	}
	sandboxProvisionWorker := environments.NewSandboxProvisionWorker(
		workerUUID,
		database,
		environmentRunner,
		nil,
		provisionWatch,
		logger.With("component", "sandbox_provision"),
	)
	codeSessionLogger := logger.With("component", "codesessions")
	prices := pricing.NewStore(cfg.Pricing, logger.With("component", "pricing"))
	if err := prices.Reload(); err != nil {
		logger.WarnContext(ctx, "load model prices failed", "error", err)
	}
	stopPrices := prices.Start(ctx)
	priorCleanup := cleanup
	cleanup = func() { stopPrices(); priorCleanup() }
	calculator := llmproviders.BillingCalculator(func(ctx context.Context, org, workspace string) (llmproviders.Catalog, error) {
		return llmproviders.LoadCatalog(ctx, database, org)
	}, prices)
	codeSessionService := codesessions.NewHarnessService(database, codeSessionLogger).
		WithToolCallNotifications(connection).
		WithBilling(calculator).
		WithWorkerEventState(nil, objectStore).
		WithTranscripts(transcriptView).
		WithSessionAttachments(filestoreService, cfg.Storage.MaxFileBytes).
		WithSessionSkills(filestoreService).
		WithSandboxTimeoutExtender(sandboxProvider, cfg.E2B.SandboxTimeout).
		WithSandboxProvisionTimeout(cfg.EnvironmentRunner.SandboxProvisionTimeout).
		WithHarnessInputSender(queue.InputSender).
		WithHarnessToolExecutePublisher(queue.PublishToolExecute).
		WithHarnessToolExecuteConsumer(func(consumeCtx context.Context, consumeLogger *slog.Logger, handle func(context.Context, db.HarnessToolExecution) codesessions.HarnessToolEventDecision) {
			queue.ConsumeSandboxToolExecutions(consumeCtx, cfg.EnvironmentRunner.SandboxToolExecuteConcurrency, consumeLogger, handle)
		}).
		WithHarnessToolEventPublisher(queue.PublishToolEvent).
		WithHarnessBatchReadyPublisher(queue.PublishToolBatchReady).
		WithHarnessSandboxProvisionPublisher(queue.PublishSandboxProvision).
		WithHarnessSandboxProvisionConsumer(func(consumeCtx context.Context, consumeLogger *slog.Logger, handle func(context.Context, db.HarnessSandboxProvision, func())) {
			queue.ConsumeSandboxProvisions(consumeCtx, cfg.EnvironmentRunner.SandboxProvisionConcurrency, consumeLogger, handle)
		}).
		WithHarnessSandboxProvisionHandler(sandboxProvisionWorker.Handle).
		WithHarnessSandboxProvisionRetirer(environmentRunner.RetireProvisionSandbox)
	if redisClient != nil {
		codeSessionService.WithHarnessMaintenanceLeader(harnesslease.NewLeaderElector(redisClient, harnesslease.LeaderOptions{
			OwnerID: workerUUID,
			Logger:  logger.With("component", "harness_maintenance_leader"),
		}))
		codeSessionService.WithCodeSessionCache(codesessions.NewRedisCodeSessionCache(redisClient))
		codeSessionService.WithSessionMetaCache(codesessions.NewRedisSessionMetaCache(redisClient))
	}
	webhookEnqueuer := webhooks.NewEnqueuer(database, webhookQueue, logger.With("component", "webhooks"))
	sessions.NewHandler(
		cfg,
		database,
		codeSessionService,
		webhookEnqueuer,
		sessionfanout.PublishOnly(sessionEventBus),
		vaultSecrets,
		logger.With("component", "sessions"),
	).WithSessionAttachments(filestoreService)
	toolHandler := codesessions.NewHandler(cfg, codeSessionService, sandboxProvider, codeSessionLogger).
		WithImageAttachments(objectStore)
	if redisClient != nil {
		toolHandler.WithSandboxToolHeartbeatCache(codesessions.NewRedisSandboxToolHeartbeatCache(redisClient))
	}
	sandboxProvisionWorker.SetHook(toolHandler)
	return toolHandler, filestoreService, cleanup, nil
}

func resolveToolWorkerID(explicit string, instance int) string {
	if explicit != "" {
		return explicit
	}
	host, _ := os.Hostname()
	if instance > 0 {
		return fmt.Sprintf("tool-worker-%s-%d", host, instance)
	}
	return fmt.Sprintf("tool-worker-%s-%d", host, os.Getpid())
}

func readWorkerToken(path string) (string, error) {
	if path == "" {
		return "", errors.New("code_session.brain_claim_token_file is required for oma-tool-worker")
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read worker token file: %w", err)
	}
	token := strings.TrimSpace(string(content))
	if len(token) < 32 {
		return "", errors.New("worker token must contain at least 32 characters")
	}
	return token, nil
}

func shutdownTelemetry(runtime *telemetry.Runtime, logger *slog.Logger) {
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := runtime.Shutdown(shutdownCtx); err != nil {
		logger.WarnContext(shutdownCtx, "shutdown telemetry", "error", err)
	}
}
