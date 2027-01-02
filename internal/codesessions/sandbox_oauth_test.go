package codesessions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/vaults"
)

type sandboxOAuthDirectory struct {
	providers []vaults.EnvOAuthProviderSnapshot
}

func (d sandboxOAuthDirectory) ListProviders(context.Context) ([]vaults.EnvOAuthProviderSnapshot, error) {
	return d.providers, nil
}
func (d sandboxOAuthDirectory) ResolveEnvOAuthProvider(_ context.Context, key string) (vaults.EnvOAuthProviderSnapshot, error) {
	for _, p := range d.providers {
		if p.ProviderKey == key {
			return p, nil
		}
	}
	return vaults.EnvOAuthProviderSnapshot{}, vaults.ErrEnvOAuthProviderUnavailable
}

func TestSandboxOAuthMatchesConfiguredClient(t *testing.T) {
	provider := vaults.EnvOAuthProviderSnapshot{ProviderKey: "custom:catalog", Enabled: true, Configured: true, DefaultSecretName: "CATALOG_TOKEN", DefaultAllowedHosts: []string{"catalog.example"}}
	input := OAuthRequest{Kind: "env_oauth", SecretName: "CATALOG_TOKEN", TargetHost: "catalog.example"}
	wildcard := provider
	wildcard.DefaultAllowedHosts = []string{"*.example"}
	withPort := provider
	withPort.DefaultAllowedHosts = []string{"catalog.example:443"}
	disabled := provider
	disabled.Enabled = false
	for _, test := range []struct {
		name      string
		providers []vaults.EnvOAuthProviderSnapshot
		workspace string
		valid     bool
	}{
		{"唯一客户端", []vaults.EnvOAuthProviderSnapshot{provider}, "workspace", true},
		{"通配域名", []vaults.EnvOAuthProviderSnapshot{wildcard}, "workspace", true},
		{"拒绝端口", []vaults.EnvOAuthProviderSnapshot{withPort}, "workspace", false},
		{"已停用客户端", []vaults.EnvOAuthProviderSnapshot{disabled}, "workspace", false},
		{"没有客户端", nil, "workspace", false},
		{"多个客户端", []vaults.EnvOAuthProviderSnapshot{provider, provider}, "workspace", false},
		{"平台客户端跨工作区", []vaults.EnvOAuthProviderSnapshot{provider}, "other", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := &Handler{envOAuthProviders: sandboxOAuthDirectory{test.providers}}
			got, err := h.resolveSandboxOAuthProvider(t.Context(), input, nil, EnvOAuthAccess{})
			if (err == nil) != test.valid || test.valid && got.ProviderKey != provider.ProviderKey {
				t.Fatalf("客户端匹配错误：%v", err)
			}
		})
	}
}

func TestSandboxOAuthPolicyFailureLogsCause(t *testing.T) {
	var logs bytes.Buffer
	s := Service{logger: slog.New(slog.NewJSONHandler(&logs, nil))}
	cause := errors.New("channel lookup failed")
	s.WithEnvOAuthProviderPolicy(func(context.Context, db.CodeSession) (EnvOAuthAccess, error) {
		return EnvOAuthAccess{}, cause
	})
	_, err := s.envOAuthAccess(t.Context(), db.CodeSession{ExternalID: "cse_test"})
	if err != errChannelOAuthUnavailable {
		t.Fatalf("unexpected public error: %v", err)
	}
	var record map[string]any
	if err := json.Unmarshal(logs.Bytes(), &record); err != nil {
		t.Fatalf("expected one JSON log record: %v", err)
	}
	if record["level"] != "ERROR" || record["code_session_id"] != "cse_test" || record["error"] != cause.Error() {
		t.Fatalf("missing OAuth policy failure details: %v", record)
	}
}

func TestSandboxOAuthChannelPolicy(t *testing.T) {
	catalog := vaults.EnvOAuthProviderSnapshot{ProviderKey: "custom:catalog", Enabled: true, Configured: true, DefaultSecretName: "TOKEN", DefaultAllowedHosts: []string{"api.example.com"}}
	docs := catalog
	docs.ProviderKey = "custom:docs"
	docs.DefaultSecretName = "DOCS_TOKEN"
	other := catalog
	other.ProviderKey = "custom:other"
	h := Handler{envOAuthProviders: sandboxOAuthDirectory{[]vaults.EnvOAuthProviderSnapshot{other, catalog, docs}}}
	access := EnvOAuthAccess{Restricted: true, Providers: []string{catalog.ProviderKey, docs.ProviderKey}}
	for _, tc := range []struct {
		name, key, secret string
		access            EnvOAuthAccess
		want              string
	}{
		{"同名变量显式选择", other.ProviderKey, "TOKEN", EnvOAuthAccess{Restricted: true, Providers: []string{catalog.ProviderKey, other.ProviderKey}}, other.ProviderKey},
		{"显式越界", other.ProviderKey, "TOKEN", access, ""},
		{"隐式越界", "", "TOKEN", EnvOAuthAccess{Restricted: true, Providers: []string{docs.ProviderKey}}, ""},
		{"空列表", "", "TOKEN", EnvOAuthAccess{Restricted: true}, ""},
		{"同名变量", "", "TOKEN", access, catalog.ProviderKey},
		{"首次授权客户端重授", catalog.ProviderKey, "TOKEN", access, catalog.ProviderKey},
		{"按需客户端", docs.ProviderKey, "DOCS_TOKEN", access, docs.ProviderKey},
		{"其他会话", other.ProviderKey, "TOKEN", EnvOAuthAccess{}, other.ProviderKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := OAuthRequest{Kind: "env_oauth", Provider: tc.key, SecretName: tc.secret, TargetHost: "api.example.com", Reason: "reauthorization_required"}
			got, err := h.resolveSandboxOAuthProvider(t.Context(), input, nil, tc.access)
			if tc.want == "" && !errors.Is(err, errChannelOAuthDenied) || tc.want != "" && (err != nil || got.ProviderKey != tc.want) {
				t.Fatalf("匹配 %q %v", got.ProviderKey, err)
			}
		})
	}
}

func TestRemovedProviderCanReuseButCannotReauthorize(t *testing.T) {
	for _, providers := range [][]string{nil, {"custom:other"}} {
		t.Run("列表"+strings.Join(providers, ","), func(t *testing.T) {
			s := Service{}
			s.WithToolOAuthAvailability(func(context.Context, db.CodeSession) bool { return true })
			s.WithEnvOAuthProviderPolicy(func(context.Context, db.CodeSession) (EnvOAuthAccess, error) {
				return EnvOAuthAccess{Restricted: true, ReuseExisting: true, Providers: providers}, nil
			})
			input := OAuthRequest{Kind: "env_oauth", Provider: "custom:docs", SecretName: "DOCS_TOKEN", ParentCallID: "call", Reason: "reauthorization_required"}
			if id, err := s.RequestSandboxOAuth(t.Context(), db.CodeSession{}, input); id != "" || !errors.Is(err, errChannelOAuthDenied) {
				t.Fatalf("越界请求发卡 %s %v", id, err)
			}
			access, err := s.envOAuthAccess(t.Context(), db.CodeSession{})
			if err != nil {
				t.Fatal(err)
			}
			h := Handler{resolveEnvOAuthCredential: func(context.Context, db.VaultCredential) (vaults.EnvOAuthProviderSnapshot, error) {
				return vaults.EnvOAuthProviderSnapshot{ProviderKey: "custom:docs", Enabled: true, Configured: true, DefaultSecretName: "DOCS_TOKEN", DefaultAllowedHosts: []string{"api.example.com"}}, nil
			}}
			credential := &db.VaultCredential{AuthType: "env_oauth"}
			if _, err := h.resolveSandboxOAuthProvider(t.Context(), input, credential, access); !errors.Is(err, errChannelOAuthDenied) {
				t.Fatalf("重授未被拒绝 %v", err)
			}
			input.Reason = "missing"
			if _, err := h.resolveSandboxOAuthProvider(t.Context(), input, nil, access); !errors.Is(err, errChannelOAuthDenied) {
				t.Fatalf("未挂载凭据仍能发起授权 %v", err)
			}
			if id, err := s.RequestSandboxOAuth(t.Context(), db.CodeSession{}, input); id != "" || !errors.Is(err, errChannelOAuthDenied) {
				t.Fatalf("缺失凭据越界发卡 %s %v", id, err)
			}
			if p, err := h.resolveSandboxOAuthProvider(t.Context(), input, credential, access); err != nil || p.ProviderKey != input.Provider {
				t.Fatalf("无法复用已挂载凭据 %v", err)
			}
			input.Provider = ""
			if p, err := h.resolveSandboxOAuthProvider(t.Context(), input, credential, access); err != nil || p.ProviderKey != "custom:docs" {
				t.Fatalf("未指定客户端时无法复用 %v", err)
			}
			input.TargetHost = "blocked.example.com"
			if _, err := h.resolveSandboxOAuthProvider(t.Context(), input, credential, access); !errors.Is(err, errChannelOAuthDenied) {
				t.Fatalf("越界主机允许复用 %v", err)
			}
		})
	}
}
