package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
)

func TestV1FallbacksRequireAuthentication(t *testing.T) {
	t.Parallel()

	credentials, err := codesessions.NewSessionCredentials(config.Config{})
	if err != nil {
		t.Fatalf("create code session credentials: %v", err)
	}
	filestoreCredentials, err := filestore.NewTokenCredentials(config.Config{})
	if err != nil {
		t.Fatalf("create filestore credentials: %v", err)
	}
	server := NewServer(ServerDeps{
		CodeSessionCredentials: credentials,
		FilestoreCredentials:   filestoreCredentials,
	})
	for _, test := range []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{name: "unknown path", method: http.MethodGet, path: "/v1/not-existing"},
		{name: "unsupported method", method: http.MethodDelete, path: "/v1/messages"},
		{name: "removed privacy consents get anonymous", method: http.MethodGet, path: "/v1/privacy-consents"},
		{name: "removed privacy consents put anonymous", method: http.MethodPut, path: "/v1/privacy-consents", body: `{"consent_type":""}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			request := httptest.NewRequest(test.method, test.path, strings.NewReader(test.body))
			response := httptest.NewRecorder()
			server.ServeHTTP(response, request)

			if response.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want %d: %s", response.Code, http.StatusUnauthorized, response.Body.String())
			}
			if body := response.Body.String(); !strings.Contains(body, `"type":"authentication_error"`) {
				t.Fatalf("body = %q, want authentication_error", body)
			}
		})
	}
}

func TestV1AuthenticationSelection(t *testing.T) {
	tests := []struct {
		name        string
		host        string
		apiKey      string
		sessionKey  string
		wantService bool
	}{
		// ---- API key → service (always) ----
		{name: "api key on any host", host: "localhost:5173", apiKey: "sk-ant-local-test", wantService: true},
		{name: "bearer token on any host", host: "localhost:5173", apiKey: "Bearer sk-ant-local-test", wantService: true},
		{name: "api key on api host", host: "api.anthropic.com", apiKey: "sk-ant-test", wantService: true},

		// ---- Session cookie → platform (always) ----
		{name: "session on localhost", host: "localhost:5173", sessionKey: "sk-ant-sid-test"},
		{name: "session on server port", host: "localhost:38080", sessionKey: "sk-ant-sid-test"},
		{name: "session on oma domain", host: "oma.duck.ai", sessionKey: "sk-ant-sid-test"},
		{name: "session on api host", host: "api.anthropic.com", sessionKey: "sk-ant-sid-test"},

		// ---- API key + session cookie → API key wins ----
		{name: "api key wins over session", host: "localhost:5173", apiKey: "sk-ant-local-test", sessionKey: "sk-ant-sid-test", wantService: true},

		// ---- No credential → platform (default, has unauthenticated routes) ----
		{name: "no auth localhost", host: "localhost:5173"},
		{name: "no auth oma", host: "oma.duck.ai"},
		{name: "no auth api host", host: "api.anthropic.com"},
		{name: "no auth empty host", host: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v1/files", nil)
			req.Host = tt.host
			if strings.HasPrefix(tt.apiKey, "Bearer ") {
				req.Header.Set("Authorization", tt.apiKey)
			} else if tt.apiKey != "" {
				req.Header.Set("X-Api-Key", tt.apiKey)
			}
			if tt.sessionKey != "" {
				req.AddCookie(&http.Cookie{Name: "sessionKey", Value: tt.sessionKey})
			}
			if got := usesServiceAuthentication(req); got != tt.wantService {
				t.Fatalf("uses service authentication = %t, want %t", got, tt.wantService)
			}
		})
	}
}

func TestBindAndValidateWorkspaceHeader(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name                string
		principalWorkspace  string
		workspaceExternalID string
		headerValue         string
		wantWorkspace       string
		wantStatus          int
		wantErrorType       string
	}{
		{
			name:                "fills empty principal workspace external id",
			workspaceExternalID: "wrkspc_fallback",
			wantWorkspace:       "wrkspc_fallback",
		},
		{
			name:                "preserves existing principal workspace external id",
			principalWorkspace:  "wrkspc_primary",
			workspaceExternalID: "wrkspc_other",
			wantWorkspace:       "wrkspc_primary",
		},
		{
			name:                "accepts matching workspace header with whitespace",
			workspaceExternalID: "wrkspc_match",
			headerValue:         "  wrkspc_match  ",
			wantWorkspace:       "wrkspc_match",
		},
		{
			name:                "rejects mismatched workspace header",
			workspaceExternalID: "wrkspc_actual",
			headerValue:         "wrkspc_wrong",
			wantStatus:          http.StatusBadRequest,
			wantErrorType:       "invalid_request_error",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
			if tc.headerValue != "" {
				req.Header.Set("Anthropic-Workspace-Id", tc.headerValue)
			}
			got, apiErr := bindAndValidateWorkspaceHeader(req, auth.Principal{
				OrganizationUUID:    "org-123",
				WorkspaceExternalID: tc.principalWorkspace,
			}, tc.workspaceExternalID)
			if tc.wantStatus != 0 {
				if apiErr == nil {
					t.Fatalf("expected error status %d, got nil", tc.wantStatus)
				}
				if apiErr.Status != tc.wantStatus || apiErr.Type != tc.wantErrorType {
					t.Fatalf("error = (%d, %q), want (%d, %q)", apiErr.Status, apiErr.Type, tc.wantStatus, tc.wantErrorType)
				}
				return
			}
			if apiErr != nil {
				t.Fatalf("unexpected error: %+v", apiErr)
			}
			if got.WorkspaceExternalID != tc.wantWorkspace {
				t.Fatalf("WorkspaceExternalID = %q, want %q", got.WorkspaceExternalID, tc.wantWorkspace)
			}
		})
	}
}

func TestAuthenticatedEmitsOrganizationAndWorkspaceHeaders(t *testing.T) {
	t.Parallel()

	server := &Server{}

	t.Run("emits org and workspace headers on success", func(t *testing.T) {
		t.Parallel()

		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			principal, ok := auth.PrincipalFromContext(r.Context())
			if !ok || principal.OrganizationUUID != "org-uuid-1" || principal.WorkspaceExternalID != "wrkspc_1" {
				t.Errorf("unexpected principal in context: %+v (ok=%v)", principal, ok)
			}
			w.WriteHeader(http.StatusOK)
		})
		handler := server.authenticated(next, func(*http.Request) (auth.Principal, *httpapi.Error) {
			return auth.Principal{
				OrganizationUUID:    "org-uuid-1",
				WorkspaceExternalID: "wrkspc_1",
			}, nil
		})
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		if got := rec.Header().Get("anthropic-organization-id"); got != "org-uuid-1" {
			t.Fatalf("anthropic-organization-id = %q, want %q", got, "org-uuid-1")
		}
		if got := rec.Header().Get("anthropic-workspace-id"); got != "wrkspc_1" {
			t.Fatalf("anthropic-workspace-id = %q, want %q", got, "wrkspc_1")
		}
	})

	t.Run("omits empty headers", func(t *testing.T) {
		t.Parallel()

		handler := server.authenticated(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}), func(*http.Request) (auth.Principal, *httpapi.Error) {
			return auth.Principal{}, nil
		})
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))

		if rec.Header().Get("anthropic-organization-id") != "" || rec.Header().Get("anthropic-workspace-id") != "" {
			t.Fatalf("unexpected headers: org=%q ws=%q", rec.Header().Get("anthropic-organization-id"), rec.Header().Get("anthropic-workspace-id"))
		}
	})

	t.Run("does not emit headers on auth error", func(t *testing.T) {
		t.Parallel()

		handler := server.authenticated(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			t.Error("next handler should not be called")
		}), func(*http.Request) (auth.Principal, *httpapi.Error) {
			return auth.Principal{}, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", "anthropic-workspace-id header does not match credential workspace")
		})
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/agents", nil))

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
		}
		if rec.Header().Get("anthropic-organization-id") != "" || rec.Header().Get("anthropic-workspace-id") != "" {
			t.Fatalf("unexpected headers on error: org=%q ws=%q", rec.Header().Get("anthropic-organization-id"), rec.Header().Get("anthropic-workspace-id"))
		}
		if !strings.Contains(rec.Body.String(), `"type":"invalid_request_error"`) {
			t.Fatalf("body = %q, want invalid_request_error", rec.Body.String())
		}
	})
}
