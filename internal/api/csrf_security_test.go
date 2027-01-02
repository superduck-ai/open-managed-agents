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

	t.Run("cookie writes without CSRF fail closed across /v1 and /api routes", func(t *testing.T) {
		for _, tc := range []struct {
			method string
			path   string
		}{
			{http.MethodPost, "/v1/vaults"},
			{http.MethodPost, "/v1/agents"},
			{http.MethodPost, "/v1/messages"},
			{http.MethodPost, "/v1/files"},
			{http.MethodPost, "/api/organizations/" + orgUUID + "/proxy/v1/messages"},
			{http.MethodPost, "/api/organizations/" + orgUUID + "/mcp/vault-auth/start"},
			{http.MethodPost, "/api/organizations/" + orgUUID + "/env-oauth/vault-auth/start"},
			{http.MethodPut, "/api/organizations/" + orgUUID},
			{http.MethodPost, "/api/" + orgUUID + "/upload_b64"},
		} {
			t.Run(tc.method+" "+tc.path, func(t *testing.T) {
				req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
				req.AddCookie(&http.Cookie{Name: "sessionKey", Value: sessionKey})
				rec := httptest.NewRecorder()
				server.ServeHTTP(rec, req)
				if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"Invalid CSRF token"`) {
					t.Fatalf("%s %s without CSRF: status=%d body=%s, want 403 Invalid CSRF token", tc.method, tc.path, rec.Code, rec.Body.String())
				}
			})
		}
	})

	t.Run("cookie write with wrong CSRF token fails closed", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1/vaults", strings.NewReader(`{}`))
		req.AddCookie(&http.Cookie{Name: "sessionKey", Value: sessionKey})
		req.Header.Set("X-CSRF-Token", auth.PlatformCSRFToken("different-session"))
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"Invalid CSRF token"`) {
			t.Fatalf("status=%d body=%s, want 403 Invalid CSRF token", rec.Code, rec.Body.String())
		}
	})

	t.Run("cookie write with valid CSRF token passes CSRF check", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1/vaults", strings.NewReader(`{}`))
		req.AddCookie(&http.Cookie{Name: "sessionKey", Value: sessionKey})
		req.Header.Set("X-CSRF-Token", auth.PlatformCSRFToken(sessionKey))
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		if strings.Contains(rec.Body.String(), "Invalid CSRF token") {
			t.Fatalf("valid CSRF token was rejected: status=%d body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("cookie GET without CSRF token passes CSRF check", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/vaults", nil)
		req.AddCookie(&http.Cookie{Name: "sessionKey", Value: sessionKey})
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		if strings.Contains(rec.Body.String(), "Invalid CSRF token") {
			t.Fatalf("GET without CSRF token was rejected: status=%d body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("unauthenticated write without cookie still returns 401", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/"+orgUUID+"/upload_b64", strings.NewReader(`{}`))
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status=%d body=%s, want 401", rec.Code, rec.Body.String())
		}
	})

	t.Run("API key and Bearer token writes bypass CSRF completely", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			header string
			value  string
			path   string
		}{
			{"api key vaults", "X-Api-Key", "sk-ant-test-key", "/v1/vaults"},
			{"bearer messages", "Authorization", "Bearer sk-ant-test-key", "/v1/messages"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{}`))
				req.Header.Set(tc.header, tc.value)
				rec := httptest.NewRecorder()
				server.ServeHTTP(rec, req)
				if strings.Contains(rec.Body.String(), "Invalid CSRF token") {
					t.Fatalf("%s must not fail CSRF: status=%d body=%s", tc.name, rec.Code, rec.Body.String())
				}
			})
		}
	})
}
