package vaults

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/networkpolicy"
)

type credentialAuthState struct {
	AuthType      string
	Key           string
	PublicAuth    json.RawMessage
	SecretPayload json.RawMessage
}

type mcpOAuthCredentialCreateInput struct {
	MCPServerURL string                      `json:"mcp_server_url"`
	AccessToken  string                      `json:"access_token"`
	ExpiresAt    *string                     `json:"expires_at"`
	Refresh      *mcpOAuthRefreshCreateInput `json:"refresh"`
}

type mcpOAuthRefreshCreateInput struct {
	TokenEndpoint     string                  `json:"token_endpoint"`
	ClientID          string                  `json:"client_id"`
	TokenEndpointAuth *tokenEndpointAuthInput `json:"token_endpoint_auth"`
	Scope             *string                 `json:"scope"`
	Resource          *string                 `json:"resource"`
	RefreshToken      string                  `json:"refresh_token"`
}

type tokenEndpointAuthInput struct {
	Type         string `json:"type"`
	ClientSecret string `json:"client_secret"`
}

type staticBearerCredentialCreateInput struct {
	MCPServerURL string `json:"mcp_server_url"`
	Token        string `json:"token"`
}

type environmentVariableCredentialCreateInput struct {
	SecretName        string                     `json:"secret_name"`
	SecretValue       string                     `json:"secret_value"`
	Networking        *credentialNetworkingInput `json:"networking"`
	InjectionLocation json.RawMessage            `json:"injection_location"`
}

type envOAuthCredentialCreateInput struct {
	CustomProvider    *EnvOAuthCustomProvider    `json:"custom_provider"`
	InjectionLocation json.RawMessage            `json:"injection_location"`
	Provider          string                     `json:"provider"`
	SecretName        string                     `json:"secret_name"`
	Networking        *credentialNetworkingInput `json:"networking"`
	AccessToken       string                     `json:"access_token"`
	RefreshToken      string                     `json:"refresh_token"`
	ExpiresAt         *string                    `json:"expires_at"`
	Scope             *string                    `json:"scope"`
}

type credentialNetworkingInput struct {
	Type         string   `json:"type"`
	AllowedHosts []string `json:"allowed_hosts"`
}

type mcpOAuthCredentialUpdateInput struct {
	MCPServerURL *string         `json:"mcp_server_url"`
	AccessToken  *string         `json:"access_token"`
	ExpiresAt    *string         `json:"expires_at"`
	Refresh      json.RawMessage `json:"refresh"`
}

type mcpOAuthRefreshUpdateInput struct {
	TokenEndpoint     *string         `json:"token_endpoint"`
	ClientID          *string         `json:"client_id"`
	TokenEndpointAuth json.RawMessage `json:"token_endpoint_auth"`
	Scope             json.RawMessage `json:"scope"`
	Resource          *string         `json:"resource"`
	RefreshToken      *string         `json:"refresh_token"`
}

type staticBearerCredentialUpdateInput struct {
	MCPServerURL json.RawMessage `json:"mcp_server_url"`
	Token        *string         `json:"token"`
}

type environmentVariableCredentialUpdateInput struct {
	SecretName        *string         `json:"secret_name"`
	SecretValue       *string         `json:"secret_value"`
	Networking        json.RawMessage `json:"networking"`
	InjectionLocation json.RawMessage `json:"injection_location"`
}

type envOAuthCredentialUpdateInput struct {
	CustomProvider    *EnvOAuthCustomProvider `json:"custom_provider"`
	InjectionLocation json.RawMessage         `json:"injection_location"`
	Provider          *string                 `json:"provider"`
	SecretName        *string                 `json:"secret_name"`
	Networking        json.RawMessage         `json:"networking"`
	AccessToken       *string                 `json:"access_token"`
	RefreshToken      *string                 `json:"refresh_token"`
	ExpiresAt         json.RawMessage         `json:"expires_at"`
	Scope             json.RawMessage         `json:"scope"`
}

func normalizeCredentialAuthForCreate(raw json.RawMessage) (credentialAuthState, error) {
	authType, err := credentialAuthTypeFromInput(raw)
	if err != nil {
		return credentialAuthState{}, err
	}
	switch authType {
	case credentialAuthTypeMCPOAuth:
		var input mcpOAuthCredentialCreateInput
		if err := decodeCredentialAuthInput(raw, &input); err != nil {
			return credentialAuthState{}, err
		}
		return normalizeMCPOAuthForCreate(input)
	case credentialAuthTypeStaticBearer:
		var input staticBearerCredentialCreateInput
		if err := decodeCredentialAuthInput(raw, &input); err != nil {
			return credentialAuthState{}, err
		}
		return normalizeStaticBearerForCreate(input)
	case credentialAuthTypeEnvironmentVariable:
		var input environmentVariableCredentialCreateInput
		if err := decodeCredentialAuthInput(raw, &input); err != nil {
			return credentialAuthState{}, err
		}
		return normalizeEnvironmentVariableForCreate(input)
	case credentialAuthTypeEnvOAuth:
		var input envOAuthCredentialCreateInput
		if err := decodeCredentialAuthInput(raw, &input); err != nil {
			return credentialAuthState{}, err
		}
		return normalizeEnvOAuthForCreate(input)
	default:
		return credentialAuthState{}, errors.New("auth.type must be mcp_oauth, static_bearer, environment_variable, or env_oauth")
	}
}

func normalizeMCPOAuthForCreate(input mcpOAuthCredentialCreateInput) (credentialAuthState, error) {
	serverURL, err := requireNonEmptyString(input.MCPServerURL, "auth.mcp_server_url")
	if err != nil {
		return credentialAuthState{}, err
	}
	if err := validateMCPServerURL(serverURL); err != nil {
		return credentialAuthState{}, err
	}
	accessToken, err := requireNonEmptyString(input.AccessToken, "auth.access_token")
	if err != nil {
		return credentialAuthState{}, err
	}
	var expiresAt *string
	if input.ExpiresAt != nil {
		trimmed, err := requireNonEmptyString(*input.ExpiresAt, "auth.expires_at")
		if err != nil {
			return credentialAuthState{}, err
		}
		if err := validateRFC3339(trimmed, "auth.expires_at"); err != nil {
			return credentialAuthState{}, err
		}
		expiresAt = &trimmed
	}
	publicAuth := &mcpOAuthCredentialAuth{
		Type:         credentialAuthTypeMCPOAuth,
		MCPServerURL: serverURL,
		ExpiresAt:    expiresAt,
	}
	secretPayload := mcpOAuthCredentialSecret{
		Type:        credentialAuthTypeMCPOAuth,
		AccessToken: accessToken,
	}
	if input.Refresh != nil {
		publicRefresh, secretRefresh, err := normalizeMCPOAuthRefreshForCreate(*input.Refresh)
		if err != nil {
			return credentialAuthState{}, err
		}
		publicAuth.Refresh = &publicRefresh
		secretPayload.Refresh = &secretRefresh
	}
	return credentialAuthStateFromValues(credentialAuthTypeMCPOAuth, serverURL, publicAuth, secretPayload)
}

func normalizeMCPOAuthRefreshForCreate(input mcpOAuthRefreshCreateInput) (mcpOAuthRefresh, mcpOAuthRefreshSecret, error) {
	if input.TokenEndpointAuth == nil {
		return mcpOAuthRefresh{}, mcpOAuthRefreshSecret{}, errors.New("auth.refresh.token_endpoint_auth is required")
	}
	tokenEndpoint, err := requireNonEmptyString(input.TokenEndpoint, "auth.refresh.token_endpoint")
	if err != nil {
		return mcpOAuthRefresh{}, mcpOAuthRefreshSecret{}, err
	}
	if err := validateHTTPURL(tokenEndpoint, "auth.refresh.token_endpoint"); err != nil {
		return mcpOAuthRefresh{}, mcpOAuthRefreshSecret{}, err
	}
	clientID, err := requireNonEmptyString(input.ClientID, "auth.refresh.client_id")
	if err != nil {
		return mcpOAuthRefresh{}, mcpOAuthRefreshSecret{}, err
	}
	refreshToken, err := requireNonEmptyString(input.RefreshToken, "auth.refresh.refresh_token")
	if err != nil {
		return mcpOAuthRefresh{}, mcpOAuthRefreshSecret{}, err
	}
	var scope *string
	if input.Scope != nil {
		trimmed, err := requireNonEmptyString(*input.Scope, "auth.refresh.scope")
		if err != nil {
			return mcpOAuthRefresh{}, mcpOAuthRefreshSecret{}, err
		}
		scope = &trimmed
	}
	var resource *string
	if input.Resource != nil {
		trimmed, err := requireNonEmptyString(*input.Resource, "auth.refresh.resource")
		if err != nil {
			return mcpOAuthRefresh{}, mcpOAuthRefreshSecret{}, err
		}
		resource = &trimmed
	}
	publicTokenAuth, secretTokenAuth, err := normalizeTokenEndpointAuth(input.TokenEndpointAuth)
	if err != nil {
		return mcpOAuthRefresh{}, mcpOAuthRefreshSecret{}, err
	}
	publicRefresh := mcpOAuthRefresh{
		TokenEndpoint:     tokenEndpoint,
		ClientID:          clientID,
		TokenEndpointAuth: publicTokenAuth,
		Scope:             scope,
		Resource:          resource,
	}
	secretRefresh := mcpOAuthRefreshSecret{
		RefreshToken:      refreshToken,
		TokenEndpointAuth: &secretTokenAuth,
	}
	return publicRefresh, secretRefresh, nil
}

func normalizeTokenEndpointAuth(input *tokenEndpointAuthInput) (tokenEndpointAuth, tokenEndpointAuthSecret, error) {
	if input == nil {
		return tokenEndpointAuth{Type: "none"}, tokenEndpointAuthSecret{Type: "none"}, nil
	}
	authType, err := requireNonEmptyString(input.Type, "auth.refresh.token_endpoint_auth.type")
	if err != nil {
		return tokenEndpointAuth{}, tokenEndpointAuthSecret{}, err
	}
	switch authType {
	case "none":
		return tokenEndpointAuth{Type: "none"}, tokenEndpointAuthSecret{Type: "none"}, nil
	case "client_secret_basic", "client_secret_post":
		clientSecret, err := requireNonEmptyString(input.ClientSecret, "auth.refresh.token_endpoint_auth.client_secret")
		if err != nil {
			return tokenEndpointAuth{}, tokenEndpointAuthSecret{}, err
		}
		return tokenEndpointAuth{Type: authType}, tokenEndpointAuthSecret{Type: authType, ClientSecret: clientSecret}, nil
	default:
		return tokenEndpointAuth{}, tokenEndpointAuthSecret{}, errors.New("auth.refresh.token_endpoint_auth.type must be none, client_secret_basic, or client_secret_post")
	}
}

func normalizeStaticBearerForCreate(input staticBearerCredentialCreateInput) (credentialAuthState, error) {
	serverURL, err := requireNonEmptyString(input.MCPServerURL, "auth.mcp_server_url")
	if err != nil {
		return credentialAuthState{}, err
	}
	if err := validateMCPServerURL(serverURL); err != nil {
		return credentialAuthState{}, err
	}
	token, err := requireNonEmptyString(input.Token, "auth.token")
	if err != nil {
		return credentialAuthState{}, err
	}
	publicAuth := &staticBearerCredentialAuth{Type: credentialAuthTypeStaticBearer, MCPServerURL: serverURL}
	secretPayload := staticBearerCredentialSecret{Type: credentialAuthTypeStaticBearer, Token: token}
	return credentialAuthStateFromValues(credentialAuthTypeStaticBearer, serverURL, publicAuth, secretPayload)
}

func normalizeEnvironmentVariableForCreate(input environmentVariableCredentialCreateInput) (credentialAuthState, error) {
	secretName, err := parseSecretName(input.SecretName)
	if err != nil {
		return credentialAuthState{}, err
	}
	secretValue, err := requireNonBlankVerbatim(input.SecretValue, "auth.secret_value")
	if err != nil {
		return credentialAuthState{}, err
	}
	if input.Networking == nil {
		return credentialAuthState{}, errors.New("auth.networking is required")
	}
	networking, err := normalizeCredentialNetworkingRequired(input.Networking)
	if err != nil {
		return credentialAuthState{}, err
	}
	locationDefaults := credentialInjectionLocation{}
	if len(input.InjectionLocation) == 0 {
		locationDefaults = credentialInjectionLocation{Header: true, Body: true}
	}
	injectionLocation, err := applyInjectionLocation(locationDefaults, input.InjectionLocation)
	if err != nil {
		return credentialAuthState{}, err
	}
	placeholder, err := generateOpaquePlaceholder()
	if err != nil {
		return credentialAuthState{}, err
	}
	publicAuth := &environmentVariableCredentialAuth{
		Type:              credentialAuthTypeEnvironmentVariable,
		SecretName:        secretName,
		Placeholder:       placeholder,
		Networking:        networking,
		InjectionLocation: injectionLocation,
	}
	secretPayload := environmentVariableCredentialSecret{Type: credentialAuthTypeEnvironmentVariable, SecretValue: secretValue}
	return credentialAuthStateFromValues(credentialAuthTypeEnvironmentVariable, secretName, publicAuth, secretPayload)
}

func normalizeEnvOAuthForCreate(input envOAuthCredentialCreateInput) (credentialAuthState, error) {
	if err := validateEnvOAuthInjectionLocation(input.InjectionLocation); err != nil {
		return credentialAuthState{}, err
	}
	custom, providerID, err := ParseEnvOAuthProviderKey(input.Provider)
	if err != nil {
		return credentialAuthState{}, errors.New("auth.provider must be builtin:feishu or custom:<provider_id>")
	}
	provider := providerID
	if custom {
		provider = EnvOAuthCustomProviderKey(providerID)
	}
	secretName, err := parseSecretName(input.SecretName)
	if err != nil {
		return credentialAuthState{}, err
	}
	accessToken, err := requireNonEmptyString(input.AccessToken, "auth.access_token")
	if err != nil {
		return credentialAuthState{}, err
	}
	if input.Networking == nil {
		return credentialAuthState{}, errors.New("auth.networking is required")
	}
	networking, err := normalizeCredentialNetworkingRequired(input.Networking)
	if err != nil {
		return credentialAuthState{}, err
	}
	expiresAt, err := optionalRFC3339String(input.ExpiresAt, "auth.expires_at")
	if err != nil {
		return credentialAuthState{}, err
	}
	scope, err := optionalTrimmedString(input.Scope, "auth.scope")
	if err != nil {
		return credentialAuthState{}, err
	}
	placeholder, err := generateOpaquePlaceholder()
	if err != nil {
		return credentialAuthState{}, err
	}
	refreshToken := strings.TrimSpace(input.RefreshToken)
	if err := NormalizeEnvOAuthCustomProvider(provider, input.CustomProvider); err != nil {
		return credentialAuthState{}, err
	}
	publicAuth := &envOAuthCredentialAuth{
		HasClientSecret:   customProviderSecret(input.CustomProvider) != "",
		CustomProvider:    customProviderDefinition(input.CustomProvider),
		Type:              credentialAuthTypeEnvOAuth,
		Provider:          provider,
		SecretName:        secretName,
		Placeholder:       placeholder,
		Networking:        networking,
		InjectionLocation: credentialInjectionLocation{Header: true},
		ExpiresAt:         expiresAt,
		Scope:             scope,
		HasRefreshToken:   refreshToken != "",
	}
	secretPayload := envOAuthCredentialSecret{
		ClientSecret: customProviderSecret(input.CustomProvider),
		Type:         credentialAuthTypeEnvOAuth,
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
	}
	return credentialAuthStateFromValues(credentialAuthTypeEnvOAuth, secretName, publicAuth, secretPayload)
}

func normalizeCredentialAuthForUpdate(current db.VaultCredential, currentSecret []byte, raw json.RawMessage) (credentialAuthState, error) {
	authType, err := credentialAuthTypeFromInput(raw)
	if err != nil {
		return credentialAuthState{}, err
	}
	if string(authType) != current.AuthType {
		return credentialAuthState{}, errors.New("auth.type cannot be changed")
	}
	stored, err := decodeCredentialAuth(current.Auth)
	if err != nil {
		return credentialAuthState{}, fmt.Errorf("decode stored credential auth: %w", err)
	}

	switch authType {
	case credentialAuthTypeMCPOAuth:
		var input mcpOAuthCredentialUpdateInput
		if err := decodeCredentialAuthInput(raw, &input); err != nil {
			return credentialAuthState{}, err
		}
		publicAuth, ok := stored.value.(*mcpOAuthCredentialAuth)
		if !ok {
			return credentialAuthState{}, errors.New("stored credential auth type is invalid")
		}
		return normalizeMCPOAuthForUpdate(current, currentSecret, input, publicAuth)
	case credentialAuthTypeStaticBearer:
		var input staticBearerCredentialUpdateInput
		if err := decodeCredentialAuthInput(raw, &input); err != nil {
			return credentialAuthState{}, err
		}
		publicAuth, ok := stored.value.(*staticBearerCredentialAuth)
		if !ok {
			return credentialAuthState{}, errors.New("stored credential auth type is invalid")
		}
		return normalizeStaticBearerForUpdate(current, currentSecret, input, publicAuth)
	case credentialAuthTypeEnvironmentVariable:
		var input environmentVariableCredentialUpdateInput
		if err := decodeCredentialAuthInput(raw, &input); err != nil {
			return credentialAuthState{}, err
		}
		publicAuth, err := requireReadyEnvironmentAuth(stored.value)
		if err != nil {
			return credentialAuthState{}, err
		}
		return normalizeEnvironmentVariableForUpdate(current, currentSecret, input, publicAuth)
	case credentialAuthTypeEnvOAuth:
		var input envOAuthCredentialUpdateInput
		if err := decodeCredentialAuthInput(raw, &input); err != nil {
			return credentialAuthState{}, err
		}
		publicAuth, err := requireReadyEnvOAuthAuth(stored.value)
		if err != nil {
			return credentialAuthState{}, err
		}
		return normalizeEnvOAuthForUpdate(current, currentSecret, input, publicAuth)
	default:
		return credentialAuthState{}, errors.New("stored credential auth type is invalid")
	}
}

func normalizeMCPOAuthForUpdate(current db.VaultCredential, currentSecret []byte, input mcpOAuthCredentialUpdateInput, publicAuth *mcpOAuthCredentialAuth) (credentialAuthState, error) {
	secretPayload := mcpOAuthCredentialSecret{Type: credentialAuthTypeMCPOAuth}
	if len(currentSecret) != 0 {
		var err error
		secretPayload, err = decodeMCPOAuthCredentialSecret(currentSecret)
		if err != nil {
			return credentialAuthState{}, err
		}
	}
	if input.MCPServerURL != nil {
		return credentialAuthState{}, errors.New("auth.mcp_server_url is immutable")
	}
	if input.AccessToken != nil {
		accessToken, err := requireNonEmptyString(*input.AccessToken, "auth.access_token")
		if err != nil {
			return credentialAuthState{}, err
		}
		secretPayload.AccessToken = accessToken
	}
	if input.ExpiresAt != nil {
		expiresAt, err := requireNonEmptyString(*input.ExpiresAt, "auth.expires_at")
		if err != nil {
			return credentialAuthState{}, err
		}
		if err := validateRFC3339(expiresAt, "auth.expires_at"); err != nil {
			return credentialAuthState{}, err
		}
		publicAuth.ExpiresAt = &expiresAt
	}
	if len(input.Refresh) != 0 {
		if isJSONNull(input.Refresh) {
			publicAuth.Refresh = nil
			secretPayload.Refresh = nil
		} else if err := patchMCPOAuthRefreshForUpdate(publicAuth, &secretPayload, input.Refresh); err != nil {
			return credentialAuthState{}, err
		}
	}
	if err := requireMCPOAuthUpdateSecrets(publicAuth, secretPayload); err != nil {
		return credentialAuthState{}, err
	}
	return credentialAuthStateFromValues(credentialAuthTypeMCPOAuth, current.CredentialKey, publicAuth, secretPayload)
}

// requireMCPOAuthUpdateSecrets checks post-merge completeness for mcp_oauth
// update. Access/refresh tokens must be present when refresh is configured.
// Sealed client_secret is not required: platform OAuth keeps deploy-config
// secrets out of the user envelope (token_endpoint_auth.type still describes
// the wire method). BYO/DCR secrets are enforced when create/patch submits
// token_endpoint_auth.
func requireMCPOAuthUpdateSecrets(publicAuth *mcpOAuthCredentialAuth, secretPayload mcpOAuthCredentialSecret) error {
	if secretPayload.AccessToken == "" {
		return ErrMissingSecretEnvelope
	}
	if publicAuth.Refresh != nil && (secretPayload.Refresh == nil || secretPayload.Refresh.RefreshToken == "") {
		return ErrMissingSecretEnvelope
	}
	return nil
}

func normalizeStaticBearerForUpdate(current db.VaultCredential, currentSecret []byte, input staticBearerCredentialUpdateInput, publicAuth *staticBearerCredentialAuth) (credentialAuthState, error) {
	secretPayload := staticBearerCredentialSecret{Type: credentialAuthTypeStaticBearer}
	if len(currentSecret) != 0 {
		var err error
		secretPayload, err = decodeStaticBearerCredentialSecret(currentSecret)
		if err != nil {
			return credentialAuthState{}, err
		}
	}
	if len(input.MCPServerURL) != 0 {
		return credentialAuthState{}, immutableCredentialServerURL()
	}
	if input.Token != nil {
		token, err := requireNonEmptyString(*input.Token, "auth.token")
		if err != nil {
			return credentialAuthState{}, err
		}
		secretPayload.Token = token
	}
	if secretPayload.Token == "" {
		return credentialAuthState{}, ErrMissingSecretEnvelope
	}
	return credentialAuthStateFromValues(credentialAuthTypeStaticBearer, current.CredentialKey, publicAuth, secretPayload)
}

func normalizeEnvironmentVariableForUpdate(current db.VaultCredential, currentSecret []byte, input environmentVariableCredentialUpdateInput, publicAuth *environmentVariableCredentialAuth) (credentialAuthState, error) {
	secretPayload := environmentVariableCredentialSecret{Type: credentialAuthTypeEnvironmentVariable}
	if len(currentSecret) != 0 {
		var err error
		secretPayload, err = decodeEnvironmentVariableCredentialSecret(currentSecret)
		if err != nil {
			return credentialAuthState{}, err
		}
	}
	if input.SecretName != nil {
		return credentialAuthState{}, errors.New("auth.secret_name is immutable")
	}
	previousNetworking := publicAuth.Networking
	if input.SecretValue != nil {
		secretValue, err := requireNonBlankVerbatim(*input.SecretValue, "auth.secret_value")
		if err != nil {
			return credentialAuthState{}, err
		}
		secretPayload.SecretValue = secretValue
	}
	if len(input.Networking) != 0 {
		networking, err := decodeNetworkingUpdate(input.Networking)
		if err != nil {
			return credentialAuthState{}, err
		}
		if credentialNetworkingWidens(previousNetworking, networking) && input.SecretValue == nil {
			return credentialAuthState{}, errors.New("expanding auth.networking requires resubmitting auth.secret_value")
		}
		publicAuth.Networking = networking
	}
	injectionLocation, err := applyInjectionLocation(publicAuth.InjectionLocation, input.InjectionLocation)
	if err != nil {
		return credentialAuthState{}, err
	}
	publicAuth.InjectionLocation = injectionLocation
	if secretPayload.SecretValue == "" {
		return credentialAuthState{}, ErrMissingSecretEnvelope
	}
	return credentialAuthStateFromValues(credentialAuthTypeEnvironmentVariable, current.CredentialKey, publicAuth, secretPayload)
}

func normalizeEnvOAuthForUpdate(current db.VaultCredential, currentSecret []byte, input envOAuthCredentialUpdateInput, publicAuth *envOAuthCredentialAuth) (credentialAuthState, error) {
	if err := validateEnvOAuthInjectionLocation(input.InjectionLocation); err != nil {
		return credentialAuthState{}, err
	}
	secretPayload := envOAuthCredentialSecret{Type: credentialAuthTypeEnvOAuth}
	if len(currentSecret) != 0 {
		var err error
		secretPayload, err = decodeEnvOAuthCredentialSecret(currentSecret)
		if err != nil {
			return credentialAuthState{}, err
		}
	}
	hadRefreshToken := secretPayload.RefreshToken != ""
	previousNetworking := publicAuth.Networking
	if input.CustomProvider != nil {
		if err := NormalizeEnvOAuthCustomProvider(publicAuth.Provider, input.CustomProvider); err != nil {
			return credentialAuthState{}, err
		}
		if err := validateEnvOAuthCustomProviderUpdate(publicAuth.CustomProvider, input.CustomProvider); err != nil {
			return credentialAuthState{}, err
		}
		if input.CustomProvider.ClientSecret != "" {
			secretPayload.ClientSecret = input.CustomProvider.ClientSecret
		}
		publicAuth.CustomProvider = customProviderDefinition(input.CustomProvider)
	}
	if input.Provider != nil {
		return credentialAuthState{}, errors.New("auth.provider is immutable")
	}
	if input.SecretName != nil {
		return credentialAuthState{}, errors.New("auth.secret_name is immutable")
	}
	if input.AccessToken != nil {
		accessToken, err := requireNonEmptyString(*input.AccessToken, "auth.access_token")
		if err != nil {
			return credentialAuthState{}, err
		}
		secretPayload.AccessToken = accessToken
	}
	if input.RefreshToken != nil {
		refreshToken, err := requireNonEmptyString(*input.RefreshToken, "auth.refresh_token")
		if err != nil {
			return credentialAuthState{}, err
		}
		secretPayload.RefreshToken = refreshToken
	}
	if len(input.ExpiresAt) != 0 {
		if isJSONNull(input.ExpiresAt) {
			publicAuth.ExpiresAt = nil
		} else {
			var value string
			if err := json.Unmarshal(input.ExpiresAt, &value); err != nil {
				return credentialAuthState{}, errors.New("auth.expires_at must be a string")
			}
			trimmed, err := requireNonEmptyString(value, "auth.expires_at")
			if err != nil {
				return credentialAuthState{}, err
			}
			if err := validateRFC3339(trimmed, "auth.expires_at"); err != nil {
				return credentialAuthState{}, err
			}
			publicAuth.ExpiresAt = &trimmed
		}
	}
	if len(input.Scope) != 0 {
		if isJSONNull(input.Scope) {
			publicAuth.Scope = nil
		} else {
			var value string
			if err := json.Unmarshal(input.Scope, &value); err != nil {
				return credentialAuthState{}, errors.New("auth.scope must be a string")
			}
			trimmed, err := requireNonEmptyString(value, "auth.scope")
			if err != nil {
				return credentialAuthState{}, err
			}
			publicAuth.Scope = &trimmed
		}
	}
	if len(input.Networking) != 0 {
		networking, err := applyEnvOAuthNetworkingUpdate(previousNetworking, input, hadRefreshToken)
		if err != nil {
			return credentialAuthState{}, err
		}
		publicAuth.Networking = networking
	}
	publicAuth.HasClientSecret = secretPayload.ClientSecret != ""
	publicAuth.HasRefreshToken = secretPayload.RefreshToken != ""
	if secretPayload.AccessToken == "" {
		return credentialAuthState{}, ErrMissingSecretEnvelope
	}
	return credentialAuthStateFromValues(credentialAuthTypeEnvOAuth, current.CredentialKey, publicAuth, secretPayload)
}

func decodeNetworkingUpdate(raw json.RawMessage) (credentialAuthNetworking, error) {
	var networkingInput *credentialNetworkingInput
	if err := json.Unmarshal(raw, &networkingInput); err != nil {
		return credentialAuthNetworking{}, errors.New("auth.networking must be an object")
	}
	if networkingInput == nil {
		return credentialAuthNetworking{}, errors.New("auth.networking is required")
	}
	return normalizeCredentialNetworkingRequired(networkingInput)
}

func applyEnvOAuthNetworkingUpdate(previous credentialAuthNetworking, input envOAuthCredentialUpdateInput, hadRefreshToken bool) (credentialAuthNetworking, error) {
	networking, err := decodeNetworkingUpdate(input.Networking)
	if err != nil {
		return credentialAuthNetworking{}, err
	}
	if credentialNetworkingWidens(previous, networking) {
		if input.AccessToken == nil {
			return credentialAuthNetworking{}, errors.New("expanding auth.networking requires resubmitting auth.access_token")
		}
		if hadRefreshToken && input.RefreshToken == nil {
			return credentialAuthNetworking{}, errors.New("expanding auth.networking requires resubmitting auth.refresh_token")
		}
	}
	return networking, nil
}

func credentialNetworkingWidens(previous, next credentialAuthNetworking) bool {
	if previous.Type == "unrestricted" {
		return false
	}
	if next.Type == "unrestricted" {
		return true
	}
	if previous.AllowedHosts == nil || next.AllowedHosts == nil {
		return true
	}
	subset, err := networkpolicy.AllowedHostsSubset(*previous.AllowedHosts, *next.AllowedHosts)
	return err != nil || !subset
}

func validateEnvOAuthCustomProviderUpdate(current *EnvOAuthProviderDefinition, next *EnvOAuthCustomProvider) error {
	if current == nil {
		return errors.New("stored custom OAuth provider is missing")
	}
	if !networkpolicy.SameTargetURL(current.TokenEndpoint, next.TokenEndpoint) {
		return errors.New("auth.custom_provider.token_endpoint is immutable")
	}
	if !networkpolicy.SameTargetURL(current.AuthorizeEndpoint, next.AuthorizeEndpoint) {
		return errors.New("auth.custom_provider.authorize_endpoint is immutable")
	}
	if next.ClientSecret == "" && current.ClientID != next.ClientID {
		return errors.New("changing the client ID requires a client secret")
	}
	return nil
}

func optionalRFC3339String(value *string, name string) (*string, error) {
	if value == nil {
		return nil, nil
	}
	trimmed, err := requireNonEmptyString(*value, name)
	if err != nil {
		return nil, err
	}
	if err := validateRFC3339(trimmed, name); err != nil {
		return nil, err
	}
	return &trimmed, nil
}

func optionalTrimmedString(value *string, name string) (*string, error) {
	if value == nil {
		return nil, nil
	}
	trimmed, err := requireNonEmptyString(*value, name)
	if err != nil {
		return nil, err
	}
	return &trimmed, nil
}

func patchMCPOAuthRefreshForUpdate(publicAuth *mcpOAuthCredentialAuth, secretPayload *mcpOAuthCredentialSecret, raw json.RawMessage) error {
	var input mcpOAuthRefreshUpdateInput
	if err := json.Unmarshal(raw, &input); err != nil {
		return errors.New("auth.refresh must be an object")
	}
	if input.TokenEndpoint != nil {
		return errors.New("auth.refresh.token_endpoint is immutable")
	}
	if input.ClientID != nil {
		return errors.New("auth.refresh.client_id is immutable")
	}
	if input.Resource != nil {
		return errors.New("auth.refresh.resource is immutable")
	}
	if publicAuth.Refresh == nil {
		return errors.New("auth.refresh cannot be added after creation")
	}
	if secretPayload.Refresh == nil {
		secretPayload.Refresh = &mcpOAuthRefreshSecret{}
	}
	if input.RefreshToken != nil {
		refreshToken, err := requireNonEmptyString(*input.RefreshToken, "auth.refresh.refresh_token")
		if err != nil {
			return err
		}
		secretPayload.Refresh.RefreshToken = refreshToken
	}
	if len(input.Scope) != 0 {
		if isJSONNull(input.Scope) {
			publicAuth.Refresh.Scope = nil
		} else {
			var scope string
			if err := json.Unmarshal(input.Scope, &scope); err != nil {
				return errors.New("auth.refresh.scope must be a string")
			}
			trimmed, err := requireNonEmptyString(scope, "auth.refresh.scope")
			if err != nil {
				return err
			}
			publicAuth.Refresh.Scope = &trimmed
		}
	}
	if len(input.TokenEndpointAuth) != 0 {
		var tokenAuthInput *tokenEndpointAuthInput
		if err := json.Unmarshal(input.TokenEndpointAuth, &tokenAuthInput); err != nil {
			return errors.New("auth.refresh.token_endpoint_auth must be an object")
		}
		publicTokenAuth, secretTokenAuth, err := normalizeTokenEndpointAuth(tokenAuthInput)
		if err != nil {
			return err
		}
		publicAuth.Refresh.TokenEndpointAuth = publicTokenAuth
		secretPayload.Refresh.TokenEndpointAuth = &secretTokenAuth
	}
	return nil
}

// normalizeCredentialNetworkingRequired rejects omit/empty type; used for
// environment_variable credentials where networking must be explicit.
func normalizeCredentialNetworkingRequired(input *credentialNetworkingInput) (credentialAuthNetworking, error) {
	if input == nil || strings.TrimSpace(input.Type) == "" {
		return credentialAuthNetworking{}, errors.New("auth.networking is required")
	}
	if input.Type == "unrestricted" {
		return credentialAuthNetworking{Type: "unrestricted"}, nil
	}
	return normalizeLimitedCredentialNetworking(input)
}

func normalizeLimitedCredentialNetworking(input *credentialNetworkingInput) (credentialAuthNetworking, error) {
	if input.Type != "limited" {
		return credentialAuthNetworking{}, errors.New("auth.networking.type must be unrestricted or limited")
	}
	if len(input.AllowedHosts) == 0 {
		return credentialAuthNetworking{}, errors.New("auth.networking.allowed_hosts must contain at least one host")
	}
	if len(input.AllowedHosts) > 16 {
		return credentialAuthNetworking{}, errors.New("auth.networking.allowed_hosts must contain at most 16 hosts")
	}
	hosts := make([]string, 0, len(input.AllowedHosts))
	for _, host := range input.AllowedHosts {
		trimmed, err := requireNonEmptyString(host, "auth.networking.allowed_hosts entry")
		if err != nil {
			return credentialAuthNetworking{}, err
		}
		if err := networkpolicy.ValidateAllowedHost(trimmed); err != nil {
			return credentialAuthNetworking{}, fmt.Errorf("auth.networking.allowed_hosts entry: %w", err)
		}
		hosts = append(hosts, trimmed)
	}
	return credentialAuthNetworking{Type: "limited", AllowedHosts: &hosts}, nil
}

func credentialAuthTypeFromInput(raw json.RawMessage) (credentialAuthType, error) {
	var input struct {
		Type credentialAuthType `json:"type"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		return "", errors.New("auth must be an object with a string type")
	}
	if input.Type == "" {
		return "", errors.New("auth.type is required")
	}
	return input.Type, nil
}

func decodeCredentialAuthInput(raw json.RawMessage, input any) error {
	if err := json.Unmarshal(raw, input); err != nil {
		return fmt.Errorf("auth has invalid field types: %w", err)
	}
	return nil
}

func credentialAuthStateFromValues(authType credentialAuthType, key string, publicAuth credentialAuthVariant, secretPayload credentialSecretVariant) (credentialAuthState, error) {
	publicRaw, err := json.Marshal(credentialAuth{value: publicAuth})
	if err != nil {
		return credentialAuthState{}, err
	}
	secretRaw, err := json.Marshal(secretPayload)
	if err != nil {
		return credentialAuthState{}, err
	}
	return credentialAuthState{
		AuthType:      string(authType),
		Key:           key,
		PublicAuth:    publicRaw,
		SecretPayload: secretRaw,
	}, nil
}

func validateMCPServerURL(value string) error {
	parsed, err := url.Parse(value)
	if err == nil && parsed.User != nil {
		return mcpServerURLUserinfoNotAllowed()
	}
	return validateHTTPURL(value, "auth.mcp_server_url")
}

func validateHTTPURL(value, name string) error {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("%s must be a valid URL", name)
	}
	if parsed.Scheme != "https" && parsed.Scheme != "http" {
		return fmt.Errorf("%s must use http or https", name)
	}
	return nil
}

func validateRFC3339(value, name string) error {
	if _, err := time.Parse(time.RFC3339Nano, value); err != nil {
		return fmt.Errorf("%s must be RFC3339", name)
	}
	return nil
}

func validateEnvOAuthInjectionLocation(raw json.RawMessage) error {
	location, err := applyInjectionLocation(credentialInjectionLocation{Header: true}, raw)
	if err != nil {
		return err
	}
	if !location.Header || location.Body {
		return errEnvOAuthInjectionLocation
	}
	return nil
}
