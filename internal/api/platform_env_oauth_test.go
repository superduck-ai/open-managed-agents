package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	vaultsapi "github.com/superduck-ai/open-managed-agents/internal/vaults"
)

func TestNormalizeEnvOAuthRedirectURL(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		env       string
		console   string
		value     string
		wantError bool
	}{
		{name: "dev http", env: config.EnvironmentDev, value: "http://oma-dev-web.localhost/oauth/vault/env-success"},
		{name: "prod https", env: config.EnvironmentProd, value: "https://oma.example.test/oauth/vault/env-success"},
		{name: "prod http", env: config.EnvironmentProd, value: "http://oma.example.test/oauth/vault/env-success", wantError: true},
		{name: "console origin match", env: config.EnvironmentProd, console: "https://console.example.test", value: "https://console.example.test/oauth/vault/env-success"},
		{name: "console origin mismatch", env: config.EnvironmentProd, console: "https://console.example.test", value: "https://attacker.example.test/oauth/vault/env-success", wantError: true},
		{name: "console scheme mismatch", env: config.EnvironmentDev, console: "https://console.example.test", value: "http://console.example.test/oauth/vault/env-success", wantError: true},
		{name: "wrong path", env: config.EnvironmentProd, value: "https://oma.example.test/oauth/vault/success", wantError: true},
		{name: "non root path", env: config.EnvironmentDev, value: "http://oma-dev-web.localhost/oauth/vault/env-success/extra", wantError: true},
		{name: "query string", env: config.EnvironmentProd, value: "https://oma.example.test/oauth/vault/env-success?next=https://attacker.example.test", wantError: true},
		{name: "fragment", env: config.EnvironmentProd, value: "https://oma.example.test/oauth/vault/env-success#fragment", wantError: true},
		{name: "userinfo", env: config.EnvironmentProd, value: "https://user@oma.example.test/oauth/vault/env-success", wantError: true},
		{name: "relative", env: config.EnvironmentDev, value: "/oauth/vault/env-success", wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			server := &Server{cfg: config.Config{Env: test.env, Auth: config.AuthConfig{ConsoleURL: test.console}}}
			got, err := server.normalizeEnvOAuthRedirectURL(test.value)
			if test.wantError {
				if err == nil {
					t.Fatalf("redirect %q accepted as %q", test.value, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("redirect %q rejected: %v", test.value, err)
			}
			if got != test.value {
				t.Fatalf("redirect = %q, want %q", got, test.value)
			}
		})
	}
}

func TestEnvOAuthTokenHTTPClientDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()
	var replayed atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		replayed.Store(true)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"redirected"}`))
	}))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer source.Close()

	_, err := vaultsapi.ExchangeOAuthTokenEndpoint(context.Background(), envOAuthTokenHTTPClient, vaultsapi.OAuthTokenEndpointExchange{
		TokenEndpoint:           source.URL,
		ClientID:                "client",
		ClientSecret:            "secret",
		TokenEndpointAuthMethod: "client_secret_post",
		TokenEndpointEncoding:   "form",
		Form:                    url.Values{"grant_type": []string{"authorization_code"}, "code": []string{"code"}},
	})
	if err == nil {
		t.Fatal("token exchange followed the redirect")
	}
	if replayed.Load() {
		t.Fatal("token endpoint body was replayed to the redirect target")
	}
}

func TestEnvOAuthCredentialSaveErrors(t *testing.T) {
	for _, test := range []struct {
		err  error
		code string
	}{
		{db.ErrDuplicate, envOAuthErrorCredentialKeyConflict},
		{db.ErrLimitExceeded, envOAuthErrorCredentialLimit},
		{db.ErrVersionConflict, envOAuthErrorCredentialVersion},
		{db.ErrNotFound, envOAuthErrorCredentialUnavailable},
		{errors.New("存储故障"), envOAuthErrorCredentialSaveFailed},
	} {
		if got := envOAuthCredentialSaveErrorCode(test.err); got != test.code {
			t.Fatalf("错误码 = %s，期望 %s", got, test.code)
		}
	}
}

func TestEnvOAuthStartValidatesDisplayName(t *testing.T) {
	server := &Server{cfg: config.Config{Env: config.EnvironmentDev}}
	for _, length := range []int{255, 256} {
		body, err := json.Marshal(envOAuthVaultAuthStartRequest{
			ProviderID: "builtin:feishu", VaultID: "vlt_test", WorkspaceID: "default", SecretName: "TOKEN",
			DisplayName: strings.Repeat("名", length), RedirectURL: "http://oma.test/oauth/vault/env-success",
			Networking: &envOAuthNetworkingInput{Type: "unrestricted"},
		})
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(body)))
		recorder := httptest.NewRecorder()
		_, _, _, ok := server.decodeEnvOAuthStartRequest(recorder, request)
		if ok != (length == 255) {
			t.Fatalf("名称长度 %d，校验结果 %v", length, ok)
		}
	}
}

func TestEnvOAuthSecretNameRequiresExplicitReauthorization(t *testing.T) {
	credentials := []db.VaultCredential{{ExternalID: "vcrd_existing", CredentialKey: "TOKEN", AuthType: "env_oauth", Auth: json.RawMessage(`{"type":"env_oauth","provider":"builtin:feishu","secret_name":"TOKEN","placeholder":"oma_ph_test","networking":{"type":"unrestricted"},"injection_location":{"header":true,"body":false}}`)}}
	for _, tc := range []struct {
		name, secret, provider, target string
		want                           bool
	}{
		{"新变量", "NEW_TOKEN", "builtin:feishu", "", true},
		{"重复变量", "TOKEN", "builtin:feishu", "", false},
		{"重新授权", "TOKEN", "builtin:feishu", "vcrd_existing", true},
		{"错误凭证", "TOKEN", "builtin:feishu", "vcrd_other", false},
		{"错误服务方", "TOKEN", "custom:poap_example", "vcrd_existing", false},
		{"目标不存在", "NEW_TOKEN", "builtin:feishu", "vcrd_missing", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := envOAuthSecretNameAvailable(credentials, tc.secret, tc.provider, tc.target); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMergeStoredEnvOAuthCustomProvider(t *testing.T) {
	t.Parallel()

	stored := &vaultsapi.EnvOAuthCustomProvider{
		EnvOAuthProviderDefinition: vaultsapi.EnvOAuthProviderDefinition{
			Name:              "Internal OAuth",
			AuthorizeEndpoint: "https://auth.example.com/authorize",
			TokenEndpoint:     "https://auth.example.com/token",
			Scope:             "read",
			ClientID:          "client-1",
		},
		ClientSecret: "stored-secret",
	}

	t.Run("reject changed token_endpoint without secret", func(t *testing.T) {
		t.Parallel()
		req := &envOAuthVaultAuthStartRequest{
			CustomProvider: &vaultsapi.EnvOAuthCustomProvider{
				EnvOAuthProviderDefinition: vaultsapi.EnvOAuthProviderDefinition{
					Name:              "Internal OAuth",
					AuthorizeEndpoint: "https://auth.example.com/authorize",
					TokenEndpoint:     "https://evil.example.net/token",
					ClientID:          "client-1",
				},
			},
		}
		err := mergeStoredEnvOAuthCustomProvider(req, stored)
		if err == nil || !strings.Contains(err.Error(), "token_endpoint is immutable") {
			t.Fatalf("error = %v, want token_endpoint immutable", err)
		}
		if req.CustomProvider.ClientSecret != "" {
			t.Fatal("stored client secret leaked into rejected request")
		}
	})

	t.Run("reject changed token_endpoint even with new secret", func(t *testing.T) {
		t.Parallel()
		req := &envOAuthVaultAuthStartRequest{
			CustomProvider: &vaultsapi.EnvOAuthCustomProvider{
				EnvOAuthProviderDefinition: vaultsapi.EnvOAuthProviderDefinition{
					Name:              "Internal OAuth",
					AuthorizeEndpoint: "https://auth.example.com/authorize",
					TokenEndpoint:     "https://evil.example.net/token",
					ClientID:          "client-1",
				},
				ClientSecret: "new-secret",
			},
		}
		err := mergeStoredEnvOAuthCustomProvider(req, stored)
		if err == nil || !strings.Contains(err.Error(), "token_endpoint is immutable") {
			t.Fatalf("error = %v, want token_endpoint immutable", err)
		}
	})

	t.Run("reject changed authorize_endpoint", func(t *testing.T) {
		t.Parallel()
		req := &envOAuthVaultAuthStartRequest{
			CustomProvider: &vaultsapi.EnvOAuthCustomProvider{
				EnvOAuthProviderDefinition: vaultsapi.EnvOAuthProviderDefinition{
					Name:              "Internal OAuth",
					AuthorizeEndpoint: "https://evil.example.net/authorize",
					TokenEndpoint:     "https://auth.example.com/token",
					ClientID:          "client-1",
				},
			},
		}
		err := mergeStoredEnvOAuthCustomProvider(req, stored)
		if err == nil || !strings.Contains(err.Error(), "authorize_endpoint is immutable") {
			t.Fatalf("error = %v, want authorize_endpoint immutable", err)
		}
	})

	t.Run("reuse stored secret when endpoints and client_id match", func(t *testing.T) {
		t.Parallel()
		req := &envOAuthVaultAuthStartRequest{
			CustomProvider: &vaultsapi.EnvOAuthCustomProvider{
				EnvOAuthProviderDefinition: vaultsapi.EnvOAuthProviderDefinition{
					Name:              "Renamed",
					AuthorizeEndpoint: "https://AUTH.EXAMPLE.COM:443/authorize",
					TokenEndpoint:     "https://AUTH.EXAMPLE.COM:443/token",
					Scope:             "read write",
					ClientID:          "client-1",
				},
			},
		}
		if err := mergeStoredEnvOAuthCustomProvider(req, stored); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if req.CustomProvider.ClientSecret != "stored-secret" {
			t.Fatalf("client secret = %q, want stored-secret", req.CustomProvider.ClientSecret)
		}
	})

	t.Run("do not reuse stored secret when client_id changes", func(t *testing.T) {
		t.Parallel()
		req := &envOAuthVaultAuthStartRequest{
			CustomProvider: &vaultsapi.EnvOAuthCustomProvider{
				EnvOAuthProviderDefinition: vaultsapi.EnvOAuthProviderDefinition{
					Name:              "Internal OAuth",
					AuthorizeEndpoint: "https://auth.example.com/authorize",
					TokenEndpoint:     "https://auth.example.com/token",
					ClientID:          "client-2",
				},
			},
		}
		if err := mergeStoredEnvOAuthCustomProvider(req, stored); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if req.CustomProvider.ClientSecret != "" {
			t.Fatalf("client secret = %q, want empty", req.CustomProvider.ClientSecret)
		}
	})
}
