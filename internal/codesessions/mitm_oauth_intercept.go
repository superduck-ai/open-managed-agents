package codesessions

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/vaults"
)

func (h *Handler) handleMITMReauthRequired(
	ctx context.Context,
	identity upstreamProxyIdentity,
	targetHost string,
	reauthErr *vaults.EnvOAuthAuthorizationRequiredError,
) (string, bool) {
	if reauthErr == nil || h.oauthCredentials == nil || h.prepareEnvOAuth == nil || h.db == nil {
		return "", false
	}
	code, found, err := h.db.GetScopedCodeSession(ctx, identity.organizationUUID, identity.workspaceUUID, identity.codeSessionExternalID)
	if err != nil || !found || !h.service.allowsToolOAuth(ctx, code) {
		return "", false
	}
	scope, err := h.db.GetCodeSessionCredentialScope(ctx, code.ExternalID, code.OrganizationUUID, code.WorkspaceUUID)
	if err != nil {
		return "", false
	}
	if scope.PinBindings && reauthErr.VaultID != "" && reauthErr.VaultID != scope.OAuthVaultID {
		return "", false
	}
	access, err := h.service.envOAuthAccess(ctx, code)
	if err != nil || !access.allows(reauthErr.ProviderKey) {
		return "", false
	}
	providerName := ""
	if h.envOAuthProviders != nil && reauthErr.ProviderKey != "" {
		if provider, err := h.envOAuthProviders.ResolveEnvOAuthProvider(ctx, reauthErr.ProviderKey); err == nil {
			providerName = provider.Name
		}
	}
	msg, _ := h.queueMITMOAuthTurn(ctx, code, OAuthRequest{
		Provider:                reauthErr.ProviderKey,
		ProviderName:            providerName,
		SecretName:              reauthErr.SecretName,
		TargetHost:              targetHost,
		Reason:                  "reauthorization_required",
		FailedCredentialID:      reauthErr.CredentialID,
		FailedCredentialVersion: reauthErr.CredentialVersion,
	})
	return msg, msg != ""
}

func (h *Handler) handleMITMPendingOAuth(
	ctx context.Context,
	identity upstreamProxyIdentity,
	target string,
	targetHost string,
	request *http.Request,
) (string, bool) {
	if !vaults.RequestContainsPendingEnvOAuthPlaceholder(request) {
		return "", false
	}
	if h.db == nil || h.envOAuthProviders == nil || h.mitmEgress == nil {
		return "", true
	}
	code, found, err := h.db.GetScopedCodeSession(ctx, identity.organizationUUID, identity.workspaceUUID, identity.codeSessionExternalID)
	if err != nil || !found || code.SessionExternalID == "" {
		return "", true
	}
	session, found, err := h.db.GetSessionCore(ctx, code.WorkspaceUUID, code.SessionExternalID)
	if err != nil || !found {
		return "", true
	}
	candidates, err := h.mitmPendingCandidates(ctx, code)
	if err != nil || len(candidates) == 0 {
		return "", true
	}
	_, port, err := net.SplitHostPort(target)
	if err != nil || port == "" {
		port = "443"
	}
	matches := vaults.MatchPendingEnvOAuthCandidates(request, session.UUID, targetHost, port, candidates)
	if len(matches) == 0 {
		return "", true
	}
	return h.resolveOrQueuePendingMatches(ctx, code, targetHost, port, request, matches)
}

func (h *Handler) mitmPendingCandidates(ctx context.Context, code db.CodeSession) ([]vaults.EnvOAuthProviderSnapshot, error) {
	access, err := h.service.envOAuthAccess(ctx, code)
	if err != nil || !access.Restricted || len(access.Providers) == 0 {
		return nil, err
	}
	candidates := make([]vaults.EnvOAuthProviderSnapshot, 0, len(access.Providers))
	for _, key := range access.Providers {
		provider, err := h.envOAuthProviders.ResolveEnvOAuthProvider(ctx, key)
		if err != nil || !provider.Enabled || !provider.Configured || provider.DefaultSecretName == "" {
			continue
		}
		candidates = append(candidates, provider)
	}
	return candidates, nil
}

func (h *Handler) resolveOrQueuePendingMatches(
	ctx context.Context,
	code db.CodeSession,
	targetHost string,
	targetPort string,
	request *http.Request,
	matches []vaults.MatchedPendingEnvOAuth,
) (string, bool) {
	scope, err := h.db.GetCodeSessionCredentialScope(ctx, code.ExternalID, code.OrganizationUUID, code.WorkspaceUUID)
	if err != nil {
		return "", true
	}
	credentials, err := h.db.ListActiveVaultCredentialsForVaultIDs(ctx, code.WorkspaceUUID, scope.VaultIDs)
	if err != nil {
		return "", true
	}
	pairs := make([]string, 0, len(matches)*2)
	for _, match := range matches {
		token, queuedMsg, rejected := h.resolveSinglePendingMatch(ctx, code, scope, credentials, targetHost, targetPort, match.Provider)
		if queuedMsg != "" || rejected {
			return queuedMsg, rejected
		}
		pairs = append(pairs, match.Placeholder, token)
	}
	vaults.ReplaceRequestHeaderPlaceholders(request, pairs)
	if vaults.RequestContainsPendingEnvOAuthPlaceholder(request) {
		return "", true
	}
	return "", false
}

func (h *Handler) resolveSinglePendingMatch(
	ctx context.Context,
	code db.CodeSession,
	scope db.CredentialScope,
	credentials []db.VaultCredential,
	targetHost string,
	targetPort string,
	provider vaults.EnvOAuthProviderSnapshot,
) (string, string, bool) {
	credential, blocked := findBoundEnvOAuthCredential(scope, credentials, provider.ProviderKey, provider.DefaultSecretName)
	if blocked {
		return "", "", true
	}
	if credential != nil {
		return h.resolveBoundPendingCredential(ctx, code, scope, credential, targetHost, targetPort, provider, true)
	}
	queuedMsg, authorized := h.queueMITMOAuthTurn(ctx, code, OAuthRequest{
		Provider:     provider.ProviderKey,
		ProviderName: provider.Name,
		SecretName:   provider.DefaultSecretName,
		TargetHost:   mitmOAuthTargetHost(targetHost, targetPort),
		Reason:       "missing",
	})
	if queuedMsg != "" {
		return "", queuedMsg, false
	}
	if !authorized || h.db == nil {
		return "", "", true
	}
	refreshed, err := h.db.ListActiveVaultCredentialsForVaultIDs(ctx, code.WorkspaceUUID, scope.VaultIDs)
	if err != nil {
		return "", "", true
	}
	credential, blocked = findBoundEnvOAuthCredential(scope, refreshed, provider.ProviderKey, provider.DefaultSecretName)
	if blocked || credential == nil {
		return "", "", true
	}
	return h.resolveBoundPendingCredential(ctx, code, scope, credential, targetHost, targetPort, provider, false)
}

func (h *Handler) resolveBoundPendingCredential(
	ctx context.Context,
	code db.CodeSession,
	scope db.CredentialScope,
	credential *db.VaultCredential,
	targetHost string,
	targetPort string,
	provider vaults.EnvOAuthProviderSnapshot,
	allowQueue bool,
) (string, string, bool) {
	covers, err := vaults.EnvOAuthCredentialCoversHost(*credential, targetHost, targetPort)
	if err != nil || !covers {
		return "", "", true
	}
	token, err := h.mitmEgress.ResolveEnvOAuthToken(ctx, credential)
	if err == nil {
		covers, err = vaults.EnvOAuthCredentialCoversHost(*credential, targetHost, targetPort)
		if err != nil || !covers {
			return "", "", true
		}
		return token, "", false
	}
	if !allowQueue || !errors.Is(err, vaults.ErrEnvOAuthReauthorizationRequired) {
		return "", "", true
	}
	if scope.PinBindings && credential.VaultExternalID != scope.OAuthVaultID {
		return "", "", true
	}
	queuedMsg, _ := h.queueMITMOAuthTurn(ctx, code, OAuthRequest{
		Provider:                provider.ProviderKey,
		ProviderName:            provider.Name,
		SecretName:              provider.DefaultSecretName,
		TargetHost:              mitmOAuthTargetHost(targetHost, targetPort),
		Reason:                  "reauthorization_required",
		FailedCredentialID:      credential.ExternalID,
		FailedCredentialVersion: credential.SecretVersion,
	})
	if queuedMsg != "" {
		return "", queuedMsg, false
	}
	return "", "", true
}

func mitmOAuthTargetHost(targetHost, targetPort string) string {
	if targetPort == "" || targetPort == "443" {
		return targetHost
	}
	return net.JoinHostPort(targetHost, targetPort)
}

func findBoundEnvOAuthCredential(scope db.CredentialScope, credentials []db.VaultCredential, providerKey, secretName string) (*db.VaultCredential, bool) {
	for _, credential := range vaults.SelectCredentialBindings(scope, credentials) {
		if credential.CredentialKey != secretName {
			continue
		}
		if credential.AuthType == "environment_variable" {
			return nil, scope.PinBindings
		}
		if credential.AuthType != "env_oauth" {
			continue
		}
		provider, err := vaults.EnvOAuthCredentialProvider(credential.Auth)
		if err != nil {
			return nil, true
		}
		if provider != providerKey {
			if scope.PinBindings {
				return nil, true
			}
			continue
		}
		return new(credential), false
	}
	return nil, false
}

func (h *Handler) queueMITMOAuthTurn(ctx context.Context, code db.CodeSession, input OAuthRequest) (string, bool) {
	if h.oauthCredentials == nil || h.prepareEnvOAuth == nil || !h.service.allowsToolOAuth(ctx, code) {
		return "", false
	}
	input.Kind = "env_oauth"
	input.ParentCallID = "mitm-egress"
	input.NextTurn = true
	raw, err := h.oauthCredentials(ctx, code, input, h.prepareEnvOAuth)
	if err != nil {
		h.logger.WarnContext(ctx, "upstream proxy MITM OAuth turn queue failed",
			"code_session_id", code.ExternalID,
			"provider", input.Provider,
			"host", input.TargetHost,
			"error", err,
		)
		return "", false
	}
	var payload struct {
		AuthorizationPending bool `json:"authorization_pending"`
		Authorized           bool `json:"authorized"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return "", false
	}
	if payload.AuthorizationPending {
		return fmt.Sprintf("%s授权已请求，本次请求已被拦截，未发送至目标服务。请结束本轮，不要重试。授权成功后 OMA 会自动发起下一轮。", cmp.Or(input.ProviderName, "OAuth ")), false
	}
	return "", payload.Authorized
}
