package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/ids"
	vaultsapi "github.com/superduck-ai/open-managed-agents/internal/vaults"

	"github.com/go-chi/chi/v5"
)

const (
	platformMCPVaultAuthAlreadyExists             = "already_exists"
	platformMCPVaultAuthOAuthDiscoveryFailed      = "oauth_discovery_failed"
	platformMCPVaultAuthTokenExchangeFailed       = "token_exchange_failed"
	platformMCPVaultAuthVerificationRequestFailed = "verification_request_failed"

	platformMCPVaultAuthFlowTTL = 15 * time.Minute
)

var (
	platformMCPVaultAuthHTTPClient = &http.Client{Timeout: 15 * time.Second}
	platformMCPVaultAuthParamRE    = regexp.MustCompile(`(?i)(resource_metadata|scope)=("[^"]*"|[^,\s]+)`)
)

type platformMCPVaultAuthStartRequest struct {
	MCPServerURL string `json:"mcp_server_url"`
	VaultID      string `json:"vault_id"`
	WorkspaceID  string `json:"workspace_id"`
	RedirectURL  string `json:"redirect_url"`
	DisplayName  string `json:"display_name,omitempty"`
	Source       string `json:"source,omitempty"`
	ClientID     string `json:"client_id,omitempty"`
	ClientSecret string `json:"client_secret,omitempty"`
}

type platformMCPVaultAuthStartResponse struct {
	OAuthFlowID string `json:"oauth_flow_id"`
	RedirectURL string `json:"redirect_url"`
}

type platformMCPVaultAuthErrorResponse struct {
	ErrorCode   string `json:"error_code,omitempty"`
	OAuthFlowID string `json:"oauth_flow_id,omitempty"`
}

type platformMCPVaultAuthCallbackPayload struct {
	Type         string `json:"type"`
	CredentialID string `json:"credential_id,omitempty"`
	VaultID      string `json:"vault_id,omitempty"`
	ErrorCode    string `json:"error_code,omitempty"`
	FlowID       string `json:"flow_id,omitempty"`
}

type platformMCPOAuthDiscovery struct {
	Issuer                   string
	Resource                 string
	Scope                    string
	AuthorizationEndpoint    string
	TokenEndpoint            string
	RegistrationEndpoint     string
	TokenEndpointAuthMethods []string
	CodeChallengeMethods     []string
}

type platformMCPOAuthProtectedResourceMetadata struct {
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers"`
	ScopesSupported      []string `json:"scopes_supported"`
}

type platformMCPOAuthAuthorizationServerMetadata struct {
	Issuer                            string   `json:"issuer"`
	AuthorizationEndpoint             string   `json:"authorization_endpoint"`
	TokenEndpoint                     string   `json:"token_endpoint"`
	RegistrationEndpoint              string   `json:"registration_endpoint"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported"`
	CodeChallengeMethodsSupported     []string `json:"code_challenge_methods_supported"`
	ScopesSupported                   []string `json:"scopes_supported"`
}

type platformMCPOAuthClientRegistrationResponse struct {
	ClientID                string `json:"client_id"`
	ClientSecret            string `json:"client_secret"`
	TokenEndpointAuthMethod string `json:"token_endpoint_auth_method"`
}

func (s *Server) handlePlatformMCPVaultAuthStart(w http.ResponseWriter, r *http.Request) {
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		writePlatformMCPVaultAuthError(w, http.StatusUnauthorized, platformMCPVaultAuthVerificationRequestFailed, "")
		return
	}
	orgUUID := strings.TrimSpace(chi.URLParam(r, "orgUuid"))
	if orgUUID == "" || orgUUID != principal.OrganizationUUID {
		writePlatformMCPVaultAuthError(w, http.StatusNotFound, platformMCPVaultAuthVerificationRequestFailed, "")
		return
	}

	req, err := httpapi.DecodeObjectBodyAs[platformMCPVaultAuthStartRequest](w, r, 1<<20)
	if err != nil {
		writePlatformMCPVaultAuthError(w, http.StatusBadRequest, platformMCPVaultAuthVerificationRequestFailed, "")
		return
	}
	req.trim()
	if req.VaultID == "" || req.WorkspaceID == "" || req.RedirectURL == "" || req.MCPServerURL == "" {
		writePlatformMCPVaultAuthError(w, http.StatusBadRequest, platformMCPVaultAuthVerificationRequestFailed, "")
		return
	}

	mcpServerURL, err := normalizePlatformMCPVaultAuthURL(req.MCPServerURL)
	if err != nil {
		writePlatformMCPVaultAuthError(w, http.StatusBadRequest, platformMCPVaultAuthOAuthDiscoveryFailed, "")
		return
	}
	redirectURL, err := normalizePlatformMCPVaultAuthURL(req.RedirectURL)
	if err != nil {
		writePlatformMCPVaultAuthError(w, http.StatusBadRequest, platformMCPVaultAuthVerificationRequestFailed, "")
		return
	}

	workspaceID := req.WorkspaceID
	if workspaceID == "default" {
		workspaceID = principal.WorkspaceExternalID
	}
	workspace, err := s.db.GetAdminWorkspace(r.Context(), principal.OrganizationUUID, workspaceID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writePlatformMCPVaultAuthError(w, http.StatusNotFound, platformMCPVaultAuthVerificationRequestFailed, "")
			return
		}
		s.logger.ErrorContext(r.Context(), "load mcp vault auth workspace", "error", err)
		writePlatformMCPVaultAuthError(w, http.StatusInternalServerError, platformMCPVaultAuthVerificationRequestFailed, "")
		return
	}
	if workspace.ArchivedAt != nil {
		writePlatformMCPVaultAuthError(w, http.StatusNotFound, platformMCPVaultAuthVerificationRequestFailed, "")
		return
	}

	vault, err := s.db.GetVaultByExternalIDOrUUID(r.Context(), workspace.UUID, req.VaultID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writePlatformMCPVaultAuthError(w, http.StatusNotFound, platformMCPVaultAuthVerificationRequestFailed, "")
			return
		}
		s.logger.ErrorContext(r.Context(), "load mcp vault auth vault", "error", err)
		writePlatformMCPVaultAuthError(w, http.StatusInternalServerError, platformMCPVaultAuthVerificationRequestFailed, "")
		return
	}
	if vault.ArchivedAt != nil {
		writePlatformMCPVaultAuthError(w, http.StatusConflict, platformMCPVaultAuthVerificationRequestFailed, "")
		return
	}

	credentials, _, err := s.db.ListVaultCredentialsPage(r.Context(), db.ListVaultCredentialsPageParams{
		WorkspaceUUID:   workspace.UUID,
		VaultExternalID: vault.ExternalID,
		Limit:           50,
		IncludeArchived: false,
	})
	if err != nil {
		s.logger.ErrorContext(r.Context(), "list mcp vault auth credentials", "error", err)
		writePlatformMCPVaultAuthError(w, http.StatusInternalServerError, platformMCPVaultAuthVerificationRequestFailed, "")
		return
	}
	credentialTargetURL := config.OAuthCredentialTargetURL(s.cfg.Vault.OAuthServiceBindings, mcpServerURL)
	if platformMCPVaultCredentialExists(credentials, credentialTargetURL) {
		writePlatformMCPVaultAuthError(w, http.StatusConflict, platformMCPVaultAuthAlreadyExists, "")
		return
	}

	flowID := uuid.NewV4().String()
	nonce, continuation := newConsoleOAuthBinding(principal, flowID, principal.OrganizationUUID, workspace.UUID)
	result, code, err := s.createMCPVaultOAuth(r.Context(), principal, vault, *req, mcpServerURL, redirectURL, flowID, continuation)
	if err != nil {
		status := http.StatusBadRequest
		if code == platformMCPVaultAuthVerificationRequestFailed {
			status = http.StatusInternalServerError
		}
		writePlatformMCPVaultAuthError(w, status, code, result.OAuthFlowID)
		return
	}
	s.setConsoleOAuthNonceCookie(w, r, nonce)
	httpapi.WriteJSON(w, http.StatusOK, result)
}

func (s *Server) handlePlatformMCPVaultAuthCallback(w http.ResponseWriter, r *http.Request) {
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	if state == "" {
		writePlatformMCPVaultAuthCallback(w, platformMCPVaultAuthCallbackPayload{
			Type:      "vault_oauth_complete",
			ErrorCode: platformMCPVaultAuthVerificationRequestFailed,
		})
		return
	}

	flow, err := s.db.GetMCPOAuthFlow(r.Context(), state)
	if err != nil {
		if !errors.Is(err, db.ErrNotFound) {
			s.logger.ErrorContext(r.Context(), "load mcp oauth callback flow", "error", err)
		}
		writePlatformMCPVaultAuthCallback(w, platformMCPVaultAuthCallbackPayload{
			Type:      "vault_oauth_complete",
			FlowID:    state,
			ErrorCode: platformMCPVaultAuthVerificationRequestFailed,
		})
		return
	}
	if status, ok := s.authorizeVaultOAuthCallback(r, flow.ExternalID, flow.OrganizationUUID, flow.WorkspaceUUID, flow.Continuation); !ok {
		writePlatformMCPVaultAuthCallbackStatus(w, status, platformMCPVaultAuthCallbackPayload{Type: "vault_oauth_complete", ErrorCode: platformMCPVaultAuthVerificationRequestFailed})
		return
	}
	if flow.Status == "completed" {
		s.completeChannelMCPOAuth(w, r, flow, flow.CredentialExternalID)
		return
	}
	if flow.Status == "failed" {
		errorCode := flow.ErrorCode
		if errorCode == "" {
			errorCode = platformMCPVaultAuthVerificationRequestFailed
		}
		writePlatformMCPVaultAuthCallback(w, platformMCPVaultAuthCallbackPayload{
			Type:      "vault_oauth_complete",
			FlowID:    flow.ExternalID,
			VaultID:   flow.VaultExternalID,
			ErrorCode: errorCode,
		})
		return
	}
	now := time.Now().UTC()
	if now.After(flow.ExpiresAt) {
		s.failPlatformMCPVaultAuthFlow(r.Context(), flow.ExternalID, platformMCPVaultAuthVerificationRequestFailed, now)
		writePlatformMCPVaultAuthCallback(w, platformMCPVaultAuthCallbackPayload{
			Type:      "vault_oauth_complete",
			FlowID:    flow.ExternalID,
			VaultID:   flow.VaultExternalID,
			ErrorCode: platformMCPVaultAuthVerificationRequestFailed,
		})
		return
	}

	if providerError := strings.TrimSpace(r.URL.Query().Get("error")); providerError != "" {
		s.logger.ErrorContext(r.Context(), "mcp oauth callback provider error for flow", "flow_external_id", flow.ExternalID, "error", providerError)
		s.failPlatformMCPVaultAuthFlow(r.Context(), flow.ExternalID, platformMCPVaultAuthTokenExchangeFailed, now)
		writePlatformMCPVaultAuthCallback(w, platformMCPVaultAuthCallbackPayload{
			Type:      "vault_oauth_complete",
			FlowID:    flow.ExternalID,
			VaultID:   flow.VaultExternalID,
			ErrorCode: platformMCPVaultAuthTokenExchangeFailed,
		})
		return
	}
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if code == "" {
		s.failPlatformMCPVaultAuthFlow(r.Context(), flow.ExternalID, platformMCPVaultAuthTokenExchangeFailed, now)
		writePlatformMCPVaultAuthCallback(w, platformMCPVaultAuthCallbackPayload{
			Type:      "vault_oauth_complete",
			FlowID:    flow.ExternalID,
			VaultID:   flow.VaultExternalID,
			ErrorCode: platformMCPVaultAuthTokenExchangeFailed,
		})
		return
	}

	openedClientSecret, codeVerifier, err := vaultsapi.OpenMCPOAuthFlowSecrets(r.Context(), s.vaultSecrets, flow)
	if err != nil {
		s.logger.ErrorContext(r.Context(), "open mcp oauth flow secrets", "flow_external_id", flow.ExternalID, "error", err)
		s.failPlatformMCPVaultAuthFlow(r.Context(), flow.ExternalID, platformMCPVaultAuthVerificationRequestFailed, now)
		writePlatformMCPVaultAuthCallback(w, platformMCPVaultAuthCallbackPayload{
			Type:      "vault_oauth_complete",
			FlowID:    flow.ExternalID,
			VaultID:   flow.VaultExternalID,
			ErrorCode: platformMCPVaultAuthVerificationRequestFailed,
		})
		return
	}
	clientSecret, err := vaultsapi.ResolveMCPOAuthTokenClientSecret(
		flow.ClientCredentialSource,
		flow.MCPServerURL,
		openedClientSecret,
		s.cfg.Vault.PlatformOAuthClients,
	)
	if err != nil {
		s.logger.ErrorContext(r.Context(), "resolve mcp oauth token client secret", "flow_external_id", flow.ExternalID, "error", err)
		s.failPlatformMCPVaultAuthFlow(r.Context(), flow.ExternalID, platformMCPVaultAuthTokenExchangeFailed, now)
		writePlatformMCPVaultAuthCallback(w, platformMCPVaultAuthCallbackPayload{
			Type:      "vault_oauth_complete",
			FlowID:    flow.ExternalID,
			VaultID:   flow.VaultExternalID,
			ErrorCode: platformMCPVaultAuthTokenExchangeFailed,
		})
		return
	}

	claimed, err := s.db.ClaimMCPOAuthFlow(r.Context(), flow.ExternalID, now)
	if err != nil || !claimed {
		writePlatformMCPVaultAuthCallback(w, platformMCPVaultAuthCallbackPayload{Type: "vault_oauth_complete", ErrorCode: platformMCPVaultAuthVerificationRequestFailed})
		return
	}

	token, err := exchangePlatformMCPOAuthCode(r.Context(), platformMCPVaultAuthHTTPClient, flow, code, clientSecret, codeVerifier)
	if err != nil {
		s.logger.ErrorContext(r.Context(), "exchange mcp oauth code for flow", "flow_external_id", flow.ExternalID, "error", err)
		s.failPlatformMCPVaultAuthFlow(r.Context(), flow.ExternalID, platformMCPVaultAuthTokenExchangeFailed, now)
		writePlatformMCPVaultAuthCallback(w, platformMCPVaultAuthCallbackPayload{
			Type:      "vault_oauth_complete",
			FlowID:    flow.ExternalID,
			VaultID:   flow.VaultExternalID,
			ErrorCode: platformMCPVaultAuthTokenExchangeFailed,
		})
		return
	}

	credentialTargetURL := config.OAuthCredentialTargetURL(s.cfg.Vault.OAuthServiceBindings, flow.MCPServerURL)
	publicAuth, secretPayload, err := buildPlatformMCPVaultOAuthCredentialPayloads(flow, credentialTargetURL, token, now, clientSecret)
	if err != nil {
		s.logger.ErrorContext(r.Context(), "build mcp oauth credential payload for flow", "flow_external_id", flow.ExternalID, "error", err)
		s.failPlatformMCPVaultAuthFlow(r.Context(), flow.ExternalID, platformMCPVaultAuthVerificationRequestFailed, now)
		writePlatformMCPVaultAuthCallback(w, platformMCPVaultAuthCallbackPayload{
			Type:      "vault_oauth_complete",
			FlowID:    flow.ExternalID,
			VaultID:   flow.VaultExternalID,
			ErrorCode: platformMCPVaultAuthVerificationRequestFailed,
		})
		return
	}

	credentialID, err := ids.New("vcrd_")
	if err != nil {
		s.logger.ErrorContext(r.Context(), "generate mcp oauth credential id", "error", err)
		s.failPlatformMCPVaultAuthFlow(r.Context(), flow.ExternalID, platformMCPVaultAuthVerificationRequestFailed, now)
		writePlatformMCPVaultAuthCallback(w, platformMCPVaultAuthCallbackPayload{
			Type:      "vault_oauth_complete",
			FlowID:    flow.ExternalID,
			VaultID:   flow.VaultExternalID,
			ErrorCode: platformMCPVaultAuthVerificationRequestFailed,
		})
		return
	}
	metadata, err := platformMCPVaultOAuthCredentialMetadata(flow)
	if err != nil {
		s.logger.ErrorContext(r.Context(), "build mcp oauth credential metadata for flow", "flow_external_id", flow.ExternalID, "error", err)
		metadata = json.RawMessage(`{}`)
	}
	credential := db.VaultCredential{
		UUID:                uuid.NewV4().String(),
		ExternalID:          credentialID,
		OrganizationUUID:    flow.OrganizationUUID,
		WorkspaceUUID:       flow.WorkspaceUUID,
		VaultUUID:           flow.VaultUUID,
		VaultExternalID:     flow.VaultExternalID,
		CreatedByAPIKeyUUID: "",
		DisplayName:         flow.DisplayName,
		Metadata:            metadata,
		AuthType:            "mcp_oauth",
		CredentialKey:       credentialTargetURL,
		Auth:                publicAuth,
		SecretPayload:       secretPayload,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	created, err := s.savePlatformMCPOAuthCredential(r.Context(), credential)
	if err != nil {
		errorCode := platformMCPVaultAuthVerificationRequestFailed
		if errors.Is(err, db.ErrDuplicate) {
			errorCode = platformMCPVaultAuthAlreadyExists
		} else if !errors.Is(err, db.ErrNotFound) && !errors.Is(err, db.ErrLimitExceeded) {
			s.logger.ErrorContext(r.Context(), "create mcp oauth vault credential for flow", "flow_external_id", flow.ExternalID, "error", err)
		}
		s.failPlatformMCPVaultAuthFlow(r.Context(), flow.ExternalID, errorCode, now)
		writePlatformMCPVaultAuthCallback(w, platformMCPVaultAuthCallbackPayload{
			Type:      "vault_oauth_complete",
			FlowID:    flow.ExternalID,
			VaultID:   flow.VaultExternalID,
			ErrorCode: errorCode,
		})
		return
	}
	if err := s.db.CompleteMCPOAuthFlow(r.Context(), flow.ExternalID, created.ExternalID, now); err != nil {
		s.logger.ErrorContext(r.Context(), "complete mcp oauth flow after credential", "flow_external_id", flow.ExternalID, "credential_id", created.ExternalID, "error", err)
		writePlatformMCPVaultAuthCallback(w, platformMCPVaultAuthCallbackPayload{Type: "vault_oauth_complete", ErrorCode: platformMCPVaultAuthVerificationRequestFailed})
		return
	}
	s.completeChannelMCPOAuth(w, r, flow, created.ExternalID)
}

// Reauthorization fills an active credential whose consumed refresh token was
// invalidated. Keep its identity and host coverage; CAS cannot overwrite a
// concurrent successful authorization. No new OAuth flow or API shape is needed.
func (s *Server) savePlatformMCPOAuthCredential(ctx context.Context, next db.VaultCredential) (db.VaultCredential, error) {
	defer clear(next.SecretPayload)
	credentials, _, err := s.db.ListVaultCredentialsPage(ctx, db.ListVaultCredentialsPageParams{
		WorkspaceUUID: next.WorkspaceUUID, VaultExternalID: next.VaultExternalID, Limit: 50,
	})
	if err != nil {
		return db.VaultCredential{}, err
	}
	replacing := false
	for _, current := range credentials {
		if current.CredentialKey != next.CredentialKey {
			continue
		}
		if current.AuthType != "mcp_oauth" || current.SecretEnvelope != nil {
			return db.VaultCredential{}, db.ErrDuplicate
		}
		next.UUID = current.UUID
		next.ExternalID = current.ExternalID
		next.CreatedAt = current.CreatedAt
		next.CreatedByAPIKeyUUID = current.CreatedByAPIKeyUUID
		next.SecretVersion = current.SecretVersion
		next.DisplayName = current.DisplayName
		metadata := make(map[string]json.RawMessage)
		for _, raw := range []json.RawMessage{current.Metadata, next.Metadata} {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil {
				return db.VaultCredential{}, fmt.Errorf("decode OAuth credential metadata: %w", err)
			}
			for key, value := range fields {
				metadata[key] = value
			}
		}
		next.Metadata, err = json.Marshal(metadata)
		if err != nil {
			return db.VaultCredential{}, err
		}
		replacing = true
		break
	}
	if err := vaultsapi.SealCredentialSecret(ctx, s.vaultSecrets, &next); err != nil {
		return db.VaultCredential{}, err
	}
	if replacing {
		return s.db.UpdateVaultCredential(ctx, next.WorkspaceUUID, next.VaultExternalID, next.ExternalID, next)
	}
	return s.db.CreateVaultCredential(ctx, next)
}

func (r *platformMCPVaultAuthStartRequest) trim() {
	r.MCPServerURL = strings.TrimSpace(r.MCPServerURL)
	r.VaultID = strings.TrimSpace(r.VaultID)
	r.WorkspaceID = strings.TrimSpace(r.WorkspaceID)
	r.RedirectURL = strings.TrimSpace(r.RedirectURL)
	r.DisplayName = strings.TrimSpace(r.DisplayName)
	r.Source = strings.TrimSpace(r.Source)
	r.ClientID = strings.TrimSpace(r.ClientID)
	r.ClientSecret = strings.TrimSpace(r.ClientSecret)
}

func normalizePlatformMCPVaultAuthURL(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", errors.New("invalid url")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", errors.New("url must use http or https")
	}
	return trimmed, nil
}

func platformMCPVaultCredentialExists(credentials []db.VaultCredential, mcpServerURL string) bool {
	for _, credential := range credentials {
		if credential.CredentialKey != mcpServerURL {
			continue
		}
		if (credential.AuthType == "mcp_oauth" && credential.SecretEnvelope != nil) || credential.AuthType == "static_bearer" {
			return true
		}
	}
	return false
}

func (s *Server) discoverPlatformMCPOAuth(ctx context.Context, client *http.Client, mcpServerURL string) (platformMCPOAuthDiscovery, error) {
	challengeParams, _ := fetchPlatformMCPWWWAuthenticateParams(ctx, client, mcpServerURL)
	if metadataURL := strings.TrimSpace(challengeParams["resource_metadata"]); metadataURL != "" {
		if discovery, err := discoverPlatformMCPOAuthFromProtectedResource(ctx, client, metadataURL, mcpServerURL, challengeParams["scope"]); err == nil {
			return discovery, nil
		} else {
			s.logger.ErrorContext(ctx, "fetch mcp oauth protected resource metadata", "metadata_host", platformMCPLogHost(metadataURL), "error", err)
		}
	}

	var lastErr error
	for _, metadataURL := range platformMCPProtectedResourceMetadataURLs(mcpServerURL) {
		discovery, err := discoverPlatformMCPOAuthFromProtectedResource(ctx, client, metadataURL, mcpServerURL, challengeParams["scope"])
		if err == nil {
			return discovery, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("no protected resource metadata URLs")
	}
	return platformMCPOAuthDiscovery{}, lastErr
}

func platformMCPLogHost(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	return parsed.Host
}

func fetchPlatformMCPWWWAuthenticateParams(ctx context.Context, client *http.Client, mcpServerURL string) (map[string]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mcpServerURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	return parsePlatformMCPWWWAuthenticate(resp.Header.Values("WWW-Authenticate")), nil
}

func parsePlatformMCPWWWAuthenticate(values []string) map[string]string {
	params := map[string]string{}
	for _, value := range values {
		for _, match := range platformMCPVaultAuthParamRE.FindAllStringSubmatch(value, -1) {
			if len(match) < 3 {
				continue
			}
			key := strings.ToLower(match[1])
			rawValue := strings.TrimSpace(match[2])
			if strings.HasPrefix(rawValue, `"`) && strings.HasSuffix(rawValue, `"`) {
				if unquoted, err := strconv.Unquote(rawValue); err == nil {
					rawValue = unquoted
				} else {
					rawValue = strings.Trim(rawValue, `"`)
				}
			}
			if rawValue != "" {
				params[key] = rawValue
			}
		}
	}
	return params
}

func discoverPlatformMCPOAuthFromProtectedResource(ctx context.Context, client *http.Client, metadataURL, mcpServerURL, challengeScope string) (platformMCPOAuthDiscovery, error) {
	var prm platformMCPOAuthProtectedResourceMetadata
	if err := getPlatformMCPJSON(ctx, client, metadataURL, &prm); err != nil {
		return platformMCPOAuthDiscovery{}, err
	}
	if len(prm.AuthorizationServers) == 0 {
		return platformMCPOAuthDiscovery{}, errors.New("protected resource metadata has no authorization servers")
	}
	resource := strings.TrimSpace(prm.Resource)
	if resource == "" {
		resource = mcpServerURL
	}

	var lastErr error
	for _, issuer := range prm.AuthorizationServers {
		metadata, err := fetchPlatformMCPAuthorizationServerMetadata(ctx, client, issuer)
		if err != nil {
			lastErr = err
			continue
		}
		scope := strings.TrimSpace(challengeScope)
		if scope == "" && len(prm.ScopesSupported) == 1 {
			scope = prm.ScopesSupported[0]
		}
		return platformMCPOAuthDiscovery{
			Issuer:                   firstNonEmpty(metadata.Issuer, issuer),
			Resource:                 resource,
			Scope:                    scope,
			AuthorizationEndpoint:    metadata.AuthorizationEndpoint,
			TokenEndpoint:            metadata.TokenEndpoint,
			RegistrationEndpoint:     metadata.RegistrationEndpoint,
			TokenEndpointAuthMethods: metadata.TokenEndpointAuthMethodsSupported,
			CodeChallengeMethods:     metadata.CodeChallengeMethodsSupported,
		}, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no authorization server metadata")
	}
	return platformMCPOAuthDiscovery{}, lastErr
}

func fetchPlatformMCPAuthorizationServerMetadata(ctx context.Context, client *http.Client, issuer string) (platformMCPOAuthAuthorizationServerMetadata, error) {
	var lastErr error
	for _, metadataURL := range platformMCPAuthorizationServerMetadataURLs(issuer) {
		var metadata platformMCPOAuthAuthorizationServerMetadata
		if err := getPlatformMCPJSON(ctx, client, metadataURL, &metadata); err != nil {
			lastErr = err
			continue
		}
		if metadata.AuthorizationEndpoint == "" || metadata.TokenEndpoint == "" {
			lastErr = fmt.Errorf("authorization server metadata %s missing endpoints", metadataURL)
			continue
		}
		return metadata, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no authorization server metadata URLs")
	}
	return platformMCPOAuthAuthorizationServerMetadata{}, lastErr
}

func getPlatformMCPJSON(ctx context.Context, client *http.Client, targetURL string, out any) error {
	if _, err := normalizePlatformMCPVaultAuthURL(targetURL); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("GET %s status %d", targetURL, resp.StatusCode)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return err
	}
	return nil
}

func platformMCPProtectedResourceMetadataURLs(mcpServerURL string) []string {
	parsed, err := url.Parse(mcpServerURL)
	if err != nil {
		return nil
	}
	var urls []string
	cleanPath := strings.TrimRight(parsed.Path, "/")
	if cleanPath != "" {
		endpoint := url.URL{Scheme: parsed.Scheme, Host: parsed.Host, Path: "/.well-known/oauth-protected-resource" + cleanPath}
		urls = append(urls, endpoint.String())
	}
	root := url.URL{Scheme: parsed.Scheme, Host: parsed.Host, Path: "/.well-known/oauth-protected-resource"}
	urls = append(urls, root.String())
	return dedupeStrings(urls)
}

func platformMCPAuthorizationServerMetadataURLs(issuer string) []string {
	parsed, err := url.Parse(strings.TrimSpace(issuer))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil
	}
	basePath := strings.TrimRight(parsed.Path, "/")
	var urls []string
	if strings.Contains(basePath, "/.well-known/") {
		urls = append(urls, parsed.String())
	}
	oauth := *parsed
	oauth.Path = "/.well-known/oauth-authorization-server" + basePath
	oauth.RawQuery = ""
	oauth.Fragment = ""
	urls = append(urls, oauth.String())
	oidc := *parsed
	oidc.Path = "/.well-known/openid-configuration" + basePath
	oidc.RawQuery = ""
	oidc.Fragment = ""
	urls = append(urls, oidc.String())
	if basePath != "" {
		oauthSuffix := *parsed
		oauthSuffix.Path = basePath + "/.well-known/oauth-authorization-server"
		oauthSuffix.RawQuery = ""
		oauthSuffix.Fragment = ""
		urls = append(urls, oauthSuffix.String())
		oidcSuffix := *parsed
		oidcSuffix.Path = basePath + "/.well-known/openid-configuration"
		oidcSuffix.RawQuery = ""
		oidcSuffix.Fragment = ""
		urls = append(urls, oidcSuffix.String())
	}
	return dedupeStrings(urls)
}

func resolvePlatformMCPOAuthClient(ctx context.Context, client *http.Client, discovery platformMCPOAuthDiscovery, redirectURL, displayName, clientID, clientSecret string) (string, string, string, error) {
	if clientID != "" {
		tokenAuthMethod, err := choosePlatformMCPTokenEndpointAuthMethod(discovery.TokenEndpointAuthMethods, clientSecret != "")
		if err != nil {
			return "", "", "", err
		}
		return clientID, clientSecret, tokenAuthMethod, nil
	}
	if discovery.RegistrationEndpoint == "" {
		return "", "", "", errors.New("authorization server has no dynamic registration endpoint")
	}
	return registerPlatformMCPOAuthClient(ctx, client, discovery, redirectURL, displayName)
}

// resolveMCPVaultOAuthClientCredentials applies BYO-over-Platform priority:
// non-empty BYO client_id wins (sealed); otherwise an exact Platform OAuth
// Client registry hit supplies credentials (platform); otherwise both stay
// empty for DCR (sealed after registration).
func resolveMCPVaultOAuthClientCredentials(byoClientID, byoClientSecret string, clients []config.PlatformOAuthClientConfig, mcpServerURL string) (clientID, clientSecret, credentialSource string) {
	if strings.TrimSpace(byoClientID) != "" {
		return strings.TrimSpace(byoClientID), strings.TrimSpace(byoClientSecret), vaultsapi.MCPOAuthClientCredentialSealed
	}
	if entry, ok := config.FindPlatformOAuthClient(clients, mcpServerURL); ok {
		return strings.TrimSpace(entry.ClientID), strings.TrimSpace(entry.ClientSecret), vaultsapi.MCPOAuthClientCredentialPlatform
	}
	return "", "", vaultsapi.MCPOAuthClientCredentialSealed
}

func registerPlatformMCPOAuthClient(ctx context.Context, client *http.Client, discovery platformMCPOAuthDiscovery, redirectURL, displayName string) (string, string, string, error) {
	clientName := strings.TrimSpace(displayName)
	if clientName == "" {
		clientName = "Claude API Server"
	}
	requestedAuthMethod, err := choosePlatformMCPRegistrationTokenEndpointAuthMethod(discovery.TokenEndpointAuthMethods)
	if err != nil {
		return "", "", "", err
	}
	payload := map[string]any{
		"client_name":                clientName,
		"redirect_uris":              []string{redirectURL},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": requestedAuthMethod,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", "", "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, discovery.RegistrationEndpoint, bytes.NewReader(body))
	if err != nil {
		return "", "", "", err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", "", "", err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", "", "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", "", fmt.Errorf("dynamic client registration status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	var registered platformMCPOAuthClientRegistrationResponse
	if err := json.Unmarshal(respBody, &registered); err != nil {
		return "", "", "", err
	}
	registered.ClientID = strings.TrimSpace(registered.ClientID)
	if registered.ClientID == "" {
		return "", "", "", errors.New("dynamic client registration returned no client_id")
	}
	tokenAuthMethod := strings.TrimSpace(registered.TokenEndpointAuthMethod)
	if tokenAuthMethod == "" {
		tokenAuthMethod = requestedAuthMethod
	}
	if (tokenAuthMethod == "client_secret_basic" || tokenAuthMethod == "client_secret_post") && registered.ClientSecret == "" {
		return "", "", "", errors.New("dynamic client registration returned no client_secret")
	}
	return registered.ClientID, registered.ClientSecret, tokenAuthMethod, nil
}

func choosePlatformMCPRegistrationTokenEndpointAuthMethod(methods []string) (string, error) {
	normalized := normalizeStringSet(methods)
	if len(normalized) == 0 || normalized["none"] {
		return "none", nil
	}
	if normalized["client_secret_basic"] {
		return "client_secret_basic", nil
	}
	if normalized["client_secret_post"] {
		return "client_secret_post", nil
	}
	return "", errors.New("unsupported dynamic registration token endpoint auth method")
}

func choosePlatformMCPTokenEndpointAuthMethod(methods []string, hasSecret bool) (string, error) {
	normalized := normalizeStringSet(methods)
	if !hasSecret {
		if len(normalized) == 0 || normalized["none"] {
			return "none", nil
		}
		return "", errors.New("authorization server requires client authentication")
	}
	if len(normalized) == 0 || normalized["client_secret_basic"] {
		return "client_secret_basic", nil
	}
	if normalized["client_secret_post"] {
		return "client_secret_post", nil
	}
	if normalized["none"] {
		return "none", nil
	}
	return "", errors.New("unsupported token endpoint auth method")
}

func newPlatformMCPOAuthPKCE(methods []string) (string, string, string, error) {
	var randomBytes [32]byte
	if _, err := rand.Read(randomBytes[:]); err != nil {
		return "", "", "", err
	}
	verifier := base64.RawURLEncoding.EncodeToString(randomBytes[:])
	methodSet := normalizeStringSet(methods)
	if len(methodSet) == 0 || methodSet["S256"] || methodSet["s256"] {
		sum := sha256.Sum256([]byte(verifier))
		return verifier, base64.RawURLEncoding.EncodeToString(sum[:]), "S256", nil
	}
	if methodSet["plain"] {
		return verifier, verifier, "plain", nil
	}
	return "", "", "", errors.New("authorization server does not support S256 or plain PKCE")
}

func buildPlatformMCPVaultAuthorizeURL(discovery platformMCPOAuthDiscovery, redirectURL, flowID, clientID, codeChallenge, codeChallengeMethod string) (string, error) {
	authorizeURL, err := url.Parse(discovery.AuthorizationEndpoint)
	if err != nil || authorizeURL.Scheme == "" || authorizeURL.Host == "" {
		return "", errors.New("invalid authorization endpoint")
	}
	values := authorizeURL.Query()
	values.Set("response_type", "code")
	values.Set("redirect_uri", redirectURL)
	values.Set("state", flowID)
	values.Set("client_id", clientID)
	values.Set("code_challenge", codeChallenge)
	values.Set("code_challenge_method", codeChallengeMethod)
	if discovery.Resource != "" {
		values.Set("resource", discovery.Resource)
	}
	if discovery.Scope != "" {
		values.Set("scope", discovery.Scope)
	}
	authorizeURL.RawQuery = values.Encode()
	return authorizeURL.String(), nil
}

func exchangePlatformMCPOAuthCode(
	ctx context.Context,
	client *http.Client,
	flow db.MCPOAuthFlow,
	code, clientSecret, codeVerifier string,
) (vaultsapi.OAuthTokenEndpointResult, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", flow.RedirectURL)
	form.Set("client_id", flow.ClientID)
	form.Set("code_verifier", codeVerifier)
	if flow.Resource != "" {
		form.Set("resource", flow.Resource)
	}
	return vaultsapi.ExchangeOAuthTokenEndpoint(ctx, client, vaultsapi.OAuthTokenEndpointExchange{
		TokenEndpoint:           flow.TokenEndpoint,
		ClientID:                flow.ClientID,
		ClientSecret:            clientSecret,
		TokenEndpointAuthMethod: flow.TokenEndpointAuthMethod,
		Form:                    form,
	})
}

func buildPlatformMCPVaultOAuthCredentialPayloads(
	flow db.MCPOAuthFlow,
	credentialTargetURL string,
	token vaultsapi.OAuthTokenEndpointResult,
	now time.Time,
	clientSecret string,
) (json.RawMessage, json.RawMessage, error) {
	return vaultsapi.BuildMCPOAuthStoredCredentialJSON(vaultsapi.MCPOAuthStoredCredentialInput{
		MCPServerURL:            credentialTargetURL,
		OAuthServiceURL:         flow.MCPServerURL,
		AccessToken:             token.AccessToken,
		RefreshToken:            token.RefreshToken,
		TokenEndpoint:           flow.TokenEndpoint,
		ClientID:                flow.ClientID,
		ClientSecret:            clientSecret,
		ClientCredentialSource:  flow.ClientCredentialSource,
		TokenEndpointAuthMethod: flow.TokenEndpointAuthMethod,
		Scope:                   firstNonEmpty(token.Scope, flow.Scope),
		Resource:                flow.Resource,
		ExpiresIn:               int64(token.ExpiresIn),
		Now:                     now,
	})
}

func platformMCPVaultOAuthCredentialMetadata(flow db.MCPOAuthFlow) (json.RawMessage, error) {
	metadata := map[string]string{
		"oauth_flow_id": flow.ExternalID,
	}
	if flow.Source != "" {
		metadata["source"] = flow.Source
	}
	raw, err := json.Marshal(metadata)
	if err != nil {
		return nil, err
	}
	return copyJSONRaw(raw), nil
}

func defaultPlatformMCPVaultCredentialName(mcpServerURL string) string {
	parsed, err := url.Parse(mcpServerURL)
	if err == nil && parsed.Host != "" {
		return parsed.Host
	}
	return "MCP OAuth"
}

func (s *Server) failPlatformMCPVaultAuthFlow(ctx context.Context, flowID, errorCode string, failedAt time.Time) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.db.FailMCPOAuthFlow(ctx, flowID, errorCode, failedAt); err != nil && !errors.Is(err, db.ErrNotFound) {
		s.logger.ErrorContext(ctx, "fail mcp oauth flow", "flow_id", flowID, "error", err)
	}
}

func writePlatformMCPVaultAuthError(w http.ResponseWriter, status int, errorCode, flowID string) {
	httpapi.WriteJSON(w, status, platformMCPVaultAuthErrorResponse{
		ErrorCode:   errorCode,
		OAuthFlowID: flowID,
	})
}

func writePlatformMCPVaultAuthCallback(w http.ResponseWriter, payload platformMCPVaultAuthCallbackPayload) {
	writePlatformMCPVaultAuthCallbackStatus(w, http.StatusOK, payload)
}

func writePlatformMCPVaultAuthCallbackStatus(w http.ResponseWriter, status int, payload platformMCPVaultAuthCallbackPayload) {
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		payloadJSON = []byte(`{"type":"vault_oauth_complete","error_code":"verification_request_failed"}`)
	}
	writeVaultOAuthCallbackStatus(w, status, "vault-oauth", payloadJSON, payload.ErrorCode != "")
}

func normalizeStringSet(values []string) map[string]bool {
	set := map[string]bool{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			set[value] = true
			set[strings.ToLower(value)] = true
		}
	}
	return set
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func dedupeStrings(values []string) []string {
	seen := map[string]bool{}
	var deduped []string
	for _, value := range values {
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		deduped = append(deduped, value)
	}
	return deduped
}

func copyJSONRaw(raw []byte) json.RawMessage {
	if raw == nil {
		return nil
	}
	copied := make([]byte, len(raw))
	copy(copied, raw)
	return copied
}

func (s *Server) createMCPVaultOAuth(ctx context.Context, principal auth.Principal, vault db.Vault, req platformMCPVaultAuthStartRequest, mcpServerURL, redirectURL, flowID string, continuation *db.OAuthContinuation) (platformMCPVaultAuthStartResponse, string, error) {
	if flowID == "" {
		flowID = uuid.NewV4().String()
	}
	discovery, err := s.discoverPlatformMCPOAuth(ctx, platformMCPVaultAuthHTTPClient, mcpServerURL)
	if err != nil {
		s.logger.ErrorContext(ctx, "discover mcp oauth", "mcp_server_host", platformMCPLogHost(mcpServerURL), "error", err)
		return platformMCPVaultAuthStartResponse{OAuthFlowID: flowID}, platformMCPVaultAuthOAuthDiscoveryFailed, err
	}

	clientID, clientSecret, credentialSource := resolveMCPVaultOAuthClientCredentials(
		req.ClientID,
		req.ClientSecret,
		s.cfg.Vault.PlatformOAuthClients,
		mcpServerURL,
	)
	clientID, clientSecret, tokenAuthMethod, err := resolvePlatformMCPOAuthClient(
		ctx,
		platformMCPVaultAuthHTTPClient,
		discovery,
		redirectURL,
		req.DisplayName,
		clientID,
		clientSecret,
	)
	if err != nil {
		s.logger.ErrorContext(ctx, "resolve mcp oauth client", "mcp_server_host", platformMCPLogHost(mcpServerURL), "error", err)
		return platformMCPVaultAuthStartResponse{OAuthFlowID: flowID}, platformMCPVaultAuthOAuthDiscoveryFailed, err
	}

	codeVerifier, codeChallenge, codeChallengeMethod, err := newPlatformMCPOAuthPKCE(discovery.CodeChallengeMethods)
	if err != nil {
		s.logger.ErrorContext(ctx, "create mcp oauth pkce", "mcp_server_host", platformMCPLogHost(mcpServerURL), "error", err)
		return platformMCPVaultAuthStartResponse{OAuthFlowID: flowID}, platformMCPVaultAuthOAuthDiscoveryFailed, err
	}
	authorizeURL, err := buildPlatformMCPVaultAuthorizeURL(discovery, redirectURL, flowID, clientID, codeChallenge, codeChallengeMethod)
	if err != nil {
		return platformMCPVaultAuthStartResponse{OAuthFlowID: flowID}, platformMCPVaultAuthOAuthDiscoveryFailed, err
	}

	now := time.Now().UTC()
	displayName := req.DisplayName
	if displayName == "" {
		displayName = defaultPlatformMCPVaultCredentialName(mcpServerURL)
	}
	flow := db.MCPOAuthFlow{
		Continuation:              continuation,
		UUID:                      uuid.NewV4().String(),
		ExternalID:                flowID,
		OrganizationUUID:          principal.OrganizationUUID,
		WorkspaceUUID:             vault.WorkspaceUUID,
		VaultUUID:                 vault.UUID,
		VaultExternalID:           vault.ExternalID,
		UserUUID:                  principal.UserUUID,
		UserExternalID:            principal.UserExternalID,
		PlatformSessionExternalID: principal.PlatformSessionExternalID,
		MCPServerURL:              mcpServerURL,
		RedirectURL:               redirectURL,
		DisplayName:               displayName,
		Source:                    req.Source,
		AuthorizationEndpoint:     discovery.AuthorizationEndpoint,
		TokenEndpoint:             discovery.TokenEndpoint,
		RegistrationEndpoint:      discovery.RegistrationEndpoint,
		Issuer:                    discovery.Issuer,
		Resource:                  discovery.Resource,
		Scope:                     discovery.Scope,
		ClientID:                  clientID,
		ClientCredentialSource:    credentialSource,
		TokenEndpointAuthMethod:   tokenAuthMethod,
		CodeChallengeMethod:       codeChallengeMethod,
		Status:                    "pending",
		CreatedAt:                 now,
		UpdatedAt:                 now,
		ExpiresAt:                 now.Add(platformMCPVaultAuthFlowTTL),
	}
	envelope, err := vaultsapi.SealMCPOAuthFlowSecrets(
		ctx,
		s.vaultSecrets,
		flow,
		clientSecret,
		codeVerifier,
	)
	if err != nil {
		s.logger.ErrorContext(ctx, "seal mcp oauth flow secrets", "error", err)
		return platformMCPVaultAuthStartResponse{OAuthFlowID: flowID}, platformMCPVaultAuthVerificationRequestFailed, err
	}
	flow.SecretEnvelope = &envelope
	if _, err := s.db.CreateMCPOAuthFlow(ctx, flow); err != nil {
		s.logger.ErrorContext(ctx, "create mcp oauth flow", "error", err)
		return platformMCPVaultAuthStartResponse{OAuthFlowID: flowID}, platformMCPVaultAuthVerificationRequestFailed, err
	}

	return platformMCPVaultAuthStartResponse{OAuthFlowID: flowID, RedirectURL: authorizeURL}, "", nil
}
