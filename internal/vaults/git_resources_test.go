package vaults

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"
	"github.com/superduck-ai/open-managed-agents/internal/sessionresource"
)

type fakeGitResourceStore struct {
	resources []db.SessionResource
	parent    db.CodeSessionCredentialContext
	session   db.Session
	found     bool
	err       error
}

func (f *fakeGitResourceStore) GetCodeSessionCredentialContextForIssue(context.Context, string, string, string) (db.CodeSessionCredentialContext, error) {
	if f.err != nil {
		return db.CodeSessionCredentialContext{}, f.err
	}
	return f.parent, nil
}

func (f *fakeGitResourceStore) GetSession(context.Context, string, string) (db.Session, bool, error) {
	if f.err != nil {
		return db.Session{}, false, f.err
	}
	return f.session, f.found, nil
}

func (f *fakeGitResourceStore) ListSessionResources(context.Context, string, string) ([]db.SessionResource, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.resources, nil
}

type scopedGitCredentialStore struct {
	fakeCredentialStore
	requestedVaultIDs [][]string
	scopeErrs         []error
}

func (s *scopedGitCredentialStore) GetCodeSessionCredentialScope(ctx context.Context, codeSessionExternalID, organizationUUID, workspaceUUID string) (db.CredentialScope, error) {
	s.vaultIDCalls++
	if len(s.scopeErrs) > 0 {
		err := s.scopeErrs[0]
		s.scopeErrs = s.scopeErrs[1:]
		if err != nil {
			return db.CredentialScope{}, err
		}
	}
	scope := s.scope
	scope.VaultIDs = append([]string(nil), s.vaultIDs...)
	return scope, nil
}

func (s *scopedGitCredentialStore) ListActiveVaultCredentialsForVaultIDs(ctx context.Context, workspaceUUID string, vaultIDs []string) ([]db.VaultCredential, error) {
	s.requestedVaultIDs = append(s.requestedVaultIDs, append([]string(nil), vaultIDs...))
	return s.fakeCredentialStore.ListActiveVaultCredentialsForVaultIDs(ctx, workspaceUUID, vaultIDs)
}

func newTestGitResourceEgress(
	t *testing.T,
	svc *secrets.Service,
	credStore *scopedGitCredentialStore,
	oauthResolver *envOAuthTokenResolver,
	resources []db.SessionResource,
) *MITMEgress {
	t.Helper()
	substitutor := newEgressSubstitutor(credStore, svc, nil)
	substitutor.setEnvOAuthTokens(oauthResolver)
	egress := newMITMEgressForTest(substitutor, nil)
	egress.gitStore = &fakeGitResourceStore{
		parent: db.CodeSessionCredentialContext{
			PublicSessionUUID:       "sesn_uuid_1",
			PublicSessionExternalID: "sesn_1",
		},
		session: db.Session{
			UUID:             "sesn_uuid_1",
			ExternalID:       "sesn_1",
			OrganizationUUID: testInjectOrgUUID,
			Status:           "running",
		},
		found:     true,
		resources: resources,
	}
	return egress
}

func testGitResource(t *testing.T, svc *secrets.Service, repoURL, staticToken string) db.SessionResource {
	t.Helper()
	payload, err := sessionresource.EncryptGitToken(context.Background(), svc, secrets.ResourceBinding{
		OrganizationUUID: testInjectOrgUUID,
		WorkspaceUUID:    testInjectWsUUID,
	}, staticToken)
	if err != nil {
		t.Fatalf("EncryptGitToken: %v", err)
	}
	return db.SessionResource{
		ResourceType: "github_repository",
		GitHubRepository: &db.SessionResourceGitHubRepository{
			URL:       repoURL,
			MountPath: "/workspace/repo",
		},
		SecretPayload: payload,
	}
}

func sealedPersonalEnvOAuthCredential(
	t *testing.T,
	svc *secrets.Service,
	vaultID string,
	credID string,
	provider string,
	secretName string,
	networkingType string,
	allowedHosts []string,
	accessToken string,
	refreshToken string,
	expiresAt *string,
) db.VaultCredential {
	t.Helper()
	networking := map[string]any{"type": networkingType}
	if networkingType == "limited" {
		networking["allowed_hosts"] = allowedHosts
	}
	auth, err := json.Marshal(map[string]any{
		"type":               "env_oauth",
		"provider":           provider,
		"secret_name":        secretName,
		"placeholder":        "oma_ph_" + credID,
		"networking":         networking,
		"injection_location": map[string]any{"header": true, "body": false},
		"expires_at":         expiresAt,
		"has_refresh_token":  refreshToken != "",
	})
	if err != nil {
		t.Fatalf("marshal auth: %v", err)
	}
	secret, err := json.Marshal(map[string]any{
		"type":          "env_oauth",
		"access_token":  accessToken,
		"refresh_token": refreshToken,
	})
	if err != nil {
		t.Fatalf("marshal secret: %v", err)
	}
	credential := db.VaultCredential{
		OrganizationUUID: testInjectOrgUUID,
		WorkspaceUUID:    testInjectWsUUID,
		VaultExternalID:  vaultID,
		ExternalID:       credID,
		AuthType:         "env_oauth",
		CredentialKey:    secretName,
		Auth:             auth,
		SecretPayload:    secret,
	}
	if err := SealCredentialSecret(context.Background(), svc, &credential); err != nil {
		t.Fatalf("seal: %v", err)
	}
	return credential
}

func testEgressSession() EgressSession {
	return EgressSession{
		CodeSessionExternalID: "cse_test",
		OrganizationUUID:      testInjectOrgUUID,
		WorkspaceUUID:         testInjectWsUUID,
	}
}

func TestAuthorizeGitResourceStaticTokenNeverFallsBackToVault(t *testing.T) {
	t.Parallel()
	svc := newTestSecretsService(t)
	personalOAuth := sealedPersonalEnvOAuthCredential(t, svc, "vlt_personal", "cred_gitlab", "custom:gitlab", "GITLAB_OAUTH_TOKEN", "limited", []string{"gitlab.gz.cvte.cn"}, "oauth-personal", "", nil)
	sharedEnv := sealedEnvCredential(t, svc, "GITLAB_TOKEN", "oma_ph_shared", "gitlab.gz.cvte.cn", "env-shared")
	credStore := &scopedGitCredentialStore{
		fakeCredentialStore: fakeCredentialStore{
			scope:       db.CredentialScope{OAuthVaultID: "vlt_personal", PinBindings: true},
			vaultIDs:    []string{"vlt_personal", "vlt_shared"},
			credentials: []db.VaultCredential{personalOAuth, sharedEnv},
		},
	}
	resource := testGitResource(t, svc, "https://gitlab.gz.cvte.cn/sspc/pbs/ds/chatdata-scope.git", "glpat-static")
	egress := newTestGitResourceEgress(t, svc, credStore, newEnvOAuthTokenResolver(credStore, svc, nil, nil), []db.SessionResource{resource})

	req := newHTTPRequest(t, http.MethodPost, "https://gitlab.gz.cvte.cn/sspc/pbs/ds/chatdata-scope.git/git-receive-pack", nil)
	req.Header.Set("Authorization", "Bearer attacker")
	_, err := egress.Prepare(context.Background(), testEgressSession(), "gitlab.gz.cvte.cn:443", req, http.DefaultTransport)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if got := req.Header.Get("Authorization"); got != oauth2Basic("glpat-static") {
		t.Fatalf("Authorization = %q, want static Basic token", got)
	}
	if credStore.vaultIDCalls != 0 || credStore.credentialCalls != 0 {
		t.Fatalf("static repository touched vault: scopeCalls=%d credCalls=%d", credStore.vaultIDCalls, credStore.credentialCalls)
	}
}

func TestAuthorizeGitResourceEmptyStaticUsesPersonalLimitedEnvOAuth(t *testing.T) {
	t.Parallel()
	svc := newTestSecretsService(t)
	steamOAuth := sealedPersonalEnvOAuthCredential(t, svc, "vlt_personal", "cred_steam", "custom:steam", "STEAM_OAUTH_TOKEN", "limited", []string{"steam.gz.cvte.cn"}, "steam-token", "", nil)
	gitlabOAuth := sealedPersonalEnvOAuthCredential(t, svc, "vlt_personal", "cred_gitlab", "custom:gitlab", "GITLAB_OAUTH_TOKEN", "limited", []string{"gitlab.gz.cvte.cn"}, "gitlab-personal-token", "", nil)
	sharedGitlab := sealedPersonalEnvOAuthCredential(t, svc, "vlt_shared", "cred_shared_gitlab", "custom:gitlab", "SHARED_GITLAB_TOKEN", "limited", []string{"gitlab.gz.cvte.cn"}, "gitlab-shared-token", "", nil)
	personalEnv := sealedEnvCredential(t, svc, "GITLAB_PAT", "oma_ph_pat", "gitlab.gz.cvte.cn", "env-pat")
	personalEnv.VaultExternalID = "vlt_personal"

	credStore := &scopedGitCredentialStore{
		fakeCredentialStore: fakeCredentialStore{
			scope:       db.CredentialScope{OAuthVaultID: "vlt_personal", PinBindings: true},
			vaultIDs:    []string{"vlt_personal", "vlt_shared"},
			credentials: []db.VaultCredential{steamOAuth, sharedGitlab, personalEnv, gitlabOAuth},
		},
	}
	resource := testGitResource(t, svc, "https://gitlab.gz.cvte.cn/sspc/pbs/ds/chatdata-scope.git", "")
	egress := newTestGitResourceEgress(t, svc, credStore, newEnvOAuthTokenResolver(credStore, svc, nil, nil), []db.SessionResource{resource})

	cases := []struct {
		name   string
		method string
		url    string
	}{
		{name: "fetch refs", method: http.MethodGet, url: "https://gitlab.gz.cvte.cn/sspc/pbs/ds/chatdata-scope.git/info/refs?service=git-upload-pack"},
		{name: "fetch pack", method: http.MethodPost, url: "https://gitlab.gz.cvte.cn/sspc/pbs/ds/chatdata-scope.git/git-upload-pack"},
		{name: "push refs", method: http.MethodGet, url: "https://gitlab.gz.cvte.cn/sspc/pbs/ds/chatdata-scope.git/info/refs?service=git-receive-pack"},
		{name: "push pack", method: http.MethodPost, url: "https://gitlab.gz.cvte.cn/sspc/pbs/ds/chatdata-scope.git/git-receive-pack"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := newHTTPRequest(t, tc.method, tc.url, nil)
			req.Header.Set("Authorization", "Bearer sandbox-spoofed")
			if _, err := egress.Prepare(context.Background(), testEgressSession(), "gitlab.gz.cvte.cn:443", req, http.DefaultTransport); err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			if got := req.Header.Get("Authorization"); got != oauth2Basic("gitlab-personal-token") {
				t.Fatalf("Authorization = %q, want personal GitLab Basic token", got)
			}
		})
	}
	for _, ids := range credStore.requestedVaultIDs {
		if !slices.Equal(ids, []string{"vlt_personal"}) {
			t.Fatalf("requested vault IDs = %v, want [vlt_personal]", ids)
		}
	}
}

func TestAuthorizeGitResourceEmptyStaticRefreshesAndRechecksNetworking(t *testing.T) {
	t.Parallel()
	past := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)

	t.Run("refresh succeeds", func(t *testing.T) {
		svc := newTestSecretsService(t)
		expired := sealedPersonalEnvOAuthCredential(t, svc, "vlt_personal", "cred_gitlab", "custom:gitlab", "GITLAB_OAUTH_TOKEN", "limited", []string{"gitlab.gz.cvte.cn"}, "stale-token", "refresh-1", &past)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "refreshed-gitlab-token",
				"refresh_token": "refresh-2",
				"expires_in":    7200,
			})
		}))
		defer server.Close()
		credStore := &scopedGitCredentialStore{
			fakeCredentialStore: fakeCredentialStore{
				scope:       db.CredentialScope{OAuthVaultID: "vlt_personal", PinBindings: true},
				vaultIDs:    []string{"vlt_personal"},
				credentials: []db.VaultCredential{expired},
				get:         expired,
			},
		}
		resolver := newEnvOAuthTokenResolver(credStore, svc, nil, nil).
			withHTTPClient(server.Client()).
			withProviders(fakeEnvOAuthProviderResolver{snapshot: EnvOAuthProviderSnapshot{
				ProviderKey:             "custom:gitlab",
				TokenEndpoint:           server.URL,
				ClientID:                "client-id",
				ClientSecret:            "client-secret",
				TokenEndpointAuthMethod: "client_secret_post",
				TokenEndpointEncoding:   "form",
			}})
		resource := testGitResource(t, svc, "https://gitlab.gz.cvte.cn/sspc/pbs/ds/chatdata-scope.git", "")
		egress := newTestGitResourceEgress(t, svc, credStore, resolver, []db.SessionResource{resource})

		req := newHTTPRequest(t, http.MethodPost, "https://gitlab.gz.cvte.cn/sspc/pbs/ds/chatdata-scope.git/git-receive-pack", nil)
		if _, err := egress.Prepare(context.Background(), testEgressSession(), "gitlab.gz.cvte.cn:443", req, http.DefaultTransport); err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if got := req.Header.Get("Authorization"); got != oauth2Basic("refreshed-gitlab-token") {
			t.Fatalf("Authorization = %q, want refreshed Basic token", got)
		}
		if credStore.updateCalls != 1 {
			t.Fatalf("updateCalls = %d, want 1", credStore.updateCalls)
		}
	})

	t.Run("refresh tightens networking", func(t *testing.T) {
		svc := newTestSecretsService(t)
		expired := sealedPersonalEnvOAuthCredential(t, svc, "vlt_personal", "cred_gitlab", "custom:gitlab", "GITLAB_OAUTH_TOKEN", "limited", []string{"gitlab.gz.cvte.cn"}, "stale-token", "refresh-1", &past)
		latest := sealedPersonalEnvOAuthCredential(t, svc, "vlt_personal", "cred_gitlab", "custom:gitlab", "GITLAB_OAUTH_TOKEN", "limited", []string{"other.gz.cvte.cn"}, "other-host-token", "refresh-1", nil)
		credStore := &scopedGitCredentialStore{
			fakeCredentialStore: fakeCredentialStore{
				scope:       db.CredentialScope{OAuthVaultID: "vlt_personal", PinBindings: true},
				vaultIDs:    []string{"vlt_personal"},
				credentials: []db.VaultCredential{expired},
				get:         latest,
			},
		}
		resource := testGitResource(t, svc, "https://gitlab.gz.cvte.cn/sspc/pbs/ds/chatdata-scope.git", "")
		egress := newTestGitResourceEgress(t, svc, credStore, newEnvOAuthTokenResolver(credStore, svc, nil, nil), []db.SessionResource{resource})

		req := newHTTPRequest(t, http.MethodGet, "https://gitlab.gz.cvte.cn/sspc/pbs/ds/chatdata-scope.git/info/refs?service=git-upload-pack", nil)
		if _, err := egress.Prepare(context.Background(), testEgressSession(), "gitlab.gz.cvte.cn:443", req, http.DefaultTransport); err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if got := req.Header.Get("Authorization"); got != "" {
			t.Fatalf("Authorization = %q, want empty after networking tightened", got)
		}
	})

	t.Run("refresh sees archived credential", func(t *testing.T) {
		svc := newTestSecretsService(t)
		expired := sealedPersonalEnvOAuthCredential(t, svc, "vlt_personal", "cred_gitlab", "custom:gitlab", "GITLAB_OAUTH_TOKEN", "limited", []string{"gitlab.gz.cvte.cn"}, "stale-token", "refresh-1", &past)
		archived := sealedPersonalEnvOAuthCredential(t, svc, "vlt_personal", "cred_gitlab", "custom:gitlab", "GITLAB_OAUTH_TOKEN", "limited", []string{"gitlab.gz.cvte.cn"}, "archived-token", "refresh-1", nil)
		archivedAt := time.Now().UTC()
		archived.ArchivedAt = &archivedAt
		credStore := &scopedGitCredentialStore{
			fakeCredentialStore: fakeCredentialStore{
				scope:       db.CredentialScope{OAuthVaultID: "vlt_personal", PinBindings: true},
				vaultIDs:    []string{"vlt_personal"},
				credentials: []db.VaultCredential{expired},
				get:         archived,
			},
		}
		resource := testGitResource(t, svc, "https://gitlab.gz.cvte.cn/sspc/pbs/ds/chatdata-scope.git", "")
		egress := newTestGitResourceEgress(t, svc, credStore, newEnvOAuthTokenResolver(credStore, svc, nil, nil), []db.SessionResource{resource})

		req := newHTTPRequest(t, http.MethodGet, "https://gitlab.gz.cvte.cn/sspc/pbs/ds/chatdata-scope.git/info/refs?service=git-upload-pack", nil)
		if _, err := egress.Prepare(context.Background(), testEgressSession(), "gitlab.gz.cvte.cn:443", req, http.DefaultTransport); err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if got := req.Header.Get("Authorization"); got != "" {
			t.Fatalf("Authorization = %q, want empty for archived credential", got)
		}
	})
}

func TestAuthorizeGitResourceEmptyStaticSafetyBoundaries(t *testing.T) {
	t.Parallel()
	svc := newTestSecretsService(t)
	past := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)

	t.Run("permanent refresh failure fails closed", func(t *testing.T) {
		expired := sealedPersonalEnvOAuthCredential(t, svc, "vlt_personal", "cred_gitlab", "custom:gitlab", "GITLAB_OAUTH_TOKEN", "limited", []string{"gitlab.gz.cvte.cn"}, "stale", "", &past)
		credStore := &scopedGitCredentialStore{
			fakeCredentialStore: fakeCredentialStore{
				scope:       db.CredentialScope{OAuthVaultID: "vlt_personal", PinBindings: true},
				vaultIDs:    []string{"vlt_personal"},
				credentials: []db.VaultCredential{expired},
				get:         expired,
			},
		}
		resource := testGitResource(t, svc, "https://gitlab.gz.cvte.cn/sspc/pbs/ds/chatdata-scope.git", "")
		egress := newTestGitResourceEgress(t, svc, credStore, newEnvOAuthTokenResolver(credStore, svc, nil, nil), []db.SessionResource{resource})

		req := newHTTPRequest(t, http.MethodPost, "https://gitlab.gz.cvte.cn/sspc/pbs/ds/chatdata-scope.git/git-upload-pack", nil)
		_, err := egress.Prepare(context.Background(), testEgressSession(), "gitlab.gz.cvte.cn:443", req, http.DefaultTransport)
		if !errors.Is(err, ErrGitResourceAuthorizationRejected) || !errors.Is(err, ErrEnvOAuthReauthorizationRequired) {
			t.Fatalf("err = %v", err)
		}
		if got := GitResourceAuthorizationPublicMessage(err); got != GitResourceOAuthReauthorizationPublicMessage {
			t.Fatalf("public message = %q", got)
		}
	})

	t.Run("multiple matching limited credentials fail closed", func(t *testing.T) {
		first := sealedPersonalEnvOAuthCredential(t, svc, "vlt_personal", "cred_a", "custom:gitlab_a", "GITLAB_A", "limited", []string{"gitlab.gz.cvte.cn"}, "tok-a", "", nil)
		second := sealedPersonalEnvOAuthCredential(t, svc, "vlt_personal", "cred_b", "custom:gitlab_b", "GITLAB_B", "limited", []string{"*.gz.cvte.cn"}, "tok-b", "", nil)
		credStore := &scopedGitCredentialStore{
			fakeCredentialStore: fakeCredentialStore{
				scope:       db.CredentialScope{OAuthVaultID: "vlt_personal", PinBindings: true},
				vaultIDs:    []string{"vlt_personal"},
				credentials: []db.VaultCredential{first, second},
			},
		}
		resource := testGitResource(t, svc, "https://gitlab.gz.cvte.cn/sspc/pbs/ds/chatdata-scope.git", "")
		egress := newTestGitResourceEgress(t, svc, credStore, newEnvOAuthTokenResolver(credStore, svc, nil, nil), []db.SessionResource{resource})

		req := newHTTPRequest(t, http.MethodPost, "https://gitlab.gz.cvte.cn/sspc/pbs/ds/chatdata-scope.git/git-upload-pack", nil)
		_, err := egress.Prepare(context.Background(), testEgressSession(), "gitlab.gz.cvte.cn:443", req, http.DefaultTransport)
		if !errors.Is(err, ErrGitResourceAuthorizationRejected) || !errors.Is(err, ErrGitResourcePersonalOAuthAmbiguous) {
			t.Fatalf("err = %v", err)
		}
		if got := GitResourceAuthorizationPublicMessage(err); got != GitResourceOAuthAmbiguousPublicMessage {
			t.Fatalf("public message = %q", got)
		}
	})

	t.Run("unrestricted credential is ignored", func(t *testing.T) {
		unrestricted := sealedPersonalEnvOAuthCredential(t, svc, "vlt_personal", "cred_unrestricted", "custom:steam", "STEAM_TOKEN", "unrestricted", nil, "steam-token", "", nil)
		credStore := &scopedGitCredentialStore{
			fakeCredentialStore: fakeCredentialStore{
				scope:       db.CredentialScope{OAuthVaultID: "vlt_personal", PinBindings: true},
				vaultIDs:    []string{"vlt_personal"},
				credentials: []db.VaultCredential{unrestricted},
			},
		}
		resource := testGitResource(t, svc, "https://github.com/octocat/Hello-World.git", "")
		egress := newTestGitResourceEgress(t, svc, credStore, newEnvOAuthTokenResolver(credStore, svc, nil, nil), []db.SessionResource{resource})

		req := newHTTPRequest(t, http.MethodGet, "https://github.com/octocat/Hello-World.git/info/refs?service=git-upload-pack", nil)
		req.Header.Set("Authorization", "Bearer sandbox")
		if _, err := egress.Prepare(context.Background(), testEgressSession(), "github.com:443", req, http.DefaultTransport); err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if got := req.Header.Get("Authorization"); got != "" {
			t.Fatalf("Authorization = %q, want anonymous", got)
		}
	})

	t.Run("missing or unmounted personal vault stays anonymous", func(t *testing.T) {
		sharedGitlab := sealedPersonalEnvOAuthCredential(t, svc, "vlt_shared", "cred_shared", "custom:gitlab", "GITLAB_SHARED", "limited", []string{"gitlab.gz.cvte.cn"}, "shared-token", "", nil)
		for _, tc := range []struct {
			name     string
			oauthID  string
			vaultIDs []string
		}{
			{name: "no oauth vault id", oauthID: "", vaultIDs: []string{"vlt_shared"}},
			{name: "oauth vault not mounted", oauthID: "vlt_other", vaultIDs: []string{"vlt_shared"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				credStore := &scopedGitCredentialStore{
					fakeCredentialStore: fakeCredentialStore{
						scope:       db.CredentialScope{OAuthVaultID: tc.oauthID, PinBindings: true},
						vaultIDs:    tc.vaultIDs,
						credentials: []db.VaultCredential{sharedGitlab},
					},
				}
				resource := testGitResource(t, svc, "https://gitlab.gz.cvte.cn/sspc/pbs/ds/chatdata-scope.git", "")
				egress := newTestGitResourceEgress(t, svc, credStore, newEnvOAuthTokenResolver(credStore, svc, nil, nil), []db.SessionResource{resource})

				req := newHTTPRequest(t, http.MethodGet, "https://gitlab.gz.cvte.cn/sspc/pbs/ds/chatdata-scope.git/info/refs?service=git-upload-pack", nil)
				req.Header.Set("Authorization", "Bearer sandbox")
				if _, err := egress.Prepare(context.Background(), testEgressSession(), "gitlab.gz.cvte.cn:443", req, http.DefaultTransport); err != nil {
					t.Fatalf("Prepare: %v", err)
				}
				if got := req.Header.Get("Authorization"); got != "" || credStore.credentialCalls != 0 {
					t.Fatalf("Authorization = %q, credentialCalls = %d, want anonymous without lookup", got, credStore.credentialCalls)
				}
			})
		}
	})

	t.Run("no matching personal oauth stays anonymous", func(t *testing.T) {
		credStore := &scopedGitCredentialStore{
			fakeCredentialStore: fakeCredentialStore{
				scope:       db.CredentialScope{OAuthVaultID: "vlt_personal", PinBindings: true},
				vaultIDs:    []string{"vlt_personal"},
				credentials: nil,
			},
		}
		resource := testGitResource(t, svc, "https://gitlab.gz.cvte.cn/sspc/pbs/ds/chatdata-scope.git", "")
		egress := newTestGitResourceEgress(t, svc, credStore, newEnvOAuthTokenResolver(credStore, svc, nil, nil), []db.SessionResource{resource})

		req := newHTTPRequest(t, http.MethodGet, "https://gitlab.gz.cvte.cn/sspc/pbs/ds/chatdata-scope.git/info/refs?service=git-upload-pack", nil)
		req.Header.Set("Authorization", "Bearer sandbox")
		if _, err := egress.Prepare(context.Background(), testEgressSession(), "gitlab.gz.cvte.cn:443", req, http.DefaultTransport); err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if got := req.Header.Get("Authorization"); got != "" {
			t.Fatalf("Authorization = %q, want anonymous", got)
		}
		if credStore.vaultIDCalls != 2 {
			t.Fatalf("vaultIDCalls = %d, want 2 for pinned zero-match revalidation", credStore.vaultIDCalls)
		}
	})

	t.Run("pinned vault archived before credential lookup fails closed", func(t *testing.T) {
		credStore := &scopedGitCredentialStore{
			fakeCredentialStore: fakeCredentialStore{
				scope:       db.CredentialScope{OAuthVaultID: "vlt_personal", PinBindings: true},
				vaultIDs:    []string{"vlt_personal"},
				credentials: nil,
			},
			scopeErrs: []error{nil, db.ErrInvalidState},
		}
		resource := testGitResource(t, svc, "https://gitlab.gz.cvte.cn/sspc/pbs/ds/chatdata-scope.git", "")
		egress := newTestGitResourceEgress(t, svc, credStore, newEnvOAuthTokenResolver(credStore, svc, nil, nil), []db.SessionResource{resource})

		req := newHTTPRequest(t, http.MethodGet, "https://gitlab.gz.cvte.cn/sspc/pbs/ds/chatdata-scope.git/info/refs?service=git-upload-pack", nil)
		req.Header.Set("Authorization", "Bearer sandbox")
		_, err := egress.Prepare(context.Background(), testEgressSession(), "gitlab.gz.cvte.cn:443", req, http.DefaultTransport)
		if !errors.Is(err, ErrGitResourceAuthorizationRejected) || !errors.Is(err, db.ErrInvalidState) {
			t.Fatalf("err = %v, want ErrGitResourceAuthorizationRejected wrapping ErrInvalidState", err)
		}
	})
}

func TestMITMEgressPrepareGitSmartHTTPSupportsEnvOAuth(t *testing.T) {
	t.Parallel()
	svc := newTestSecretsService(t)
	past := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	expired := sealedPersonalEnvOAuthCredential(t, svc, "vlt_personal", "cred_gitlab", "custom:gitlab", "GITLAB_OAUTH_TOKEN", "limited", []string{"gitlab.gz.cvte.cn"}, "stale-token", "refresh-1", &past)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "fresh-unmatched-token",
			"refresh_token": "refresh-2",
			"expires_in":    3600,
		})
	}))
	defer server.Close()

	store := &fakeCredentialStore{
		vaultIDs:    []string{"vlt_personal"},
		credentials: []db.VaultCredential{expired},
		get:         expired,
	}
	substitutor := newEgressSubstitutor(store, svc, nil)
	substitutor.setEnvOAuthTokens(newEnvOAuthTokenResolver(store, svc, nil, nil).
		withHTTPClient(server.Client()).
		withProviders(fakeEnvOAuthProviderResolver{snapshot: EnvOAuthProviderSnapshot{
			ProviderKey:             "custom:gitlab",
			TokenEndpoint:           server.URL,
			ClientID:                "client-id",
			ClientSecret:            "client-secret",
			TokenEndpointAuthMethod: "client_secret_post",
			TokenEndpointEncoding:   "form",
		}}))
	egress := newMITMEgressForTest(substitutor, nil)

	req := newHTTPRequest(t, http.MethodPost, "https://gitlab.gz.cvte.cn/other/repo.git/git-receive-pack", nil)
	if _, err := egress.Prepare(context.Background(), testEgressSession(), "gitlab.gz.cvte.cn:443", req, http.DefaultTransport); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if got := req.Header.Get("Authorization"); got != oauth2Basic("fresh-unmatched-token") {
		t.Fatalf("Authorization = %q, want refreshed env_oauth Basic token", got)
	}

	t.Run("ignores unrestricted env_oauth", func(t *testing.T) {
		unrestricted := sealedPersonalEnvOAuthCredential(t, svc, "vlt_personal", "cred_steam", "custom:steam", "STEAM_TOKEN", "unrestricted", nil, "steam-stale", "", &past)
		unrestrictedStore := &fakeCredentialStore{
			vaultIDs:    []string{"vlt_personal"},
			credentials: []db.VaultCredential{unrestricted},
			get:         unrestricted,
		}
		unrestrictedSub := newEgressSubstitutor(unrestrictedStore, svc, nil)
		unrestrictedSub.setEnvOAuthTokens(newEnvOAuthTokenResolver(unrestrictedStore, svc, nil, nil))
		unrestrictedEgress := newMITMEgressForTest(unrestrictedSub, nil)

		publicReq := newHTTPRequest(t, http.MethodGet, "https://github.com/octocat/Hello-World.git/info/refs?service=git-upload-pack", nil)
		if _, err := unrestrictedEgress.Prepare(context.Background(), testEgressSession(), "github.com:443", publicReq, http.DefaultTransport); err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if got := publicReq.Header.Get("Authorization"); got != "" {
			t.Fatalf("Authorization = %q, want empty for unrestricted env_oauth", got)
		}
	})

	t.Run("reauthorization message preserved", func(t *testing.T) {
		stale := sealedPersonalEnvOAuthCredential(t, svc, "vlt_personal", "cred_gitlab", "custom:gitlab", "GITLAB_OAUTH_TOKEN", "limited", []string{"gitlab.gz.cvte.cn"}, "stale", "", &past)
		staleStore := &fakeCredentialStore{
			vaultIDs:    []string{"vlt_personal"},
			credentials: []db.VaultCredential{stale},
			get:         stale,
		}
		staleSub := newEgressSubstitutor(staleStore, svc, nil)
		staleSub.setEnvOAuthTokens(newEnvOAuthTokenResolver(staleStore, svc, nil, nil))
		staleEgress := newMITMEgressForTest(staleSub, nil)

		staleReq := newHTTPRequest(t, http.MethodPost, "https://gitlab.gz.cvte.cn/other/repo.git/git-upload-pack", nil)
		_, err := staleEgress.Prepare(context.Background(), testEgressSession(), "gitlab.gz.cvte.cn:443", staleReq, http.DefaultTransport)
		if !errors.Is(err, ErrSubstitutionRejected) || !errors.Is(err, ErrEnvOAuthReauthorizationRequired) {
			t.Fatalf("err = %v", err)
		}
		if got := SubstitutionPublicMessage(err); got != EnvOAuthReauthorizationPublicMessage {
			t.Fatalf("public message = %q, want %q", got, EnvOAuthReauthorizationPublicMessage)
		}
	})
}
