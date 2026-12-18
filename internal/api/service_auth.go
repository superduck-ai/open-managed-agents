package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	filestoreapi "github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
)

func (s *Server) authenticateService(r *http.Request) (auth.Principal, *httpapi.Error) {
	apiKey := auth.ExtractAPIKey(r)
	if apiKey == "" {
		return auth.Principal{}, httpapi.NewError(http.StatusUnauthorized, "authentication_error", "Missing API key")
	}
	principal, found, apiErr := s.authenticateWorkspaceAPIKey(r, apiKey)
	if apiErr != nil {
		return auth.Principal{}, apiErr
	}
	if !found {
		principal, apiErr = s.authenticateScopedServiceCredential(r, apiKey)
		if apiErr != nil {
			return auth.Principal{}, apiErr
		}
	}
	workspace, err := s.db.GetAdminWorkspace(r.Context(), principal.OrganizationUUID, principal.WorkspaceUUID)
	if errors.Is(err, db.ErrNotFound) || workspace.ArchivedAt != nil {
		return auth.Principal{}, httpapi.NewError(http.StatusForbidden, "permission_error", "Workspace not allowed")
	}
	if err != nil {
		return auth.Principal{}, httpapi.NewError(http.StatusInternalServerError, "api_error", "Authentication failed")
	}
	return bindAndValidateWorkspaceHeader(r, principal, workspace.ExternalID)
}

func bindAndValidateWorkspaceHeader(r *http.Request, principal auth.Principal, workspaceExternalID string) (auth.Principal, *httpapi.Error) {
	if principal.WorkspaceExternalID == "" {
		principal.WorkspaceExternalID = workspaceExternalID
	}
	if requestedWorkspace := strings.TrimSpace(r.Header.Get("Anthropic-Workspace-Id")); requestedWorkspace != "" && requestedWorkspace != principal.WorkspaceExternalID {
		return auth.Principal{}, serviceWorkspaceMismatch()
	}
	return principal, nil
}

type filestoreProtocolError struct {
	status  int
	code    string
	message string
}

func invalidFilestoreBearerToken() *filestoreProtocolError {
	return &filestoreProtocolError{
		status:  http.StatusUnauthorized,
		code:    "unauthenticated",
		message: "Invalid bearer token",
	}
}

func filestoreAuthenticationFailed() *filestoreProtocolError {
	return &filestoreProtocolError{
		status:  http.StatusInternalServerError,
		code:    "internal",
		message: "Authentication failed",
	}
}

// authenticateFilestore 是 Filestore 命名空间的唯一鉴权入口。
// 该资源只接受专用 Bearer JWT，既不复用 workspace API key，也不回退到 code-session 凭证。
// 所有失败都在这里确定 Filestore 线协议的 status、code 和 message；middleware 只负责写出。
func (s *Server) authenticateFilestore(r *http.Request) (filestoreapi.Principal, *filestoreProtocolError) {
	rawToken := auth.ExtractBearerToken(r)
	if rawToken == "" {
		return filestoreapi.Principal{}, invalidFilestoreBearerToken()
	}
	return s.authenticateFilestoreToken(r, rawToken)
}

func (s *Server) authenticateWorkspaceAPIKey(r *http.Request, apiKey string) (auth.Principal, bool, *httpapi.Error) {
	return s.authenticateWorkspaceAPIKeyContext(r.Context(), apiKey)
}

func (s *Server) authenticateWorkspaceAPIKeyContext(ctx context.Context, apiKey string) (auth.Principal, bool, *httpapi.Error) {
	if s.db == nil {
		return auth.Principal{}, false, httpapi.NewError(http.StatusInternalServerError, "api_error", "Authentication failed")
	}
	key, err := s.db.GetAPIKey(ctx, auth.HashAPIKey(apiKey))
	if errors.Is(err, db.ErrNotFound) {
		return auth.Principal{}, false, nil
	}
	if err != nil {
		s.logger.ErrorContext(ctx, "authenticate api key", "error", err)
		return auth.Principal{}, false, httpapi.NewError(http.StatusInternalServerError, "api_error", "Authentication failed")
	}
	if s.keyLastUsed != nil {
		s.keyLastUsed.TouchAPIKey(ctx, key.UUID.String(), time.Now().UTC())
	}
	return auth.Principal{
		CredentialType:      auth.CredentialTypeAPIKey,
		APIKeyUUID:          key.UUID.String(),
		APIKeyExternalID:    key.ExternalID,
		OrganizationUUID:    key.OrganizationUUID.String(),
		WorkspaceUUID:       key.WorkspaceUUID.String(),
		WorkspaceExternalID: key.WorkspaceExternalID,
		AccountUUID:         key.RuntimeUserUUID,
	}, true, nil
}

func (s *Server) authenticateScopedServiceCredential(r *http.Request, apiKey string) (auth.Principal, *httpapi.Error) {
	if strings.HasPrefix(apiKey, "oma_work.") {
		return s.authenticateWorkToken(r, apiKey)
	}
	if isEnvironmentCredentialPath(r.URL.Path) {
		principal, found, apiErr := s.authenticateEnvironmentCredential(r, apiKey)
		if found || apiErr != nil {
			return principal, apiErr
		}
	}
	if r.Method == http.MethodPost && (isMessagesPath(r.URL.Path) || r.URL.Path == "/v1/chat/completions" || r.URL.Path == "/v1/responses") {
		return s.authenticateCodeSessionMessagesCredential(r, apiKey)
	}
	return auth.Principal{}, httpapi.NewError(http.StatusUnauthorized, "authentication_error", "Invalid API key")
}

func (s *Server) authenticateEnvironmentCredential(r *http.Request, apiKey string) (auth.Principal, bool, *httpapi.Error) {
	// found 用来区分“不是 environment key”和“查询失败”，前者允许继续尝试其他受限凭证。
	envKey, err := s.db.GetEnvironmentKey(r.Context(), auth.HashAPIKey(apiKey))
	if err == nil {
		if s.keyLastUsed != nil {
			s.keyLastUsed.TouchEnvironmentKey(r.Context(), envKey.UUID, time.Now().UTC())
		}
		return auth.Principal{
			CredentialType:        auth.CredentialTypeEnvironmentKey,
			EnvironmentKeyUUID:    envKey.UUID,
			OrganizationUUID:      envKey.OrganizationUUID,
			WorkspaceUUID:         envKey.WorkspaceUUID,
			WorkspaceExternalID:   envKey.WorkspaceExternalID,
			EnvironmentUUID:       envKey.EnvironmentUUID,
			EnvironmentExternalID: envKey.EnvironmentExternalID,
		}, true, nil
	}
	if errors.Is(err, db.ErrNotFound) {
		return auth.Principal{}, false, nil
	}
	s.logger.ErrorContext(r.Context(), "authenticate environment key", "error", err)
	return auth.Principal{}, false, httpapi.NewError(http.StatusInternalServerError, "api_error", "Authentication failed")
}

func (s *Server) authenticateCodeSessionMessagesCredential(r *http.Request, apiKey string) (auth.Principal, *httpapi.Error) {
	// 数据库查询同时要求 session/code session 未终止，且 CCR worker lease 仍有效。
	// 下游 Messages handler 不读取 body，也能从 Principal 获得审计上下文。
	codeSession, err := s.db.GetCodeSessionByOAuthAccessTokenHash(r.Context(), auth.HashAPIKey(apiKey))
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return auth.Principal{}, httpapi.NewError(http.StatusUnauthorized, "authentication_error", "Invalid API key")
		}
		s.logger.ErrorContext(r.Context(), "authenticate code session OAuth-compatible credential", "error", err)
		return auth.Principal{}, httpapi.NewError(http.StatusInternalServerError, "api_error", "Authentication failed")
	}
	return principalFromCodeSessionCredential(codeSession, auth.CredentialTypeCodeSessionOAuth), nil
}

func (s *Server) authenticateFilestoreToken(r *http.Request, rawToken string) (filestoreapi.Principal, *filestoreProtocolError) {
	if s.filestoreCredentials == nil || s.db == nil {
		return filestoreapi.Principal{}, filestoreAuthenticationFailed()
	}
	claims, err := s.filestoreCredentials.Verify(rawToken)
	if err != nil {
		return filestoreapi.Principal{}, invalidFilestoreBearerToken()
	}
	scope, err := s.db.ResolveFilestoreTokenScope(
		r.Context(),
		claims.OrgUUID,
		claims.AccountUUID,
		claims.WorkspaceUUID,
		claims.WorkspaceTaggedID,
		claims.ResolvedWorkspaceTaggedID,
		claims.FilesystemID,
		claims.SandboxUUID,
	)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return filestoreapi.Principal{}, invalidFilestoreBearerToken()
		}
		s.logger.ErrorContext(r.Context(), "resolve filestore token scope", "error", err)
		return filestoreapi.Principal{}, filestoreAuthenticationFailed()
	}
	// 签名只证明签发时的快照未被篡改；组织 taints 与 CMEK 配置状态还须匹配数据库现值。
	// 因此策略变更后，旧 token 会在下一次请求时失效，不能继续携带过期的租户安全属性。
	// 这里校验的是 CMEK 配置状态；具体密钥选择和 S3 加密参数仍属于对象存储边界。
	if !filestoreapi.OrgTaintsEqual(scope.OrgTaints, claims.OrgTaints) ||
		scope.WorkspaceCMEKEnabled != claims.WorkspaceCMEKEnabled {
		return filestoreapi.Principal{}, invalidFilestoreBearerToken()
	}
	workspace, workspaceErr := s.db.GetAdminWorkspace(r.Context(), scope.OrganizationUUID, scope.WorkspaceUUID)
	if workspaceErr != nil || workspace.ArchivedAt != nil {
		return filestoreapi.Principal{}, invalidFilestoreBearerToken()
	}
	readonly := claims.Readonly != nil && *claims.Readonly
	return filestoreapi.Principal{
		Subject:              claims.Subject,
		OrganizationUUID:     scope.OrganizationUUID,
		WorkspaceUUID:        scope.WorkspaceUUID,
		WorkspaceExternalID:  scope.WorkspaceExternalID,
		AccountUUID:          scope.AccountUUID,
		AccountExternalID:    scope.AccountExternalID,
		FilesystemUUID:       scope.FilesystemUUID,
		FilesystemExternalID: scope.FilesystemExternalID,
		Readonly:             readonly,
		OrganizationTaints:   append([]string(nil), claims.OrgTaints...),
		WorkspaceCMEKEnabled: claims.WorkspaceCMEKEnabled,
	}, nil
}

func principalFromCodeSessionCredential(codeSession db.CodeSessionCredentialContext, credentialType string) auth.Principal {
	return auth.Principal{
		CredentialType:          credentialType,
		OrganizationUUID:        codeSession.OrganizationUUID,
		WorkspaceUUID:           codeSession.WorkspaceUUID,
		WorkspaceExternalID:     codeSession.WorkspaceExternalID,
		CodeSessionUUID:         codeSession.CodeSessionUUID,
		CodeSessionExternalID:   codeSession.CodeSessionExternalID,
		PublicSessionUUID:       codeSession.PublicSessionUUID,
		PublicSessionExternalID: codeSession.PublicSessionExternalID,
		AgentUUID:               codeSession.AgentUUID,
		AgentExternalID:         codeSession.AgentExternalID,
		AgentVersion:            codeSession.AgentVersion,
		ExecutionRuntime:        codeSession.ExecutionRuntime,
		WorkerEpoch:             codeSession.WorkerEpoch,
		HarnessThreadUUID:       codeSession.HarnessThreadUUID,
		HarnessTurnUUID:         codeSession.HarnessTurnUUID,
	}
}

func isMessagesPath(requestPath string) bool {
	// 只接受 canonical Messages 路径；尾部斜杠兼容由这里显式处理，不开放其他 /v1 子资源。
	return strings.TrimRight(strings.TrimSpace(requestPath), "/") == "/v1/messages"
}
