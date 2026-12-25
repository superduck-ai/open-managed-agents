package vaults

import (
	"errors"
	"net/http"
	"testing"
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

func TestMatchPendingEnvOAuthCandidateAndReplace(t *testing.T) {
	placeholder := PendingEnvOAuthPlaceholder("sess-1", "builtin:feishu", "LARKSUITE_CLI_USER_ACCESS_TOKEN")
	candidates := []PendingEnvOAuthCandidate{{
		ProviderKey:    "builtin:feishu",
		ProviderName:   "飞书",
		SecretName:     "LARKSUITE_CLI_USER_ACCESS_TOKEN",
		NetworkingType: "limited",
		AllowedHosts:   []string{"open.feishu.cn"},
	}}

	req, _ := http.NewRequest(http.MethodGet, "https://open.feishu.cn/open-apis/authen/v1/user_info", nil)
	req.Header.Set("Authorization", "Bearer "+placeholder)
	if !RequestContainsPendingEnvOAuthPlaceholder(req) {
		t.Fatal("expected request to contain pending placeholder")
	}
	if _, _, matched := MatchPendingEnvOAuthCandidate(req, "sess-1", "evil.example.com", "443", candidates); matched {
		t.Fatal("unexpected match for disallowed host")
	}
	candidate, matchedPlaceholder, matched := MatchPendingEnvOAuthCandidate(req, "sess-1", "open.feishu.cn", "443", candidates)
	if !matched || candidate.ProviderKey != "builtin:feishu" || matchedPlaceholder != placeholder {
		t.Fatalf("MatchPendingEnvOAuthCandidate = (%+v, %q, %v)", candidate, matchedPlaceholder, matched)
	}
	ReplaceRequestHeaderPlaceholder(req, matchedPlaceholder, "u-real-token")
	if got := req.Header.Get("Authorization"); got != "Bearer u-real-token" {
		t.Fatalf("Authorization = %q, want Bearer u-real-token", got)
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
