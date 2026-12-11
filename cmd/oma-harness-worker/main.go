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

	"github.com/superduck-ai/open-managed-agents/internal/agentspans"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/mcpworker"
	"github.com/superduck-ai/open-managed-agents/internal/natsclient"
	"github.com/superduck-ai/open-managed-agents/internal/secretservice"
	"github.com/superduck-ai/open-managed-agents/internal/sessionfanout"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry"
	"github.com/superduck-ai/open-managed-agents/internal/telemetryexport"
	"github.com/superduck-ai/open-managed-agents/internal/webhooks"
)

func main() {
	logger := slog.New(logging.NewConsoleHandler(os.Stderr, slog.LevelInfo))
	slog.SetDefault(logger)
	if err := run(logger); err != nil {
		logger.Error("harness worker stopped", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	apiURL := flag.String("api-url", os.Getenv("OMA_API_URL"), "OMA model gateway base URL")
	wait := flag.Duration("wait", 30*time.Second, "Deadline for one input delivery")
	timeout := flag.Duration("timeout", 2*time.Minute, "Deadline for processing one input delivery")
	drainTimeout := flag.Duration("drain-timeout", 20*time.Second, "Deadline for draining in-flight MCP tool calls on shutdown")
	instance := flag.Int("instance", 0, "Optional worker replica index")
	workerIDFlag := flag.String("worker-id", os.Getenv("OMA_WORKER_ID"), "Optional stable worker identifier for affinity ownership")
	cacheDir := flag.String("cache-dir", os.Getenv("OMA_HARNESS_CACHE_DIR"), "Optional directory for L2 JSONL conversation history cache")
	stateFile := flag.String("state-file", "", "Optional runtime state JSON file path")
	serve := flag.Bool("serve", false, "Keep polling for input deliveries")
	flag.Parse()
	baseURL, err := llmproviders.ValidateBaseURL(strings.TrimSpace(*apiURL))
	if err != nil {
		return fmt.Errorf("configure OMA gateway: %w", err)
	}
	if *wait <= 0 || *timeout <= 0 || *drainTimeout <= 0 {
		return fmt.Errorf("wait, timeout, and drain-timeout must be positive")
	}
	if *instance < 0 {
		return errors.New("instance must be non-negative")
	}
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
	spanSink := agentspans.NewSink(cfg.Observability, traceExporter, resolveWorkspaceExternalID(database), logger.With("component", "agent_spans"))
	defer spanSink.Close(context.Background())
	worker := harnessworker.New(database, queue, baseURL, logger.With("component", "harness_worker", "pid", os.Getpid())).
		WithObjectStore(objectStore).
		WithHistoryCache(historyCache).
		WithAgentSpans(spanSink).
		ConfigureDirectRuntime(harnessworker.DirectRuntimeDeps{
			Config:          cfg,
			Secrets:         vaultSecrets,
			SessionEventBus: sessionEventBus,
			Webhooks:        webhookQueue,
		})
	worker.SetStatusTracker(tracker)
	if *serve {
		return serveUnifiedWorker(ctx, cfg, database, queue, baseURL, worker, tracker, *instance, strings.TrimSpace(*workerIDFlag), *wait, *timeout, *drainTimeout, logger)
	}
	tracker.MarkReady("", "")
	logger.InfoContext(ctx, "harness worker ready")
	claimed, err := worker.RunOnce(ctx, *wait, *timeout)
	if err == nil && !claimed {
		logger.InfoContext(ctx, "no harness input available")
	}
	return err
}

func serveUnifiedWorker(
	ctx context.Context,
	cfg config.Config,
	database *db.DB,
	queue *harnessworker.Queue,
	baseURL string,
	worker *harnessworker.Worker,
	tracker *harnessworker.StatusTracker,
	instance int,
	explicitWorkerID string,
	wait time.Duration,
	timeout time.Duration,
	drainTimeout time.Duration,
	logger *slog.Logger,
) error {
	workerToken, err := loadWorkerToken(cfg)
	if err != nil {
		return err
	}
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
	mcpRunner := mcpworker.New(database, queue, mcpworker.Options{
		APIURL:        baseURL,
		WorkerToken:   workerToken,
		TunnelConfig:  cfg.Tunnel,
		DrainTimeout:  drainTimeout,
		StatusTracker: tracker,
		Logger:        logger.With("component", "mcp_worker", "worker_id", workerID, "pid", os.Getpid()),
	})
	tracker.MarkReady(workerID, mcpRunner.WorkerUUID())
	logger.InfoContext(ctx, "harness worker ready", "worker_id", workerID, "mcp_worker_uuid", mcpRunner.WorkerUUID())
	var wg sync.WaitGroup
	wg.Go(func() {
		worker.Serve(ctx, wait, timeout)
	})
	wg.Go(func() {
		if err := mcpRunner.Serve(ctx); err != nil && ctx.Err() == nil {
			logger.WarnContext(ctx, "mcp worker loop exited", "error", err)
		}
	})
	wg.Wait()
	return nil
}

func loadWorkerToken(cfg config.Config) (string, error) {
	path := cfg.CodeSession.BrainClaimTokenFile
	if path == "" {
		return "", errors.New("code_session.brain_claim_token_file is required for oma-harness-worker")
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

func resolveWorkspaceExternalID(database *db.DB) agentspans.WorkspaceResolver {
	return func(ctx context.Context, organizationUUID, workspaceUUID string) (string, error) {
		ids, err := database.TelemetryWorkspaceExternalIDs(ctx, organizationUUID, []string{workspaceUUID})
		if err != nil {
			return "", err
		}
		return ids[workspaceUUID], nil
	}
}
