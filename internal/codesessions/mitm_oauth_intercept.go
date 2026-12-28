package codesessions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/vaults"
)

type mitmPendingAction int

const (
	mitmPendingNone mitmPendingAction = iota
	mitmPendingResolved
	mitmPendingQueued
	mitmPendingRejected
)

type mitmPendingOutcome struct {
	action  mitmPendingAction
	message string
}

type mitmQueueStatus int

const (
	mitmQueueFailed mitmQueueStatus = iota
	mitmQueuePending
	mitmQueueAuthorized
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
	providerName := h.mitmOAuthProviderName(ctx, reauthErr.ProviderKey)
	status, msg := h.queueMITMOAuthTurn(ctx, code, reauthErr.ProviderKey, providerName, reauthErr.SecretName, targetHost, "reauthorization_required", reauthErr.CredentialID, reauthErr.CredentialVersion)
	return msg, status == mitmQueuePending
}

func (h *Handler) handleMITMPendingOAuth(
	ctx context.Context,
	identity upstreamProxyIdentity,
	target string,
	targetHost string,
	request *http.Request,
) mitmPendingOutcome {
	if !vaults.RequestContainsPendingEnvOAuthPlaceholder(request) {
		return mitmPendingOutcome{action: mitmPendingNone}
	}
	if h.db == nil || h.envOAuthProviders == nil || h.mitmEgress == nil {
		return mitmPendingOutcome{action: mitmPendingRejected}
	}
	code, found, err := h.db.GetScopedCodeSession(ctx, identity.organizationUUID, identity.workspaceUUID, identity.codeSessionExternalID)
	if err != nil || !found || code.SessionExternalID == "" {
		return mitmPendingOutcome{action: mitmPendingRejected}
	}
	session, found, err := h.db.GetSessionCore(ctx, code.WorkspaceUUID, code.SessionExternalID)
	if err != nil || !found {
		return mitmPendingOutcome{action: mitmPendingRejected}
	}
	candidates, err := h.mitmPendingCandidates(ctx, code)
	if err != nil || len(candidates) == 0 {
		return mitmPendingOutcome{action: mitmPendingRejected}
	}
	_, port, err := net.SplitHostPort(target)
	if err != nil || port == "" {
		port = "443"
	}
	matches := vaults.MatchPendingEnvOAuthCandidates(request, session.UUID, targetHost, port, candidates)
	if len(matches) == 0 {
		return mitmPendingOutcome{action: mitmPendingRejected}
	}
	return h.resolveOrQueuePendingMatches(ctx, code, targetHost, port, request, matches)
}

func (h *Handler) mitmPendingCandidates(ctx context.Context, code db.CodeSession) ([]vaults.PendingEnvOAuthCandidate, error) {
	access, err := h.service.envOAuthAccess(ctx, code)
	if err != nil || !access.Restricted || len(access.Providers) == 0 {
		return nil, err
	}
	candidates := make([]vaults.PendingEnvOAuthCandidate, 0, len(access.Providers))
	for _, key := range access.Providers {
		provider, err := h.envOAuthProviders.ResolveEnvOAuthProvider(ctx, key)
		if err != nil {
			continue
		}
		if !provider.Enabled || !provider.Configured || provider.DefaultSecretName == "" {
			continue
		}
		candidates = append(candidates, vaults.PendingEnvOAuthCandidate{
			ProviderKey:    provider.ProviderKey,
			ProviderName:   provider.Name,
			SecretName:     provider.DefaultSecretName,
			NetworkingType: provider.NetworkingType,
			AllowedHosts:   provider.DefaultAllowedHosts,
		})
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
) mitmPendingOutcome {
	scope, err := h.db.GetCodeSessionCredentialScope(ctx, code.ExternalID, code.OrganizationUUID, code.WorkspaceUUID)
	if err != nil {
		return mitmPendingOutcome{action: mitmPendingRejected}
	}
	credentials, err := h.db.ListActiveVaultCredentialsForVaultIDs(ctx, code.WorkspaceUUID, scope.VaultIDs)
	if err != nil {
		return mitmPendingOutcome{action: mitmPendingRejected}
	}
	replacements := make([]vaults.HeaderPlaceholderReplacement, 0, len(matches))
	for _, match := range matches {
		token, outcome := h.resolveSinglePendingMatch(ctx, code, scope, credentials, targetHost, targetPort, match.Candidate)
		if outcome.action != mitmPendingResolved {
			return outcome
		}
		replacements = append(replacements, vaults.HeaderPlaceholderReplacement{
			Placeholder: match.Placeholder,
			SecretValue: token,
		})
	}
	vaults.ReplaceRequestHeaderPlaceholders(request, replacements)
	if vaults.RequestContainsPendingEnvOAuthPlaceholder(request) {
		return mitmPendingOutcome{action: mitmPendingRejected}
	}
	return mitmPendingOutcome{action: mitmPendingResolved}
}

func (h *Handler) resolveSinglePendingMatch(
	ctx context.Context,
	code db.CodeSession,
	scope db.CredentialScope,
	credentials []db.VaultCredential,
	targetHost string,
	targetPort string,
	candidate vaults.PendingEnvOAuthCandidate,
) (string, mitmPendingOutcome) {
	credential, blocked := findBoundEnvOAuthCredential(scope, credentials, candidate.ProviderKey, candidate.SecretName)
	if blocked {
		return "", mitmPendingOutcome{action: mitmPendingRejected}
	}
	if credential != nil {
		return h.resolveBoundPendingCredential(ctx, code, scope, credential, targetHost, targetPort, candidate, true)
	}
	status, msg := h.queueMITMOAuthTurn(ctx, code, candidate.ProviderKey, candidate.ProviderName, candidate.SecretName, mitmOAuthTargetHost(targetHost, targetPort), "missing", "", 0)
	if status == mitmQueuePending {
		return "", mitmPendingOutcome{action: mitmPendingQueued, message: msg}
	}
	if status == mitmQueueAuthorized {
		return h.retryAuthorizedPendingMatch(ctx, code, scope, targetHost, targetPort, candidate)
	}
	return "", mitmPendingOutcome{action: mitmPendingRejected}
}

func (h *Handler) retryAuthorizedPendingMatch(
	ctx context.Context,
	code db.CodeSession,
	scope db.CredentialScope,
	targetHost string,
	targetPort string,
	candidate vaults.PendingEnvOAuthCandidate,
) (string, mitmPendingOutcome) {
	if h.db == nil {
		return "", mitmPendingOutcome{action: mitmPendingRejected}
	}
	refreshed, err := h.db.ListActiveVaultCredentialsForVaultIDs(ctx, code.WorkspaceUUID, scope.VaultIDs)
	if err != nil {
		return "", mitmPendingOutcome{action: mitmPendingRejected}
	}
	credential, blocked := findBoundEnvOAuthCredential(scope, refreshed, candidate.ProviderKey, candidate.SecretName)
	if blocked || credential == nil {
		return "", mitmPendingOutcome{action: mitmPendingRejected}
	}
	return h.resolveBoundPendingCredential(ctx, code, scope, credential, targetHost, targetPort, candidate, false)
}

func (h *Handler) resolveBoundPendingCredential(
	ctx context.Context,
	code db.CodeSession,
	scope db.CredentialScope,
	credential *db.VaultCredential,
	targetHost string,
	targetPort string,
	candidate vaults.PendingEnvOAuthCandidate,
	allowQueue bool,
) (string, mitmPendingOutcome) {
	covers, err := vaults.EnvOAuthCredentialCoversHost(*credential, targetHost, targetPort)
	if err != nil || !covers {
		return "", mitmPendingOutcome{action: mitmPendingRejected}
	}
	token, err := h.mitmEgress.ResolveEnvOAuthToken(ctx, credential)
	if err == nil {
		covers, err = vaults.EnvOAuthCredentialCoversHost(*credential, targetHost, targetPort)
		if err != nil || !covers {
			return "", mitmPendingOutcome{action: mitmPendingRejected}
		}
		return token, mitmPendingOutcome{action: mitmPendingResolved}
	}
	if !allowQueue || !errors.Is(err, vaults.ErrEnvOAuthReauthorizationRequired) {
		return "", mitmPendingOutcome{action: mitmPendingRejected}
	}
	if scope.PinBindings && credential.VaultExternalID != scope.OAuthVaultID {
		return "", mitmPendingOutcome{action: mitmPendingRejected}
	}
	status, msg := h.queueMITMOAuthTurn(ctx, code, candidate.ProviderKey, candidate.ProviderName, candidate.SecretName, mitmOAuthTargetHost(targetHost, targetPort), "reauthorization_required", credential.ExternalID, credential.SecretVersion)
	if status == mitmQueuePending {
		return "", mitmPendingOutcome{action: mitmPendingQueued, message: msg}
	}
	return "", mitmPendingOutcome{action: mitmPendingRejected}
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

func (h *Handler) queueMITMOAuthTurn(
	ctx context.Context,
	code db.CodeSession,
	providerKey string,
	providerName string,
	secretName string,
	targetHost string,
	reason string,
	failedCredentialID string,
	failedCredentialVersion int64,
) (mitmQueueStatus, string) {
	if h.oauthCredentials == nil || h.prepareEnvOAuth == nil || !h.service.allowsToolOAuth(ctx, code) {
		return mitmQueueFailed, ""
	}
	input := OAuthRequest{
		Kind:                    "env_oauth",
		Provider:                providerKey,
		ProviderName:            providerName,
		SecretName:              secretName,
		TargetHost:              targetHost,
		ParentCallID:            "mitm-egress",
		Reason:                  reason,
		NextTurn:                true,
		FailedCredentialID:      failedCredentialID,
		FailedCredentialVersion: failedCredentialVersion,
	}
	raw, err := h.oauthCredentials(ctx, code, input, h.prepareEnvOAuth)
	if err != nil {
		h.logger.WarnContext(ctx, "upstream proxy MITM OAuth turn queue failed",
			"code_session_id", code.ExternalID,
			"provider", providerKey,
			"host", targetHost,
			"error", err,
		)
		return mitmQueueFailed, ""
	}
	var payload struct {
		AuthorizationPending bool `json:"authorization_pending"`
		Authorized           bool `json:"authorized"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return mitmQueueFailed, ""
	}
	if payload.AuthorizationPending {
		return mitmQueuePending, mitmOAuthPendingMessage(providerName)
	}
	if payload.Authorized {
		return mitmQueueAuthorized, ""
	}
	return mitmQueueFailed, ""
}

func (h *Handler) mitmOAuthProviderName(ctx context.Context, providerKey string) string {
	if h.envOAuthProviders == nil || providerKey == "" {
		return ""
	}
	provider, err := h.envOAuthProviders.ResolveEnvOAuthProvider(ctx, providerKey)
	if err != nil {
		return ""
	}
	return provider.Name
}

func mitmOAuthPendingMessage(providerName string) string {
	if providerName == "" {
		return "OAuth 授权已请求，本次请求已被拦截，未发送至目标服务。请结束本轮，不要重试。授权成功后 OMA 会自动发起下一轮。"
	}
	return fmt.Sprintf("%s授权已请求，本次请求已被拦截，未发送至目标服务。请结束本轮，不要重试。授权成功后 OMA 会自动发起下一轮。", providerName)
}
