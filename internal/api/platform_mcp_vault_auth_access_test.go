package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/workspaceaccess"
)

type fakeMCPVaultWorkspaceStore struct {
	users      map[string]db.AdminUser
	workspaces map[string]db.AdminWorkspace
	members    map[string]db.AdminWorkspaceMember
	err        error
}

func (f *fakeMCPVaultWorkspaceStore) GetAdminUser(_ context.Context, orgUUID, userID string) (db.AdminUser, error) {
	if f.err != nil {
		return db.AdminUser{}, f.err
	}
	user, ok := f.users[orgUUID+"|"+userID]
	if !ok {
		return db.AdminUser{}, db.ErrNotFound
	}
	return user, nil
}

func (f *fakeMCPVaultWorkspaceStore) GetAdminWorkspace(_ context.Context, orgUUID, workspaceID string) (db.AdminWorkspace, error) {
	if f.err != nil {
		return db.AdminWorkspace{}, f.err
	}
	workspace, ok := f.workspaces[orgUUID+"|"+workspaceID]
	if !ok {
		return db.AdminWorkspace{}, db.ErrNotFound
	}
	return workspace, nil
}

func (f *fakeMCPVaultWorkspaceStore) GetAdminWorkspaceMember(_ context.Context, orgUUID, workspaceID, userID string) (db.AdminWorkspaceMember, error) {
	if f.err != nil {
		return db.AdminWorkspaceMember{}, f.err
	}
	member, ok := f.members[orgUUID+"|"+workspaceID+"|"+userID]
	if !ok {
		return db.AdminWorkspaceMember{}, db.ErrNotFound
	}
	return member, nil
}

func newMCPVaultAuthAccessTestServer(store workspaceaccess.Store) *Server {
	return &Server{
		workspaceAccess: workspaceaccess.New(store),
		logger:          slog.New(slog.DiscardHandler),
	}
}

func TestHandlePlatformMCPVaultAuthStartEnforcesWorkspaceAccess(t *testing.T) {
	orgUUID := "11111111-1111-4111-8111-111111111111"
	archivedAt := time.Now().UTC()
	store := &fakeMCPVaultWorkspaceStore{
		users: map[string]db.AdminUser{
			orgUUID + "|user_regular": {
				UUID:             "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
				ExternalID:       "user_regular",
				OrganizationUUID: orgUUID,
				Role:             "user",
			},
			orgUUID + "|user_admin": {
				UUID:             "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
				ExternalID:       "user_admin",
				OrganizationUUID: orgUUID,
				Role:             "admin",
			},
		},
		workspaces: map[string]db.AdminWorkspace{
			orgUUID + "|wrkspc_default": {
				UUID:             "22222222-2222-4222-8222-222222222222",
				ExternalID:       "wrkspc_default",
				OrganizationUUID: orgUUID,
				IsDefault:        true,
			},
			orgUUID + "|wrkspc_foreign": {
				UUID:             "33333333-3333-4333-8333-333333333333",
				ExternalID:       "wrkspc_foreign",
				OrganizationUUID: orgUUID,
				IsDefault:        false,
			},
			orgUUID + "|wrkspc_archived": {
				UUID:             "44444444-4444-4444-8444-444444444444",
				ExternalID:       "wrkspc_archived",
				OrganizationUUID: orgUUID,
				IsDefault:        false,
				ArchivedAt:       &archivedAt,
			},
		},
		members: map[string]db.AdminWorkspaceMember{},
	}

	server := newMCPVaultAuthAccessTestServer(store)
	regularPrincipal := auth.Principal{
		OrganizationUUID:    orgUUID,
		UserExternalID:      "user_regular",
		WorkspaceExternalID: "wrkspc_default",
	}

	for _, tc := range []struct {
		name        string
		workspaceID string
	}{
		{name: "unauthorized non-default workspace", workspaceID: "wrkspc_foreign"},
		{name: "nonexistent workspace", workspaceID: "wrkspc_missing"},
		{name: "archived workspace", workspaceID: "wrkspc_archived"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"vault_id":"vlt_foreign","workspace_id":"` + tc.workspaceID + `","redirect_url":"https://app.example/oauth/vault/success","mcp_server_url":"https://mcp.example/v1"}`
			req := httptest.NewRequest(http.MethodPost, "/api/organizations/"+orgUUID+"/mcp/vault-auth/start", strings.NewReader(body))
			req = req.WithContext(auth.WithPrincipal(req.Context(), regularPrincipal))
			routeCtx := chi.NewRouteContext()
			routeCtx.URLParams.Add("orgUuid", orgUUID)
			req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx))

			recorder := httptest.NewRecorder()
			server.handlePlatformMCPVaultAuthStart(recorder, req)

			if recorder.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403: %s", recorder.Code, recorder.Body.String())
			}
			var payload map[string]any
			if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
				t.Fatalf("decode error payload: %v", err)
			}
			if payload["error_code"] != platformMCPVaultAuthVerificationRequestFailed {
				t.Fatalf("error_code = %v, want %q", payload["error_code"], platformMCPVaultAuthVerificationRequestFailed)
			}
		})
	}
}

func TestResolvePlatformMCPVaultAuthWorkspaceAllowsAuthorizedPrincipals(t *testing.T) {
	orgUUID := "11111111-1111-4111-8111-111111111111"
	store := &fakeMCPVaultWorkspaceStore{
		users: map[string]db.AdminUser{
			orgUUID + "|user_member": {
				UUID:             "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
				ExternalID:       "user_member",
				OrganizationUUID: orgUUID,
				Role:             "user",
			},
			orgUUID + "|user_admin": {
				UUID:             "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
				ExternalID:       "user_admin",
				OrganizationUUID: orgUUID,
				Role:             "admin",
			},
		},
		workspaces: map[string]db.AdminWorkspace{
			orgUUID + "|wrkspc_default": {
				UUID:             "22222222-2222-4222-8222-222222222222",
				ExternalID:       "wrkspc_default",
				OrganizationUUID: orgUUID,
				IsDefault:        true,
			},
			orgUUID + "|wrkspc_team": {
				UUID:             "33333333-3333-4333-8333-333333333333",
				ExternalID:       "wrkspc_team",
				OrganizationUUID: orgUUID,
				IsDefault:        false,
			},
		},
		members: map[string]db.AdminWorkspaceMember{
			orgUUID + "|wrkspc_team|user_member": {
				OrganizationUUID:    orgUUID,
				WorkspaceUUID:       "33333333-3333-4333-8333-333333333333",
				WorkspaceExternalID: "wrkspc_team",
				UserUUID:            "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
				UserExternalID:      "user_member",
				WorkspaceRole:       "workspace_user",
			},
		},
	}

	server := newMCPVaultAuthAccessTestServer(store)

	for _, tc := range []struct {
		name        string
		principal   auth.Principal
		workspaceID string
		wantUUID    string
	}{
		{
			name: "default workspace alias for regular user",
			principal: auth.Principal{
				OrganizationUUID:    orgUUID,
				UserExternalID:      "user_member",
				WorkspaceExternalID: "wrkspc_default",
			},
			workspaceID: "default",
			wantUUID:    "22222222-2222-4222-8222-222222222222",
		},
		{
			name: "explicit workspace member",
			principal: auth.Principal{
				OrganizationUUID:    orgUUID,
				UserExternalID:      "user_member",
				WorkspaceExternalID: "wrkspc_default",
			},
			workspaceID: "wrkspc_team",
			wantUUID:    "33333333-3333-4333-8333-333333333333",
		},
		{
			name: "organization admin on non-default workspace",
			principal: auth.Principal{
				OrganizationUUID:    orgUUID,
				UserExternalID:      "user_admin",
				WorkspaceExternalID: "wrkspc_default",
			},
			workspaceID: "wrkspc_team",
			wantUUID:    "33333333-3333-4333-8333-333333333333",
		},
		{
			name: "platform admin",
			principal: auth.Principal{
				AccountUUID:              "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
				CredentialType:           auth.CredentialTypePlatformSession,
				OrganizationUUID:         orgUUID,
				OrganizationAccessSource: auth.OrganizationAccessPlatformAdmin,
				WorkspaceAccess: auth.WorkspaceAccess{
					OrganizationRole: "admin",
					Role:             "workspace_admin",
					Source:           string(auth.OrganizationAccessPlatformAdmin),
				},
			},
			workspaceID: "wrkspc_team",
			wantUUID:    "33333333-3333-4333-8333-333333333333",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/organizations/"+orgUUID+"/mcp/vault-auth/start", nil)
			recorder := httptest.NewRecorder()
			workspace, ok := server.resolvePlatformMCPVaultAuthWorkspace(recorder, req, tc.principal, tc.workspaceID)
			if !ok {
				t.Fatalf("resolvePlatformMCPVaultAuthWorkspace denied: status=%d body=%s", recorder.Code, recorder.Body.String())
			}
			if workspace.UUID != tc.wantUUID {
				t.Fatalf("workspace.UUID = %q, want %q", workspace.UUID, tc.wantUUID)
			}
		})
	}

	t.Run("backend failure returns 500", func(t *testing.T) {
		errServer := newMCPVaultAuthAccessTestServer(&fakeMCPVaultWorkspaceStore{err: errors.New("db unavailable")})
		req := httptest.NewRequest(http.MethodPost, "/api/organizations/"+orgUUID+"/mcp/vault-auth/start", nil)
		recorder := httptest.NewRecorder()
		if _, ok := errServer.resolvePlatformMCPVaultAuthWorkspace(recorder, req, auth.Principal{
			OrganizationUUID: orgUUID,
			UserExternalID:   "user_member",
		}, "wrkspc_team"); ok {
			t.Fatal("expected failure on store error")
		}
		if recorder.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", recorder.Code)
		}
	})
}
