package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/superduck-ai/open-managed-agents/internal/agentspans"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnesssupervisor"
	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
	"github.com/superduck-ai/open-managed-agents/internal/natsclient"
	"github.com/superduck-ai/open-managed-agents/internal/pricing"
	"github.com/superduck-ai/open-managed-agents/internal/redisclient"
	"github.com/superduck-ai/open-managed-agents/internal/secretservice"
	"github.com/superduck-ai/open-managed-agents/internal/sessionfanout"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry"
	"github.com/superduck-ai/open-managed-agents/internal/telemetryexport"
	"github.com/superduck-ai/open-managed-agents/internal/tunnels"
	"github.com/superduck-ai/open-managed-agents/internal/webhooks"
	"github.com/superduck-ai/open-managed-agents/internal/webtools"
)

func main() {
	logger := slog.New(logging.NewConsoleHandler(os.Stderr, slog.LevelInfo))
	slog.SetDefault(logger)
	if err := run(logger); err != nil {
		logger.Error("harness worker stopped", "error", err)
		os.Exit(1)
	}
}

func validateWorkerOptions(wait, timeout, drainTimeout time.Duration, maxDeliveries, instance int) error {
	if wait <= 0 || timeout <= 0 {
		return fmt.Errorf("wait and timeout must be positive")
	}
	if drainTimeout < 0 {
		return errors.New("drain-timeout must be non-negative")
	}
	if maxDeliveries <= 0 {
		return errors.New("max-concurrent-deliveries must be positive")
	}
	if instance < 0 {
		return errors.New("instance must be non-negative")
	}
	return nil
}

func run(logger *slog.Logger) error {
	wait := flag.Duration("wait", 30*time.Second, "Deadline for one input delivery")
	timeout := flag.Duration("timeout", 2*time.Minute, "Scheduling budget for one input delivery")
	first := flag.Duration("model-first-token-timeout", 2*time.Minute, "Time to first model output")
	idle := flag.Duration("model-stream-idle-timeout", 2*time.Minute, "Maximum gap between model outputs")
	total := flag.Duration("model-request-timeout", 10*time.Minute, "Total time for a model request")
	instance := flag.Int("instance", 0, "Optional worker replica index")
	workerIDFlag := flag.String("worker-id", os.Getenv("OMA_WORKER_ID"), "Optional stable worker identifier for affinity ownership")
	cacheDir := flag.String("cache-dir", os.Getenv("OMA_HARNESS_CACHE_DIR"), "Optional directory for L2 JSONL conversation history cache")
	stateFile := flag.String("state-file", "", "Optional runtime state JSON file path")
	maxDeliveries := flag.Int("max-concurrent-deliveries", harnessworker.DefaultMaxConcurrentDeliveries, "Maximum concurrent deliveries in serve mode")
	drainTimeout := flag.Duration("drain-timeout", 10*time.Second, "Grace period for admitted deliveries on shutdown (zero cancels immediately)")
	serve := flag.Bool("serve", false, "Keep polling for input deliveries")
	supervise := flag.Bool("supervise", false, "Supervise direct claims until worker exit")
	flag.Parse()
	if err := validateWorkerOptions(*wait, *timeout, *drainTimeout, *maxDeliveries, *instance); err != nil {
		return err
	}
	if min(*first, *idle, *total) <= 0 {
		return errors.New("model timeouts must be positive")
	}
	registry, err := harnesssupervisor.Inherited()
	if err != nil {
		return err
	}
	if *supervise && registry == nil {
		return superviseWorker(logger)
	}
	configureWorkerMemoryLimit(logger)
	tracker := harnessworker.NewStatusTracker(strings.TrimSpace(*stateFile), os.Getpid(), *instance)
	tracker.MarkStarting()
	defer tracker.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if err := config.ValidateObservabilityConfig(cfg.Observability); err != nil {
		cfg.Observability.Enabled = false
		logger.With("component", "observability").Warn("observability disabled", "error", err)
	}
	telCfg := cfg.Telemetry
	if telCfg.ServiceName == "" || telCfg.ServiceName == "oma-server" {
		telCfg.ServiceName = "oma-harness-worker"
	}
	telemetryRuntime, err := telemetry.Setup(ctx, telCfg, cfg.Env, logger)
	if err != nil {
		return fmt.Errorf("setup telemetry: %w", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := telemetryRuntime.Shutdown(shutdownCtx); err != nil {
			logger.WarnContext(shutdownCtx, "shutdown telemetry", "error", err)
		}
	}()
	database, err := db.OpenHarnessWorker(ctx, cfg, logger.With("component", "database"))
	if err != nil {
		return err
	}
	defer database.Close()
	connection, err := natsclient.Open(ctx, cfg.NATS, logger.With("component", "nats"))
	if err != nil {
		return err
	}
	defer connection.Close()
	queue, err := harnessworker.Bind(ctx, connection)
	if err != nil {
		return fmt.Errorf("bind harness input consumer: %w", err)
	}
	storageClient, err := storage.New(cfg.Storage)
	if err != nil {
		return fmt.Errorf("create object storage client: %w", err)
	}
	objectStore, err := storageClient.ForBucket(cfg.Storage.S3.Bucket)
	if err != nil {
		return fmt.Errorf("bind object storage bucket: %w", err)
	}
	redisClient, err := openWorkerRedis(ctx, cfg.Redis.URL, logger)
	if err != nil {
		return fmt.Errorf("open redis client: %w", err)
	}
	defer redisClient.Close()
	tunnelBroker, err := tunnels.NewBroker(ctx, connection, cfg.Tunnel, tunnels.NewPayloadStore(database, objectStore), tunnels.NewRequestBindings(redisClient, cfg.Tunnel.RequestTimeout+cfg.Tunnel.TombstoneTTL))
	if err != nil {
		return fmt.Errorf("open tunnel broker: %w", err)
	}
	defer tunnelBroker.Close()
	vaultSecrets, err := secretservice.New(cfg.Vault.MasterKey)
	if err != nil {
		return fmt.Errorf("load vault secrets service: %w", err)
	}
	sessionEventBus, err := sessionfanout.NewNATS(ctx, connection, logger.With("component", "session_event_bus"))
	if err != nil {
		return fmt.Errorf("open session event fanout: %w", err)
	}
	defer sessionEventBus.Close()
	webhookQueue, err := webhooks.NewQueue(ctx, connection, cfg.NATS.WebhookStream, cfg.Webhook)
	if err != nil {
		return fmt.Errorf("open webhook queue: %w", err)
	}
	historyCache := harnessworker.NewConversationCache(harnessworker.HistoryCacheOptions{
		DiskDir: strings.TrimSpace(*cacheDir),
		Logger:  logger.With("component", "history_cache"),
	})
	var traceExporter *telemetryexport.Exporter
	if exportQueue, qErr := telemetryexport.NewQueue(ctx, connection, cfg.NATS.TelemetryExportStream, cfg.TelemetryExport); qErr != nil {
		logger.WarnContext(ctx, "telemetry export queue unavailable in harness worker", "error", qErr)
	} else {
		traceExporter = telemetryexport.NewExporter(database, exportQueue)
	}
	webToolsClient, err := webtools.Load(cfg.WebTools)
	if err != nil {
		return fmt.Errorf("load web tools: %w", err)
	}
	webToolsClient.WithDisableSSRFProtection(cfg.CodeSession.UpstreamProxyDisableSSRFProtection)
	prices := pricing.NewStore(cfg.Pricing, logger.With("component", "pricing"))
	if err := prices.Reload(); err != nil {
		logger.WarnContext(ctx, "load model prices failed", "error", err)
	}
	defer prices.Start(ctx)()
	capabilities, err := modelcaps.NewStore(cfg.LLMModelCapabilitiesFile, logger.With("component", "model_capabilities"))
	if err != nil {
		return err
	}
	calculator := llmproviders.BillingCalculator(func(ctx context.Context, org, workspace string) (llmproviders.Catalog, error) {
		return llmproviders.LoadCatalog(ctx, database, org)
	}, prices)
	optional, err := cfg.ReadOptionalConfig()
	if err != nil {
		return err
	}
	calculator.ResponseCosts = optional.Pricing.ResponseCosts
	spanSink := agentspans.NewSink(cfg.Observability, traceExporter, resolveWorkspaceExternalID(database), logger.With("component", "agent_spans"))
	defer spanSink.Close(context.Background())
	worker := harnessworker.New(database, queue, logger.With("component", "harness_worker", "pid", os.Getpid())).
		WithRegistry(registry).
		WithModelTimeouts(*first, *idle, *total).
		WithMaxConcurrentDeliveries(*maxDeliveries).
		WithDrainTimeout(*drainTimeout).
		WithObjectStore(objectStore).
		WithHistoryCache(historyCache).
		WithAgentSpans(spanSink).
		ConfigureDirectRuntime(harnessworker.DirectRuntimeDeps{
			Config:            cfg,
			Billing:           calculator,
			ModelCapabilities: capabilities,
			Secrets:           vaultSecrets,
			SessionEventBus:   sessionEventBus,
			Webhooks:          webhookQueue,
			NATSConn:          connection,
			Redis:             redisClient,
			TunnelBroker:      tunnelBroker,
			TraceExporter:     traceExporter,
			WebTools:          webToolsClient,
		})
	worker.SetStatusTracker(tracker)
	if *serve {
		return serveHarnessWorker(ctx, worker, tracker, *instance, strings.TrimSpace(*workerIDFlag), *wait, *timeout, logger)
	}
	tracker.MarkReady("", "")
	logger.InfoContext(ctx, "harness worker ready")
	claimed, err := worker.RunOnce(ctx, *wait, *timeout)
	if err == nil && !claimed {
		logger.InfoContext(ctx, "no harness input available")
	}
	return err
}

func openWorkerRedis(ctx context.Context, url string, logger *slog.Logger) (*redis.Client, error) {
	client, err := redisclient.New(url)
	if err != nil {
		return nil, err
	}
	probe, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	err = client.Ping(probe).Err()
	if err == nil {
		return client, nil
	}
	var network net.Error
	if ctx.Err() == nil && (errors.As(err, &network) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
		logger.WarnContext(ctx, "Redis unreachable at worker startup, continuing with global queue", "error", err)
		return client, nil
	}
	_ = client.Close()
	return nil, fmt.Errorf("connect redis: %w", err)
}

func serveHarnessWorker(
	ctx context.Context,
	worker *harnessworker.Worker,
	tracker *harnessworker.StatusTracker,
	instance int,
	explicitWorkerID string,
	wait time.Duration,
	timeout time.Duration,
	logger *slog.Logger,
) error {
	host, _ := os.Hostname()
	workerID := explicitWorkerID
	if workerID == "" {
		if instance > 0 {
			workerID = fmt.Sprintf("harness-worker-%s-%d", host, instance)
		} else {
			workerID = fmt.Sprintf("harness-worker-%s-%d", host, os.Getpid())
		}
	}
	worker.WithWorkerID(workerID)
	tracker.MarkReady(workerID, "")
	logger.InfoContext(ctx, "harness worker ready", "worker_id", workerID)
	worker.Serve(ctx, wait, timeout)
	return nil
}

func resolveWorkspaceExternalID(database *db.DB) agentspans.WorkspaceResolver {
	return func(ctx context.Context, organizationUUID, workspaceUUID string) (string, error) {
		ids, err := database.TelemetryWorkspaceExternalIDs(ctx, organizationUUID, []string{workspaceUUID})
		if err != nil {
			return "", err
		}
		return ids[workspaceUUID], nil
	}
}
