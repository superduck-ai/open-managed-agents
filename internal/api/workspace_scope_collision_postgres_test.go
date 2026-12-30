//go:build integration

package api

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/admin"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/platformapi"
	"github.com/superduck-ai/open-managed-agents/internal/workspaceaccess"
)

func TestWorkspaceIdentifierCollisionSafetyPostgres(t *testing.T) {
	database := platformAdminAPIDatabase(t)
	ctx := t.Context()

	orgUUID := "01000000-0000-4000-8000-000000000001"
	workspaceAUUID := "02000000-0000-4000-8000-000000000002"
	workspaceBUUID := "03000000-0000-4000-8000-000000000003"
	workspaceCUUID := "04000000-0000-4000-8000-000000000004"

	now := time.Now().UTC().Truncate(time.Second)
	identity := db.DevIdentity{
		OrganizationUUID: orgUUID,
		OrganizationName: "Collision Test Org",
		User: db.AdminUser{
			ExternalID: "user_admin",
			Role:       "admin",
			Name:       "Admin",
			Email:      "admin@example.org",
		},
		Workspaces: []db.AdminWorkspace{
			{UUID: workspaceAUUID, ExternalID: "wrkspc_A", OrganizationUUID: orgUUID, Name: "A", CreatedAt: now, DataResidency: []byte(`{}`), Tags: []byte(`{}`)},
			{UUID: workspaceBUUID, ExternalID: workspaceAUUID, OrganizationUUID: orgUUID, Name: "B", CreatedAt: now, DataResidency: []byte(`{}`), Tags: []byte(`{}`)},
			{UUID: workspaceCUUID, ExternalID: "default", OrganizationUUID: orgUUID, Name: "C", CreatedAt: now, DataResidency: []byte(`{}`), Tags: []byte(`{}`)},
		},
	}
	if err := database.CreateDevIdentity(ctx, identity); err != nil {
		t.Fatal(err)
	}
	if err := database.CreateDevIdentity(ctx, db.DevIdentity{
		OrganizationUUID: orgUUID,
		OrganizationName: "Collision Test Org",
		User: db.AdminUser{
			ExternalID: "user_target",
			Role:       "user",
			Name:       "Target",
			Email:      "target@example.org",
		},
	}); err != nil {
		t.Fatal(err)
	}
	target, err := database.GetAdminUser(ctx, orgUUID, "user_target")
	if err != nil {
		t.Fatal(err)
	}

	adminPrincipal := auth.Principal{
		OrganizationUUID: orgUUID,
		UserExternalID:   "user_admin",
		WorkspaceAccess:  auth.WorkspaceAccess{OrganizationRole: "admin", Role: "workspace_admin"},
	}

	t.Run("member POST targets exact workspace B when B external_id equals A uuid", func(t *testing.T) {
		router := chi.NewRouter()
		router.Route("/organizations/{orgUuid}", func(r chi.Router) {
			platformapi.RegisterConsoleWorkspaceMemberRoutes(r, database)
		})
		req := httptest.NewRequest(
			http.MethodPost,
			"/organizations/"+orgUUID+"/workspaces/"+workspaceBUUID+"/members",
			strings.NewReader(`{"user_id":"user_target","workspace_role":"workspace_user"}`),
		)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req.WithContext(auth.WithPrincipal(ctx, adminPrincipal)))
		if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Fatalf("POST member to B status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if _, err := database.GetAdminWorkspaceMember(ctx, orgUUID, workspaceAUUID, target.UUID); err == nil {
			t.Fatal("member unexpectedly written to workspace A")
		}
		if _, err := database.GetAdminWorkspaceMember(ctx, orgUUID, workspaceBUUID, target.UUID); err != nil {
			t.Fatalf("member missing in workspace B: %v", err)
		}

		adminService := admin.NewService(config.Config{}, database)
		member, err := adminService.GetWorkspaceMember(ctx, adminPrincipal, workspaceBUUID, target.ExternalID)
		if err != nil || member.WorkspaceRole != "workspace_user" {
			t.Fatalf("GetWorkspaceMember(B) = (%+v, %v), want workspace_user", member, err)
		}
	})

	resolveConsoleScope := func(t *testing.T, ref, header string) (platformapi.ConsoleWorkspaceRequestScope, bool, int) {
		t.Helper()
		principal := auth.Principal{OrganizationUUID: orgUUID, UserExternalID: "user_admin"}
		server := Server{logger: slog.Default(), workspaceAccess: workspaceaccess.New(database)}
		req := httptest.NewRequest(http.MethodGet, "/api/console/organizations/"+orgUUID+"/workspaces/"+ref+"/api_keys", nil)
		req.Header.Set("X-Workspace-ID", header)
		resolvedPrincipal, apiErr := server.resolvePlatformWorkspaceScope(req, principal)
		if apiErr != nil {
			t.Fatalf("resolvePlatformWorkspaceScope(header=%q) error = %+v", header, apiErr)
		}
		routeCtx := chi.NewRouteContext()
		routeCtx.URLParams.Add("orgUuid", orgUUID)
		routeCtx.URLParams.Add("workspaceId", ref)
		req = req.WithContext(auth.WithPrincipal(context.WithValue(ctx, chi.RouteCtxKey, routeCtx), resolvedPrincipal))
		rec := httptest.NewRecorder()
		scope, ok := platformapi.ResolveConsoleWorkspaceRequest(rec, req, database)
		return scope, ok, rec.Code
	}

	t.Run("console path with A uuid selects A regardless of X-Workspace-ID header", func(t *testing.T) {
		for _, header := range []string{workspaceCUUID, workspaceBUUID} {
			scope, ok, code := resolveConsoleScope(t, workspaceAUUID, header)
			if !ok || scope.WorkspaceUUID != workspaceAUUID {
				t.Fatalf("path=%s header=%s got (ok=%t, status=%d, workspace=%s), want (true, %s)", workspaceAUUID, header, ok, code, scope.WorkspaceUUID, workspaceAUUID)
			}
		}
	})

	t.Run("reserved console path default returns 404 when no is_default workspace exists", func(t *testing.T) {
		for _, header := range []string{workspaceCUUID, workspaceBUUID} {
			scope, ok, code := resolveConsoleScope(t, "default", header)
			if ok || code != http.StatusNotFound {
				t.Fatalf("path=default header=%s got (ok=%t, status=%d, workspace=%s), want (false, 404)", header, ok, code, scope.WorkspaceUUID)
			}
		}
	})

	t.Run("reserved console path default preserves 403 when is_default workspace is archived", func(t *testing.T) {
		defaultUUID := "05000000-0000-4000-8000-000000000005"
		if _, err := database.CreateAdminWorkspace(ctx, db.AdminWorkspace{
			UUID: defaultUUID, ExternalID: "wrkspc_default_archived", OrganizationUUID: orgUUID,
			Name: "Archived Default", IsDefault: true, CreatedAt: now, DataResidency: []byte(`{}`), Tags: []byte(`{}`),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := database.ArchiveAdminWorkspace(ctx, orgUUID, "wrkspc_default_archived"); err != nil {
			t.Fatal(err)
		}
		scope, ok, code := resolveConsoleScope(t, "default", workspaceBUUID)
		if ok || code != http.StatusForbidden {
			t.Fatalf("path=default archived got (ok=%t, status=%d, workspace=%s), want (false, 403)", ok, code, scope.WorkspaceUUID)
		}
	})

	t.Run("OAuth handlers preserve header-selected workspace B when B external_id equals A uuid", func(t *testing.T) {
		vaultA, err := database.CreateVault(ctx, db.Vault{
			UUID: "06000000-0000-4000-8000-000000000006", ExternalID: "vault_A_only",
			OrganizationUUID: orgUUID, WorkspaceUUID: workspaceAUUID, DisplayName: "Vault A",
			Metadata: []byte(`{}`), CreatedAt: now, UpdatedAt: now,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := database.ArchiveVault(ctx, workspaceAUUID, vaultA.ExternalID); err != nil {
			t.Fatal(err)
		}
		vaultB, err := database.CreateVault(ctx, db.Vault{
			UUID: "07000000-0000-4000-8000-000000000007", ExternalID: "vault_B_only",
			OrganizationUUID: orgUUID, WorkspaceUUID: workspaceBUUID, DisplayName: "Vault B",
			Metadata: []byte(`{}`), CreatedAt: now, UpdatedAt: now,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := database.ArchiveVault(ctx, workspaceBUUID, vaultB.ExternalID); err != nil {
			t.Fatal(err)
		}

		server := Server{db: database, logger: slog.Default(), workspaceAccess: workspaceaccess.New(database)}
		router := chi.NewRouter()
		router.Post("/api/organizations/{orgUuid}/mcp/vault-auth/start", server.handlePlatformMCPVaultAuthStart)
		router.Post("/api/organizations/{orgUuid}/env-oauth/vault-auth/start", server.handleEnvOAuthVaultAuthStart)

		resolveHeaderB := func(t *testing.T, req *http.Request) auth.Principal {
			t.Helper()
			req.Header.Set("X-Workspace-ID", workspaceBUUID)
			resolved, apiErr := server.resolvePlatformWorkspaceScope(req, auth.Principal{OrganizationUUID: orgUUID, UserExternalID: "user_admin"})
			if apiErr != nil || resolved.WorkspaceUUID != workspaceBUUID {
				t.Fatalf("resolvePlatformWorkspaceScope(header=B) = (%+v, %+v), want WorkspaceUUID %s", resolved, apiErr, workspaceBUUID)
			}
			return resolved
		}

		for _, ref := range []string{"", "default"} {
			req := httptest.NewRequest(http.MethodGet, "/api/organizations/"+orgUUID+"/env-oauth/providers", nil)
			resolved := resolveHeaderB(t, req)
			rec := httptest.NewRecorder()
			workspace, ok := server.resolveEnvOAuthWorkspace(rec, req.WithContext(ctx), resolved, ref)
			if !ok || workspace.UUID != workspaceBUUID {
				t.Fatalf("resolveEnvOAuthWorkspace(ref=%q) = (%+v, %t, status=%d), want WorkspaceUUID %s", ref, workspace, ok, rec.Code, workspaceBUUID)
			}
		}

		cases := []struct {
			name    string
			vaultID string
			want    int
		}{
			{name: "A-only archived vault is missed from workspace B", vaultID: vaultA.ExternalID, want: http.StatusNotFound},
			{name: "B-only archived vault hits conflict from workspace B", vaultID: vaultB.ExternalID, want: http.StatusConflict},
		}
		for _, tc := range cases {
			for _, route := range []string{"mcp", "env-oauth"} {
				for _, ref := range []string{workspaceBUUID, "default"} {
					body := `{"workspace_id":"` + ref + `","vault_id":"` + tc.vaultID + `","redirect_url":"https://example.org/oauth/vault/env-success",`
					if route == "mcp" {
						body += `"mcp_server_url":"https://example.org/mcp"}`
					} else {
						body += `"provider_id":"example","secret_name":"EXAMPLE","networking":{"type":"unrestricted"}}`
					}
					req := httptest.NewRequest(http.MethodPost, "/api/organizations/"+orgUUID+"/"+route+"/vault-auth/start", strings.NewReader(body))
					resolved := resolveHeaderB(t, req)
					rec := httptest.NewRecorder()
					router.ServeHTTP(rec, req.WithContext(auth.WithPrincipal(ctx, resolved)))
					if rec.Code != tc.want {
						t.Fatalf("%s route=%s body_workspace=%s status=%d, want %d: %s", tc.name, route, ref, rec.Code, tc.want, rec.Body.String())
					}
				}
			}
		}
	})
}
