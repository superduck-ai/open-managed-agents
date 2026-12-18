package sessions

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/superduck-ai/open-managed-agents/internal/apperr"
	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/sessionresource"
	skillsapi "github.com/superduck-ai/open-managed-agents/internal/skills"
)

var ErrStreamReset = errors.New("session stream interrupted; replay required")
var ErrStreamHeartbeat = errors.New("session stream heartbeat due")

var errHarnessSettlementExhausted = errors.New("harness model settlement retries exhausted")

var errSessionUpdateInactive = errors.New("session must be non-terminated and unarchived to update")
var errSessionAgentUpdateRequiresIdle = errors.New("session must be idle to update the agent")
var errSessionUpdateTitleLength = errors.New("title must contain between 1 and 500 characters")
var errSessionVaultUpdateUnsupported = errors.New("vault_ids updates are not supported")
var errSessionUpdateCreateOnly = errors.New("environment_id and resources cannot be changed by a session update")
var errInvalidExecutionRuntime = errors.New("execution_runtime must be one of cloud_harness, oma_brain_dsh")
var errCloudHarnessDisabled = errors.New("cloud_harness execution runtime is not enabled")
var errCloudHarnessRequiresCloudEnvironment = errors.New("cloud_harness execution runtime requires a cloud environment")

func sessionUpdateConflict(err error) error {
	return apperr.New(apperr.Conflict, "session changed during update; retry the request", err)
}

var errSessionAgentUpdateObjectRequired = errors.New("agent update must be an object")
var errSessionAgentUpdateUnsupportedFields = errors.New("only tools and mcp_servers can be updated in an existing session")
var errStoredSessionAgentInvalid = errors.New("stored session agent is invalid")
var errInvalidSessionAgentType = errors.New("agent.type must be agent or agent_with_overrides")
var errInvalidSessionSystemOverride = errors.New("agent.system override must be a string of at most 100000 characters or null")
var errSessionOverrideModelsUnavailable = errors.New("workspace model configuration is unavailable")
var errSessionOverrideModelNotConfigured = errors.New("session override model is not configured for this workspace")

func invalidRequest(err error) error {
	return apperr.New(apperr.InvalidArgument, err.Error(), err)
}

func budgetValidationError(err error) error {
	if errors.Is(err, billing.ErrModelNotBudgetable) {
		return apperr.NewWithCode(apperr.InvalidArgument, "model_not_budgetable", err.Error(), err)
	}
	return invalidRequest(err)
}

func internalError(message string, cause error) error {
	return apperr.New(apperr.Internal, message, cause)
}

func queueCodeSessionEventsError(cause error) error {
	// code session service 已将传输失败包装为 Unavailable 应用错误，直接透传
	// 保持 503 语义，不再二次解释 sentinel。
	if errors.Is(cause, codesessions.ErrWorkerEventUnavailable) {
		return cause
	}
	return internalError("Could not queue events for the code session worker", cause)
}

func invalidSessionPort(port string) error {
	return apperr.New(apperr.InvalidArgument, "port must be an integer between 1 and 65535 that is not reserved: "+port, nil)
}

func sessionRouteNotFound() error {
	return apperr.New(apperr.NotFound, "Not found", nil)
}

func sessionAuthenticationRequired() error {
	return apperr.New(apperr.Unauthenticated, "Missing API key", nil)
}

func environmentKeyCannotAccessSession() error {
	return apperr.New(apperr.PermissionDenied, "Environment key cannot access this session", nil)
}

func environmentKeyCannotManageSession() error {
	return apperr.New(apperr.PermissionDenied, "Environment key cannot manage this session", nil)
}

func environmentKeyCannotManageSessions() error {
	return apperr.New(apperr.PermissionDenied, "Environment key cannot manage sessions", nil)
}

func environmentNotFound(environmentID string, cause error) error {
	return apperr.New(apperr.NotFound, "Environment not found: "+environmentID, cause)
}

func memoryStoreNotFound(memoryStoreID string, cause error) error {
	return apperr.New(apperr.NotFound, "Memory store not found: "+memoryStoreID, cause)
}

func sessionNotFound(sessionID string, cause error) error {
	return apperr.New(apperr.NotFound, "Session not found: "+sessionID, cause)
}

func threadNotFound(threadID string, cause error) error {
	return apperr.New(apperr.NotFound, "Thread not found: "+threadID, cause)
}

func resourceNotFound(resourceID string, cause error) error {
	return apperr.New(apperr.NotFound, "Resource not found: "+resourceID, cause)
}

func mapResourceBuildError(err error) error {
	if errors.Is(err, sessionresource.ErrGitTokenCrypto) {
		return internalError("Could not secure Git resource token", err)
	}
	if mapped, ok := mapFileResourcePersistenceError(err); ok {
		return mapped
	}
	var refErr resourceReferenceError
	if !errors.As(err, &refErr) {
		return invalidRequest(err)
	}
	if refErr.ResourceType == sessionresource.MemoryStoreType && errors.Is(refErr.Err, db.ErrNotFound) {
		return memoryStoreNotFound(refErr.ResourceID, err)
	}
	if refErr.ResourceType == sessionresource.MemoryStoreType && errors.Is(refErr.Err, db.ErrInvalidState) {
		return apperr.New(apperr.InvalidArgument, "memory store must not be archived", err)
	}
	return internalError(
		"Could not validate session resource",
		fmt.Errorf("validate %s reference %q: %w", refErr.ResourceType, refErr.ResourceID, refErr.Err),
	)
}

func sessionTurnQueueFull(cause error) error {
	return apperr.New(
		apperr.RateLimited,
		fmt.Sprintf("Session already has %d queued turns; wait for pending turns to complete or interrupt the session before sending more messages", sessioncontract.HarnessMaxQueuedTurnsPerSession),
		cause,
	)
}

func mapSessionLoadError(err error, sessionID string) error {
	if mapped, ok := mapFileResourcePersistenceError(err); ok {
		return mapped
	}
	if errors.Is(err, db.ErrHarnessTurnQueueFull) {
		return sessionTurnQueueFull(err)
	}
	if errors.Is(err, db.ErrNotFound) {
		return sessionNotFound(sessionID, err)
	}
	if errors.Is(err, db.ErrInvalidState) {
		return apperr.New(apperr.InvalidArgument, "session state does not allow this operation", err)
	}
	if errors.Is(err, db.ErrSessionInterruptTargetInvalid) {
		return invalidRequest(err)
	}
	if errors.Is(err, db.ErrSessionToolConfirmationInvalid) {
		return invalidRequest(err)
	}
	if errors.Is(err, db.ErrSessionInputPaused) || errors.Is(err, db.ErrSessionBudgetNotRaised) {
		return invalidRequest(err)
	}
	if errors.Is(err, db.ErrSessionInputConflict) {
		return apperr.New(apperr.Conflict, "Session cannot accept this input now", err)
	}
	if errors.Is(err, db.ErrSessionInputRequestConflict) {
		return apperr.New(apperr.Conflict, "Idempotency-Key was already used with different events", err)
	}
	return internalError("Session operation failed", fmt.Errorf("session %q operation: %w", sessionID, err))
}

func mapSessionCreateError(err error) (error, bool) {
	if mapped, ok := mapFileResourcePersistenceError(err); ok {
		return mapped, true
	}
	if errors.Is(err, db.ErrHarnessTurnQueueFull) {
		return sessionTurnQueueFull(err), true
	}
	if errors.Is(err, db.ErrConsoleIdentityNotFound) {
		return apperr.New(apperr.NotFound, "执行身份不存在", err), true
	}
	if errors.Is(err, db.ErrConsoleIdentityDisabled) {
		return apperr.New(apperr.Conflict, "Identity 已停用，不能创建新的执行", err), true
	}
	return nil, false
}

func mapFileResourcePersistenceError(err error) (error, bool) {
	var limitErr *db.SessionFileResourceLimitError
	if errors.As(err, &limitErr) {
		return invalidRequest(limitErr), true
	}
	var mountConflictErr *db.SessionFileMountConflictError
	if errors.As(err, &mountConflictErr) {
		return apperr.New(apperr.InvalidArgument, "file resource mount_path conflicts with another Session file resource", err), true
	}
	if errors.Is(err, db.ErrFileReferenceNotFound) {
		return apperr.New(apperr.NotFound, "File referenced by the session resource was not found", err), true
	}
	if errors.Is(err, db.ErrFilestorePathExists) {
		return apperr.New(apperr.Conflict, "File resource mount_path conflicts with the session filesystem", err), true
	}
	var memoryLimitErr *db.SessionMemoryStoreLimitError
	if errors.As(err, &memoryLimitErr) {
		return invalidRequest(memoryLimitErr), true
	}
	var memoryDuplicateErr *db.SessionMemoryStoreDuplicateError
	if errors.As(err, &memoryDuplicateErr) {
		return invalidRequest(memoryDuplicateErr), true
	}
	return nil, false
}

func mapThreadLoadError(err error, threadID string) error {
	if errors.Is(err, db.ErrNotFound) {
		return threadNotFound(threadID, err)
	}
	if errors.Is(err, db.ErrInvalidState) {
		return invalidRequest(errors.New("thread must be idle or terminated to archive"))
	}
	return internalError("Thread operation failed", fmt.Errorf("thread %q operation: %w", threadID, err))
}

func mapResourceLoadError(err error, resourceID string) error {
	if errors.Is(err, db.ErrNotFound) {
		return resourceNotFound(resourceID, err)
	}
	return internalError("Resource operation failed", fmt.Errorf("resource %q operation: %w", resourceID, err))
}

func streamingUnsupported() error {
	return internalError("Streaming is not supported", errors.New("response writer does not implement http.Flusher"))
}

func gitTokenUpdateRequiredError() error {
	return invalidRequest(errors.New("authorization_token must be provided when updating a Git resource"))
}

type resourceReferenceError = sessionresource.ReferenceError

func invalidSessionCreateBody(err error) error {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return apperr.New(apperr.RequestTooLarge, "Request body exceeds maximum size", err)
	}
	return invalidRequest(err)
}

func unsupportedSelfHostedResource(environmentID, resourceType string) error {
	return invalidRequest(fmt.Errorf("environment %s is self-hosted; %s resources are not supported", environmentID, resourceType))
}

func invalidResourceEnvironmentConfig(cause error) error {
	return internalError("Could not validate session resources", fmt.Errorf("decode resource environment config: %w", cause))
}

func resourceEnvironmentLoadError(environmentID string, cause error) error {
	if errors.Is(cause, db.ErrNotFound) {
		return environmentNotFound(environmentID, cause)
	}
	return internalError("Could not validate session resources", fmt.Errorf("load resource environment %q: %w", environmentID, cause))
}

func vaultNotFound(vaultID string, cause error) error {
	return apperr.New(apperr.NotFound, fmt.Sprintf("Vault '%s' was not found.", vaultID), cause)
}

func mapVaultBindingError(err error) error {
	var applicationError *apperr.Error
	if errors.As(err, &applicationError) {
		return err
	}
	return invalidRequest(err)
}

func mapSkillReferenceValidationError(err error) error {
	if errors.Is(err, skillsapi.ErrInvalidSkillReference) {
		return invalidRequest(err)
	}
	return internalError("Could not validate Session Skill references", fmt.Errorf("validate Session Skill references: %w", err))
}

func oauthWaitCancelled() error { return apperr.New(apperr.Conflict, "OAuth 等待已取消", nil) }

func oauthAuthorizationIncomplete() error {
	return apperr.New(apperr.Conflict, "OAuth 授权未完成", nil)
}

func oauthAuthorizationUnconfirmed() error {
	return apperr.New(apperr.Conflict, "OAuth 授权未确认", nil)
}

func oauthCredentialNotReady() error {
	return apperr.New(apperr.Conflict, "OAuth 凭据未就绪", nil)
}

func oauthBoundToEnvironmentCredential() error {
	return apperr.New(apperr.Conflict, "当前变量已绑定普通环境凭据", nil)
}

func oauthBoundToDifferentProvider() error {
	return apperr.New(apperr.Conflict, "当前变量已绑定其他 OAuth 连接", nil)
}
