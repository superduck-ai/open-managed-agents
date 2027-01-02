package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/platformsession"
)

func TestUniformCSRFEnforcementOnCookieAuthenticatedWriteRoutes(t *testing.T) {
	t.Parallel()

	credentials, err := codesessions.NewSessionCredentials(config.Config{})
	if err != nil {
		t.Fatalf("create code session credentials: %v", err)
	}
	filestoreCredentials, err := filestore.NewTokenCredentials(config.Config{})
	if err != nil {
		t.Fatalf("create filestore credentials: %v", err)
	}
	store := platformsession.NewMemoryStore()
	const (
		sessionKey = "cookie-session-csrf-test"
		orgUUID    = "11111111-1111-4111-8111-111111111111"
		wsUUID     = "22222222-2222-4222-8222-222222222222"
	)
	expiresAt := time.Now().Add(time.Hour)
	if err := store.Save(context.Background(), sessionKey, platformsession.Session{
		VerifiedEmail:       "admin@example.com",
		ExternalID:          "sess_csrf_test",
		UserUUID:            "33333333-3333-4333-8333-333333333333",
		UserExternalID:      "user_csrf_test",
		OrganizationUUID:    orgUUID,
		WorkspaceUUID:       wsUUID,
		WorkspaceExternalID: "wrkspc_csrf_test",
		ExpiresAt:           &expiresAt,
	}); err != nil {
		t.Fatalf("save platform session: %v", err)
	}
	server := NewServer(ServerDeps{
		CodeSessionCredentials: credentials,
		FilestoreCredentials:   filestoreCredentials,
		PlatformStore:          store,
	})

	serve := func(method, path string, headers map[string]string, withCookie bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
		if withCookie {
			req.AddCookie(&http.Cookie{Name: "sessionKey", Value: sessionKey})
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}

	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/v1/vaults"},
		{http.MethodPost, "/v1/agents"},
		{http.MethodPost, "/v1/messages"},
		{http.MethodPost, "/v1/files"},
		{http.MethodPost, "/v1/identities/idn_test/enable"},
		{http.MethodDelete, "/v1/identities/idn_test"},
		{http.MethodPost, "/api/organizations/" + orgUUID + "/proxy/v1/messages"},
		{http.MethodPost, "/api/organizations/" + orgUUID + "/mcp/vault-auth/start"},
		{http.MethodPost, "/api/organizations/" + orgUUID + "/env-oauth/vault-auth/start"},
		{http.MethodPost, "/api/oauth/organizations/" + orgUUID + "/environments/env_1/tokens"},
		{http.MethodPost, "/api/console/organizations/" + orgUUID + "/workspaces"},
		{http.MethodPut, "/api/organizations/" + orgUUID},
		{http.MethodPost, "/api/" + orgUUID + "/upload_b64"},
	} {
		t.Run("missing csrf "+tc.method+" "+tc.path, func(t *testing.T) {
			rec := serve(tc.method, tc.path, nil, true)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"Invalid CSRF token"`) {
				t.Fatalf("%s %s: status=%d body=%s, want 403 Invalid CSRF token", tc.method, tc.path, rec.Code, rec.Body.String())
			}
		})
	}

	if rec := serve(http.MethodPost, "/v1/vaults", map[string]string{"X-CSRF-Token": auth.PlatformCSRFToken("other")}, true); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"Invalid CSRF token"`) {
		t.Fatalf("wrong CSRF: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := serve(http.MethodPost, "/v1/vaults", map[string]string{"X-CSRF-Token": auth.PlatformCSRFToken(sessionKey)}, true); strings.Contains(rec.Body.String(), "Invalid CSRF token") {
		t.Fatalf("valid CSRF rejected: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := serve(http.MethodGet, "/v1/vaults", nil, true); strings.Contains(rec.Body.String(), "Invalid CSRF token") {
		t.Fatalf("GET rejected: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := serve(http.MethodPost, "/api/"+orgUUID+"/upload_b64", nil, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated write status=%d, want 401", rec.Code)
	}
	for _, tc := range []struct{ header, value, path string }{
		{"X-Api-Key", "sk-ant-test-key", "/v1/agents"},
		{"X-Api-Key", "sk-ant-test-key", "/v1/vaults"},
		{"Authorization", "Bearer sk-ant-test-key", "/v1/messages"},
	} {
		if rec := serve(http.MethodPost, tc.path, map[string]string{tc.header: tc.value}, false); strings.Contains(rec.Body.String(), "Invalid CSRF token") {
			t.Fatalf("%s failed CSRF: status=%d body=%s", tc.header, rec.Code, rec.Body.String())
		}
	}
}
