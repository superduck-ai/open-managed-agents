package channels

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/channels/contracts"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/vaults"
)

func TestOAuthTurnPreservesOrigin(t *testing.T) {
	meta := toolOAuthMetadata{ChatType: "group", ActorID: "alice", ScopeKey: "chat:room:actor:alice"}
	src := db.ChannelInput{MessageID: "msg", UUID: "origin", ScopeKey: meta.ScopeKey, SessionExternalID: "session", Payload: `{"message_id":"msg","user_id":"alice","chat_type":"group","chat_id":"room","root_id":"topic","content":"do not replay"}`}
	req := codesessions.OAuthRequest{Provider: "builtin:feishu", InvocationID: "first"}
	wrong := meta
	wrong.ActorID = "bob"
	if _, err := newOAuthTurn(src, wrong, req); err == nil {
		t.Fatal("cross-user resume")
	}
	wrong = meta
	wrong.ScopeKey = "chat:elsewhere"
	if _, err := newOAuthTurn(src, wrong, req); err == nil {
		t.Fatal("cross-chat resume")
	}
	msg, err := newOAuthTurn(src, meta, req)
	if err != nil || msg.OAuthTurn.SessionID != "session" || msg.RootID != "topic" || msg.ChatID != "room" || msg.OAuthTurn.ReplyTo != "msg" || msg.UserID != "alice" || strings.Contains(msg.Content, "do not replay") {
		t.Fatalf("%+v %v", msg, err)
	}
	req.InvocationID = "second"
	retry, err := newOAuthTurn(src, meta, req)
	if err != nil || retry.MessageID != msg.MessageID {
		t.Fatal("same turn should not enqueue a second card")
	}
}

func TestOAuthTurnRequiresNewCredentialAfterReauthorization(t *testing.T) {
	turn := &contracts.OAuthTurn{Reason: contracts.OAuthReauthorizationRequired, CredentialID: "vault_cred_1", CredentialVersion: 2}
	if !oauthTurnNeedsNewCredential(turn, &db.VaultCredential{ExternalID: "vault_cred_1", SecretVersion: 2}) {
		t.Fatal("旧凭据仍满足重授权续办")
	}
	if oauthTurnNeedsNewCredential(turn, &db.VaultCredential{ExternalID: "vault_cred_1", SecretVersion: 3}) {
		t.Fatal("新版本凭据仍被拦截")
	}
	if oauthTurnNeedsNewCredential(turn, &db.VaultCredential{ExternalID: "vault_cred_2", SecretVersion: 1}) {
		t.Fatal("新建凭据仍被拦截")
	}
	if oauthTurnNeedsNewCredential(turn, nil) {
		t.Fatal("缺少凭据不能视为已完成授权")
	}
	if oauthTurnNeedsNewCredential(&contracts.OAuthTurn{Reason: "missing", CredentialID: "vault_cred_1", CredentialVersion: 2}, &db.VaultCredential{ExternalID: "vault_cred_1", SecretVersion: 2}) {
		t.Fatal("首次授权不应套用旧凭据版本判断")
	}
}

type stubEnvOAuthResolver map[string]vaults.EnvOAuthProviderSnapshot

func (s stubEnvOAuthResolver) ResolveEnvOAuthProvider(_ context.Context, key string) (vaults.EnvOAuthProviderSnapshot, error) {
	p, ok := s[key]
	if !ok {
		return vaults.EnvOAuthProviderSnapshot{}, db.ErrNotFound
	}
	return p, nil
}

func TestPendingEnvOAuthCandidatesSkipsNonChannelSessions(t *testing.T) {
	svc := &Service{
		oauthProviders: stubEnvOAuthResolver{
			"builtin:feishu": {
				ProviderKey:         "builtin:feishu",
				Name:                "飞书",
				Enabled:             true,
				Configured:          true,
				DefaultSecretName:   "LARKSUITE_CLI_USER_ACCESS_TOKEN",
				NetworkingType:      "limited",
				DefaultAllowedHosts: []string{"open.feishu.cn"},
			},
		},
	}
	webSession := db.Session{
		UUID:     "sess-web",
		VaultIDs: []string{"vlt_shared"},
		Metadata: json.RawMessage(`{"source":"web"}`),
	}
	candidates, err := svc.PendingEnvOAuthCandidates(t.Context(), webSession)
	if err != nil || len(candidates) != 0 {
		t.Fatalf("web session candidates = %+v, err = %v", candidates, err)
	}
}

func TestValidateTurnProviderRequest(t *testing.T) {
	svc := &Service{
		oauthProviders: stubEnvOAuthResolver{
			"custom:gitlab": {
				ProviderKey:         "custom:gitlab",
				Name:                "GitLab",
				Enabled:             true,
				Configured:          true,
				DefaultSecretName:   "GITLAB_TOKEN",
				NetworkingType:      "limited",
				DefaultAllowedHosts: []string{"gitlab.example.com"},
			},
		},
	}
	valid := codesessions.OAuthRequest{
		Provider:   "custom:gitlab",
		SecretName: "GITLAB_TOKEN",
		TargetHost: "gitlab.example.com",
	}
	if err := svc.validateTurnProviderRequest(t.Context(), valid); err != nil {
		t.Fatalf("expected valid custom provider request to pass, got %v", err)
	}
	wrongHost := valid
	wrongHost.TargetHost = "evil.example.com"
	if err := svc.validateTurnProviderRequest(t.Context(), wrongHost); err == nil {
		t.Fatal("expected disallowed host to fail")
	}
	wrongSecret := valid
	wrongSecret.SecretName = "OTHER_TOKEN"
	if err := svc.validateTurnProviderRequest(t.Context(), wrongSecret); err == nil {
		t.Fatal("expected mismatched secret name to fail")
	}
	withPort := valid
	withPort.TargetHost = "gitlab.example.com:8443"
	if err := svc.validateTurnProviderRequest(t.Context(), withPort); err != nil {
		t.Fatalf("expected non-default port 8443 on bare allowed host to pass, got %v", err)
	}
	portSvc := &Service{
		oauthProviders: stubEnvOAuthResolver{
			"custom:gitlab": {
				ProviderKey:         "custom:gitlab",
				Name:                "GitLab",
				Enabled:             true,
				Configured:          true,
				DefaultSecretName:   "GITLAB_TOKEN",
				NetworkingType:      "limited",
				DefaultAllowedHosts: []string{"gitlab.example.com:8443"},
			},
		},
	}
	if err := portSvc.validateTurnProviderRequest(t.Context(), withPort); err == nil {
		t.Fatal("expected port-qualified default_allowed_hosts to fail closed")
	}
	if err := portSvc.validateTurnProviderRequest(t.Context(), valid); err == nil {
		t.Fatal("expected port-qualified default_allowed_hosts to reject default port")
	}
}

func TestSessionMatchesChannelBindingFallbackWindow(t *testing.T) {
	now := time.Now()
	if now.Sub(now.Add(-time.Minute)) <= firstBindingFallbackWindow {
		t.Fatal("unexpected fallback window")
	}
	for _, tc := range []struct {
		name    string
		session db.Session
		want    bool
	}{
		{
			name:    "first binding window idle session",
			session: db.Session{ExternalID: "sesn_new", WorkspaceUUID: "ws_1", Status: "idle", CreatedAt: now},
			want:    true,
		},
		{
			name:    "reset running session rejected",
			session: db.Session{ExternalID: "sesn_reset", WorkspaceUUID: "ws_1", Status: "running", CreatedAt: now},
			want:    false,
		},
		{
			name:    "reset aged idle session rejected",
			session: db.Session{ExternalID: "sesn_old", WorkspaceUUID: "ws_1", Status: "idle", CreatedAt: now.Add(-2 * time.Minute)},
			want:    false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := eligibleForFirstBindingFallback(tc.session); got != tc.want {
				t.Fatalf("fallback eligibility = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOAuthTurnCustomProviderReadyAndMessage(t *testing.T) {
	provider := vaults.EnvOAuthProviderSnapshot{
		ProviderKey:         "custom:gitlab",
		Name:                "GitLab",
		Enabled:             true,
		Configured:          true,
		DefaultSecretName:   "GITLAB_TOKEN",
		NetworkingType:      "limited",
		DefaultAllowedHosts: []string{"gitlab.example.com"},
	}
	if !envOAuthProviderReady(provider, provider.DefaultSecretName) {
		t.Fatal("expected custom provider with custom DefaultSecretName to be ready")
	}
	if msg := oauthTurnContinueMessage("GitLab"); !strings.Contains(msg, "GitLab个人授权已完成") {
		t.Fatalf("unexpected custom provider continue message: %q", msg)
	}
	if msg := oauthTurnContinueMessage("飞书"); msg != continueCLIMessage {
		t.Fatalf("unexpected Feishu continue message: %q", msg)
	}
}
