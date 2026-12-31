package codesessions

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/networkpolicy"
	"github.com/superduck-ai/open-managed-agents/internal/vaults"
)

type OAuthCredentialWaiter func(context.Context, db.CodeSession, OAuthRequest, func(context.Context, db.VaultCredential) error) (json.RawMessage, error)

func (h *Handler) WithOAuthCredentials(wait OAuthCredentialWaiter) *Handler {
	h.oauthCredentials = wait
	return h
}

func (h *Handler) handleSandboxOAuth(w http.ResponseWriter, r *http.Request) {
	claims, _, ok := h.authorizeRuntimeSession(w, r)
	if !ok {
		return
	}
	if claims.Role != "sandbox" || h.oauthCredentials == nil || h.prepareEnvOAuth == nil {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusForbidden, "permission_error", "OAuth requires a sandbox tool call"))
		return
	}
	input, err := httpapi.DecodeObjectBodyAs[OAuthRequest](w, r, 4096)
	if err == nil {
		err = input.Validate()
	}
	if err != nil {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", "Invalid OAuth request"))
		return
	}
	parent, err := h.db.GetSandboxToolCall(r.Context(), db.SandboxToolCallScope{
		OrganizationUUID: claims.OrganizationUUID, WorkspaceUUID: claims.WorkspaceUUID,
		CodeSessionID: claims.SessionID, SandboxUUID: claims.SandboxUUID, ThreadID: "root", CallID: input.ParentCallID,
	})
	if err != nil || parent.SandboxUUID == nil || *parent.SandboxUUID != claims.SandboxUUID || parent.State != "running" || parent.CancelRequestedAt != nil || parent.ToolName != "bash" || parent.UUID != r.Header.Get("X-OMA-Tool-Call") || input.InvocationID == "" {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusForbidden, "permission_error", "OAuth request requires its running Bash call"))
		return
	}
	code, found, err := h.db.GetScopedCodeSession(r.Context(), claims.OrganizationUUID, claims.WorkspaceUUID, claims.SessionID)
	if err != nil || !found {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusNotFound, "not_found_error", "Session unavailable"))
		return
	}
	access, err := h.service.envOAuthAccess(r.Context(), code)
	if err != nil {
		h.errorAdapter.Write(w, r, toolCallOperationError(err))
		return
	}
	selectedCredential, err := h.sandboxOAuthCredential(r.Context(), claims, *input, access)
	if err != nil {
		h.errorAdapter.Write(w, r, toolCallOperationError(err))
		return
	}
	var provider vaults.EnvOAuthProviderSnapshot
	if selectedCredential != nil && selectedCredential.AuthType == "environment_variable" {
		if input.Provider != "" {
			httpapi.WriteError(w, r, httpapi.NewError(http.StatusConflict, "invalid_request_error", "OAuth provider does not match the selected credential"))
			return
		}
	} else {
		provider, err = h.resolveSandboxOAuthProvider(r.Context(), *input, selectedCredential, access)
		if err != nil {
			httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", err.Error()))
			return
		}
		input.Provider = provider.ProviderKey
		input.ProviderName = provider.Name
	}
	input.NextTurn = r.Header.Get("X-OMA-OAuth-Mode") == "next-turn"
	result, err := h.requestSandboxCredential(r.Context(), claims, code, *input, parent)
	if err != nil {
		if errors.Is(err, errInteractiveToolOAuthUnavailable) {
			httpapi.WriteError(w, r, toolOAuthAuthenticationFailed())
			return
		}
		message := "OAuth 未完成，当前操作未继续"
		if errors.Is(err, errChannelOAuthDenied) {
			message = errChannelOAuthDenied.Error()
		}
		if errors.Is(err, vaults.ErrCredentialAuthorizationManaged) {
			message = vaults.ErrCredentialAuthorizationManaged.Error()
		}
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusConflict, "invalid_request_error", message))
		return
	}
	httpapi.WriteJSON(w, http.StatusOK, result)
}

func (h *Handler) requestSandboxCredential(ctx context.Context, claims SessionCredentialClaims, code db.CodeSession, input OAuthRequest, parent db.SandboxToolCall) (json.RawMessage, error) {
	if input.NextTurn {
		return h.oauthCredentials(ctx, code, input, h.prepareEnvOAuth)
	}
	report := db.SandboxToolCallReport{Scope: db.SandboxToolCallScope{
		OrganizationUUID: claims.OrganizationUUID, WorkspaceUUID: claims.WorkspaceUUID,
		CodeSessionID: claims.SessionID, SandboxUUID: claims.SandboxUUID,
	}, CallUUID: parent.UUID, Attempt: parent.Attempt, Event: "oauth_wait"}
	if _, err := h.db.ReportSandboxToolCall(ctx, report); err != nil {
		return nil, toolCallOperationError(err)
	}
	result, err := h.oauthCredentials(ctx, code, input, h.prepareEnvOAuth)
	resumeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	report.Event = "oauth_resume"
	if _, resumeErr := h.db.ReportSandboxToolCall(resumeCtx, report); err == nil && resumeErr != nil {
		return nil, toolCallOperationError(resumeErr)
	}
	return result, err
}

func (h *Handler) sandboxOAuthCredential(ctx context.Context, claims SessionCredentialClaims, input OAuthRequest, access EnvOAuthAccess) (*db.VaultCredential, error) {
	if input.Provider != "" && input.Provider != vaults.EnvOAuthProviderInline && !access.ReuseExisting {
		return nil, nil
	}
	scope, err := h.db.GetCodeSessionCredentialScope(ctx, claims.SessionID, claims.OrganizationUUID, claims.WorkspaceUUID)
	if err != nil {
		return nil, err
	}
	credentials, err := h.db.ListActiveVaultCredentialsForVaultIDs(ctx, claims.WorkspaceUUID, scope.VaultIDs)
	if err != nil {
		return nil, err
	}
	for _, credential := range vaults.SelectCredentialBindings(scope, credentials) {
		if credential.CredentialKey == input.SecretName && (credential.AuthType == "environment_variable" || credential.AuthType == "env_oauth") {
			return new(credential), nil
		}
	}
	return nil, nil
}

func (h *Handler) resolveSandboxOAuthProvider(ctx context.Context, input OAuthRequest, credential *db.VaultCredential, access EnvOAuthAccess) (vaults.EnvOAuthProviderSnapshot, error) {
	reuse := access.ReuseExisting && credential != nil && input.Reason == "missing"
	if !reuse && (access.Restricted && len(access.Providers) == 0 || input.Provider != "" && !access.allows(input.Provider)) {
		return vaults.EnvOAuthProviderSnapshot{}, errChannelOAuthDenied
	}
	var candidates []vaults.EnvOAuthProviderSnapshot
	if credential != nil {
		provider, err := h.resolveEnvOAuthCredential(ctx, *credential)
		if err != nil {
			return vaults.EnvOAuthProviderSnapshot{}, err
		}
		if input.Provider != "" && input.Provider != provider.ProviderKey {
			return vaults.EnvOAuthProviderSnapshot{}, fmt.Errorf("当前变量已绑定其他 OAuth 连接")
		}
		candidates = []vaults.EnvOAuthProviderSnapshot{provider}
	} else if input.Provider != "" {
		provider, err := h.envOAuthProviders.ResolveEnvOAuthProvider(ctx, input.Provider)
		if err != nil {
			return vaults.EnvOAuthProviderSnapshot{}, fmt.Errorf("OAuth 客户端不可用")
		}
		candidates = []vaults.EnvOAuthProviderSnapshot{provider}
	} else {
		var err error
		candidates, err = h.envOAuthProviders.ListProviders(ctx)
		if err != nil {
			return vaults.EnvOAuthProviderSnapshot{}, fmt.Errorf("OAuth 客户端目录不可用")
		}
	}
	var selected *vaults.EnvOAuthProviderSnapshot
	for _, provider := range candidates {
		if !reuse && !access.allows(provider.ProviderKey) {
			continue
		}
		if !provider.Enabled || !provider.Configured || provider.DefaultSecretName != input.SecretName {
			continue
		}
		if input.TargetHost != "" && provider.NetworkingType != "unrestricted" {
			allowed, err := networkpolicy.AllowsHost(provider.DefaultAllowedHosts, input.TargetHost, "443")
			if err != nil || !allowed {
				continue
			}
		}
		if selected != nil {
			return vaults.EnvOAuthProviderSnapshot{}, fmt.Errorf("存在多个匹配的 OAuth 客户端，请明确指定连接")
		}
		selected = new(provider)
	}
	if selected == nil {
		if access.Restricted {
			return vaults.EnvOAuthProviderSnapshot{}, errChannelOAuthDenied
		}
		return vaults.EnvOAuthProviderSnapshot{}, fmt.Errorf("没有匹配当前变量和目标服务的可用 OAuth 客户端")
	}
	return *selected, nil
}

func (s *Service) RequestSandboxOAuth(ctx context.Context, code db.CodeSession, input OAuthRequest) (string, error) {
	if err := input.Validate(); err != nil {
		return "", err
	}
	if input.Kind == "env_oauth" {
		access, err := s.envOAuthAccess(ctx, code)
		if err != nil {
			return "", err
		}
		if !access.allows(input.Provider) {
			return "", errChannelOAuthDenied
		}
	}
	if !s.allowsToolOAuth(ctx, code) {
		return "", errInteractiveToolOAuthUnavailable
	}
	data, err := jsonv2.Marshal(input)
	if err != nil {
		return "", err
	}
	var fields map[string]any
	if err := jsonv2.Unmarshal(data, &fields); err != nil {
		return "", err
	}

	requestID := fmt.Sprintf("sandbox-oauth:%x", sha256.Sum256([]byte(code.ExternalID+"\x00"+input.ParentCallID+"\x00"+input.Provider+"\x00"+input.InvocationID)))
	payload := workerControlRequestPayload{RequestID: requestID, Request: workerPermissionRequest{
		Subtype: "request_oauth", ToolName: "RequestOAuth", ToolUseID: input.toolUseID(), Input: fields,
	}}
	if err := s.handleOAuthRequest(ctx, code.ExternalID, code.CurrentWorkerEpoch, &payload, EventMetadata{RequestID: &requestID}); err != nil {
		return "", err
	}
	request := toolPermissionRequestFromWorkerEvent(&payload, EventMetadata{RequestID: &requestID})
	request, _, err = toolCallPublicPayload(code.ExternalID, request, toolIdentity{Kind: "oauth"}, resolvedToolPermissionAllow, code.CreatedAt)
	return request.PublicEventID, err
}

func sandboxOAuthRequest(request toolPermissionRequest) bool {
	return request.ToolName == "RequestOAuth" && strings.HasPrefix(request.RequestID, "sandbox-oauth:")
}

func (input OAuthRequest) toolUseID() string {
	invocation := sha256.Sum256([]byte(input.InvocationID))
	return fmt.Sprintf("%s:oauth:%s:%x", input.ParentCallID, input.Provider, invocation[:8])
}
