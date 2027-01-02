package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/platformsession"
)

func TestChannelOAuthBrowserBinding(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/oauth/vault/env-success", nil)
	continuation := &db.OAuthContinuation{
		ChannelUUID: "channel-1",
		BrowserHash: channelOAuthBrowserHash("original-browser"),
	}
	if validChannelOAuthBrowser(request, nil) {
		t.Fatal("nil continuation must not be accepted as channel OAuth browser")
	}
	if validChannelOAuthBrowser(request, &db.OAuthContinuation{}) {
		t.Fatal("empty continuation must not be accepted")
	}
	if validChannelOAuthBrowser(request, &db.OAuthContinuation{Console: &db.OAuthConsoleBinding{BrowserHash: "hash"}}) {
		t.Fatal("console binding must not be accepted as channel continuation")
	}
	if validChannelOAuthBrowser(request, continuation) {
		t.Fatal("missing channel cookie must be rejected")
	}
	request.AddCookie(&http.Cookie{Name: "oma_channel_oauth", Value: "another-browser"})
	if validChannelOAuthBrowser(request, continuation) {
		t.Fatal("mismatched channel cookie must be rejected")
	}
	request.Header.Del("Cookie")
	request.AddCookie(&http.Cookie{Name: "oma_channel_oauth", Value: "original-browser"})
	if !validChannelOAuthBrowser(request, continuation) {
		t.Fatal("matching channel browser cookie was rejected")
	}
}

func TestConsoleOAuthCallbackBindingAndAuthRejection(t *testing.T) {
	const (
		orgUUID   = "11111111-1111-4111-8111-111111111111"
		wsUUID    = "22222222-2222-4222-8222-222222222222"
		userUUID  = "33333333-3333-4333-8333-333333333333"
		otherUser = "44444444-4444-4444-8444-444444444444"
		flowID    = "eof_console_flow_1"
	)
	store := platformsession.NewMemoryStore()
	if err := store.Save(t.Context(), "valid-session", platformsession.Session{
		ExternalID:       "psess_1",
		OrganizationUUID: orgUUID,
		UserUUID:         userUUID,
		UserExternalID:   "user_initiator",
		VerifiedEmail:    "initiator@example.com",
	}); err != nil {
		t.Fatal(err)
	}
	server := &Server{
		cfg:           config.Config{Env: config.EnvironmentProd},
		platformStore: store,
	}
	initiator := auth.Principal{
		AccountUUID:      userUUID,
		UserUUID:         userUUID,
		UserExternalID:   "user_initiator",
		OrganizationUUID: orgUUID,
		WorkspaceUUID:    wsUUID,
		WorkspaceAccess:  auth.WorkspaceAccess{OrganizationRole: "user", Role: "workspace_user"},
	}
	nonce, continuation := newConsoleOAuthBinding(initiator, flowID, orgUUID, wsUUID)
	if continuation.IsChannel() {
		t.Fatal("console binding was misclassified as channel continuation")
	}

	t.Run("unauthenticated callback fails 401", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/oauth/vault/env-success?state="+flowID+"&code=victim", nil)
		req.AddCookie(&http.Cookie{Name: consoleOAuthNonceCookie, Value: nonce})
		status, ok := server.authorizeVaultOAuthCallback(req, flowID, orgUUID, wsUUID, continuation)
		if ok || status != http.StatusUnauthorized {
			t.Fatalf("status=%d ok=%t, want 401 false", status, ok)
		}
	})

	t.Run("invalid session cookie fails 401", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/oauth/vault/env-success?state="+flowID+"&code=victim", nil)
		req.AddCookie(&http.Cookie{Name: "sessionKey", Value: "unknown-session"})
		req.AddCookie(&http.Cookie{Name: consoleOAuthNonceCookie, Value: nonce})
		status, ok := server.authorizeVaultOAuthCallback(req, flowID, orgUUID, wsUUID, continuation)
		if ok || status != http.StatusUnauthorized {
			t.Fatalf("status=%d ok=%t, want 401 false", status, ok)
		}
	})

	t.Run("nil continuation fails closed 403", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/oauth/vault/env-success?state="+flowID+"&code=victim", nil)
		req.AddCookie(&http.Cookie{Name: "sessionKey", Value: "valid-session"})
		req.AddCookie(&http.Cookie{Name: consoleOAuthNonceCookie, Value: nonce})
		status, ok := server.authorizeVaultOAuthCallback(req, flowID, orgUUID, wsUUID, nil)
		if ok || status != http.StatusForbidden {
			t.Fatalf("status=%d ok=%t, want 403 false", status, ok)
		}
	})

	t.Run("missing nonce cookie fails 403", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/oauth/vault/env-success?state="+flowID+"&code=victim", nil)
		req.AddCookie(&http.Cookie{Name: "sessionKey", Value: "valid-session"})
		status, ok := server.authorizeVaultOAuthCallback(req, flowID, orgUUID, wsUUID, continuation)
		if ok || status != http.StatusForbidden {
			t.Fatalf("status=%d ok=%t, want 403 false", status, ok)
		}
	})

	t.Run("wrong nonce or wrong flow state fails 403", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			cookieValue string
			checkFlowID string
		}{
			{name: "wrong nonce", cookieValue: "wrong-nonce", checkFlowID: flowID},
			{name: "replayed nonce across flow state", cookieValue: nonce, checkFlowID: "eof_other_flow"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/oauth/vault/env-success?state="+tc.checkFlowID+"&code=victim", nil)
				req.AddCookie(&http.Cookie{Name: "sessionKey", Value: "valid-session"})
				req.AddCookie(&http.Cookie{Name: consoleOAuthNonceCookie, Value: tc.cookieValue})
				status, ok := server.authorizeVaultOAuthCallback(req, tc.checkFlowID, orgUUID, wsUUID, continuation)
				if ok || status != http.StatusForbidden {
					t.Fatalf("status=%d ok=%t, want 403 false", status, ok)
				}
			})
		}
	})

	t.Run("wrong user, org, or workspace fails principal match", func(t *testing.T) {
		binding := continuation.ConsoleBinding()
		for _, tc := range []struct {
			name      string
			principal auth.Principal
		}{
			{
				name: "different user",
				principal: auth.Principal{
					AccountUUID: otherUser, UserUUID: otherUser, UserExternalID: "user_victim",
					OrganizationUUID: orgUUID, WorkspaceUUID: wsUUID,
					WorkspaceAccess: auth.WorkspaceAccess{OrganizationRole: "user", Role: "workspace_user"},
				},
			},
			{
				name: "different org",
				principal: auth.Principal{
					AccountUUID: userUUID, UserUUID: userUUID, UserExternalID: "user_initiator",
					OrganizationUUID: "99999999-9999-4999-8999-999999999999", WorkspaceUUID: wsUUID,
					WorkspaceAccess: auth.WorkspaceAccess{OrganizationRole: "user", Role: "workspace_user"},
				},
			},
			{
				name: "different workspace",
				principal: auth.Principal{
					AccountUUID: userUUID, UserUUID: userUUID, UserExternalID: "user_initiator",
					OrganizationUUID: orgUUID, WorkspaceUUID: "88888888-8888-4888-8888-888888888888",
					WorkspaceAccess: auth.WorkspaceAccess{OrganizationRole: "user", Role: "workspace_user"},
				},
			},
			{
				name: "no workspace resource access",
				principal: auth.Principal{
					AccountUUID: userUUID, UserUUID: userUUID, UserExternalID: "user_initiator",
					OrganizationUUID: orgUUID, WorkspaceUUID: wsUUID,
					WorkspaceAccess: auth.WorkspaceAccess{},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if consoleOAuthPrincipalMatches(tc.principal, orgUUID, wsUUID, binding) {
					t.Fatalf("unexpectedly matched %s", tc.name)
				}
			})
		}
		if !consoleOAuthPrincipalMatches(initiator, orgUUID, wsUUID, binding) {
			t.Fatal("initiating principal was rejected")
		}
	})

	t.Run("cookie attributes set and cleared cleanly", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/organizations/"+orgUUID+"/env-oauth/vault-auth/start", nil)
		server.setConsoleOAuthNonceCookie(rec, req, nonce)
		cookies := rec.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatalf("cookies = %d, want 1", len(cookies))
		}
		c := cookies[0]
		if c.Name != consoleOAuthNonceCookie || c.Value != nonce || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != consoleOAuthCookiePath || c.MaxAge != consoleOAuthCookieMaxAge {
			t.Fatalf("unexpected cookie attributes: %+v", c)
		}

		clearRec := httptest.NewRecorder()
		server.clearConsoleOAuthNonceCookie(clearRec, req)
		cleared := clearRec.Result().Cookies()
		if len(cleared) != 1 || cleared[0].Name != consoleOAuthNonceCookie || cleared[0].MaxAge != -1 || cleared[0].Path != consoleOAuthCookiePath {
			t.Fatalf("unexpected cleared cookie: %+v", cleared)
		}
	})

	t.Run("channel continuation succeeds without console session", func(t *testing.T) {
		channelCont := &db.OAuthContinuation{
			ChannelUUID: "chan-1",
			SessionUUID: "sess-1",
			BrowserHash: channelOAuthBrowserHash("channel-browser-secret"),
		}
		req := httptest.NewRequest(http.MethodGet, "/oauth/vault/env-success?state=eof_chan&code=ok", nil)
		req.AddCookie(&http.Cookie{Name: "oma_channel_oauth", Value: "channel-browser-secret"})
		status, ok := server.authorizeVaultOAuthCallback(req, "eof_chan", orgUUID, wsUUID, channelCont)
		if !ok || status != http.StatusOK {
			t.Fatalf("channel continuation rejected: status=%d ok=%t", status, ok)
		}
	})
}

func TestVaultOAuthCallbackKeepsFailureVisible(t *testing.T) {
	for _, test := range []struct {
		name   string
		status string
		title  string
	}{
		{"授权失败", "error", "授权未完成"},
		{"授权成功", "ok", "授权成功"},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			writeEnvOAuthCallback(response, envOAuthCallbackPayload{Type: "vault_oauth_complete", Status: test.status})
			body := response.Body.String()
			if !strings.Contains(body, "<h1>"+test.title+"</h1>") || !strings.Contains(body, "if (window.opener)") || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("回调页面必须提供可见结果，并保留控制台通知")
			}
			if test.status == "ok" && !strings.Contains(body, "if (true) setTimeout(() => window.close(), 3000)") {
				t.Fatal("成功回调应在三秒后尝试关闭")
			}
			if test.status == "error" && !strings.Contains(body, "if (false) setTimeout") {
				t.Fatal("失败回调不得自动关闭")
			}
		})
	}
}
