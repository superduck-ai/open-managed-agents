package vaults

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestPendingEnvOAuthPlaceholderDeterministicAndScoped(t *testing.T) {
	first := PendingEnvOAuthPlaceholder("sess-1", "builtin:feishu", "LARKSUITE_CLI_USER_ACCESS_TOKEN")
	second := PendingEnvOAuthPlaceholder("sess-1", "builtin:feishu", "LARKSUITE_CLI_USER_ACCESS_TOKEN")
	otherSession := PendingEnvOAuthPlaceholder("sess-2", "builtin:feishu", "LARKSUITE_CLI_USER_ACCESS_TOKEN")
	otherProvider := PendingEnvOAuthPlaceholder("sess-1", "custom:gitlab", "LARKSUITE_CLI_USER_ACCESS_TOKEN")
	if !IsPendingEnvOAuthPlaceholder(first) {
		t.Fatalf("placeholder = %q, want prefix %q", first, PendingEnvOAuthPlaceholderPrefix)
	}
	if first != second {
		t.Fatalf("placeholders differ for same input: %q vs %q", first, second)
	}
	if first == otherSession || first == otherProvider {
		t.Fatalf("placeholders collided across session/provider: %q", first)
	}
}

func TestMergePendingEnvOAuthPlaceholders(t *testing.T) {
	existing := map[string]string{
		"EXISTING_TOKEN": "oma_ph_existing",
	}
	got := MergePendingEnvOAuthPlaceholders(existing, "sess-1", []PendingEnvOAuthCandidate{
		{ProviderKey: "builtin:feishu", SecretName: "LARKSUITE_CLI_USER_ACCESS_TOKEN"},
		{ProviderKey: "custom:existing", SecretName: "EXISTING_TOKEN"},
		{ProviderKey: "custom:reserved", SecretName: "ANTHROPIC_API_KEY"},
		{ProviderKey: "custom:dup1", SecretName: "DUP_TOKEN"},
		{ProviderKey: "custom:dup2", SecretName: "DUP_TOKEN"},
	})
	if got["EXISTING_TOKEN"] != "oma_ph_existing" {
		t.Fatalf("EXISTING_TOKEN = %q, want preserved", got["EXISTING_TOKEN"])
	}
	if _, ok := got["ANTHROPIC_API_KEY"]; ok {
		t.Fatal("reserved variable must not be injected")
	}
	if _, ok := got["DUP_TOKEN"]; ok {
		t.Fatal("ambiguous secret name must not be injected")
	}
	want := PendingEnvOAuthPlaceholder("sess-1", "builtin:feishu", "LARKSUITE_CLI_USER_ACCESS_TOKEN")
	if got["LARKSUITE_CLI_USER_ACCESS_TOKEN"] != want {
		t.Fatalf("LARKSUITE_CLI_USER_ACCESS_TOKEN = %q, want %q", got["LARKSUITE_CLI_USER_ACCESS_TOKEN"], want)
	}
}

func TestMatchPendingEnvOAuthCandidatesAndReplaceMultiple(t *testing.T) {
	firstPlaceholder := PendingEnvOAuthPlaceholder("sess-1", "builtin:feishu", "LARKSUITE_CLI_USER_ACCESS_TOKEN")
	secondPlaceholder := PendingEnvOAuthPlaceholder("sess-1", "custom:feishu-extra", "FEISHU_EXTRA_TOKEN")
	candidates := []PendingEnvOAuthCandidate{
		{
			ProviderKey:    "builtin:feishu",
			ProviderName:   "飞书",
			SecretName:     "LARKSUITE_CLI_USER_ACCESS_TOKEN",
			NetworkingType: "limited",
			AllowedHosts:   []string{"open.feishu.cn"},
		},
		{
			ProviderKey:    "custom:feishu-extra",
			ProviderName:   "飞书扩展",
			SecretName:     "FEISHU_EXTRA_TOKEN",
			NetworkingType: "limited",
			AllowedHosts:   []string{"open.feishu.cn"},
		},
	}

	req, _ := http.NewRequest(http.MethodGet, "https://open.feishu.cn/open-apis/authen/v1/user_info", nil)
	req.Header.Set("Authorization", "Bearer "+firstPlaceholder)
	req.Header.Set("X-Extra-Token", secondPlaceholder)
	if !RequestContainsPendingEnvOAuthPlaceholder(req) {
		t.Fatal("expected request to contain pending placeholder")
	}
	if matches := MatchPendingEnvOAuthCandidates(req, "sess-1", "evil.example.com", "443", candidates); len(matches) != 0 {
		t.Fatalf("unexpected matches for disallowed host: %+v", matches)
	}
	matches := MatchPendingEnvOAuthCandidates(req, "sess-1", "open.feishu.cn", "443", candidates)
	if len(matches) != 2 || matches[0].Candidate.ProviderKey != "builtin:feishu" || matches[1].Candidate.ProviderKey != "custom:feishu-extra" {
		t.Fatalf("MatchPendingEnvOAuthCandidates = %+v", matches)
	}
	ReplaceRequestHeaderPlaceholders(req, []HeaderPlaceholderReplacement{
		{Placeholder: matches[0].Placeholder, SecretValue: "u-real-token"},
		{Placeholder: matches[1].Placeholder, SecretValue: "u-extra-token"},
	})
	if got := req.Header.Get("Authorization"); got != "Bearer u-real-token" {
		t.Fatalf("Authorization = %q, want Bearer u-real-token", got)
	}
	if got := req.Header.Get("X-Extra-Token"); got != "u-extra-token" {
		t.Fatalf("X-Extra-Token = %q, want u-extra-token", got)
	}
	if RequestContainsPendingEnvOAuthPlaceholder(req) {
		t.Fatal("expected no pending placeholders remaining after replacement")
	}
}

func TestEnvOAuthCredentialCoversHost(t *testing.T) {
	credential := db.VaultCredential{
		AuthType: "env_oauth",
		Auth:     json.RawMessage(`{"type":"env_oauth","provider":"builtin:feishu","secret_name":"LARKSUITE_CLI_USER_ACCESS_TOKEN","placeholder":"oma_ph_123","networking":{"type":"limited","allowed_hosts":["open.feishu.cn"]},"injection_location":{"header":true,"body":false}}`),
	}
	covers, err := EnvOAuthCredentialCoversHost(credential, "open.feishu.cn", "443")
	if err != nil || !covers {
		t.Fatalf("expected allowed host to match: covers=%v err=%v", covers, err)
	}
	covers, err = EnvOAuthCredentialCoversHost(credential, "accounts.feishu.cn", "443")
	if err != nil || covers {
		t.Fatalf("expected narrower credential networking to reject host: covers=%v err=%v", covers, err)
	}
}

func TestEnvOAuthAuthorizationRequiredErrorUnwraps(t *testing.T) {
	err := &EnvOAuthAuthorizationRequiredError{
		ProviderKey: "builtin:feishu",
		SecretName:  "LARKSUITE_CLI_USER_ACCESS_TOKEN",
		VaultID:     "vlt_personal",
		Reason:      "reauthorization_required",
		Cause:       ErrEnvOAuthReauthorizationRequired,
	}
	if !errors.Is(err, ErrSubstitutionRejected) {
		t.Fatal("expected error to wrap ErrSubstitutionRejected")
	}
	if !errors.Is(err, ErrEnvOAuthReauthorizationRequired) {
		t.Fatal("expected error to wrap ErrEnvOAuthReauthorizationRequired")
	}
	typed, ok := errors.AsType[*EnvOAuthAuthorizationRequiredError](err)
	if !ok || typed.ProviderKey != "builtin:feishu" || typed.VaultID != "vlt_personal" {
		t.Fatalf("typed = %+v, ok = %v", typed, ok)
	}
}
