package vaults

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/gitlease"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"
	"github.com/superduck-ai/open-managed-agents/internal/sessionresource"
)

type gitLeaseResourceStore struct {
	gitResourceStore
	resources []db.SessionResource
	err       error
}

func (s gitLeaseResourceStore) ListSessionResources(context.Context, string, string) ([]db.SessionResource, error) {
	return s.resources, s.err
}

func TestAuthorizeGitLease(t *testing.T) {
	const repositoryURL = "https://github.com/acme/widgets.git"
	service := newTestSecretsService(t)
	binding := secrets.ResourceBinding{OrganizationUUID: testInjectOrgUUID, WorkspaceUUID: testInjectWsUUID}
	sealed, err := sessionresource.EncryptGitToken(context.Background(), service, binding, "pat")
	if err != nil {
		t.Fatal(err)
	}
	resource := db.SessionResource{
		ExternalID: "sesrsc_1", ResourceType: sessionresource.GitRepositoryType, SecretPayload: sealed,
		GitHubRepository: &db.SessionResourceGitHubRepository{URL: repositoryURL, MountPath: "/workspace/widgets"},
	}
	grant := gitlease.Grant{
		OrganizationUUID: testInjectOrgUUID, WorkspaceUUID: testInjectWsUUID, SessionExternalID: "sesn_1",
		ResourceExternalID: "sesrsc_1", RepositoryURL: repositoryURL,
	}
	authorize := func(store gitLeaseResourceStore) (http.Header, error) {
		header := http.Header{"Authorization": {"Bearer client"}}
		egress := &MITMEgress{env: newEgressSubstitutor(nil, service, nil), gitStore: store}
		return header, egress.AuthorizeGitLease(context.Background(), grant, header)
	}

	deleted, moved, other, foreign := resource, resource, resource, resource
	now := time.Now()
	deleted.DeletedAt = &now
	moved.GitHubRepository = &db.SessionResourceGitHubRepository{URL: "https://github.com/acme/other.git", MountPath: "/workspace/widgets"}
	other.ExternalID = "sesrsc_2"
	for name, resources := range map[string][]db.SessionResource{
		"removed": nil, "deleted": {deleted}, "repository changed": {moved}, "another resource": {other},
	} {
		if _, err := authorize(gitLeaseResourceStore{resources: resources}); !errors.Is(err, ErrGitLeaseRevoked) {
			t.Errorf("%s: error = %v", name, err)
		}
	}
	storeFailure := errors.New("database down")
	if _, err := authorize(gitLeaseResourceStore{err: storeFailure}); !errors.Is(err, storeFailure) || errors.Is(err, ErrGitLeaseRevoked) {
		t.Errorf("store failure: %v", err)
	}
	foreign.SecretPayload = []byte(`{"envelope":{}}`)
	if _, err := authorize(gitLeaseResourceStore{resources: []db.SessionResource{foreign}}); !errors.Is(err, ErrGitResourceAuthorizationRejected) {
		t.Errorf("unreadable token: %v", err)
	}
	if err := (*MITMEgress)(nil).AuthorizeGitLease(context.Background(), grant, http.Header{}); err == nil {
		t.Error("unconfigured credentials accepted")
	}

	header, err := authorize(gitLeaseResourceStore{resources: []db.SessionResource{other, resource}})
	if err != nil {
		t.Fatal(err)
	}
	if want := "Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2:pat")); header.Get("Authorization") != want {
		t.Errorf("Authorization = %q", header.Get("Authorization"))
	}
	anonymous := resource
	anonymous.SecretPayload = nil
	header, err = authorize(gitLeaseResourceStore{resources: []db.SessionResource{anonymous}})
	if err != nil || header.Get("Authorization") != "" {
		t.Errorf("anonymous repository: header %q, error %v", header.Get("Authorization"), err)
	}
}
