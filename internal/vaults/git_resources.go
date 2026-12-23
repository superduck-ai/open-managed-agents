package vaults

import (
	"context"
	"net"
	"net/http"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/gitlease"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"
	"github.com/superduck-ai/open-managed-agents/internal/sessionresource"
)

// gitResourceStore reloads session state and credentials on each request so rotation and termination take effect.
type gitResourceStore interface {
	GetCodeSessionCredentialContextForIssue(context.Context, string, string, string) (db.CodeSessionCredentialContext, error)
	GetSession(context.Context, string, string) (db.Session, bool, error)
	ListSessionResources(context.Context, string, string) ([]db.SessionResource, error)
}

// authorizeGitResource returns true for matched anonymous repositories too, preventing Vault fallback.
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
	if err := e.setGitResourceAuthorization(ctx, identity.OrganizationUUID, identity.WorkspaceUUID, match, req.Header); err != nil {
		return false, err
	}
	return true, nil
}

func (e *MITMEgress) setGitResourceAuthorization(ctx context.Context, organizationUUID, workspaceUUID string, resource *db.SessionResource, header http.Header) error {
	token, err := sessionresource.DecryptGitToken(ctx, e.env.secretSvc, secrets.ResourceBinding{
		OrganizationUUID: organizationUUID,
		WorkspaceUUID:    workspaceUUID,
	}, resource.SecretPayload)
	if err != nil {
		return gitResourceAuthorizationRejected(err)
	}
	// Anonymous resources must also discard client-supplied credentials.
	header.Del("Authorization")
	if token != "" {
		setGitSmartHTTPAuthorization(header, token)
	}
	return nil
}

func (e *MITMEgress) AuthorizeGitLease(ctx context.Context, grant gitlease.Grant, header http.Header) error {
	if e == nil || e.gitStore == nil {
		return gitResourceAuthorizationRejected(errGitResourceStoreUnavailable)
	}
	resources, err := e.gitStore.ListSessionResources(ctx, grant.WorkspaceUUID, grant.SessionExternalID)
	if err != nil {
		return err
	}
	for i := range resources {
		resource := &resources[i]
		if resource.ExternalID != grant.ResourceExternalID || resource.ResourceType != sessionresource.GitRepositoryType || resource.DeletedAt != nil {
			continue
		}
		spec, err := sessionresource.StoredGitRepositorySpec(resource.GitHubRepository)
		if err != nil {
			return gitResourceAuthorizationRejected(err)
		}
		if spec.URL != grant.RepositoryURL {
			break
		}
		return e.setGitResourceAuthorization(ctx, grant.OrganizationUUID, grant.WorkspaceUUID, resource, header)
	}
	return ErrGitLeaseRevoked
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
