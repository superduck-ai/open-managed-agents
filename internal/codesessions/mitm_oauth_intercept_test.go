package codesessions

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/vaults"
)

func TestHandleMITMPendingOAuthSkipsOrdinaryRequests(t *testing.T) {
	handler := &Handler{logger: slog.Default()}
	req, _ := http.NewRequest(http.MethodGet, "https://open.feishu.cn/open-apis/authen/v1/user_info", nil)
	req.Header.Set("Authorization", "Bearer oma_ph_regular123")

	outcome := handler.handleMITMPendingOAuth(t.Context(), upstreamProxyIdentity{}, "open.feishu.cn:443", "open.feishu.cn", req)
	if outcome.action != mitmPendingNone {
		t.Fatalf("action = %v, want mitmPendingNone", outcome.action)
	}
}

func TestQueueMITMOAuthTurnRespectsChannelAvailability(t *testing.T) {
	var captured OAuthRequest
	service := &Service{}
	service.WithToolOAuthAvailability(func(context.Context, db.CodeSession) bool { return false })
	handler := &Handler{
		service:         service,
		logger:          slog.Default(),
		prepareEnvOAuth: func(context.Context, db.VaultCredential) error { return nil },
		oauthCredentials: func(_ context.Context, _ db.CodeSession, input OAuthRequest, _ func(context.Context, db.VaultCredential) error) (json.RawMessage, error) {
			captured = input
			return json.RawMessage(`{"authorization_pending":true}`), nil
		},
	}

	if status, msg := handler.queueMITMOAuthTurn(t.Context(), db.CodeSession{ExternalID: "cs_web"}, "builtin:feishu", "飞书", "LARKSUITE_CLI_USER_ACCESS_TOKEN", "open.feishu.cn", "missing", "", 0); status != mitmQueueFailed || msg != "" {
		t.Fatalf("web session unexpectedly queued OAuth turn: status=%v msg=%q", status, msg)
	}

	service.WithToolOAuthAvailability(func(context.Context, db.CodeSession) bool { return true })
	status, msg := handler.queueMITMOAuthTurn(t.Context(), db.CodeSession{ExternalID: "cs_channel"}, "builtin:feishu", "飞书", "LARKSUITE_CLI_USER_ACCESS_TOKEN", "open.feishu.cn", "reauthorization_required", "vcrd_old", 3)
	if status != mitmQueuePending || msg == "" {
		t.Fatalf("expected channel session to queue OAuth turn, got status=%v msg=%q", status, msg)
	}
	if !captured.NextTurn || captured.Provider != "builtin:feishu" || captured.TargetHost != "open.feishu.cn" || captured.Reason != "reauthorization_required" || captured.FailedCredentialID != "vcrd_old" || captured.FailedCredentialVersion != 3 {
		t.Fatalf("unexpected captured OAuthRequest: %+v", captured)
	}

	handler.oauthCredentials = func(context.Context, db.CodeSession, OAuthRequest, func(context.Context, db.VaultCredential) error) (json.RawMessage, error) {
		return json.RawMessage(`{"authorized":true,"secret_name":"LARKSUITE_CLI_USER_ACCESS_TOKEN","placeholder":"oma_ph_ready"}`), nil
	}
	if status, msg := handler.queueMITMOAuthTurn(t.Context(), db.CodeSession{ExternalID: "cs_channel"}, "builtin:feishu", "飞书", "LARKSUITE_CLI_USER_ACCESS_TOKEN", "open.feishu.cn", "missing", "", 0); status != mitmQueueAuthorized || msg != "" {
		t.Fatalf("expected authorized response to return mitmQueueAuthorized, got status=%v msg=%q", status, msg)
	}

	handler.oauthCredentials = func(context.Context, db.CodeSession, OAuthRequest, func(context.Context, db.VaultCredential) error) (json.RawMessage, error) {
		return nil, errors.New("not a channel turn")
	}
	if status, msg := handler.queueMITMOAuthTurn(t.Context(), db.CodeSession{ExternalID: "cs_channel"}, "builtin:feishu", "飞书", "LARKSUITE_CLI_USER_ACCESS_TOKEN", "open.feishu.cn", "missing", "", 0); status != mitmQueueFailed || msg != "" {
		t.Fatalf("failed queue should return mitmQueueFailed, got status=%v msg=%q", status, msg)
	}
}

func TestMITMOAuthTargetHostPreservesNonDefaultPort(t *testing.T) {
	if got := mitmOAuthTargetHost("open.feishu.cn", ""); got != "open.feishu.cn" {
		t.Fatalf("empty port target = %q", got)
	}
	if got := mitmOAuthTargetHost("open.feishu.cn", "443"); got != "open.feishu.cn" {
		t.Fatalf("443 port target = %q", got)
	}
	if got := mitmOAuthTargetHost("gitlab.example.com", "8443"); got != "gitlab.example.com:8443" {
		t.Fatalf("8443 port target = %q", got)
	}
}

func TestFindBoundEnvOAuthCredential(t *testing.T) {
	scope := db.CredentialScope{
		VaultIDs:     []string{"vlt_personal", "vlt_shared"},
		PinBindings:  true,
		OAuthVaultID: "vlt_personal",
	}
	feishu := db.VaultCredential{
		ExternalID:      "vcrd_feishu",
		VaultExternalID: "vlt_personal",
		CredentialKey:   "LARKSUITE_CLI_USER_ACCESS_TOKEN",
		AuthType:        "env_oauth",
		Auth:            json.RawMessage(`{"type":"env_oauth","provider":"builtin:feishu","secret_name":"LARKSUITE_CLI_USER_ACCESS_TOKEN","placeholder":"oma_ph_123","networking":{"type":"limited","allowed_hosts":["open.feishu.cn"]},"injection_location":{"header":true,"body":false}}`),
	}
	got, blocked := findBoundEnvOAuthCredential(scope, []db.VaultCredential{feishu}, "builtin:feishu", "LARKSUITE_CLI_USER_ACCESS_TOKEN")
	if blocked || got == nil || got.ExternalID != "vcrd_feishu" {
		t.Fatalf("got = %+v, blocked = %v", got, blocked)
	}

	staticEnv := db.VaultCredential{
		ExternalID:      "vcrd_env",
		VaultExternalID: "vlt_personal",
		CredentialKey:   "LARKSUITE_CLI_USER_ACCESS_TOKEN",
		AuthType:        "environment_variable",
		Auth:            json.RawMessage(`{"type":"environment_variable","secret_name":"LARKSUITE_CLI_USER_ACCESS_TOKEN"}`),
	}
	if got, blocked := findBoundEnvOAuthCredential(scope, []db.VaultCredential{staticEnv}, "builtin:feishu", "LARKSUITE_CLI_USER_ACCESS_TOKEN"); !blocked || got != nil {
		t.Fatalf("expected pinned environment_variable conflict to block: got=%+v blocked=%v", got, blocked)
	}
}

func TestResolveBoundPendingCredentialRejectsDisallowedHost(t *testing.T) {
	service := &Service{}
	service.WithToolOAuthAvailability(func(context.Context, db.CodeSession) bool { return true })
	queued := false
	handler := &Handler{
		service:         service,
		logger:          slog.Default(),
		prepareEnvOAuth: func(context.Context, db.VaultCredential) error { return nil },
		oauthCredentials: func(context.Context, db.CodeSession, OAuthRequest, func(context.Context, db.VaultCredential) error) (json.RawMessage, error) {
			queued = true
			return json.RawMessage(`{"authorization_pending":true}`), nil
		},
	}
	credential := &db.VaultCredential{
		ExternalID:      "vcrd_feishu",
		VaultExternalID: "vlt_personal",
		CredentialKey:   "LARKSUITE_CLI_USER_ACCESS_TOKEN",
		AuthType:        "env_oauth",
		Auth:            json.RawMessage(`{"type":"env_oauth","provider":"builtin:feishu","secret_name":"LARKSUITE_CLI_USER_ACCESS_TOKEN","placeholder":"oma_ph_123","networking":{"type":"limited","allowed_hosts":["open.feishu.cn"]},"injection_location":{"header":true,"body":false}}`),
	}
	candidate := vaults.PendingEnvOAuthCandidate{
		ProviderKey:    "builtin:feishu",
		ProviderName:   "飞书",
		SecretName:     "LARKSUITE_CLI_USER_ACCESS_TOKEN",
		NetworkingType: "limited",
		AllowedHosts:   []string{"open.feishu.cn", "accounts.feishu.cn"},
	}
	scope := db.CredentialScope{VaultIDs: []string{"vlt_personal"}, PinBindings: true, OAuthVaultID: "vlt_personal"}
	token, outcome := handler.resolveBoundPendingCredential(t.Context(), db.CodeSession{ExternalID: "cs_channel"}, scope, credential, "accounts.feishu.cn", "443", candidate, true)
	if token != "" || outcome.action != mitmPendingRejected || queued {
		t.Fatalf("expected narrower credential networking to reject without queuing: token=%q outcome=%+v queued=%v", token, outcome, queued)
	}
}
