package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/channels"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/platformsession"
	"github.com/superduck-ai/open-managed-agents/internal/vaults"
)

const (
	consoleOAuthNonceCookiePrefix = "oma_oauth_nonce_"
	consoleOAuthCookiePath        = "/oauth/vault"
	consoleOAuthCookieMaxAge      = 900
)

func (s *Server) startChannelMCPOAuth(ctx context.Context, target channels.OAuthTarget) (string, error) {
	ctx, err := s.channelContext(ctx, target.Scope.APIKey)
	if err != nil {
		return "", err
	}
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		return "", fmt.Errorf("渠道运行身份不可用")
	}
	result, _, err := s.createMCPVaultOAuth(ctx, principal, target.Vault, platformMCPVaultAuthStartRequest{
		MCPServerURL: target.Request.MCPServerURL, DisplayName: target.Request.MCPServerName, Source: "channel",
	}, target.Request.MCPServerURL, s.cfg.Auth.ConsoleURL+"/oauth/vault/success", "", target.Continuation)
	return result.RedirectURL, err
}

func channelOAuthBrowserHash(value string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(value)))
}

func consoleOAuthNonceCookieName(flowID string) string {
	sum := sha256.Sum256([]byte(flowID))
	return fmt.Sprintf("%s%x", consoleOAuthNonceCookiePrefix, sum[:8])
}

func consoleOAuthNonceHash(flowID, nonce string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(flowID+"\x00"+nonce)))
}

func newConsoleOAuthBinding(principal auth.Principal, flowID, organizationUUID, workspaceUUID string) (string, *db.OAuthContinuation) {
	nonce := rand.Text() + rand.Text()
	accountUUID := firstNonEmpty(principal.AccountUUID, principal.UserUUID)
	return nonce, &db.OAuthContinuation{
		Console: &db.OAuthConsoleBinding{
			AccountUUID:      accountUUID,
			UserUUID:         principal.UserUUID,
			UserExternalID:   principal.UserExternalID,
			OrganizationUUID: organizationUUID,
			WorkspaceUUID:    workspaceUUID,
			BrowserHash:      consoleOAuthNonceHash(flowID, nonce),
		},
	}
}

func (s *Server) oauthCookieSecure(r *http.Request) bool {
	return r.TLS != nil || s.cfg.Env == config.EnvironmentProd || strings.HasPrefix(s.cfg.Auth.ConsoleURL, "https://")
}

func (s *Server) writeConsoleOAuthNonceCookie(w http.ResponseWriter, r *http.Request, flowID, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     consoleOAuthNonceCookieName(flowID),
		Value:    value,
		Path:     consoleOAuthCookiePath,
		Secure:   s.oauthCookieSecure(r),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   maxAge,
	})
}

func (s *Server) setConsoleOAuthNonceCookie(w http.ResponseWriter, r *http.Request, flowID, nonce string) {
	s.writeConsoleOAuthNonceCookie(w, r, flowID, nonce, consoleOAuthCookieMaxAge)
}

func (s *Server) clearConsoleOAuthNonceCookie(w http.ResponseWriter, r *http.Request, flowID string) {
	s.writeConsoleOAuthNonceCookie(w, r, flowID, "", -1)
}

func validChannelOAuthBrowser(r *http.Request, continuation *db.OAuthContinuation) bool {
	if !continuation.IsChannel() || continuation.BrowserHash == "" {
		return false
	}
	cookie, err := r.Cookie("oma_channel_oauth")
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(channelOAuthBrowserHash(cookie.Value)), []byte(continuation.BrowserHash)) == 1
}

func (s *Server) authorizeVaultOAuthCallback(
	r *http.Request,
	flowID, organizationUUID, workspaceUUID string,
	continuation *db.OAuthContinuation,
) (int, bool) {
	if continuation.IsChannel() {
		if !validChannelOAuthBrowser(r, continuation) {
			return http.StatusForbidden, false
		}
		return http.StatusOK, true
	}
	return s.authorizeConsoleOAuthCallback(r, flowID, organizationUUID, workspaceUUID, continuation.ConsoleBinding())
}

func (s *Server) authorizeConsoleOAuthCallback(
	r *http.Request,
	flowID, organizationUUID, workspaceUUID string,
	binding *db.OAuthConsoleBinding,
) (int, bool) {
	session, authErr := s.loadPlatformSession(r)
	if authErr != nil {
		return authErr.Status, false
	}
	if !validConsoleOAuthBinding(r, flowID, organizationUUID, workspaceUUID, binding) {
		return http.StatusForbidden, false
	}
	principal, scopeErr := s.resolveConsoleOAuthCallbackPrincipal(r, session, organizationUUID, workspaceUUID, binding)
	if scopeErr != nil {
		if scopeErr.Status >= http.StatusInternalServerError {
			return scopeErr.Status, false
		}
		return http.StatusForbidden, false
	}
	if !consoleOAuthPrincipalMatches(principal, organizationUUID, workspaceUUID, binding) {
		return http.StatusForbidden, false
	}
	return http.StatusOK, true
}

func validConsoleOAuthBinding(r *http.Request, flowID, organizationUUID, workspaceUUID string, binding *db.OAuthConsoleBinding) bool {
	if binding == nil || binding.BrowserHash == "" {
		return false
	}
	if binding.OrganizationUUID != organizationUUID || binding.WorkspaceUUID != workspaceUUID {
		return false
	}
	cookie, err := r.Cookie(consoleOAuthNonceCookieName(flowID))
	if err != nil || cookie.Value == "" {
		return false
	}
	expected := consoleOAuthNonceHash(flowID, cookie.Value)
	return subtle.ConstantTimeCompare([]byte(expected), []byte(binding.BrowserHash)) == 1
}

func (s *Server) resolveConsoleOAuthCallbackPrincipal(
	r *http.Request,
	session platformsession.Session,
	organizationUUID, workspaceUUID string,
	binding *db.OAuthConsoleBinding,
) (auth.Principal, *httpapi.Error) {
	if s.db == nil {
		return auth.Principal{}, platformIdentityUnavailable()
	}
	checkPlatformAdmin := binding.UserUUID == "" && session.VerifiedLogin() && s.platformAuth != nil && s.platformAuth.VerifiedLoginEnabled()
	resolved, err := s.db.ResolvePlatformRequestAuth(r.Context(), db.PlatformRequestAuthParams{
		OrganizationUUID:   organizationUUID,
		AccountUUID:        session.UserUUID,
		CheckPlatformAdmin: checkPlatformAdmin,
		Email:              session.VerifiedEmail,
		WorkspaceRef:       workspaceUUID,
	})
	if err != nil {
		s.logger.ErrorContext(r.Context(), "resolve console oauth callback auth", "error", err)
		return auth.Principal{}, platformIdentityUnavailable()
	}
	return s.principalFromPlatformRequestAuth(r, session, resolved)
}

func consoleOAuthPrincipalMatches(
	principal auth.Principal,
	organizationUUID, workspaceUUID string,
	binding *db.OAuthConsoleBinding,
) bool {
	if principal.OrganizationUUID != organizationUUID || principal.WorkspaceUUID != workspaceUUID || !principal.WorkspaceAccess.UseResources() {
		return false
	}
	callerAccount := firstNonEmpty(principal.AccountUUID, principal.UserUUID)
	if binding.AccountUUID != "" {
		if callerAccount == "" || subtle.ConstantTimeCompare([]byte(binding.AccountUUID), []byte(callerAccount)) != 1 {
			return false
		}
	} else if binding.UserExternalID != "" {
		if principal.UserExternalID == "" || subtle.ConstantTimeCompare([]byte(binding.UserExternalID), []byte(principal.UserExternalID)) != 1 {
			return false
		}
	} else {
		return false
	}
	if binding.UserUUID != "" && principal.UserUUID != binding.UserUUID {
		return false
	}
	if binding.UserExternalID != "" && principal.UserExternalID != "" && principal.UserExternalID != binding.UserExternalID {
		return false
	}
	return true
}

func (s *Server) handleChannelOAuthStart(w http.ResponseWriter, r *http.Request) {
	browser := rand.Text() + rand.Text()
	if cookie, err := r.Cookie("oma_channel_oauth"); err == nil && len(cookie.Value) >= 32 {
		browser = cookie.Value
	}
	var link string
	var err error
	if id := chi.URLParam(r, "input_id"); id != "" {
		link, err = s.channelService.BeginPairingOAuth(r.Context(), chi.URLParam(r, "channel_id"), id, r.URL.Query().Get("provider"), channelOAuthBrowserHash(browser))
	} else {
		link, err = s.channelService.BeginOAuth(r.Context(), chi.URLParam(r, "channel_id"), chi.URLParam(r, "session_id"), chi.URLParam(r, "request_id"), channelOAuthBrowserHash(browser))
	}
	if err != nil {
		http.Error(w, "授权请求不可用，请回到原对话重新发起。", http.StatusConflict)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.SetCookie(w, &http.Cookie{Name: "oma_channel_oauth", Value: browser, Path: "/oauth", Secure: r.TLS != nil || s.cfg.Env != "dev", HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 900})
	http.Redirect(w, r, link, http.StatusSeeOther)
}

func (s *Server) resolveEnvOAuthFlowProvider(ctx context.Context, flow db.EnvOAuthFlow) (vaults.EnvOAuthProviderSnapshot, error) {
	if flow.Continuation != nil && flow.Continuation.Identity {
		return s.channelService.OAuthIdentityProvider(ctx, flow)
	}
	return s.envOAuthProviders.ResolveEnvOAuthProvider(ctx, flow.ProviderKey)
}

func (s *Server) completeChannelOAuthIdentity(w http.ResponseWriter, r *http.Request, flow db.EnvOAuthFlow, token string) {
	link, err := s.channelService.CompleteOAuthIdentity(r.Context(), flow, token)
	if err == nil {
		err = s.db.CompleteEnvOAuthIdentity(r.Context(), flow.ExternalID, time.Now().UTC())
	}
	if err != nil {
		s.failEnvOAuthFlow(r.Context(), flow.ExternalID, envOAuthErrorInvalidRequest, time.Now().UTC())
		writeEnvOAuthCallback(w, envOAuthCallbackPayload{Type: "vault_oauth_complete", Status: "error", ErrorCode: envOAuthErrorInvalidRequest})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, link, http.StatusSeeOther)
}

func (s *Server) resumeChannelOAuth(ctx context.Context, workspaceUUID string, continuation *db.OAuthContinuation, credentialID string) error {
	if !continuation.IsChannel() {
		return nil
	}
	if continuation.InputUUID != "" {
		return s.channelService.CompletePairingOAuth(ctx, workspaceUUID, continuation, credentialID)
	}
	target, result, err := s.channelService.OAuthCompletion(ctx, workspaceUUID, continuation, credentialID)
	if err != nil {
		return err
	}
	ctx, err = s.channelContext(ctx, target.Scope.APIKey)
	if err != nil {
		return err
	}
	return s.sessions.ResolveOAuthResult(ctx, target.Scope.Session.ExternalID, target.Event.ExternalID, result)
}

func (s *Server) completeChannelEnvOAuth(w http.ResponseWriter, r *http.Request, flow db.EnvOAuthFlow, credentialID string) {
	if !flow.Continuation.IsChannel() {
		s.clearConsoleOAuthNonceCookie(w, r, flow.ExternalID)
	}
	payload := envOAuthCallbackPayload{
		Type: "vault_oauth_complete", Status: "ok", FlowID: flow.ExternalID,
		VaultID: flow.VaultExternalID, CredentialID: credentialID,
	}
	if err := s.resumeChannelOAuth(r.Context(), flow.WorkspaceUUID, flow.Continuation, credentialID); err != nil {
		s.logger.WarnContext(r.Context(), "resume channel oauth", "flow_uuid", flow.UUID, "error", err)
		payload.Status, payload.ErrorCode = "error", envOAuthErrorInvalidRequest
	}
	writeEnvOAuthCallback(w, payload)
}

func (s *Server) completeChannelMCPOAuth(w http.ResponseWriter, r *http.Request, flow db.MCPOAuthFlow, credentialID string) {
	if !flow.Continuation.IsChannel() {
		s.clearConsoleOAuthNonceCookie(w, r, flow.ExternalID)
	}
	payload := platformMCPVaultAuthCallbackPayload{
		Type: "vault_oauth_complete", FlowID: flow.ExternalID,
		VaultID: flow.VaultExternalID, CredentialID: credentialID,
	}
	if err := s.resumeChannelOAuth(r.Context(), flow.WorkspaceUUID, flow.Continuation, credentialID); err != nil {
		s.logger.WarnContext(r.Context(), "resume channel mcp oauth", "flow_uuid", flow.UUID, "error", err)
		payload.ErrorCode = platformMCPVaultAuthVerificationRequestFailed
	}
	writePlatformMCPVaultAuthCallback(w, payload)
}
