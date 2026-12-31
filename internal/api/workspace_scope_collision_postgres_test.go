//go:build integration

package api

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/platformapi"
	"github.com/superduck-ai/open-managed-agents/internal/platformsession"
	"github.com/superduck-ai/open-managed-agents/internal/workspaceaccess"
)

func TestWorkspaceIdentifierCollisionSafetyPostgres(t *testing.T) {
	database := platformAdminAPIDatabase(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)

	const (
		orgUUID        = "01000000-0000-4000-8000-000000000001"
		workspaceAUUID = "02000000-0000-4000-8000-000000000002"
		workspaceBUUID = "03000000-0000-4000-8000-000000000003"
		workspaceCUUID = "04000000-0000-4000-8000-000000000004"
		cleanOrgUUID   = "08000000-0000-4000-8000-000000000008"
		cleanDefUUID   = "09000000-0000-4000-8000-000000000009"
		cleanActUUID   = "0a000000-0000-4000-8000-00000000000a"
	)

	ws := func(id, ext, org, name string, isDef bool) db.AdminWorkspace {
		return db.AdminWorkspace{
			UUID: id, ExternalID: ext, OrganizationUUID: org, Name: name,
			IsDefault: isDef, CreatedAt: now, DataResidency: []byte(`{}`), Tags: []byte(`{}`),
		}
	}
	for _, identity := range []db.DevIdentity{
		{
			OrganizationUUID: orgUUID, OrganizationName: "Collision Org",
			User: db.AdminUser{ExternalID: "user_admin", Role: "admin", Name: "Admin", Email: "admin@example.org"},
			Workspaces: []db.AdminWorkspace{
				ws(workspaceAUUID, "wrkspc_A", orgUUID, "A", false),
				ws(workspaceBUUID, workspaceAUUID, orgUUID, "B", false),
				ws(workspaceCUUID, "default", orgUUID, "C", false),
			},
		},
		{
			OrganizationUUID: cleanOrgUUID, OrganizationName: "Clean Org",
			User: db.AdminUser{ExternalID: "user_clean_admin", Role: "admin", Name: "Clean", Email: "clean@example.org"},
			Workspaces: []db.AdminWorkspace{
				ws(cleanDefUUID, "wrkspc_clean_default", cleanOrgUUID, "Clean Default", true),
				ws(cleanActUUID, "wrkspc_clean_active", cleanOrgUUID, "Clean Active", false),
			},
		},
	} {
		if err := database.CreateDevIdentity(ctx, identity); err != nil {
			t.Fatal(err)
		}
	}

	server := Server{db: database, logger: slog.Default(), workspaceAccess: workspaceaccess.New(database)}
	adminSession := platformsession.Session{OrganizationUUID: orgUUID, VerifiedEmail: "admin@example.org"}
	cleanSession := platformsession.Session{OrganizationUUID: cleanOrgUUID, VerifiedEmail: "clean@example.org"}

	resolveScope := func(t *testing.T, sess platformsession.Session, org, ref, header string) (platformapi.ConsoleWorkspaceRequestScope, bool, int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/console/organizations/"+org+"/workspaces/"+ref+"/api_keys", nil)
		req.Header.Set("X-Workspace-ID", header)
		principal, apiErr := server.resolvePlatformSessionPrincipal(req, sess, "")
		if apiErr != nil {
			t.Fatalf("resolvePlatformSessionPrincipal(header=%q) error = %+v", header, apiErr)
		}
		rc := chi.NewRouteContext()
		rc.URLParams.Add("orgUuid", org)
		rc.URLParams.Add("workspaceId", ref)
		req = req.WithContext(auth.WithPrincipal(context.WithValue(ctx, chi.RouteCtxKey, rc), principal))
		rec := httptest.NewRecorder()
		scope, ok := platformapi.ResolveConsoleWorkspaceRequest(rec, req, database)
		return scope, ok, rec.Code
	}

	t.Run("platform session auth enforces fail-closed collision and tenant isolation", func(t *testing.T) {
		for _, tc := range []struct {
			name, orgHeader, wsHeader, wantUUID string
			wantStatus                          int
		}{
			{"colliding A uuid fails closed", "", workspaceAUUID, "", http.StatusInternalServerError},
			{"unambiguous B uuid resolves B", "", workspaceBUUID, workspaceBUUID, 0},
			{"unambiguous wrkspc_A resolves A", "", "wrkspc_A", workspaceAUUID, 0},
			{"cross-org access denied", cleanOrgUUID, "default", "", http.StatusForbidden},
		} {
			req := httptest.NewRequest(http.MethodGet, "/v1/sessions", nil)
			req.Header.Set("X-Workspace-ID", tc.wsHeader)
			resolved, apiErr := server.resolvePlatformSessionPrincipal(req, adminSession, tc.orgHeader)
			if tc.wantStatus != 0 {
				if apiErr == nil || apiErr.Status != tc.wantStatus {
					t.Fatalf("%s: err = %+v, want status %d", tc.name, apiErr, tc.wantStatus)
				}
				continue
			}
			if apiErr != nil || resolved.WorkspaceUUID != tc.wantUUID {
				t.Fatalf("%s: got (%+v, %+v), want %s", tc.name, resolved, apiErr, tc.wantUUID)
			}
		}
	})

	t.Run("console path collision and reserved default semantics", func(t *testing.T) {
		for _, header := range []string{workspaceCUUID, workspaceBUUID, "wrkspc_A"} {
			if scope, ok, code := resolveScope(t, adminSession, orgUUID, workspaceAUUID, header); ok || code != http.StatusInternalServerError {
				t.Fatalf("path=A uuid header=%s got (ok=%t, status=%d, ws=%s), want (false, 500)", header, ok, code, scope.WorkspaceUUID)
			}
		}
		for _, header := range []string{workspaceCUUID, workspaceBUUID} {
			if scope, ok, code := resolveScope(t, adminSession, orgUUID, "default", header); ok || code != http.StatusNotFound {
				t.Fatalf("path=default without is_default header=%s got (ok=%t, status=%d, ws=%s), want (false, 404)", header, ok, code, scope.WorkspaceUUID)
			}
		}

		if _, err := database.CreateAdminWorkspace(ctx, ws("05000000-0000-4000-8000-000000000005", "wrkspc_def_arch", orgUUID, "Archived Default", true)); err != nil {
			t.Fatal(err)
		}
		if _, err := database.ArchiveAdminWorkspace(ctx, orgUUID, "wrkspc_def_arch"); err != nil {
			t.Fatal(err)
		}
		if scope, ok, code := resolveScope(t, adminSession, orgUUID, "default", workspaceBUUID); ok || code != http.StatusInternalServerError {
			t.Fatalf("path=default collision got (ok=%t, status=%d, ws=%s), want (false, 500)", ok, code, scope.WorkspaceUUID)
		}
		if _, apiErr := server.resolvePlatformSessionPrincipal(httptest.NewRequest(http.MethodGet, "/v1/sessions", nil), adminSession, ""); apiErr == nil || apiErr.Status != http.StatusInternalServerError {
			t.Fatalf("default auth collision err = %+v, want 500", apiErr)
		}

		if _, err := database.ArchiveAdminWorkspace(ctx, cleanOrgUUID, "wrkspc_clean_default"); err != nil {
			t.Fatal(err)
		}
		if scope, ok, code := resolveScope(t, cleanSession, cleanOrgUUID, "default", cleanActUUID); ok || code != http.StatusForbidden {
			t.Fatalf("archived default got (ok=%t, status=%d, ws=%s), want (false, 403)", ok, code, scope.WorkspaceUUID)
		}
	})

	t.Run("consoleWorkspaceScope preserves unambiguous wrkspc_A under reverse collision", func(t *testing.T) {
		router := chi.NewRouter()
		router.Route("/api/console/organizations/{orgUuid}/workspaces/{workspaceId}", func(r chi.Router) {
			r.With(server.consoleWorkspaceScope).Get("/check", func(w http.ResponseWriter, r *http.Request) {
				resolved, _ := auth.PrincipalFromContext(r.Context())
				_, _ = w.Write([]byte(resolved.WorkspaceUUID))
			})
		})
		req := httptest.NewRequest(http.MethodGet, "/api/console/organizations/"+orgUUID+"/workspaces/wrkspc_A/check", nil)
		req.Header.Set("X-Workspace-ID", workspaceBUUID)
		principal, apiErr := server.resolvePlatformSessionPrincipal(req, adminSession, "")
		if apiErr != nil {
			t.Fatalf("resolvePlatformSessionPrincipal(header=B) error = %+v", apiErr)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req.WithContext(auth.WithPrincipal(ctx, principal)))
		if rec.Code != http.StatusOK || rec.Body.String() != workspaceAUUID {
			t.Fatalf("consoleWorkspaceScope(wrkspc_A) = (%d, %q), want (200, %q)", rec.Code, rec.Body.String(), workspaceAUUID)
		}
	})
}
