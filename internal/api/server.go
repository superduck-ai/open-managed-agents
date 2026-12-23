package api

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/nats-io/nats.go"
	"github.com/redis/go-redis/v9"
	"github.com/riverqueue/river"
	adminapi "github.com/superduck-ai/open-managed-agents/internal/admin"
	"github.com/superduck-ai/open-managed-agents/internal/agents"
	"github.com/superduck-ai/open-managed-agents/internal/agentspans"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/batches"
	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/open-managed-agents/internal/channels"
	channelcontracts "github.com/superduck-ai/open-managed-agents/internal/channels/contracts"
	"github.com/superduck-ai/open-managed-agents/internal/channels/feishu"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	deploymentsapi "github.com/superduck-ai/open-managed-agents/internal/deployments"
	"github.com/superduck-ai/open-managed-agents/internal/environments"
	evaluationsapi "github.com/superduck-ai/open-managed-agents/internal/evaluations"
	"github.com/superduck-ai/open-managed-agents/internal/files"
	filestoreapi "github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/harnesslease"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/identities"
	"github.com/superduck-ai/open-managed-agents/internal/ids"
	"github.com/superduck-ai/open-managed-agents/internal/invitations"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/mcpcatalogs"
	"github.com/superduck-ai/open-managed-agents/internal/mcpservers"
	memoryapi "github.com/superduck-ai/open-managed-agents/internal/memory"
	messagesapi "github.com/superduck-ai/open-managed-agents/internal/messages"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
	modelsapi "github.com/superduck-ai/open-managed-agents/internal/models"
	"github.com/superduck-ai/open-managed-agents/internal/observability"
	"github.com/superduck-ai/open-managed-agents/internal/platform"
	"github.com/superduck-ai/open-managed-agents/internal/platformadmin"
	platformapi "github.com/superduck-ai/open-managed-agents/internal/platformapi"
	"github.com/superduck-ai/open-managed-agents/internal/platformauth"
	"github.com/superduck-ai/open-managed-agents/internal/platformoauth"
	"github.com/superduck-ai/open-managed-agents/internal/platformsession"
	"github.com/superduck-ai/open-managed-agents/internal/porttunnel"
	"github.com/superduck-ai/open-managed-agents/internal/pricing"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"
	"github.com/superduck-ai/open-managed-agents/internal/sessionfanout"
	"github.com/superduck-ai/open-managed-agents/internal/sessionports"
	sessionsapi "github.com/superduck-ai/open-managed-agents/internal/sessions"
	skillsapi "github.com/superduck-ai/open-managed-agents/internal/skills"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
	"github.com/superduck-ai/open-managed-agents/internal/telemetrydestinations"
	"github.com/superduck-ai/open-managed-agents/internal/telemetryexport"
	tunnelsapi "github.com/superduck-ai/open-managed-agents/internal/tunnels"
	vaultsapi "github.com/superduck-ai/open-managed-agents/internal/vaults"
	webhooksapi "github.com/superduck-ai/open-managed-agents/internal/webhooks"
	"github.com/superduck-ai/open-managed-agents/internal/webtools"
	workbenchapi "github.com/superduck-ai/open-managed-agents/internal/workbench"
	"github.com/superduck-ai/open-managed-agents/internal/workerevents"
	"github.com/superduck-ai/open-managed-agents/internal/workspaceaccess"
)

type Server struct {
	platformAccess       *platformadmin.Service
	invitationJobs       *river.Client[*sql.Tx]
	billing              *billing.Calculator
	modelCapabilities    *modelcaps.Store
	workspaceAccess      *workspaceaccess.Service
	cfg                  config.Config
	db                   *db.DB
	logger               *slog.Logger
	router               chi.Router
	platformStore        platformsession.Store
	platformAuth         *platformauth.EmailProvider
	keyLastUsed          auth.KeyLastUsedStore
	filestoreCredentials *filestoreapi.TokenCredentials
	vaultSecrets         *secrets.Service
	envOAuthProviders    *platformoauth.Resolver
	admin                *adminapi.Handler
	agents               *agents.Handler
	batch                *batches.Handler
	codeSessions         *codesessions.Handler
	connector            *tunnelsapi.ConnectorHandler
	consoleTunnels       *tunnelsapi.ConsoleHandler
	deployments          *deploymentsapi.Handler
	deploymentRuns       *deploymentsapi.RunsHandler
	envs                 *environments.Handler
	files                *files.Handler
	filestore            *filestoreapi.Handler
	memory               *memoryapi.Handler
	messages             *messagesapi.Handler
	models               *modelsapi.Handler
	sessions             *sessionsapi.Handler
	skills               *skillsapi.Handler
	workspaceChannels    http.Handler
	identities           *identities.Handler
	channelService       *channels.Service
	tunnels              *tunnelsapi.Handler
	tunnelIngress        *tunnelsapi.IngressHandler
	tunnelBroker         *tunnelsapi.Broker
	vaults               *vaultsapi.Handler
	webhooks             *webhooksapi.Handler
	sessionPortTunnel    *porttunnel.Handler
}

// ServerDeps 汇总组装 HTTP API Server 所需依赖。
// PlatformStore 为 nil 时回落到内存 store。
// ObjectStore 由应用启动层从共享 storage.Client 派生，绑定默认 bucket，供对象资源与 Filestore 共用。
// Logger 是进程根 logger；nil 时统一回落到 slog.Default，生产组装应显式传入。
type ServerDeps struct {
	ToolCallNotifications       *nats.Conn
	ToolCallContext             context.Context
	InvitationJobs              *river.Client[*sql.Tx]
	EvaluationRunner            *evaluationsapi.TaskRunner
	SandboxProvisioner          codesessions.SandboxProvisioner
	CloudHarnessInitializer     sessionsapi.CloudHarnessSessionInitializer
	Prebuilds                   *environments.Prebuilds
	SandboxLifecycle            *environments.SandboxLifecycle
	Config                      config.Config
	DB                          *db.DB
	Deployments                 *deploymentsapi.Store
	WebhookEnqueuer             *webhooksapi.Enqueuer
	TelemetryExporter           *telemetryexport.Exporter
	AgentSpans                  *agentspans.Sink
	ObjectStore                 storage.ObjectStore
	Logger                      *slog.Logger
	PlatformStore               platformsession.Store
	PlatformAuth                *platformauth.EmailProvider
	CodeSessionCredentials      *codesessions.SessionCredentials
	BrainClaims                 codesessions.BrainClaimAuthenticator
	WebTools                    *webtools.Client
	SandboxTimeoutExtender      codesessions.SandboxTimeoutExtender
	FilestoreCredentials        *filestoreapi.TokenCredentials
	FilestoreService            *filestoreapi.Service
	VaultSecrets                *secrets.Service
	Redis                       *redis.Client
	SessionEventBus             sessionfanout.EventBus
	WorkerEventBroker           workerevents.Broker
	HarnessInputSender          codesessions.HarnessInputSenderFactory
	HarnessSessionPurger        func(context.Context, string) error
	HarnessThreadPurger         func(context.Context, string, string) error
	HarnessControlPublisher     func(context.Context, db.HarnessControlSignal) error
	HarnessControlCapturer      func(context.Context, db.HarnessControlSignal) (*db.HarnessInterruptedPreview, error)
	HarnessToolExecutePublisher func(context.Context, db.HarnessToolExecution) error
	HarnessToolEventPublisher   func(context.Context, db.HarnessToolEvent) error
	HarnessToolEventConsumer    codesessions.HarnessToolEventConsumer
	HarnessBatchReadyPublisher  func(string, string, string) error
	TunnelBroker                *tunnelsapi.Broker
	TunnelPresence              *tunnelsapi.ConnectorPresence
	WorkerEventAcks             workerevents.AckStore
	SessionPorts                *sessionports.Settings
	SessionPortRegistry         *porttunnel.Registry
	SessionPortRouter           porttunnel.Router
	Prices                      *pricing.Store
	ModelCapabilities           *modelcaps.Store
}

// NewServer 用显式依赖组装 HTTP API Server。
// 注入 CodeSessionCredentials，保证 HTTP 验签与 sandbox 启动签发使用同一公钥身份。
func NewServer(deps ServerDeps) *Server {
	rootLogger := logging.LoggerOrDefault(deps.Logger)
	if err := config.ValidateObservabilityConfig(deps.Config.Observability); err != nil {
		deps.Config.Observability.Enabled = false
		rootLogger.With("component", "observability").Warn("observability disabled", "error", err)
	}
	componentLogger := func(component string) *slog.Logger {
		return rootLogger.With("component", component)
	}
	platformStore := deps.PlatformStore
	if platformStore == nil {
		platformStore = platformsession.NewMemoryStore()
	}
	codeSessionLogger := componentLogger("codesessions")
	// ACK store 由 main 统一构造注入（与 WorkerEventBroker 同源）；未注入的组装
	// 方（如部分测试）回退到进程内实现。
	workerEventAcks := deps.WorkerEventAcks
	if workerEventAcks == nil {
		workerEventAcks = workerevents.NewMemoryAcknowledgementStore()
	}
	billingCalculator := llmproviders.BillingCalculator(func(ctx context.Context, org, workspace string) (llmproviders.Catalog, error) {
		return llmproviders.LoadCatalog(ctx, deps.DB, org)
	}, deps.Prices)
	optionalConfig := loadOptionalConfig(deps.Config, rootLogger)
	billingCalculator.ResponseCosts = optionalConfig.Pricing.ResponseCosts
	codeSessionService := codesessions.NewServiceWithCredentials(deps.DB, deps.CodeSessionCredentials, codeSessionLogger).
		WithToolCallNotifications(deps.ToolCallNotifications).
		WithSandboxProvisioner(deps.SandboxProvisioner).
		WithModelCapabilities(deps.ModelCapabilities).
		WithWorkerEventBroker(deps.WorkerEventBroker).
		WithHarnessInputSender(deps.HarnessInputSender).
		WithHarnessSessionPurger(deps.HarnessSessionPurger).
		WithHarnessThreadPurger(deps.HarnessThreadPurger).
		WithHarnessControlPublisher(deps.HarnessControlPublisher).
		WithHarnessControlCapturer(deps.HarnessControlCapturer).
		WithHarnessToolExecutePublisher(deps.HarnessToolExecutePublisher).
		WithHarnessToolEventPublisher(deps.HarnessToolEventPublisher).
		WithHarnessToolEventConsumer(deps.HarnessToolEventConsumer).
		WithHarnessBatchReadyPublisher(deps.HarnessBatchReadyPublisher).
		WithWorkerEventState(workerEventAcks, deps.ObjectStore).
		WithBilling(billingCalculator).
		WithAgentSpans(deps.AgentSpans).
		WithSandboxTimeoutExtender(deps.SandboxTimeoutExtender, deps.Config.E2B.SandboxTimeout)
	webhookLogger := componentLogger("webhooks")
	webhookEnqueuer := deps.WebhookEnqueuer
	workbenchLogger := componentLogger("workbench")
	mcpCatalogHandler := mcpcatalogs.NewHandler(deps.DB, componentLogger("mcp_catalogs"))
	mcpServerHandler := mcpservers.NewHandler(deps.DB, componentLogger("mcp_servers"))
	filestoreService := deps.FilestoreService
	if filestoreService == nil {
		filestoreService = filestoreapi.NewService(deps.Config, deps.DB, deps.DB, deps.ObjectStore)
	}
	codeSessionService.WithSessionAttachments(filestoreService, deps.Config.Storage.MaxFileBytes)
	codeSessionService.WithSessionSkills(filestoreService)
	filestoreHandler := filestoreapi.NewHandler(deps.Config, filestoreService, componentLogger("filestore"))
	channelLogger := componentLogger("channels")
	channelService := channels.NewService(deps.Config, deps.DB, channelLogger, deps.VaultSecrets, channels.Dependencies{
		Adapters:          map[string]channelcontracts.AdapterFactory{"feishu": feishu.New},
		Registrar:         feishu.Registrar{},
		TokenURL:          feishu.TokenURL,
		ValidAppID:        feishu.ValidAppID,
		CheckCredentials:  feishu.MatchCredentials,
		EnsureDefaultMenu: feishu.EnsureNewSessionMenu,
	})
	identityService := identities.NewService(deps.DB, componentLogger("identities"))
	if deps.InvitationJobs != nil {
		identityService.UseCleanupQueue(identities.NewRiverCleanup(deps.InvitationJobs))
	}
	channelService.UseIdentities(identityService)
	identityHandler := identities.NewHandler(identityService, componentLogger("identities"))
	agentChannels := channelService.AgentHandler()
	workspaceChannels := channelService.WorkspaceHandler()
	var oauthRefreshLease vaultsapi.OAuthRefreshLease
	var keyLastUsed auth.KeyLastUsedStore
	if deps.Redis != nil {
		lease, err := vaultsapi.NewRedisOAuthRefreshLease(deps.Redis)
		if err != nil {
			panic("api: oauth refresh lease: " + err.Error())
		}
		oauthRefreshLease = lease
		keyLastUsed = auth.NewRedisKeyLastUsedStore(deps.Redis)
		codeSessionService.WithHarnessLeaseSweeper(harnesslease.NewSweeper(deps.Redis, harnesslease.SweeperOptions{
			Logger: componentLogger("harness_lease_sweeper"),
		}))
		codeSessionService.WithHarnessMaintenanceLeader(harnesslease.NewLeaderElector(deps.Redis, harnesslease.LeaderOptions{
			Logger: componentLogger("harness_maintenance_leader"),
		}))
		codeSessionService.WithCodeSessionCache(codesessions.NewRedisCodeSessionCache(deps.Redis))
		codeSessionService.WithSessionMetaCache(codesessions.NewRedisSessionMetaCache(deps.Redis))
	}
	envOAuthProviders := platformoauth.NewResolver(deps.DB, deps.VaultSecrets, componentLogger("env_oauth_providers"))
	s := &Server{
		platformAccess:       platformadmin.New(deps.DB, componentLogger("platform_access")),
		envOAuthProviders:    envOAuthProviders,
		invitationJobs:       deps.InvitationJobs,
		billing:              billingCalculator,
		modelCapabilities:    deps.ModelCapabilities,
		workspaceAccess:      workspaceaccess.New(deps.DB),
		cfg:                  deps.Config,
		db:                   deps.DB,
		logger:               componentLogger("api"),
		platformStore:        platformStore,
		platformAuth:         deps.PlatformAuth,
		keyLastUsed:          keyLastUsed,
		filestoreCredentials: deps.FilestoreCredentials,
		vaultSecrets:         deps.VaultSecrets,
		admin: adminapi.NewHandler(deps.Config, deps.DB, componentLogger("admin")).WithTelemetryDestinations(telemetrydestinations.NewHandler(
			telemetrydestinations.NewService(deps.DB, deps.VaultSecrets, telemetryexport.NewTester(deps.VaultSecrets, telemetryexport.Config{AllowInsecure: deps.Config.TelemetryExport.AllowInsecure, Timeout: deps.Config.TelemetryExport.Timeout}), deps.Config.TelemetryExport.AllowInsecure),
			componentLogger("telemetry_destinations"),
		)),
		agents:            agents.NewHandler(deps.DB, deps.Deployments, componentLogger("agents")).WithModelCapabilities(deps.ModelCapabilities).WithWebhooks(webhookEnqueuer).WithChannels(agentChannels),
		workspaceChannels: workspaceChannels,
		channelService:    channelService,
		batch:             batches.NewHandler(deps.Config, deps.DB, deps.ObjectStore, componentLogger("batches")),
		codeSessions:      codesessions.NewHandler(deps.Config, codeSessionService, deps.SandboxTimeoutExtender, codeSessionLogger).WithEnvOAuthProviders(envOAuthProviders).WithVaultSecrets(deps.VaultSecrets, oauthRefreshLease, webhookEnqueuer).WithBrainClaims(deps.BrainClaims).WithWebTools(deps.WebTools).WithTraceExporter(deps.TelemetryExporter).WithAgentSpans(deps.AgentSpans).WithImageAttachments(deps.ObjectStore),
		deployments:       deploymentsapi.NewHandler(deps.DB, deps.Deployments, deps.VaultSecrets, billingCalculator, componentLogger("deployments")),
		deploymentRuns:    deploymentsapi.NewRunsHandler(deps.DB, componentLogger("deployment_runs")),
		envs:              environments.NewHandler(deps.Config, deps.DB, componentLogger("environments")).WithWebhooks(webhookEnqueuer).WithPrebuilds(deps.Prebuilds),
		files:             files.NewHandler(deps.Config, deps.DB, deps.ObjectStore, componentLogger("files")),
		filestore:         filestoreHandler,
		memory:            memoryapi.NewHandler(deps.Config, deps.DB, deps.ObjectStore, componentLogger("memory")).WithWebhooks(webhookEnqueuer),
		messages:          messagesapi.NewHandler(deps.DB, deps.VaultSecrets, codeSessionService, componentLogger("messages")).WithMetering(billingCalculator).WithFileStore(deps.ObjectStore),
		models:            modelsapi.NewHandler(deps.DB),
		sessions:          sessionsapi.NewHandler(deps.Config, deps.DB, codeSessionService, webhookEnqueuer, deps.SessionEventBus, deps.VaultSecrets, componentLogger("sessions")).WithModelCapabilities(deps.ModelCapabilities).WithSessionAttachments(filestoreService).WithIdentityGate(identityService.AdmitExecution, identityService.ResolveConsoleSessionIdentity),
		identities:        identityHandler,
		skills:            skillsapi.NewHandler(deps.DB, deps.ObjectStore, componentLogger("skills")),
		vaults:            vaultsapi.NewHandler(deps.Config, deps.DB, deps.VaultSecrets, webhookEnqueuer, componentLogger("vaults")).WithRefreshLease(oauthRefreshLease),
		webhooks:          webhooksapi.NewHandler(deps.Config.Webhook, deps.DB, webhookLogger),
		tunnelBroker:      deps.TunnelBroker,
	}
	channelService.WithSessionEvents(s.subscribeChannelEvents).WithSessionAttachments(s.putChannelAttachment)
	channelService.WithIdentitySessionCreator(func(ctx context.Context, apiKey string, payload []byte, binding db.InsertSessionIdentityParams) (string, error) {
		principal, err := s.channelPrincipal(ctx, apiKey)
		if err != nil {
			return "", err
		}
		return s.sessions.CreateChannelSession(ctx, principal, payload, binding)
	})
	s.codeSessions.WithOAuthCredentials(s.sessions.WaitForOAuthCredential)
	if deps.Redis != nil {
		s.codeSessions.WithSandboxToolHeartbeatCache(codesessions.NewRedisSandboxToolHeartbeatCache(deps.Redis))
	}
	channelService.WithOAuthProviders(envOAuthProviders, s.startChannelMCPOAuth)
	codeSessionService.WithToolOAuthAvailability(channelService.AllowsToolOAuth)
	if deps.SandboxLifecycle != nil {
		s.sessions.WithSandboxReclaimer(deps.SandboxLifecycle)
	}
	cloudHarnessInitializer := deps.CloudHarnessInitializer
	if cloudHarnessInitializer == nil {
		cloudHarnessInitializer, _ = deps.SandboxProvisioner.(sessionsapi.CloudHarnessSessionInitializer)
	}
	if cloudHarnessInitializer != nil {
		s.sessions.WithCloudHarnessInitializer(cloudHarnessInitializer)
	}
	if deps.Deployments != nil {
		deps.Deployments.WithCloudHarness(deps.Config.EnvironmentRunner.CloudHarness, cloudHarnessInitializer, codeSessionService)
	}
	evaluationHandler := newEvaluationHandler(deps, s.sessions, componentLogger("evaluations"))
	s.configureTunnels(mcpCatalogHandler, rootLogger, deps.TunnelPresence)
	router := chi.NewRouter()
	router.Use(s.requestIDMiddleware)
	router.Use(observeRequests(componentLogger("http"), router))
	router.Use(s.recoverMiddleware)
	if gateway := s.configureSessionPorts(deps, codeSessionService, componentLogger("session_port_tunnel"), componentLogger("session_port_gateway")); gateway != nil {
		router.Use(gateway.Middleware)
		router.Get(porttunnel.Path, s.sessionPortTunnel.ServeHTTP)
	}
	router.NotFound(notFound)
	router.MethodNotAllowed(notFound)
	router.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		httpapi.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	router.Get("/readyz", s.handleReadiness)
	if s.connector != nil {
		router.Mount("/connector", s.connector)
		router.With(s.v1AuthMiddleware).Get("/.well-known/oauth-protected-resource/v1/mcp/{tunnel_id}", s.tunnelIngress.HandleOAuthProtectedResource)
		router.With(s.v1AuthMiddleware).Get("/.well-known/oauth-protected-resource/v1/mcp/{tunnel_id}/{channel}", s.tunnelIngress.HandleOAuthProtectedResource)
	}
	router.Get("/.well-known/oauth-protected-resource/v2/ccr-sessions/{code_session_id}/mcp/*", s.codeSessions.HandleMCPProtectedResource)
	s.registerVersionedAPIRoutes(router)
	s.registerPlatformConsoleRoutes(router, workbenchLogger, mcpCatalogHandler, mcpServerHandler, evaluationHandler)
	if deps.ToolCallContext != nil {
		go s.codeSessions.RunToolCallMaintenance(deps.ToolCallContext)
		go s.codeSessions.RunHarnessTurnMaintenance(deps.ToolCallContext)
		go s.codeSessions.RunHarnessToolEventConsumer(deps.ToolCallContext)
	}
	s.router = router
	return s
}

func (s *Server) handleReadiness(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	checks := map[string]string{"database": "ok", "tunnel_nats": "ok", "tunnel_redis": "ok"}
	ready := true
	if s.db == nil || s.db.SQLDB().PingContext(ctx) != nil {
		checks["database"] = "unavailable"
		ready = false
	}
	if s.tunnelBroker == nil || s.tunnelBroker.Ping(ctx) != nil {
		checks["tunnel_nats"] = "unavailable"
		ready = false
	}
	if s.tunnelBroker == nil || s.tunnelBroker.PingRedis(ctx) != nil {
		checks["tunnel_redis"] = "unavailable"
		ready = false
	}
	status := http.StatusOK
	state := "ready"
	if !ready {
		status = http.StatusServiceUnavailable
		state = "not_ready"
	}
	httpapi.WriteJSON(w, status, map[string]any{"status": state, "checks": checks})
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.router.ServeHTTP(w, r)
}

func (s *Server) RegisterSessionTitleWorker(workers *river.Workers, client *river.Client[*sql.Tx]) {
	s.sessions.RegisterTitleWorker(workers, client)
}

func notFound(w http.ResponseWriter, r *http.Request) {
	httpapi.WriteError(w, r, httpapi.NewError(http.StatusNotFound, "not_found_error", "Not found"))
}

func (s *Server) registerVersionedAPIRoutes(router chi.Router) {
	router.Route("/v1", func(r chi.Router) {
		// code-session runtime、worker 与旧版 ingress 各自执行协议鉴权，因此注册在 workspace/service 通用鉴权组之外。
		s.codeSessions.RegisterV1Routes(r)
		platformapi.RegisterPlatformPrivacyConsentRoutes(r)
		// 整个 Filestore 命名空间使用专用鉴权和错误外观；具体协议操作由资源 Handler 校验。
		r.Route("/filestore", func(r chi.Router) {
			r.Use(s.filestoreAuthMiddleware)
			r.Mount("/fs", s.filestore)
			r.NotFound(filestoreNotFound)
			r.MethodNotAllowed(filestoreNotFound)
		})
		r.With(s.v1AuthMiddleware).Group(func(r chi.Router) {
			s.registerAuthenticatedV1Routes(r)
		})
		// 未知路径和错误 method 的 fallback 也先鉴权，保持统一的 API 级鉴权边界和错误语义。
		r.With(s.v1AuthMiddleware).NotFound(notFound)
		r.With(s.v1AuthMiddleware).MethodNotAllowed(notFound)
	})
	router.Route("/v2", s.codeSessions.RegisterV2Routes)
}

func (s *Server) filestoreAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, authErr := s.authenticateFilestore(r)
		if authErr != nil {
			// 鉴权发生在 Handler 之外，也必须维持 rclone-filestore 可识别的扁平错误信封。
			filestoreapi.WriteProtocolError(w, authErr.status, authErr.code, authErr.message)
			return
		}
		next.ServeHTTP(w, r.WithContext(filestoreapi.WithPrincipal(r.Context(), principal)))
	})
}

func filestoreNotFound(w http.ResponseWriter, _ *http.Request) {
	filestoreapi.WriteProtocolError(w, http.StatusNotFound, "not_found", "Not found")
}

func (s *Server) registerPlatformConsoleRoutes(
	router chi.Router,
	workbenchLogger *slog.Logger,
	mcpCatalogHandler *mcpcatalogs.Handler,
	mcpServerHandler *mcpservers.Handler,
	evaluationHandler *evaluationsapi.Handler,
) {
	s.registerPlatformAdminRoutes(router)
	secureCookies := s.cfg.Env == config.EnvironmentProd || strings.HasPrefix(s.cfg.Auth.ConsoleURL, "https://")
	platformapi.RegisterPlatformEmailLoginRoutes(router, s.db, s.platformAuth, s.platformStore, secureCookies)
	router.Group(func(r chi.Router) {
		r.Use(s.platformIdentityMiddleware)
		r.Route("/api/invitations", func(r chi.Router) {
			invitations.NewHandler(s.db, verifiedInvitationEmail, s.logger.With("component", "invitations")).RegisterRoutes(r)
		})
	})
	router.Group(func(r chi.Router) {
		r.Use(s.optionalPlatformAuthMiddleware)
		platformapi.RegisterDirectoryRoutes(r)
		s.registerPlatformAccountRoutes(r)
		platformapi.RegisterPlatformBillingRoutes(r)
	})
	router.Get("/oauth/vault/success", s.handlePlatformMCPVaultAuthCallback)
	router.Get("/oauth/vault/env-success", s.handleEnvOAuthVaultAuthCallback)
	router.Get("/oauth/channels/{channel_id}/pairing/{input_id}", s.handleChannelOAuthStart)
	router.Get("/oauth/channels/{channel_id}/sessions/{session_id}/requests/{request_id}", s.handleChannelOAuthStart)
	router.Group(func(r chi.Router) {
		r.Use(s.platformAuthMiddleware)
		r.Route("/api/organizations/{orgUuid}", func(r chi.Router) {
			platformapi.RegisterOrganizationRootRoutes(r, s.db)
			platformapi.RegisterOrganizationProfileRoutes(r, s.db)
			platformapi.RegisterOrganizationSSORoutes(r)
			platformapi.RegisterOrganizationOnboardingRoutes(r)
			platformapi.RegisterOrganizationExperienceRoutes(r)
			platformapi.RegisterOrganizationBillingRoutes(r)
			platformapi.RegisterOrganizationRuntimeCostRoutes(r, s.db)
			platformapi.RegisterOrganizationUsageRoutes(r, s.db)
			platformapi.RegisterWorkspaceOverviewRoute(r, s.db)
			platformapi.RegisterOrganizationProxyRoutes(r, s.db, s.vaultSecrets, s.billing, s.logger.With("component", "console_metering"))
			workbenchapi.RegisterOrgWorkbenchRoutes(r, s.db, s.vaultSecrets, workbenchLogger, s.billing)
			r.Post("/mcp/vault-auth/start", s.handlePlatformMCPVaultAuthStart)
			r.Get("/env-oauth/providers", s.handleEnvOAuthProviders)
			r.Post("/env-oauth/vault-auth/start", s.handleEnvOAuthVaultAuthStart)
			if s.cfg.Observability.Enabled {
				obsLogger := s.logger.With("component", "observability")
				// 配置校验保证 enabled 时 backend 只会是受支持的值。
				backend := observability.NewOpenObserve(s.cfg.Observability.OpenObserve, nil)
				handler := observability.New(backend, s.db)
				platformapi.RegisterOrganizationObservabilityRoutes(r, handler, obsLogger)
			}
		})
		r.Route("/api/oauth/organizations/{orgUuid}", func(r chi.Router) {
			platformapi.RegisterOrganizationOAuthEnvironmentRoutes(r)
		})
		r.Route("/api/console/organizations/{orgUuid}", func(r chi.Router) {
			r.Use(platformCSRFMiddleware)
			platformapi.RegisterConsoleOrganizationWorkspaceRoutes(r, s.db)
			platformapi.RegisterConsoleOrganizationAdminRequestRoutes(r, s.db)
			platformapi.RegisterConsoleOrganizationAPIKeyRoutes(r, s.db, s.logger.With("component", "console_api_keys"), s.keyLastUsed)
			platformapi.RegisterConsoleLLMProviderRoutes(r, s.db, s.vaultSecrets, s.cfg.LLMProviderPresetsFile, s.modelCapabilities)
			platformapi.RegisterConsoleOrganizationMemberRoutes(r, s.db)
			platformapi.RegisterConsoleOrganizationInviteRoutes(r, s.db, invitations.NewMailer(s.cfg.Auth, s.db, s.logger.With("component", "invitation_mail")))
			platformapi.RegisterConsoleWorkspaceMemberRoutes(r, s.db)
			mcpCatalogHandler.RegisterRoutes(r)
			mcpServerHandler.RegisterRoutes(r)
			s.files.RegisterConsoleRoutes(r)
			evaluationHandler.RegisterRoutes(r)
			if s.identities != nil {
				s.identities.RegisterConsole(r)
			}
			r.With(s.skillConsoleScope).Mount("/workspaces/{workspaceId}/skills", s.skills.ConsoleRoutes())
			if s.consoleTunnels != nil {
				r.Mount("/workspaces/{workspaceId}/mcp_tunnels", s.consoleTunnels)
			}
		})
		r.Route("/api/{orgUuid}", func(r chi.Router) {
			s.files.RegisterPlatformRoutes(r)
		})
		r.Get("/web-api/sessions/{sessionId}/stream", s.handlePlatformWebSessionStream)
	})
}

func platformSessionCSRF(next http.Handler) http.Handler {
	protected := platformCSRFMiddleware(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, _ := auth.PrincipalFromContext(r.Context())
		if principal.CredentialType == auth.CredentialTypePlatformSession {
			protected.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func platformCSRFMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}
		sessionKey := auth.ExtractPlatformSessionKey(r)
		if sessionKey == "" || !auth.ValidatePlatformCSRFToken(sessionKey, r.Header.Get("X-CSRF-Token")) {
			httpapi.WriteError(w, r, httpapi.NewError(http.StatusForbidden, "permission_error", "Invalid CSRF token"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) registerAuthenticatedV1Routes(r chi.Router) {
	r.Post("/agents:search", s.agents.Search)
	r.Mount("/agents", s.agents)
	if s.workspaceChannels != nil {
		r.Mount("/channels", s.workspaceChannels)
	}
	if s.identities != nil {
		s.identities.RegisterV1(r.With(platformSessionCSRF))
	}
	r.Mount("/deployment_runs", s.deploymentRuns)
	r.Mount("/deployments", s.deployments)
	r.Mount("/environments", s.envs)
	r.Mount("/files", s.files)
	r.Mount("/memory_stores", s.memory)
	if s.tunnelIngress != nil {
		r.Mount("/mcp", s.tunnelIngress)
	}
	r.Post("/messages", s.messages.Create)
	r.Post("/chat/completions", s.messages.ChatCompletions)
	r.Post("/responses", s.messages.Responses)
	r.Mount("/messages/batches", s.batch)
	r.Mount("/models", s.models)
	r.Mount("/organizations", s.admin)
	r.Mount("/sessions", s.sessions.Router())
	r.Mount("/skills", s.skills)
	if s.tunnels != nil {
		r.Mount("/tunnels", s.tunnels)
	}
	r.Mount("/vaults", s.vaults)
	r.Mount("/webhooks", s.webhooks)
}

func (s *Server) requestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID := r.Header.Get("request-id")
		if requestID == "" {
			generated, err := ids.New("req_")
			if err != nil {
				requestID = "req_unknown"
			} else {
				requestID = generated
			}
		}
		w.Header().Set("request-id", requestID)
		next.ServeHTTP(w, r.WithContext(httpapi.WithRequestID(r.Context(), requestID)))
	})
}

func (s *Server) recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				if abort, ok := recovered.(error); ok && errors.Is(abort, http.ErrAbortHandler) {
					panic(recovered)
				}
				requestID := httpapi.RequestID(r.Context())
				s.logger.ErrorContext(
					r.Context(),
					"panic recovered",
					"request_id", requestID,
					"panic", recovered,
					"stack", string(debug.Stack()),
				)
				httpapi.WriteError(w, r, httpapi.NewError(http.StatusInternalServerError, "api_error", "Internal server error"))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) serviceAuthMiddleware(next http.Handler) http.Handler {
	return s.authenticated(next, s.authenticateService)
}

// v1AuthMiddleware 优先把携带 API key 的请求送入 service 鉴权，否则使用 platform session，使资源路由不必注册两次。
func (s *Server) v1AuthMiddleware(next http.Handler) http.Handler {
	service := s.serviceAuthMiddleware(next)
	platform := s.platformAuthMiddleware(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if usesServiceAuthentication(r) {
			service.ServeHTTP(w, r)
			return
		}
		platform.ServeHTTP(w, r)
	})
}

func usesServiceAuthentication(r *http.Request) bool {
	return auth.ExtractAPIKey(r) != ""
}

func (s *Server) platformAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, err := s.authenticatePlatformSession(r)
		if err != nil {
			if err.Status == http.StatusUnauthorized && auth.ExtractPlatformSessionKey(r) != "" {
				clearPlatformSessionCookies(w)
			}
			httpapi.WriteError(w, r, err)
			return
		}
		if !platformActionAllowed(r, principal.WorkspaceAccess) {
			httpapi.WriteError(w, r, httpapi.NewError(http.StatusForbidden, "permission_error", "Action not allowed"))
			return
		}
		annotatePrincipalSpan(r.Context(), principal)
		ctx := auth.WithPrincipal(r.Context(), principal)
		if orgAlias := s.platformMirrorOrganizationAlias(r, principal); orgAlias != "" {
			ctx = auth.WithPlatformMirrorOrganizationAlias(ctx, orgAlias)
		}
		s.servePlatformPrincipal(w, r.WithContext(ctx), next, principal)
	})
}

func (s *Server) optionalPlatformAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		orgHeader := strings.TrimSpace(r.Header.Get("X-Organization-UUID"))
		query := r.URL.Query()
		workspaceBootstrap := r.URL.Path == "/api/bootstrap" && query.Has("target_workspace_id")
		scoped := orgHeader != "" || workspaceBootstrap
		if workspaceBootstrap {
			w.Header().Set("Cache-Control", "no-store")
		}
		session, err := s.loadPlatformSession(r)
		if err != nil {
			if err.Status == http.StatusUnauthorized && auth.ExtractPlatformSessionKey(r) != "" {
				clearPlatformSessionCookies(w)
			}
			if err.Status >= http.StatusInternalServerError || scoped {
				httpapi.WriteError(w, r, err)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		ctx := platformsession.WithSession(r.Context(), session)
		var principal auth.Principal
		var scopeErr *httpapi.Error
		if workspaceBootstrap {
			principal, scopeErr = s.workspaceBootstrapPrincipal(r, session, query.Get("target_workspace_id"))
		} else {
			principal, scopeErr = s.resolvePlatformSessionPrincipal(r, session, orgHeader)
		}
		if scopeErr == nil {
			ctx = auth.WithPrincipal(ctx, principal)
		} else if scoped {
			httpapi.WriteError(w, r, scopeErr)
			return
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) authenticated(next http.Handler, authenticate func(*http.Request) (auth.Principal, *httpapi.Error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, err := authenticate(r)
		if err != nil {
			if err.Status == http.StatusUnauthorized && auth.ExtractPlatformSessionKey(r) != "" {
				clearPlatformSessionCookies(w)
			}
			httpapi.WriteError(w, r, err)
			return
		}
		annotatePrincipalSpan(r.Context(), principal)
		if principal.OrganizationUUID != "" {
			w.Header().Set("anthropic-organization-id", principal.OrganizationUUID)
		}
		if principal.WorkspaceExternalID != "" {
			w.Header().Set("anthropic-workspace-id", principal.WorkspaceExternalID)
		}
		next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), principal)))
	})
}

func clearPlatformSessionCookies(w http.ResponseWriter) {
	for _, name := range []string{"sessionKey", "lastActiveOrg"} {
		http.SetCookie(w, &http.Cookie{
			Name:     name,
			Value:    "",
			Path:     "/",
			MaxAge:   -1,
			HttpOnly: false,
		})
	}
}

func (s *Server) authenticatePlatformSession(r *http.Request) (auth.Principal, *httpapi.Error) {
	session, err := s.loadPlatformSession(r)
	if err != nil {
		return auth.Principal{}, err
	}
	return s.resolvePlatformSessionPrincipal(r, session, strings.TrimSpace(r.Header.Get("X-Organization-UUID")))
}

func (s *Server) resolvePlatformWorkspaceScope(r *http.Request, principal auth.Principal) (auth.Principal, *httpapi.Error) {
	return s.resolvePlatformWorkspace(r, principal, platformRequestWorkspaceID(r))
}

func (s *Server) resolvePlatformWorkspace(r *http.Request, principal auth.Principal, workspaceID string) (auth.Principal, *httpapi.Error) {
	if workspaceID == "" {
		workspaceID = "default"
	}
	workspace, access, err := s.workspaceAccess.ResolvePrincipal(r.Context(), principal, workspaceID)
	if err != nil {
		if errors.Is(err, workspaceaccess.ErrDenied) {
			return auth.Principal{}, httpapi.NewError(http.StatusForbidden, "permission_error", "Workspace not allowed")
		}
		s.logger.ErrorContext(r.Context(), "resolve workspace access", "error", err)
		return auth.Principal{}, httpapi.NewError(http.StatusInternalServerError, "api_error", "Authentication failed")
	}
	principal.WorkspaceUUID = workspace.UUID
	principal.WorkspaceExternalID = workspace.ExternalID
	principal.WorkspaceAccess = access
	return principal, nil
}

func (s *Server) platformMirrorOrganizationAlias(r *http.Request, principal auth.Principal) string {
	if principal.PlatformOrganizationAdmin(principal.OrganizationUUID) {
		return ""
	}
	if s.db == nil {
		return ""
	}
	orgID := platformAPIPathOrganizationID(r.URL.Path)
	if orgID == "" || orgID == principal.OrganizationUUID {
		return ""
	}
	org, err := s.db.GetPlatformOrganization(r.Context(), orgID)
	if err == nil {
		if org.UUID == principal.OrganizationUUID {
			return ""
		}
		return ""
	}
	if errors.Is(err, db.ErrNotFound) || errors.Is(err, platform.ErrNotFound) {
		return orgID
	}
	s.logger.ErrorContext(r.Context(), "load platform mirror organization alias", "error", err)
	return ""
}

func platformAPIPathOrganizationID(path string) string {
	for _, prefix := range []string{
		"/api/console/organizations/",
		"/api/oauth/organizations/",
		"/api/organizations/",
	} {
		if segment := firstPathSegmentAfterPrefix(path, prefix); segment != "" {
			return segment
		}
	}
	if segment := firstPathSegmentAfterPrefix(path, "/api/"); segment != "" && platformGenericAPIOrgSegment(segment) {
		return segment
	}
	return ""
}

func firstPathSegmentAfterPrefix(path string, prefix string) string {
	if !strings.HasPrefix(path, prefix) {
		return ""
	}
	rest := strings.TrimPrefix(path, prefix)
	segment, _, _ := strings.Cut(rest, "/")
	return strings.TrimSpace(segment)
}

func platformGenericAPIOrgSegment(segment string) bool {
	if strings.Contains(segment, ".") || strings.Contains(segment, "_") {
		return true
	}
	return len(segment) == 36 && strings.Count(segment, "-") == 4
}

func platformRequestWorkspaceID(r *http.Request) string {
	for _, value := range []string{
		r.Header.Get("X-Workspace-ID"),
		r.URL.Query().Get("workspace_id"),
	} {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func isEnvironmentWorkPath(path string) bool {
	return strings.HasPrefix(path, "/v1/environments/") && strings.Contains(path, "/work")
}

func isEnvironmentCredentialPath(path string) bool {
	return isEnvironmentWorkPath(path) || strings.HasPrefix(path, "/v1/sessions/") || path == "/v1/skills" || strings.HasPrefix(path, "/v1/skills/")
}

func (s *Server) StartChannels(ctx context.Context) {
	if s == nil || s.channelService == nil {
		return
	}
	s.channelService.Start(ctx)
}

func (s *Server) StopChannels() {
	if s == nil || s.channelService == nil {
		return
	}
	s.channelService.Stop()
}
