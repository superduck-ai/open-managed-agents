package codesessions

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/superduck-ai/open-managed-agents/internal/apperr"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/porttunnel"
	"github.com/superduck-ai/open-managed-agents/internal/vaults"
)

var errMessageImageRejected = errors.New("message image source rejected")
var errNativeTrajectoryPayload = errors.New("invalid DSH event envelope")

var errRuntimeSubagentConfig = errors.New("invalid runtime subagent configuration")
var errSandboxUnavailable = errors.New("sandbox is unavailable")
var errSessionIngressIdentity = errors.New("session ingress identity does not match an active code session")

var errSandboxCredentialUnbound = errors.New("sandbox credential requires a sandbox UUID")
var errSandboxCredentialScope = errors.New("invalid session ingress credential scope")
var errSandboxCredentialPath = errors.New("sandbox credential does not match request path")
var errSandboxCredentialLifecycle = errors.New("sandbox credential requires persistent lifecycle validation")
var errRuntimeCredentialInvalid = errors.New("invalid runtime credential")
var errRuntimeCredentialUnavailable = errors.New("runtime credential validation unavailable")

var ErrWorkerEventUnavailable = errors.New("worker event transport unavailable")

func invalidWebToolRequest() error {
	return apperr.New(apperr.InvalidArgument, "Invalid web tool request", nil)
}

func webToolDenied() error {
	return apperr.New(apperr.PermissionDenied, "Web tool is disabled by the Agent permission policy", nil)
}

func webToolContextFailure(cause error) error {
	if errors.Is(cause, db.ErrNotFound) {
		return apperr.New(apperr.PermissionDenied, "Could not authorize web tool session or network policy", cause)
	}
	if app, ok := errors.AsType[*apperr.Error](cause); ok && app.Kind == apperr.PermissionDenied {
		return app
	}
	return apperr.New(apperr.Internal, "Could not load web tool session or network policy", cause)
}

func portToolDenied() error {
	return apperr.New(apperr.PermissionDenied, "get_port_url is not enabled for this Agent", nil)
}

func portToolContextFailure(cause error) error {
	if errors.Is(cause, db.ErrNotFound) {
		return apperr.New(apperr.PermissionDenied, "Could not authorize port URL session", cause)
	}
	return apperr.New(apperr.Internal, "Could not load port URL session", cause)
}

func sessionPortsDisabled() error {
	return apperr.New(apperr.Conflict, "Session port URLs are not enabled on this server", nil)
}

func invalidSessionPort() error {
	return apperr.New(apperr.InvalidArgument, "port must be an integer between 1 and 65535", nil)
}

func sessionPortBlocked(port int) error {
	return apperr.New(apperr.InvalidArgument, fmt.Sprintf("port %d is reserved by the sandbox and has no session port URL", port), nil)
}

func sandboxToolDenied() error {
	return apperr.New(apperr.PermissionDenied, "Sandbox tool is not permitted for this session", nil)
}
func sandboxOperationError(cause error) error {
	if errors.Is(cause, errSandboxUnavailable) {
		return apperr.New(apperr.Unavailable, "Sandbox is unavailable", cause)
	}
	if errors.Is(cause, db.ErrNotFound) {
		return codeSessionNotFound(cause)
	}
	if errors.Is(cause, db.ErrInvalidState) || errors.Is(cause, db.ErrWorkerEpochMismatch) {
		return apperr.New(apperr.Conflict, "Worker epoch or sandbox state conflict", cause)
	}
	return internalError("Sandbox operation failed", cause)
}

var (
	ErrMCPDeclarationInvalid          = errors.New("MCP server declarations must have unique canonical names and valid targets")
	ErrMCPGatewayMissing              = errors.New("code_session.sandbox_api_base_url is required for managed-agent MCP tunnels")
	ErrMCPRuntimeIdentityMissing      = errors.New("managed-agent MCP Tunnel runtime identity is incomplete")
	errInboundPayloadTooLarge         = errors.New("worker event payload exceeds 16 MiB")
	errLargePayloadStorageUnavailable = errors.New("worker event payload object storage is unavailable")
	errLargePayloadDigestMismatch     = errors.New("worker event payload digest mismatch")
	errActivationSnapshotChanged      = errors.New("code session activation snapshot changed")
)

func codeSessionNotFound(cause error) error {
	return apperr.New(apperr.NotFound, "Code session not found", cause)
}

func codeSessionNotActive(cause error) error {
	return apperr.New(apperr.Conflict, "Code session is not active", cause)
}

func internalError(message string, cause error) error {
	return apperr.New(apperr.Internal, message, cause)
}

func sessionModelBackendsFailure(cause error) error {
	return internalError("Could not resolve model API backends", cause)
}

func sessionBillingContextFailure(cause error) error {
	return internalError("Could not build session billing context", cause)
}

func sessionMCPConfigFailure(cause error) error {
	return internalError("Could not build session MCP configuration", cause)
}

func mcpUpstreamAuthenticationRejected() *httpapi.Error {
	return httpapi.NewError(http.StatusUnauthorized, "authentication_error", "MCP upstream authentication failed")
}

var errInteractiveToolOAuthUnavailable = errors.New("interactive tool OAuth is unavailable for this session")

func toolOAuthAuthenticationFailed() *httpapi.Error {
	return httpapi.NewError(http.StatusUnauthorized, "authentication_error", "工具认证失败，请在凭据保险库配置或更新 OAuth 凭据")
}

func codeSessionRouteNotFound() error {
	return apperr.New(apperr.NotFound, "Not found", nil)
}

func sessionIngressTokenRequired() error {
	return apperr.New(apperr.Unauthenticated, "Missing session ingress token", nil)
}

func sessionIngressTokenInvalid(cause error) error {
	return apperr.New(apperr.Unauthenticated, "Invalid session ingress token", cause)
}

func invalidSignCommitRequest(message string, cause error) error {
	return apperr.New(apperr.InvalidArgument, message, cause)
}

func signCommitRequestTooLarge(cause error) error {
	return apperr.New(apperr.RequestTooLarge, "Request body exceeds maximum size", cause)
}

func signCommitFailure(cause error) error {
	return internalError("Could not sign commit", cause)
}

func workerEventStreamUnavailable(cause error) error {
	return apperr.New(apperr.Unavailable, "Could not connect code session worker stream", cause)
}

// workerEventUnavailable 将传输层失败包装为 503 应用错误，同时保留
// ErrWorkerEventUnavailable sentinel，供调用方与测试用 errors.Is 识别。
func workerEventUnavailable(cause error) error {
	return apperr.New(apperr.Unavailable, "Could not deliver events to the code session worker", fmt.Errorf("%w: %w", ErrWorkerEventUnavailable, cause))
}

func mapCodeSessionLoadError(err error, codeSessionID string) error {
	if errors.Is(err, db.ErrNotFound) {
		return codeSessionNotFound(err)
	}
	return internalError(
		"Could not load code session",
		fmt.Errorf("load code session %q: %w", codeSessionID, err),
	)
}

func invalidWorkerPayload(message string, cause error) error {
	return &workerPayloadError{message: message, cause: cause}
}

type workerPayloadError struct {
	message string
	cause   error
}

func (e *workerPayloadError) Error() string { return e.message }

func (e *workerPayloadError) Unwrap() error { return e.cause }

func selfHostedResultRoutingError(stage string, err error) error {
	return fmt.Errorf("self-hosted tool result %s: %w", stage, err)
}

func brainClaimUnauthenticated() error {
	return apperr.New(apperr.Unauthenticated, "Invalid brain claim token", nil)
}

func brainClaimInvalidRequest(message string, cause error) error {
	return apperr.New(apperr.InvalidArgument, message, cause)
}

func brainClaimFailure(cause error) error {
	return internalError("Could not claim code session", cause)
}

func mapBrainClaimReleaseError(err error) error {
	if errors.Is(err, db.ErrPreconditionFailed) {
		return apperr.New(apperr.Conflict, "Brain claim is no longer held", err)
	}
	return internalError("Could not release code session claim", err)
}

func workerIngressAuthorizationFailure(cause error) error {
	if errors.Is(cause, errSessionIngressIdentity) {
		return apperr.New(apperr.Unauthenticated, "Session ingress identity is no longer active", cause)
	}
	if errors.Is(cause, db.ErrWorkerEpochMismatch) {
		return apperr.New(apperr.Conflict, "Worker epoch mismatch", cause)
	}
	return internalError("Could not authorize code session worker", cause)
}

var errRuntimeSkillsUnavailable = errors.New("session skill reader is unavailable")
var errRuntimeSkillFrontmatter = errors.New("unterminated skill frontmatter")
var errRuntimeSkillDirectory = errors.New("fixed skill directory is unavailable")

func runtimeSkillsFailure(cause error) error {
	if errors.Is(cause, db.ErrNotFound) {
		return codeSessionNotFound(cause)
	}
	return internalError("Could not load session skills", cause)
}

func toolCallInputError(cause error) error {
	var tooLarge *http.MaxBytesError
	if errors.As(cause, &tooLarge) {
		return apperr.New(apperr.RequestTooLarge, "Tool call exceeds the request size limit", cause)
	}
	return apperr.New(apperr.InvalidArgument, "Invalid sandbox tool call", cause)
}

func toolCallAuthenticationError(cause error) error {
	return apperr.New(apperr.Unauthenticated, "Invalid sandbox credential", cause)
}

func toolCallOperationError(cause error) error {
	if errors.Is(cause, db.ErrToolCallConflict) {
		return apperr.New(apperr.Conflict, "Tool call conflicts with persisted state", cause)
	}
	if errors.Is(cause, db.ErrNotFound) {
		return apperr.New(apperr.NotFound, "Tool call not found", cause)
	}
	if errors.Is(cause, db.ErrWorkerEpochMismatch) {
		return apperr.New(apperr.Conflict, "Worker epoch has changed", cause)
	}
	if errors.Is(cause, db.ErrToolCallSandboxRetired) {
		return apperr.New(apperr.Gone, "Sandbox no longer accepts tool calls", cause)
	}
	return apperr.New(apperr.Internal, "Sandbox tool call operation failed", cause)
}

var errToolCallResult = errors.New("invalid tool call result body or digest")

var errToolCallTrailingData = errors.New("request must contain one JSON value")

func tunnelCredentialFailure(cause error) error {
	if errors.Is(cause, errRuntimeCredentialInvalid) || errors.Is(cause, errSessionIngressIdentity) ||
		errors.Is(cause, db.ErrWorkerEpochMismatch) || errors.Is(cause, db.ErrNotFound) {
		return fmt.Errorf("%w: %w", porttunnel.ErrUnauthorized, cause)
	}
	return cause
}

var ErrModelPriceUnavailable = errors.New("model price unavailable for budgeted session")

func toolOAuthCredentialError(err error) error {
	if _, ok := errors.AsType[*apperr.Error](err); !ok {
		switch {
		case errors.Is(err, vaults.ErrCredentialAuthorizationManaged), errors.Is(err, vaults.ErrEnvOAuthReauthorizationRequired):
			return apperr.New(apperr.Conflict, "工具授权未就绪", err)
		case errors.Is(err, db.ErrNotFound):
			return toolCallOperationError(err)
		default:
			return apperr.New(apperr.Unavailable, "暂时无法读取工具授权", err)
		}
	}
	return err
}

func gitEgressLeaseInvalid(cause error) error {
	return apperr.New(apperr.Unauthenticated, "Git lease is invalid", cause)
}

func gitEgressDenied(cause error) error {
	return apperr.New(apperr.PermissionDenied, "Git repository access is not allowed", cause)
}

func gitEgressPolicyUnavailable(cause error) error {
	return apperr.New(apperr.PermissionDenied, "Could not authorize the Git repository host", cause)
}

func gitEgressRequestInvalid(cause error) error {
	return apperr.New(apperr.InvalidArgument, "Git request body is invalid", cause)
}

func gitEgressUnavailable(cause error) error {
	return apperr.New(apperr.Unavailable, "Git repository is unavailable", cause)
}

func gitEgressScopeFailure(cause error) error {
	if errors.Is(cause, db.ErrNotFound) {
		return gitEgressDenied(cause)
	}
	return gitEgressUnavailable(cause)
}

func gitEgressAuthorizationFailure(cause error) error {
	if errors.Is(cause, vaults.ErrGitLeaseRevoked) {
		return gitEgressDenied(cause)
	}
	return gitEgressUnavailable(cause)
}

func gitEgressUpstreamFailure(status int) error {
	cause := fmt.Errorf("git upstream returned HTTP %d", status)
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return gitEgressDenied(cause)
	case http.StatusNotFound:
		return apperr.New(apperr.NotFound, "Git repository not found", cause)
	case http.StatusTooManyRequests:
		return apperr.New(apperr.RateLimited, "Git repository host is rate limiting requests", cause)
	default:
		return gitEgressUnavailable(cause)
	}
}

func gitEgressForwardFailure(cause error) error {
	if app, ok := errors.AsType[*apperr.Error](cause); ok {
		return app
	}
	if target, ok := errors.AsType[*upstreamProxyTargetError](cause); ok && target.status == http.StatusForbidden {
		return gitEgressDenied(cause)
	}
	return gitEgressUnavailable(cause)
}
