package codesessions

import (
	"net/http"

	"github.com/superduck-ai/open-managed-agents/internal/httpapi"

	"github.com/go-chi/chi/v5"
)

// RegisterV1Routes 在已经挂载到 /v1 的 chi router 中注册 code-session 资源。
func (h *Handler) RegisterV1Routes(router chi.Router) {
	h.registerToolCallRoutes(router)
	h.registerRuntimeRoutes(router)
	h.registerCodeSessionRoutes(router)
	h.registerBrainClaimRoutes(router)
	// HTTP session_ingress 校验签名 token 与请求路径；CCR v2 的 worker epoch/lease
	// 约束由对应 /worker/* handler 的状态机执行。
	h.registerSessionIngressRoutes(router)
}

// RegisterV2Routes 在已经挂载到 /v2 的 chi router 中注册 CCRv2 兼容资源。
func (h *Handler) RegisterV2Routes(router chi.Router) {
	h.registerSessionIngressRoutes(router)
	router.Get("/sessions/{code_session_id}", h.handleSessionContext)
	router.Head("/sessions/{code_session_id}/budget", h.handleSessionBudget)
	router.Get("/sessions/{code_session_id}/skills", h.handleSessionSkills)
	router.Handle("/ccr-sessions/{code_session_id}/mcp", http.HandlerFunc(h.handleMCPProxy))
	router.Route("/ccr-sessions/{code_session_id}/threads/{thread_id}/tool-calls", func(r chi.Router) {
		r.Post("/", h.handleToolCallSubmit)
		r.Get("/{call_id}", h.handleToolCallWait)
		r.Post("/{call_id}/cancel", h.handleToolCallCancel)
		r.Post("/{call_id}/oauth-credential", h.handleToolOAuthCredential)
	})
	router.Get("/ccr-sessions/{code_session_id}/harness/turns/{turn_uuid}/skills", h.handleHarnessSkills)
	router.Get("/ccr-sessions/{code_session_id}/harness/turns/{turn_uuid}/mcp-tools", h.handleHarnessMCPTools)
	router.Route("/ccr-sessions/{code_session_id}/harness/turns/{turn_uuid}/tools/{task_uuid}", func(r chi.Router) {
		r.Post("/", h.handleHarnessToolSubmit)
		r.Get("/", h.handleHarnessToolWait)
		r.Get("/batch", h.handleHarnessToolBatchWait)
		r.Post("/result", h.handleHarnessToolResult)
	})
	router.Post("/ccr-sessions/{code_session_id}/web/search", h.handleWebSearch)
	router.Post("/ccr-sessions/{code_session_id}/web/fetch", h.handleWebFetch)
	router.Post("/ccr-sessions/{code_session_id}/port-url", h.handlePortURL)
	router.Handle("/ccr-sessions/{code_session_id}/mcp/*", http.HandlerFunc(h.handleNamedMCPProxy))
}

func (h *Handler) registerRuntimeRoutes(router chi.Router) {
	router.Post("/code/sandbox/oauth", h.handleSandboxOAuth)
	router.Route("/code/upstreamproxy", func(router chi.Router) {
		router.Get("/ca-cert", h.handleUpstreamProxyCACertificate)
		router.Get("/ws", h.handleUpstreamProxyWebSocket)
	})
}

func (h *Handler) registerCodeSessionRoutes(router chi.Router) {
	// code-session ID 只在资源根路径声明一次；worker 作为该 session 的子资源注册，
	// 避免通过字符串拼接重复完整路径，并让后续资源级中间件可以挂载在明确的 chi 子路由上。
	router.Route("/code/sessions/{code_session_id}", func(sessionRouter chi.Router) {
		sessionRouter.Post("/", h.handleSessionIngressPersistence)
		sessionRouter.Put("/", h.handleSessionIngressPersistence)
		// The former root GET poll endpoint is intentionally unavailable. Keep a
		// resource-scoped method response so it cannot fall through to the generic
		// /v1 API-key authentication fallback.
		sessionRouter.MethodNotAllowed(handleRemovedCodeSessionPoll)
		sessionRouter.Post("/sign-commit", h.errorAdapter.Wrap(h.handleSignCommit))
		sessionRouter.Route("/worker", func(workerRouter chi.Router) {
			if h.imageAttachments != nil {
				h.imageAttachments.RegisterRoutes(workerRouter)
			}
			workerRouter.Get("/", h.handleGetCodeSessionWorker)
			workerRouter.Get("/subagent-threads/{thread_id}", h.handleGetCodeSessionSubagentThread)
			workerRouter.Put("/", h.handlePutCodeSessionWorker)
			workerRouter.HandleFunc("/internal-events", h.handleCodeSessionWorkerInternalEvents)
			workerRouter.Get("/events/stream", h.handleCodeSessionWorkerEventsStream)
			workerRouter.Post("/register", h.handleCodeSessionWorkerRegister)
			workerRouter.Post("/events", h.handleCodeSessionWorkerEvents)
			workerRouter.Post("/events/delivery", h.handleCodeSessionWorkerDelivery)
			workerRouter.Post("/diagnostics", h.handleCodeSessionWorkerDiagnostics)
			workerRouter.Post("/heartbeat", h.handleCodeSessionWorkerHeartbeat)
			workerRouter.Post("/otlp/v1/logs", h.handleCodeSessionWorkerOTLP)
			workerRouter.Post("/otlp/v1/traces", h.handleCodeSessionWorkerTraces)
		})
	})
}

func handleRemovedCodeSessionPoll(w http.ResponseWriter, r *http.Request) {
	httpapi.WriteError(w, r, httpapi.NewError(http.StatusMethodNotAllowed, "method_not_allowed_error", "Method not allowed"))
}

func (h *Handler) registerSessionIngressRoutes(router chi.Router) {
	const sessionPath = "/session_ingress/session/{code_session_id}"

	// 旧 WebSocket ingress 已永久退役；显式 tombstone 保证它不落入通用 /v1 鉴权 fallback。
	router.Get("/session_ingress/ws/{code_session_id}", handleRetiredSessionIngressWebSocket)
	router.Get(sessionPath, h.handleSessionIngressPersistence)
	router.Post(sessionPath, h.handleSessionIngressPersistence)
	router.Put(sessionPath, h.handleSessionIngressPersistence)
	router.Post(sessionPath+"/events", h.handleSessionIngressEvents)
	router.Post(sessionPath+"/diag_logs", h.handleSessionIngressDiagLogs)
}

func handleRetiredSessionIngressWebSocket(w http.ResponseWriter, r *http.Request) {
	httpapi.WriteError(w, r, httpapi.NewError(http.StatusNotFound, "not_found_error", "Not found"))
}
