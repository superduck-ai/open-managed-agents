package vaults

import (
	"context"
	"net"
	"net/http"
	"slices"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"
	"github.com/superduck-ai/open-managed-agents/internal/sessionresource"
)

// gitResourceStore reloads session state and credentials on each request so rotation and termination take effect.
type gitResourceStore interface {
	GetCodeSessionCredentialContextForIssue(context.Context, string, string, string) (db.CodeSessionCredentialContext, error)
	GetSession(context.Context, string, string) (db.Session, bool, error)
	ListSessionResources(context.Context, string, string) ([]db.SessionResource, error)
}

func (e *MITMEgress) authorizeGitResource(ctx context.Context, identity EgressSession, host, port string, req *http.Request) (bool, error) {
	repoPath := gitSmartHTTPRepositoryPath(req)
	if e.gitStore == nil || repoPath == "" {
		return false, nil
	}
	requestKey, err := sessionresource.GitRepositoryKey("https://" + net.JoinHostPort(host, port) + repoPath)
	if err != nil {
		return false, gitResourceAuthorizationRejected(err)
	}
	resources, err := e.loadGitResources(ctx, identity)
	if err != nil {
		return false, gitResourceAuthorizationRejected(err)
	}
	var match *db.SessionResource
	for i := range resources {
		resource := &resources[i]
		if resource.ResourceType != "github_repository" || resource.DeletedAt != nil {
			continue
		}
		spec, err := sessionresource.StoredGitRepositorySpec(resource.GitHubRepository)
		if err != nil {
			return false, gitResourceAuthorizationRejected(err)
		}
		resourceKey, err := sessionresource.GitRepositoryKey(spec.URL)
		if err != nil {
			return false, gitResourceAuthorizationRejected(err)
		}
		if resourceKey != requestKey {
			continue
		}
		if match != nil {
			return false, gitResourceAuthorizationRejected(errAmbiguousGitResource)
		}
		match = resource
	}
	if match == nil {
		return false, nil
	}
	token, err := sessionresource.DecryptGitToken(ctx, e.env.secretSvc, secrets.ResourceBinding{
		OrganizationUUID: identity.OrganizationUUID,
		WorkspaceUUID:    identity.WorkspaceUUID,
	}, match.SecretPayload)
	if err != nil {
		return false, gitResourceAuthorizationRejected(err)
	}
	req.Header.Del("Authorization")
	if token != "" {
		setGitSmartHTTPAuthorization(req.Header, token)
		return true, nil
	}
	oauthToken, found, err := e.resolvePersonalOAuthGitToken(ctx, identity, host, port)
	if err != nil {
		return true, gitResourceAuthorizationRejected(err)
	}
	if found {
		setGitSmartHTTPAuthorization(req.Header, oauthToken)
	}
	return true, nil
}

func (e *MITMEgress) resolvePersonalOAuthGitToken(ctx context.Context, identity EgressSession, host, port string) (string, bool, error) {
	if e.env == nil || e.env.store == nil {
		return "", false, nil
	}
	scope, err := e.env.store.GetCodeSessionCredentialScope(ctx, identity.CodeSessionExternalID, identity.OrganizationUUID, identity.WorkspaceUUID)
	if err != nil {
		return "", false, err
	}
	if scope.OAuthVaultID == "" || !slices.Contains(scope.VaultIDs, scope.OAuthVaultID) {
		return "", false, nil
	}
	credentials, err := e.env.store.ListActiveVaultCredentialsForVaultIDs(ctx, identity.WorkspaceUUID, []string{scope.OAuthVaultID})
	if err != nil {
		return "", false, err
	}
	var candidate *envOAuthCredential
	for i := range credentials {
		cred := credentials[i]
		if cred.VaultExternalID != scope.OAuthVaultID || credentialAuthType(cred.AuthType) != credentialAuthTypeEnvOAuth {
			continue
		}
		value, err := decodeEnvOAuthCredentialAuth(cred.Auth)
		if err != nil {
			return "", false, err
		}
		if PlatformReservedSecretName(value.SecretName) || !value.InjectionLocation.Header || value.Networking.Type != "limited" {
			continue
		}
		covers, err := credentialNetworkingCoversHost(value.Networking, host, port)
		if err != nil {
			return "", false, err
		}
		if !covers {
			continue
		}
		if candidate != nil {
			return "", false, ErrGitResourcePersonalOAuthAmbiguous
		}
		candidate = &envOAuthCredential{row: cred, value: value}
	}
	if candidate == nil {
		if scope.PinBindings {
			latestScope, recheckErr := e.env.store.GetCodeSessionCredentialScope(ctx, identity.CodeSessionExternalID, identity.OrganizationUUID, identity.WorkspaceUUID)
			if recheckErr != nil {
				return "", false, recheckErr
			}
			if latestScope.OAuthVaultID != scope.OAuthVaultID || !slices.Contains(latestScope.VaultIDs, scope.OAuthVaultID) {
				return "", false, db.ErrInvalidState
			}
		}
		return "", false, nil
	}
	resolved, allowed, err := resolveEnvOAuthGitToken(ctx, e.env.oauthTokens, *candidate, host, port)
	if err != nil {
		e.env.logger.WarnContext(ctx, "resolve personal oauth git credential failed",
			"credential_id", candidate.row.ExternalID,
			"host", host,
			"error", err,
		)
		return "", false, err
	}
	return resolved, allowed, nil
}

func (e *MITMEgress) loadGitResources(ctx context.Context, identity EgressSession) ([]db.SessionResource, error) {
	parent, err := e.gitStore.GetCodeSessionCredentialContextForIssue(ctx,
		identity.OrganizationUUID, identity.WorkspaceUUID, identity.CodeSessionExternalID)
	if err != nil {
		return nil, err
	}
	session, found, err := e.gitStore.GetSession(ctx, identity.WorkspaceUUID, parent.PublicSessionExternalID)
	if err != nil {
		return nil, err
	}
	if !found || session.OrganizationUUID != identity.OrganizationUUID || session.UUID != parent.PublicSessionUUID ||
		session.ArchivedAt != nil || session.DeletedAt != nil || session.Status == "terminated" {
		return nil, db.ErrNotFound
	}
	return e.gitStore.ListSessionResources(ctx, identity.WorkspaceUUID, session.ExternalID)
}
