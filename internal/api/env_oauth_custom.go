package api

import (
	"cmp"
	"context"
	"errors"

	"github.com/superduck-ai/open-managed-agents/internal/networkpolicy"
	vaultsapi "github.com/superduck-ai/open-managed-agents/internal/vaults"
)

func (s *Server) resolveEnvOAuthStartProvider(ctx context.Context, req *envOAuthVaultAuthStartRequest, workspaceUUID, vaultID string) (vaultsapi.EnvOAuthProviderSnapshot, error) {
	if req.ProviderID != vaultsapi.EnvOAuthProviderInline {
		if req.CustomProvider != nil {
			return vaultsapi.EnvOAuthProviderSnapshot{}, errors.New("custom_provider requires an inline OAuth provider")
		}
		return s.envOAuthProviders.ResolveEnvOAuthProvider(ctx, req.ProviderID)
	}
	if req.CustomProvider != nil {
		if err := vaultsapi.NormalizeEnvOAuthCustomProvider(req.ProviderID, req.CustomProvider); err != nil {
			return vaultsapi.EnvOAuthProviderSnapshot{}, err
		}
	}
	var version int64
	if req.CredentialID != "" {
		current, err := s.db.GetVaultCredential(ctx, workspaceUUID, vaultID, req.CredentialID)
		if err != nil {
			return vaultsapi.EnvOAuthProviderSnapshot{}, err
		}
		version = current.SecretVersion
		stored, err := vaultsapi.OpenEnvOAuthCustomProvider(ctx, s.vaultSecrets, current)
		if err != nil {
			return vaultsapi.EnvOAuthProviderSnapshot{}, err
		}
		if err := mergeStoredEnvOAuthCustomProvider(req, stored); err != nil {
			return vaultsapi.EnvOAuthProviderSnapshot{}, err
		}
	}
	if req.CustomProvider == nil {
		return vaultsapi.EnvOAuthProviderSnapshot{}, errors.New("custom_provider is required")
	}
	custom := req.CustomProvider
	if custom.ClientID == "" || custom.ClientSecret == "" {
		return vaultsapi.EnvOAuthProviderSnapshot{}, errors.New("custom OAuth authorization requires client ID and secret")
	}
	return vaultsapi.EnvOAuthProviderSnapshot{Enabled: true, Version: version, ProviderKey: vaultsapi.EnvOAuthProviderInline, Name: custom.Name, AuthorizeEndpoint: custom.AuthorizeEndpoint, TokenEndpoint: custom.TokenEndpoint, Scope: custom.Scope, ClientID: custom.ClientID, ClientSecret: custom.ClientSecret, TokenEndpointAuthMethod: cmp.Or(custom.TokenEndpointAuthMethod, "client_secret_post"), TokenEndpointEncoding: "form"}, nil
}

func mergeStoredEnvOAuthCustomProvider(req *envOAuthVaultAuthStartRequest, stored *vaultsapi.EnvOAuthCustomProvider) error {
	if req.CustomProvider == nil {
		req.CustomProvider = stored
		return nil
	}
	if !networkpolicy.SameTargetURL(stored.TokenEndpoint, req.CustomProvider.TokenEndpoint) {
		return errors.New("custom_provider.token_endpoint is immutable")
	}
	if !networkpolicy.SameTargetURL(stored.AuthorizeEndpoint, req.CustomProvider.AuthorizeEndpoint) {
		return errors.New("custom_provider.authorize_endpoint is immutable")
	}
	if req.CustomProvider.ClientSecret == "" && req.CustomProvider.ClientID == stored.ClientID {
		req.CustomProvider.ClientSecret = stored.ClientSecret
	}
	return nil
}
