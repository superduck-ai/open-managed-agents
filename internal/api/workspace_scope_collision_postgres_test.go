//go:build integration

package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/admin"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/platform"
	"github.com/superduck-ai/open-managed-agents/internal/platformapi"
	"github.com/superduck-ai/open-managed-agents/internal/platformsession"
	"github.com/superduck-ai/open-managed-agents/internal/workbench"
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

	adminSession := platformsession.Session{
		OrganizationUUID: orgUUID,
		VerifiedEmail:    "admin@example.org",
	}

	resolveConsoleScope := func(t *testing.T, ref, header string) (platformapi.ConsoleWorkspaceRequestScope, bool, int) {
		t.Helper()
		server := Server{db: database, logger: slog.Default(), workspaceAccess: workspaceaccess.New(database)}
		req := httptest.NewRequest(http.MethodGet, "/api/console/organizations/"+orgUUID+"/workspaces/"+ref+"/api_keys", nil)
		req.Header.Set("X-Workspace-ID", header)
		resolvedPrincipal, apiErr := server.resolvePlatformSessionPrincipal(req, adminSession, "")
		if apiErr != nil {
			t.Fatalf("resolvePlatformSessionPrincipal(header=%q) error = %+v", header, apiErr)
		}
		routeCtx := chi.NewRouteContext()
		routeCtx.URLParams.Add("orgUuid", orgUUID)
		routeCtx.URLParams.Add("workspaceId", ref)
		req = req.WithContext(auth.WithPrincipal(context.WithValue(ctx, chi.RouteCtxKey, routeCtx), resolvedPrincipal))
		rec := httptest.NewRecorder()
		scope, ok := platformapi.ResolveConsoleWorkspaceRequest(rec, req, database)
		return scope, ok, rec.Code
	}

	t.Run("platform session auth fails closed on ambiguous header and resolves exact UUID on unambiguous headers", func(t *testing.T) {
		server := Server{db: database, logger: slog.Default(), workspaceAccess: workspaceaccess.New(database)}
		ambiguousReq := httptest.NewRequest(http.MethodGet, "/v1/sessions", nil)
		ambiguousReq.Header.Set("X-Workspace-ID", workspaceAUUID)
		if _, apiErr := server.resolvePlatformSessionPrincipal(ambiguousReq, adminSession, ""); apiErr == nil || apiErr.Status != http.StatusInternalServerError {
			t.Fatalf("resolvePlatformSessionPrincipal(header=A uuid) error = %+v, want 500", apiErr)
		}
		for header, wantUUID := range map[string]string{
			workspaceBUUID: workspaceBUUID,
			"wrkspc_A":     workspaceAUUID,
		} {
			req := httptest.NewRequest(http.MethodGet, "/v1/sessions", nil)
			req.Header.Set("X-Workspace-ID", header)
			resolved, apiErr := server.resolvePlatformSessionPrincipal(req, adminSession, "")
			if apiErr != nil || resolved.WorkspaceUUID != wantUUID {
				t.Fatalf("resolvePlatformSessionPrincipal(header=%q) = (%+v, %+v), want WorkspaceUUID %s", header, resolved, apiErr, wantUUID)
			}
		}
	})

	t.Run("console path with colliding A uuid fails closed across all X-Workspace-ID headers including wrkspc_A", func(t *testing.T) {
		for _, header := range []string{workspaceCUUID, workspaceBUUID, "wrkspc_A"} {
			scope, ok, code := resolveConsoleScope(t, workspaceAUUID, header)
			if ok || code != http.StatusInternalServerError {
				t.Fatalf("path=%s header=%s got (ok=%t, status=%d, workspace=%s), want (false, 500)", workspaceAUUID, header, ok, code, scope.WorkspaceUUID)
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

	t.Run("reserved console path default fails closed when both archived is_default and external_id default exist", func(t *testing.T) {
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
		if ok || code != http.StatusInternalServerError {
			t.Fatalf("path=default collision got (ok=%t, status=%d, workspace=%s), want (false, 500)", ok, code, scope.WorkspaceUUID)
		}
	})

	t.Run("reserved console path default preserves 403 when only archived is_default workspace exists", func(t *testing.T) {
		cleanOrgUUID := "08000000-0000-4000-8000-000000000008"
		cleanDefaultUUID := "09000000-0000-4000-8000-000000000009"
		cleanActiveUUID := "0a000000-0000-4000-8000-00000000000a"
		if err := database.CreateDevIdentity(ctx, db.DevIdentity{
			OrganizationUUID: cleanOrgUUID,
			OrganizationName: "Clean Default Org",
			User:             db.AdminUser{ExternalID: "user_clean_admin", Role: "admin", Name: "Clean Admin", Email: "clean@example.org"},
			Workspaces: []db.AdminWorkspace{
				{UUID: cleanDefaultUUID, ExternalID: "wrkspc_clean_default", OrganizationUUID: cleanOrgUUID, Name: "Clean Default", IsDefault: true, CreatedAt: now, DataResidency: []byte(`{}`), Tags: []byte(`{}`)},
				{UUID: cleanActiveUUID, ExternalID: "wrkspc_clean_active", OrganizationUUID: cleanOrgUUID, Name: "Clean Active", CreatedAt: now, DataResidency: []byte(`{}`), Tags: []byte(`{}`)},
			},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := database.ArchiveAdminWorkspace(ctx, cleanOrgUUID, "wrkspc_clean_default"); err != nil {
			t.Fatal(err)
		}
		server := Server{db: database, logger: slog.Default(), workspaceAccess: workspaceaccess.New(database)}
		req := httptest.NewRequest(http.MethodGet, "/api/console/organizations/"+cleanOrgUUID+"/workspaces/default/api_keys", nil)
		req.Header.Set("X-Workspace-ID", cleanActiveUUID)
		resolvedPrincipal, apiErr := server.resolvePlatformSessionPrincipal(req, platformsession.Session{OrganizationUUID: cleanOrgUUID, VerifiedEmail: "clean@example.org"}, "")
		if apiErr != nil {
			t.Fatalf("resolvePlatformSessionPrincipal error = %+v", apiErr)
		}
		routeCtx := chi.NewRouteContext()
		routeCtx.URLParams.Add("orgUuid", cleanOrgUUID)
		routeCtx.URLParams.Add("workspaceId", "default")
		req = req.WithContext(auth.WithPrincipal(context.WithValue(ctx, chi.RouteCtxKey, routeCtx), resolvedPrincipal))
		rec := httptest.NewRecorder()
		scope, ok := platformapi.ResolveConsoleWorkspaceRequest(rec, req, database)
		if ok || rec.Code != http.StatusForbidden {
			t.Fatalf("clean archived default got (ok=%t, status=%d, workspace=%s), want (false, 403)", ok, rec.Code, scope.WorkspaceUUID)
		}
	})

	t.Run("Admin API /v1/organizations/workspaces fails closed on collision and round-trips non-colliding UUID external_id", func(t *testing.T) {
		adminHandler := admin.NewHandler(config.Config{}, database, slog.Default())
		callAdmin := func(method, path, body string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(method, path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			adminHandler.ServeHTTP(rec, req.WithContext(auth.WithPrincipal(ctx, adminPrincipal)))
			return rec
		}

		listRec := callAdmin(http.MethodGet, "/workspaces", "")
		if listRec.Code != http.StatusOK {
			t.Fatalf("GET /workspaces status = %d, body = %s", listRec.Code, listRec.Body.String())
		}
		var listBody struct {
			Data []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"data"`
		}
		if err := json.Unmarshal(listRec.Body.Bytes(), &listBody); err != nil {
			t.Fatalf("decode list: %v", err)
		}
		var foundPublicB bool
		for _, item := range listBody.Data {
			if item.ID == workspaceAUUID && item.Name == "B" {
				foundPublicB = true
			}
		}
		if !foundPublicB {
			t.Fatalf("expected B with public id %s in list: %+v", workspaceAUUID, listBody.Data)
		}

		if rec := callAdmin(http.MethodGet, "/workspaces/"+workspaceAUUID, ""); rec.Code != http.StatusInternalServerError {
			t.Fatalf("GET colliding workspace id status = %d, want 500: %s", rec.Code, rec.Body.String())
		}
		if rec := callAdmin(http.MethodPost, "/workspaces/"+workspaceAUUID, `{"name":"Hijacked A"}`); rec.Code != http.StatusInternalServerError {
			t.Fatalf("POST colliding workspace id status = %d, want 500: %s", rec.Code, rec.Body.String())
		}
		if rec := callAdmin(http.MethodPost, "/workspaces/"+workspaceAUUID+"/archive", `{}`); rec.Code != http.StatusInternalServerError {
			t.Fatalf("POST archive colliding workspace id status = %d, want 500: %s", rec.Code, rec.Body.String())
		}

		afterA, err := database.GetAdminWorkspace(ctx, orgUUID, "wrkspc_A")
		if err != nil {
			t.Fatalf("GetAdminWorkspace(wrkspc_A) error = %v", err)
		}
		if afterA.Name != "A" || afterA.ArchivedAt != nil {
			t.Fatalf("workspace A was unexpectedly mutated or archived: %+v", afterA)
		}

		nonCollidingUUID := uuid.NewV4().String()
		nonCollidingExtID := uuid.NewV4().String()
		if _, err := database.CreateAdminWorkspace(ctx, db.AdminWorkspace{
			UUID: nonCollidingUUID, ExternalID: nonCollidingExtID, OrganizationUUID: orgUUID,
			Name: "NonColliding D", CreatedAt: now, DataResidency: []byte(`{}`), Tags: []byte(`{}`),
		}); err != nil {
			t.Fatal(err)
		}
		if rec := callAdmin(http.MethodGet, "/workspaces/"+nonCollidingExtID, ""); rec.Code != http.StatusOK {
			t.Fatalf("GET non-colliding UUID external_id status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if rec := callAdmin(http.MethodPost, "/workspaces/"+nonCollidingExtID, `{"name":"Renamed D"}`); rec.Code != http.StatusOK {
			t.Fatalf("POST non-colliding UUID external_id status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if rec := callAdmin(http.MethodPost, "/workspaces/"+nonCollidingExtID+"/archive", `{}`); rec.Code != http.StatusOK {
			t.Fatalf("POST archive non-colliding UUID external_id status = %d, body = %s", rec.Code, rec.Body.String())
		}
		afterD, err := database.GetAdminWorkspace(ctx, orgUUID, nonCollidingUUID)
		if err != nil || afterD.Name != "Renamed D" || afterD.ArchivedAt == nil {
			t.Fatalf("non-colliding workspace D after update+archive = (%+v, %v)", afterD, err)
		}
	})

	t.Run("Workbench cross-workspace collision prevents unauthorized read/write/restore in B for both sort orders", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			nameA string
			nameB string
		}{
			{name: "B sorts before A", nameA: "ZZZ_Workspace_A", nameB: "AAA_Workspace_B"},
			{name: "A sorts before B", nameA: "AAA_Workspace_A", nameB: "ZZZ_Workspace_B"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				wbOrgUUID := uuid.NewV4().String()
				wbAUUID := uuid.NewV4().String()
				wbBUUID := uuid.NewV4().String()
				if err := database.CreateDevIdentity(ctx, db.DevIdentity{
					OrganizationUUID: wbOrgUUID,
					OrganizationName: "Workbench " + tc.name,
					User:             db.AdminUser{ExternalID: "wb_admin_" + wbOrgUUID, Role: "admin", Name: "WB Admin", Email: "wb-admin-" + wbOrgUUID + "@example.org"},
					Workspaces: []db.AdminWorkspace{
						{UUID: wbAUUID, ExternalID: "wrkspc_wb_a_" + wbOrgUUID, OrganizationUUID: wbOrgUUID, Name: tc.nameA, CreatedAt: now, DataResidency: []byte(`{}`), Tags: []byte(`{}`)},
						{UUID: wbBUUID, ExternalID: wbAUUID, OrganizationUUID: wbOrgUUID, Name: tc.nameB, CreatedAt: now, DataResidency: []byte(`{}`), Tags: []byte(`{}`)},
					},
				}); err != nil {
					t.Fatal(err)
				}
				if err := database.CreateDevIdentity(ctx, db.DevIdentity{
					OrganizationUUID: wbOrgUUID,
					OrganizationName: "Workbench " + tc.name,
					User:             db.AdminUser{ExternalID: "wb_user_a_" + wbOrgUUID, Role: "user", Name: "WB User A", Email: "wb-user-" + wbOrgUUID + "@example.org"},
				}); err != nil {
					t.Fatal(err)
				}
				wbUser, err := database.GetAdminUser(ctx, wbOrgUUID, "wb_user_a_"+wbOrgUUID)
				if err != nil {
					t.Fatal(err)
				}
				if err := database.EnsureAdminWorkspaceMember(ctx, wbOrgUUID, wbAUUID, "wrkspc_wb_a_"+wbOrgUUID, wbUser.UUID, wbUser.ExternalID, "workspace_user"); err != nil {
					t.Fatal(err)
				}
				promptA, err := database.UpsertWorkbenchPrompt(ctx, platform.WorkbenchPromptRecord{
					OrgUUID: wbOrgUUID, PromptUUID: "prompt_a_" + wbOrgUUID, WorkspaceUUID: wbAUUID, WorkspaceDisplayID: "wrkspc_wb_a_" + wbOrgUUID, Name: "Prompt A",
				})
				if err != nil {
					t.Fatal(err)
				}
				promptB, err := database.UpsertWorkbenchPrompt(ctx, platform.WorkbenchPromptRecord{
					OrgUUID: wbOrgUUID, PromptUUID: "prompt_b_" + wbOrgUUID, WorkspaceUUID: wbBUUID, WorkspaceDisplayID: wbAUUID, Name: "Secret Prompt B",
				})
				if err != nil {
					t.Fatal(err)
				}

				router := chi.NewRouter()
				router.Route("/api/organizations/{orgUuid}", func(r chi.Router) {
					workbench.RegisterOrgWorkbenchRoutes(r, database, nil, slog.Default(), nil)
				})

				userPrincipal := auth.Principal{
					OrganizationUUID: wbOrgUUID,
					UserUUID:         wbUser.UUID,
					UserExternalID:   wbUser.ExternalID,
				}
				callWB := func(method, path, body string) *httptest.ResponseRecorder {
					req := httptest.NewRequest(method, path, strings.NewReader(body))
					req.Header.Set("Content-Type", "application/json")
					rec := httptest.NewRecorder()
					router.ServeHTTP(rec, req.WithContext(auth.WithPrincipal(ctx, userPrincipal)))
					return rec
				}

				if rec := callWB(http.MethodGet, "/api/organizations/"+wbOrgUUID+"/workspaces/"+wbAUUID+"/prompts", ""); rec.Code != http.StatusInternalServerError {
					t.Fatalf("colliding workbench GET status = %d, want 500: %s", rec.Code, rec.Body.String())
				}
				if rec := callWB(http.MethodPost, "/api/organizations/"+wbOrgUUID+"/workspaces/"+wbAUUID+"/prompts", `{"name":"Hijacked B"}`); rec.Code != http.StatusInternalServerError {
					t.Fatalf("colliding workbench POST status = %d, want 500: %s", rec.Code, rec.Body.String())
				}
				if rec := callWB(http.MethodGet, "/api/organizations/"+wbOrgUUID+"/workspaces/"+wbBUUID+"/prompts", ""); rec.Code != http.StatusForbidden {
					t.Fatalf("unauthorized B workbench GET status = %d, want 403: %s", rec.Code, rec.Body.String())
				}
				if rec := callWB(http.MethodPost, "/api/organizations/"+wbOrgUUID+"/workspaces/"+wbBUUID+"/prompts", `{"name":"Unauthorized B"}`); rec.Code != http.StatusForbidden {
					t.Fatalf("unauthorized B workbench POST status = %d, want 403: %s", rec.Code, rec.Body.String())
				}

				okList := callWB(http.MethodGet, "/api/organizations/"+wbOrgUUID+"/workspaces/wrkspc_wb_a_"+wbOrgUUID+"/prompts", "")
				if okList.Code != http.StatusOK {
					t.Fatalf("authorized A workbench GET status = %d, body = %s", okList.Code, okList.Body.String())
				}
				if strings.Contains(okList.Body.String(), promptB.PromptUUID) || !strings.Contains(okList.Body.String(), promptA.PromptUUID) {
					t.Fatalf("unexpected A workbench listing: %s", okList.Body.String())
				}
				okCreate := callWB(http.MethodPost, "/api/organizations/"+wbOrgUUID+"/workspaces/wrkspc_wb_a_"+wbOrgUUID+"/prompts", `{"name":"Created In A"}`)
				if okCreate.Code != http.StatusOK {
					t.Fatalf("authorized A workbench POST status = %d, body = %s", okCreate.Code, okCreate.Body.String())
				}
				if rec := callWB(http.MethodGet, "/api/organizations/"+wbOrgUUID+"/workbench/prompts/"+promptA.PromptUUID, ""); rec.Code != http.StatusOK {
					t.Fatalf("authorized promptA GET status = %d, want 200: %s", rec.Code, rec.Body.String())
				}
				if rec := callWB(http.MethodGet, "/api/organizations/"+wbOrgUUID+"/workbench/prompts/"+promptB.PromptUUID, ""); rec.Code != http.StatusForbidden {
					t.Fatalf("unauthorized promptB GET status = %d, want 403: %s", rec.Code, rec.Body.String())
				}
				bPrompts, err := database.ListWorkbenchPrompts(ctx, wbOrgUUID, wbBUUID)
				if err != nil {
					t.Fatal(err)
				}
				if len(bPrompts) != 1 || bPrompts[0].PromptUUID != promptB.PromptUUID || bPrompts[0].Name != "Secret Prompt B" {
					t.Fatalf("workspace B prompts unexpectedly changed: %+v", bPrompts)
				}
			})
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
			resolved, apiErr := server.resolvePlatformSessionPrincipal(req, adminSession, "")
			if apiErr != nil || resolved.WorkspaceUUID != workspaceBUUID {
				t.Fatalf("resolvePlatformSessionPrincipal(header=B) = (%+v, %+v), want WorkspaceUUID %s", resolved, apiErr, workspaceBUUID)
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

		t.Run("reverse collision: unambiguous wrkspc_A never re-triggers collision via A uuid", func(t *testing.T) {
			if err := database.CreateDevIdentity(ctx, db.DevIdentity{
				OrganizationUUID: orgUUID,
				OrganizationName: "Collision Test Org",
				User: db.AdminUser{
					ExternalID: "user_target_a",
					Role:       "user",
					Name:       "Target A",
					Email:      "target-a@example.org",
				},
			}); err != nil {
				t.Fatal(err)
			}
			targetA, err := database.GetAdminUser(ctx, orgUUID, "user_target_a")
			if err != nil {
				t.Fatal(err)
			}

			memberRouter := chi.NewRouter()
			memberRouter.Route("/organizations/{orgUuid}", func(r chi.Router) {
				platformapi.RegisterConsoleWorkspaceMemberRoutes(r, database)
			})
			postReq := httptest.NewRequest(
				http.MethodPost,
				"/organizations/"+orgUUID+"/workspaces/wrkspc_A/members",
				strings.NewReader(`{"user_id":"user_target_a","workspace_role":"workspace_user"}`),
			)
			postRec := httptest.NewRecorder()
			memberRouter.ServeHTTP(postRec, postReq.WithContext(auth.WithPrincipal(ctx, adminPrincipal)))
			if postRec.Code != http.StatusOK && postRec.Code != http.StatusCreated {
				t.Fatalf("POST member to wrkspc_A status = %d, want 200/201: %s", postRec.Code, postRec.Body.String())
			}
			if _, err := database.GetAdminWorkspaceMember(ctx, orgUUID, workspaceAUUID, targetA.UUID); err != nil {
				t.Fatalf("member missing in workspace A: %v", err)
			}
			if _, err := database.GetAdminWorkspaceMember(ctx, orgUUID, workspaceBUUID, targetA.UUID); err == nil {
				t.Fatal("member unexpectedly written to workspace B")
			}

			adminHandler := admin.NewHandler(config.Config{}, database, slog.Default())
			callAdmin := func(path string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodGet, path, nil)
				rec := httptest.NewRecorder()
				adminHandler.ServeHTTP(rec, req.WithContext(auth.WithPrincipal(ctx, adminPrincipal)))
				return rec
			}
			listMembersRec := callAdmin("/workspaces/wrkspc_A/members")
			if listMembersRec.Code != http.StatusOK || !strings.Contains(listMembersRec.Body.String(), "user_target_a") {
				t.Fatalf("GET /workspaces/wrkspc_A/members status = %d body = %s", listMembersRec.Code, listMembersRec.Body.String())
			}
			getMemberRec := callAdmin("/workspaces/wrkspc_A/members/user_target_a")
			if getMemberRec.Code != http.StatusOK || !strings.Contains(getMemberRec.Body.String(), "workspace_user") {
				t.Fatalf("GET /workspaces/wrkspc_A/members/user_target_a status = %d body = %s", getMemberRec.Code, getMemberRec.Body.String())
			}

			scopeRouter := chi.NewRouter()
			scopeRouter.Route("/api/console/organizations/{orgUuid}/workspaces/{workspaceId}", func(r chi.Router) {
				r.With(server.consoleWorkspaceScope).Get("/check", func(w http.ResponseWriter, r *http.Request) {
					resolved, _ := auth.PrincipalFromContext(r.Context())
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(resolved.WorkspaceUUID))
				})
			})
			scopeReq := httptest.NewRequest(http.MethodGet, "/api/console/organizations/"+orgUUID+"/workspaces/wrkspc_A/check", nil)
			scopeReq.Header.Set("X-Workspace-ID", workspaceBUUID)
			headerBPrincipal, apiErr := server.resolvePlatformSessionPrincipal(scopeReq, adminSession, "")
			if apiErr != nil {
				t.Fatalf("resolvePlatformSessionPrincipal(header=B) error = %+v", apiErr)
			}
			scopeRec := httptest.NewRecorder()
			scopeRouter.ServeHTTP(scopeRec, scopeReq.WithContext(auth.WithPrincipal(ctx, headerBPrincipal)))
			if scopeRec.Code != http.StatusOK || scopeRec.Body.String() != workspaceAUUID {
				t.Fatalf("consoleWorkspaceScope(wrkspc_A) = (%d, %q), want (200, %q)", scopeRec.Code, scopeRec.Body.String(), workspaceAUUID)
			}

			resolveHeaderA := func(t *testing.T, req *http.Request) auth.Principal {
				t.Helper()
				req.Header.Set("X-Workspace-ID", "wrkspc_A")
				resolved, apiErr := server.resolvePlatformSessionPrincipal(req, adminSession, "")
				if apiErr != nil || resolved.WorkspaceUUID != workspaceAUUID {
					t.Fatalf("resolvePlatformSessionPrincipal(header=wrkspc_A) = (%+v, %+v), want WorkspaceUUID %s", resolved, apiErr, workspaceAUUID)
				}
				return resolved
			}

			for _, ref := range []string{"", "default"} {
				req := httptest.NewRequest(http.MethodGet, "/api/organizations/"+orgUUID+"/env-oauth/providers", nil)
				resolved := resolveHeaderA(t, req)
				rec := httptest.NewRecorder()
				workspace, ok := server.resolveEnvOAuthWorkspace(rec, req.WithContext(ctx), resolved, ref)
				if !ok || workspace.UUID != workspaceAUUID {
					t.Fatalf("resolveEnvOAuthWorkspace(header=wrkspc_A, ref=%q) = (%+v, %t, status=%d), want WorkspaceUUID %s", ref, workspace, ok, rec.Code, workspaceAUUID)
				}
			}

			reverseCases := []struct {
				name    string
				vaultID string
				want    int
			}{
				{name: "A-only archived vault hits conflict from header wrkspc_A", vaultID: vaultA.ExternalID, want: http.StatusConflict},
				{name: "B-only archived vault is missed from header wrkspc_A", vaultID: vaultB.ExternalID, want: http.StatusNotFound},
			}
			for _, tc := range reverseCases {
				for _, route := range []string{"mcp", "env-oauth"} {
					body := `{"workspace_id":"default","vault_id":"` + tc.vaultID + `","redirect_url":"https://example.org/oauth/vault/env-success",`
					if route == "mcp" {
						body += `"mcp_server_url":"https://example.org/mcp"}`
					} else {
						body += `"provider_id":"example","secret_name":"EXAMPLE","networking":{"type":"unrestricted"}}`
					}
					req := httptest.NewRequest(http.MethodPost, "/api/organizations/"+orgUUID+"/"+route+"/vault-auth/start", strings.NewReader(body))
					resolved := resolveHeaderA(t, req)
					rec := httptest.NewRecorder()
					router.ServeHTTP(rec, req.WithContext(auth.WithPrincipal(ctx, resolved)))
					if rec.Code != tc.want {
						t.Fatalf("%s route=%s status=%d, want %d: %s", tc.name, route, rec.Code, tc.want, rec.Body.String())
					}
				}
			}
		})
	})
}
