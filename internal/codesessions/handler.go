package codesessions

import (
	"context"
	"github.com/superduck-ai/open-managed-agents/internal/agentspans"
	"github.com/superduck-ai/open-managed-agents/internal/brainattachments"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"
	"github.com/superduck-ai/open-managed-agents/internal/telemetryexport"
	"github.com/superduck-ai/open-managed-agents/internal/vaults"
	"github.com/superduck-ai/open-managed-agents/internal/webhooks"
	"github.com/superduck-ai/open-managed-agents/internal/webtools"
	"golang.org/x/sync/singleflight"
)

// Handler 是 code-session 的 HTTP transport 边界。
// 它持有协议相关的鉴权、代理连接和日志状态；业务状态与业务编排统一委托给 Service。
type Handler struct {
	oauthCredentials          OAuthCredentialWaiter
	prepareEnvOAuth           func(context.Context, db.VaultCredential) error
	resolveEnvOAuthCredential func(context.Context, db.VaultCredential) (vaults.EnvOAuthProviderSnapshot, error)
	cfg                       config.Config
	db                        *db.DB
	service                   *Service
	logger                    *slog.Logger
	errorAdapter              *httpapi.ErrorAdapter
	sandboxTimeoutExtender    SandboxTimeoutExtender
	sandboxRenewals           sandboxRenewals
	sandboxEnsures            singleflight.Group
	upstreamProxy             upstreamProxyRuntime
	mcpProxyTransport         http.RoundTripper
	wrapMCPVaultTransport     mcpProxyTransportWrapper
	mitmEgress                *vaults.MITMEgress
	envOAuthProviders         vaults.EnvOAuthProviderDirectory
	tunnelInvoker             TunnelInvoker
	// 策略加载函数在生产环境读取数据库，测试可替换为 fixture。
	loadUpstreamPolicyContext func(ctx context.Context, identity upstreamProxyIdentity) (upstreamProxyPolicyContext, error)
	loadMCPPolicyContext      func(ctx context.Context, identity upstreamProxyIdentity) (mcpProxyPolicyContext, error)
	loadMemoryToolMounts      func(context.Context, db.CodeSession) ([]db.SessionMemoryMount, error)
	loadMemoryToolVersion     func(context.Context, db.CodeSession, string, string) (memoryToolVersion, error)
	otlpSink                  otlpSink
	otlpAdmission             *otlpAdmission
	agentSpans                *agentspans.Sink
	traceExporter             *telemetryexport.Exporter
	traceAdmission            *otlpAdmission
	brainClaims               BrainClaimAuthenticator
	webTools                  *webtools.Client
	imageAttachments          *brainattachments.Handler
	mcpDiscoverySlots         chan struct{}
	sandboxToolHeartbeats     SandboxToolHeartbeatCache
}

// TunnelInvoker is implemented by the Tunnel DataPlane. Named Runtime Gateway
// routes never fall back to ordinary MCP proxying when this boundary declines a
// target. The implementation owns tunnel lookup, broker dispatch, and protocol
// response mapping.
type TunnelInvoker interface {
	ServeTunnel(
		w http.ResponseWriter,
		r *http.Request,
		organizationUUID string,
		workspaceUUID string,
		target *url.URL,
	) bool
	ServeTunnelOAuthDiscovery(
		w http.ResponseWriter,
		r *http.Request,
		organizationUUID string,
		workspaceUUID string,
		target *url.URL,
	) bool
}

// SandboxTimeoutExtender resumes or renews the provider-side lifetime of a
// managed-agent sandbox after worker liveness or new queued work is observed.
type SandboxTimeoutExtender interface {
	SetTimeout(ctx context.Context, sandboxID string, timeout time.Duration) error
}

// NewHandler 创建长生命周期的 HTTP handler。Handler 直接复用 Service 的数据库依赖，
// 避免 HTTP 路由和跨资源业务服务意外连接到不同的数据源。
func NewHandler(cfg config.Config, service *Service, sandboxTimeoutExtender SandboxTimeoutExtender, logger *slog.Logger) *Handler {
	if service == nil {
		panic("codesessions: service is required")
	}
	logger = logging.LoggerOrDefault(logger)
	handler := &Handler{
		cfg:                    cfg,
		db:                     service.db,
		service:                service,
		logger:                 logger,
		errorAdapter:           httpapi.NewErrorAdapter(logger),
		sandboxTimeoutExtender: sandboxTimeoutExtender,
		upstreamProxy:          newUpstreamProxyRuntime(),
		mcpProxyTransport:      newMCPProxyTransport(cfg.CodeSession.UpstreamProxyDisableSSRFProtection),
		otlpSink:               newOTLPSink(cfg.Observability),
		otlpAdmission:          newOTLPAdmission(defaultOTLPGlobalConcurrency, defaultOTLPSessionConcurrency),
		traceAdmission:         newOTLPAdmission(defaultOTLPGlobalConcurrency, defaultOTLPSessionConcurrency),
		mcpDiscoverySlots:      make(chan struct{}, harnessMCPMaxConcurrentDiscovery),
	}
	handler.loadUpstreamPolicyContext = handler.loadUpstreamProxyPolicyContext
	handler.loadMCPPolicyContext = handler.loadMCPProxyPolicyContext
	handler.loadMemoryToolMounts = handler.loadSandboxMemoryMounts
	handler.loadMemoryToolVersion = handler.loadSandboxMemoryVersion
	// 只有 MITM 开启时才在构造阶段读取稳定私钥并签发一年期根证书，使配置错误在启动期失败。
	// MITM 关闭时私钥路径完全休眠，由 CA 下载接口按需生成进程级临时 CA。
	if cfg.CodeSession.UpstreamProxyMITMEnabled {
		if _, err := handler.loadUpstreamProxyCA(); err != nil {
			panic("codesessions: load upstream proxy CA: " + err.Error())
		}
	}
	return handler
}

// WithVaultSecrets wires vault credential injection (static_bearer / mcp_oauth)
// into Session MCP HTTP proxy and CONNECT MITM, and environment_variable egress
// rewriting (placeholder substitution + Git Smart HTTP Authorization) on MITM
// via MITMEgress.Prepare. Platform OAuth client secrets are re-resolved from
// cfg at refresh time.
func (h *Handler) WithVaultSecrets(secretSvc *secrets.Service, refreshLease vaults.OAuthRefreshLease, webhookEnqueuer *webhooks.Enqueuer) *Handler {
	if h == nil || h.db == nil || secretSvc == nil {
		return h
	}
	injector := vaults.NewInjector(h.db, secretSvc, h.logger).
		WithPlatformOAuthClients(h.cfg.Vault.PlatformOAuthClients).
		WithEnvOAuthProviders(h.envOAuthProviders).
		WithWebhooks(webhookEnqueuer)
	if refreshLease != nil {
		injector = injector.WithRefreshLease(refreshLease)
	}
	h.wrapMCPVaultTransport = func(ctx context.Context, claims SessionCredentialClaims, target *url.URL, base http.RoundTripper) http.RoundTripper {
		return injector.WrapMCPTransport(
			ctx,
			claims.SessionID,
			claims.OrganizationUUID,
			claims.WorkspaceUUID,
			target,
			base,
		)
	}
	h.mitmEgress = vaults.NewMITMEgress(h.db, secretSvc, h.logger, injector)
	h.prepareEnvOAuth = injector.PrepareEnvOAuthCredential
	h.resolveEnvOAuthCredential = func(ctx context.Context, credential db.VaultCredential) (vaults.EnvOAuthProviderSnapshot, error) {
		return vaults.ResolveEnvOAuthCredentialProvider(ctx, secretSvc, credential, h.envOAuthProviders)
	}
	return h
}

func (h *Handler) WithEnvOAuthProviders(providers vaults.EnvOAuthProviderDirectory) *Handler {
	if h == nil {
		return nil
	}
	h.envOAuthProviders = providers
	return h
}

// WithTunnelInvoker enables in-process dispatch for configured Tunnel URLs.
func (h *Handler) WithTunnelInvoker(invoker TunnelInvoker) *Handler {
	h.tunnelInvoker = invoker
	return h
}

func (h *Handler) WithAgentSpans(sink *agentspans.Sink) *Handler {
	if h != nil {
		h.agentSpans = sink
	}
	return h
}

func (h *Handler) WithSandboxToolHeartbeatCache(cache SandboxToolHeartbeatCache) *Handler {
	if h != nil {
		h.sandboxToolHeartbeats = cache
	}
	return h
}

func (h *Handler) getScopedCodeSessionByUUID(ctx context.Context, orgUUID, workspaceUUID, codeSessionUUID string) (db.CodeSession, bool, error) {
	if h != nil && h.service != nil {
		return h.service.getScopedCodeSessionByUUID(ctx, orgUUID, workspaceUUID, codeSessionUUID)
	}
	return h.db.GetScopedCodeSessionByUUID(ctx, orgUUID, workspaceUUID, codeSessionUUID)
}

func (h *Handler) getSessionByUUIDCached(ctx context.Context, workspaceUUID, sessionUUID string) (db.Session, bool, error) {
	if h != nil && h.service != nil {
		return h.service.getSessionByUUIDCached(ctx, workspaceUUID, sessionUUID)
	}
	return h.db.GetSessionByUUID(ctx, workspaceUUID, sessionUUID)
}

func (h *Handler) agentSpanSink() *agentspans.Sink {
	if h == nil {
		return nil
	}
	if h.agentSpans != nil {
		return h.agentSpans
	}
	if h.service != nil {
		return h.service.agentSpans
	}
	return nil
}
