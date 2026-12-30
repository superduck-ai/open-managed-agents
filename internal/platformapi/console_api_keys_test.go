package platformapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"

	"github.com/go-chi/chi/v5"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestListConsoleWorkspaceAPIKeysRejectsUnknownWorkspaceBeforeStoreQuery(t *testing.T) {
	store := &consoleAPIKeyScopeStore{}
	request := consoleWorkspaceAPIKeyTestRequest("workspace_missing")
	recorder := httptest.NewRecorder()

	handleListConsoleWorkspaceAPIKeys(store, testLogger()).ServeHTTP(recorder, request)

	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d: %s", recorder.Code, http.StatusNotFound, recorder.Body.String())
	}
	if store.apiKeyListCalls != 0 {
		t.Fatalf("API key list calls = %d, want 0", store.apiKeyListCalls)
	}
}

func TestListConsoleWorkspaceAPIKeysResolvesExternalIDOnceAtBoundary(t *testing.T) {
	workspaceUUID := "00000000-0000-4000-8000-000000000001"
	store := &consoleAPIKeyScopeStore{
		workspaces: []ConsoleWorkspace{{
			UUID:       workspaceUUID,
			ExternalID: "workspace_test",
		}},
	}
	request := consoleWorkspaceAPIKeyTestRequest("workspace_test")
	recorder := httptest.NewRecorder()

	handleListConsoleWorkspaceAPIKeys(store, testLogger()).ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
	if store.workspaceListCalls != 0 {
		t.Fatalf("workspace list calls = %d, want 0", store.workspaceListCalls)
	}
	if store.workspaceLookupCalls != 1 {
		t.Fatalf("workspace lookup calls = %d, want 1", store.workspaceLookupCalls)
	}
	if store.apiKeyListCalls != 1 || store.workspaceUUID == nil || *store.workspaceUUID != workspaceUUID {
		t.Fatalf("API key query scope = %#v after %d calls, want %q", store.workspaceUUID, store.apiKeyListCalls, workspaceUUID)
	}
}

func TestCreateConsoleWorkspaceAPIKeyUsesPrincipalUserUUID(t *testing.T) {
	const (
		organizationUUID = "00000000-0000-4000-8000-000000000002"
		workspaceUUID    = "00000000-0000-4000-8000-000000000001"
		userUUID         = "00000000-0000-4000-8000-000000000003"
	)
	store := &consoleAPIKeyScopeStore{
		workspaces: []ConsoleWorkspace{{
			UUID:       workspaceUUID,
			ExternalID: "workspace_test",
		}},
	}
	request := httptest.NewRequest(
		http.MethodPost,
		"/api/organizations/"+organizationUUID+"/workspaces/workspace_test/api_keys",
		strings.NewReader(`{"name":"test key"}`),
	)
	routeContext := chi.NewRouteContext()
	routeContext.URLParams.Add("orgUuid", organizationUUID)
	routeContext.URLParams.Add("workspaceId", "workspace_test")
	requestContext := context.WithValue(request.Context(), chi.RouteCtxKey, routeContext)
	requestContext = auth.WithPrincipal(requestContext, auth.Principal{
		OrganizationUUID: organizationUUID,
		UserUUID:         userUUID,
		UserExternalID:   "user_external",
	})
	recorder := httptest.NewRecorder()

	handleCreateConsoleWorkspaceAPIKey(store, testLogger()).ServeHTTP(recorder, request.WithContext(requestContext))

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
	if store.createInput == nil || store.createInput.CreatedByUserUUID == nil ||
		*store.createInput.CreatedByUserUUID != userUUID {
		t.Fatalf("created-by UUID = %#v, want internal user UUID %q", store.createInput, userUUID)
	}
}

type consoleAPIKeyScopeStore struct {
	workspaces           []ConsoleWorkspace
	workspaceListCalls   int
	workspaceLookupCalls int
	apiKeyListCalls      int
	workspaceUUID        *string
	createInput          *CreateConsoleAPIKeyInput
	apiKeyCounts         map[string]int
}

func (s *consoleAPIKeyScopeStore) ListConsoleWorkspaces(
	context.Context,
	string,
	bool,
) ([]ConsoleWorkspace, error) {
	s.workspaceListCalls++
	return s.workspaces, nil
}

func (s *consoleAPIKeyScopeStore) ListConsoleAPIKeys(
	_ context.Context,
	_ string,
	workspaceUUID *string,
) ([]ConsoleAPIKey, error) {
	s.apiKeyListCalls++
	s.workspaceUUID = workspaceUUID
	return []ConsoleAPIKey{}, nil
}

func (s *consoleAPIKeyScopeStore) CreateConsoleAPIKey(
	_ context.Context,
	input CreateConsoleAPIKeyInput,
) (CreateConsoleAPIKeyResult, error) {
	s.createInput = &input
	return CreateConsoleAPIKeyResult{}, nil
}

func (s *consoleAPIKeyScopeStore) UpdateConsoleAPIKeyStatus(
	context.Context,
	UpdateConsoleAPIKeyStatusInput,
) (ConsoleAPIKey, error) {
	return ConsoleAPIKey{}, nil
}

func (s *consoleAPIKeyScopeStore) CountConsoleAPIKeysByOrganization(
	context.Context,
	string,
) (map[string]int, error) {
	return s.apiKeyCounts, nil
}

func (s *consoleAPIKeyScopeStore) ListUserWorkspaceRoles(
	context.Context,
	string,
	string,
) ([]db.WorkspaceRoleFact, error) {
	return []db.WorkspaceRoleFact{}, nil
}

func TestListConsoleWorkspacesReturnsCreatedAtAndAPIKeyCounts(t *testing.T) {
	workspaceUUID := "00000000-0000-4000-8000-000000000001"
	store := &consoleAPIKeyScopeStore{
		workspaces: []ConsoleWorkspace{{
			UUID:       workspaceUUID,
			ExternalID: "workspace_test",
			Name:       "test workspace",
			OrgUUID:    "org_test",
			CreatedAt:  time.Date(2026, 2, 3, 7, 12, 0, 0, time.UTC),
		}},
		apiKeyCounts: map[string]int{workspaceUUID: 3},
	}
	request := httptest.NewRequest(http.MethodGet, "/api/organizations/org_test/workspaces", nil)
	routeContext := chi.NewRouteContext()
	routeContext.URLParams.Add("orgUuid", "org_test")
	requestContext := context.WithValue(request.Context(), chi.RouteCtxKey, routeContext)
	requestContext = auth.WithPrincipal(requestContext, auth.Principal{
		OrganizationUUID: "org_test",
		UserUUID:         "00000000-0000-4000-8000-000000000003",
		UserExternalID:   "user_external",
		WorkspaceAccess:  auth.WorkspaceAccess{OrganizationRole: "admin"},
	})
	request = request.WithContext(requestContext)
	recorder := httptest.NewRecorder()

	handleListConsoleWorkspaces(store).ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
	var entries []map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &entries); err != nil {
		t.Fatalf("unmarshal response %s: %v", recorder.Body.String(), err)
	}
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	if entries[0]["id"] != "workspace_test" {
		t.Fatalf("id = %v, want workspace_test", entries[0]["id"])
	}
	if entries[0]["created_at"] != "2026-02-03T07:12:00Z" {
		t.Fatalf("created_at = %v, want 2026-02-03T07:12:00Z", entries[0]["created_at"])
	}
	if entries[0]["api_keys_count"].(float64) != 3 {
		t.Fatalf("api_keys_count = %v, want 3", entries[0]["api_keys_count"])
	}
}

func (s *consoleAPIKeyScopeStore) CountConsoleAPIKeys(context.Context, string, string) (int, error) {
	return 0, nil
}

func consoleWorkspaceAPIKeyTestRequest(workspaceReference string) *http.Request {
	const orgUUID = "00000000-0000-4000-8000-000000000002"
	request := httptest.NewRequest(http.MethodGet, "/api/organizations/"+orgUUID+"/workspaces/"+workspaceReference+"/api_keys", nil)
	routeContext := chi.NewRouteContext()
	routeContext.URLParams.Add("orgUuid", orgUUID)
	routeContext.URLParams.Add("workspaceId", workspaceReference)
	contextWithRoute := context.WithValue(request.Context(), chi.RouteCtxKey, routeContext)
	contextWithPrincipal := auth.WithPrincipal(contextWithRoute, auth.Principal{OrganizationUUID: orgUUID, UserExternalID: "actor"})
	return request.WithContext(contextWithPrincipal)
}

func (s *consoleAPIKeyScopeStore) GetAdminUser(_ context.Context, orgUUID, userID string) (db.AdminUser, error) {
	return db.AdminUser{UUID: "00000000-0000-4000-8000-000000000003", ExternalID: userID, OrganizationUUID: orgUUID, Role: "admin"}, nil
}
func (s *consoleAPIKeyScopeStore) GetAdminWorkspace(_ context.Context, orgUUID, workspaceID string) (db.AdminWorkspace, error) {
	s.workspaceLookupCalls++
	for _, workspace := range s.workspaces {
		if workspace.UUID == workspaceID || workspace.ExternalID == workspaceID ||
			(workspaceID == defaultConsoleWorkspaceID && workspace.IsDefault) {
			return db.AdminWorkspace{
				UUID:             workspace.UUID,
				ExternalID:       workspace.ExternalID,
				OrganizationUUID: orgUUID,
				IsDefault:        workspace.IsDefault,
				ArchivedAt:       workspace.ArchivedAt,
			}, nil
		}
	}
	return db.AdminWorkspace{}, db.ErrNotFound
}
func (s *consoleAPIKeyScopeStore) GetAdminWorkspaceMember(context.Context, string, string, string) (db.AdminWorkspaceMember, error) {
	return db.AdminWorkspaceMember{}, db.ErrNotFound
}

type consoleWorkspaceMutationStore struct {
	updated      ConsoleWorkspace
	updateErr    error
	archived     ConsoleWorkspace
	archiveErr   error
	updateCalls  int
	updateOrg    string
	updateID     string
	updateName   string
	updateColor  string
	archiveCalls int
	archiveOrg   string
	archiveID    string
}

func (s *consoleWorkspaceMutationStore) UpdateConsoleWorkspace(
	_ context.Context, orgUUID, workspaceID, name, displayColor string,
) (ConsoleWorkspace, error) {
	s.updateCalls++
	s.updateOrg, s.updateID, s.updateName, s.updateColor = orgUUID, workspaceID, name, displayColor
	if s.updateErr != nil {
		return ConsoleWorkspace{}, s.updateErr
	}
	return s.updated, nil
}

func (s *consoleWorkspaceMutationStore) ArchiveConsoleWorkspace(
	_ context.Context, orgUUID, workspaceID string,
) (ConsoleWorkspace, error) {
	s.archiveCalls++
	s.archiveOrg, s.archiveID = orgUUID, workspaceID
	if s.archiveErr != nil {
		return ConsoleWorkspace{}, s.archiveErr
	}
	return s.archived, nil
}

func consoleWorkspaceMutationRequest(method, workspaceID, body string) *http.Request {
	const organizationUUID = "00000000-0000-4000-8000-000000000002"
	request := httptest.NewRequest(
		method,
		"/api/organizations/"+organizationUUID+"/workspaces/"+workspaceID,
		strings.NewReader(body),
	)
	routeContext := chi.NewRouteContext()
	routeContext.URLParams.Add("orgUuid", organizationUUID)
	routeContext.URLParams.Add("workspaceId", workspaceID)
	contextWithRoute := context.WithValue(request.Context(), chi.RouteCtxKey, routeContext)
	return request.WithContext(auth.WithPrincipal(contextWithRoute, auth.Principal{
		OrganizationUUID: organizationUUID,
		UserUUID:         "00000000-0000-4000-8000-000000000003",
		UserExternalID:   "user_external",
		WorkspaceAccess:  auth.WorkspaceAccess{OrganizationRole: "admin"},
	}))
}

func TestUpdateConsoleWorkspaceRenamesAndRecolors(t *testing.T) {
	updatedAt := time.Date(2026, 9, 11, 8, 0, 0, 0, time.UTC)
	store := &consoleWorkspaceMutationStore{
		updated: ConsoleWorkspace{
			UUID: "00000000-0000-4000-8000-000000000001", ExternalID: "wrkspc_test", OrgUUID: "org_test",
			Name: "renamed", DisplayColor: "#123456", Color: "#123456", UpdatedAt: updatedAt,
		},
	}

	recorder := httptest.NewRecorder()
	handleUpdateConsoleWorkspace(store).ServeHTTP(
		recorder,
		consoleWorkspaceMutationRequest(http.MethodPatch, "wrkspc_test", `{"name":"renamed","display_color":"#123456"}`),
	)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
	if store.updateCalls != 1 || store.updateOrg != "00000000-0000-4000-8000-000000000002" || store.updateID != "wrkspc_test" ||
		store.updateName != "renamed" || store.updateColor != "#123456" {
		t.Fatalf("update input = %v/%v/%v/%v, unexpected", store.updateOrg, store.updateID, store.updateName, store.updateColor)
	}
	var entry map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &entry); err != nil {
		t.Fatalf("unmarshal response %s: %v", recorder.Body.String(), err)
	}
	if entry["name"] != "renamed" || entry["display_color"] != "#123456" {
		t.Fatalf("entry = %v, want renamed workspace", entry)
	}
}

func TestUpdateConsoleWorkspaceReservesDefaultName(t *testing.T) {
	recorder := httptest.NewRecorder()
	handleUpdateConsoleWorkspace(&consoleWorkspaceMutationStore{}).ServeHTTP(
		recorder,
		consoleWorkspaceMutationRequest(http.MethodPatch, "wrkspc_test", `{"name":"Default"}`),
	)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d: %s", recorder.Code, http.StatusBadRequest, recorder.Body.String())
	}
}

func TestUpdateConsoleWorkspaceReturnsNotFoundForMissingWorkspace(t *testing.T) {
	store := &consoleWorkspaceMutationStore{updateErr: db.ErrNotFound}

	recorder := httptest.NewRecorder()
	handleUpdateConsoleWorkspace(store).ServeHTTP(
		recorder,
		consoleWorkspaceMutationRequest(http.MethodPatch, "wrkspc_missing", `{"name":"renamed"}`),
	)

	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d: %s", recorder.Code, http.StatusNotFound, recorder.Body.String())
	}
}

func TestArchiveConsoleWorkspaceReturnsArchivedWorkspace(t *testing.T) {
	archivedAt := time.Date(2026, 9, 11, 9, 30, 0, 0, time.UTC)
	store := &consoleWorkspaceMutationStore{
		archived: ConsoleWorkspace{
			UUID: "00000000-0000-4000-8000-000000000001", ExternalID: "wrkspc_test", OrgUUID: "org_test",
			Name: "legacy", ArchivedAt: &archivedAt, UpdatedAt: archivedAt,
		},
	}

	recorder := httptest.NewRecorder()
	handleArchiveConsoleWorkspace(store).ServeHTTP(
		recorder,
		consoleWorkspaceMutationRequest(http.MethodPost, "wrkspc_test", ""),
	)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
	if store.archiveCalls != 1 || store.archiveOrg != "00000000-0000-4000-8000-000000000002" || store.archiveID != "wrkspc_test" {
		t.Fatalf("archive input = %v/%v/%v, unexpected", store.archiveOrg, store.archiveID, store.archiveCalls)
	}
	var entry map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &entry); err != nil {
		t.Fatalf("unmarshal response %s: %v", recorder.Body.String(), err)
	}
	if entry["archived_at"] != "2026-09-11T09:30:00Z" {
		t.Fatalf("archived_at = %v, want 2026-09-11T09:30:00Z", entry["archived_at"])
	}
}

func TestArchiveConsoleWorkspaceRejectsDefaultWorkspace(t *testing.T) {
	store := &consoleWorkspaceMutationStore{archiveErr: db.ErrNotFound}

	recorder := httptest.NewRecorder()
	handleArchiveConsoleWorkspace(store).ServeHTTP(
		recorder,
		consoleWorkspaceMutationRequest(http.MethodPost, "default", ""),
	)

	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d: %s", recorder.Code, http.StatusNotFound, recorder.Body.String())
	}
	if store.archiveCalls != 1 {
		t.Fatalf("archive calls = %d, want 1", store.archiveCalls)
	}
}

func TestPlatformAPIKeyCreatorRejectsMissingResolver(t *testing.T) {
	request := consoleWorkspaceAPIKeyTestRequest("workspace_test")
	request.Method = http.MethodPost
	request.Body = io.NopCloser(strings.NewReader(`{"name":"platform key"}`))
	principal := auth.Principal{AccountUUID: "account", OrganizationUUID: "00000000-0000-4000-8000-000000000002", CredentialType: auth.CredentialTypePlatformSession, OrganizationAccessSource: auth.OrganizationAccessPlatformAdmin, WorkspaceAccess: auth.WorkspaceAccess{OrganizationRole: "admin", Role: "workspace_admin", Source: "platform_admin"}}
	store := &consoleAPIKeyScopeStore{workspaces: []ConsoleWorkspace{{UUID: "00000000-0000-4000-8000-000000000001", ExternalID: "workspace_test"}}}
	response := httptest.NewRecorder()
	handleCreateConsoleWorkspaceAPIKey(store, testLogger()).ServeHTTP(response, request.WithContext(auth.WithPrincipal(request.Context(), principal)))
	if response.Code != http.StatusInternalServerError || store.createInput != nil {
		t.Fatalf("status=%d creator=%+v", response.Code, store.createInput)
	}
}

func TestFormatConsoleAPIKeyIncludesCreatorProfile(t *testing.T) {
	creatorUUID := "00000000-0000-4000-8000-000000000003"
	key := ConsoleAPIKey{
		CreatedByUserUUID: &creatorUUID,
		CreatedByName:     "Real Creator",
		CreatedByEmail:    "creator@example.com",
	}
	createdBy, ok := formatConsoleAPIKey(key)["created_by"].(map[string]any)
	if !ok || createdBy["id"] != creatorUUID || createdBy["name"] != "Real Creator" || createdBy["email"] != "creator@example.com" {
		t.Fatalf("created_by = %#v", createdBy)
	}
}

func TestFormatConsoleAPIKeyOmitsMissingCreatorProfile(t *testing.T) {
	creatorUUID := "00000000-0000-4000-8000-000000000003"
	createdBy, ok := formatConsoleAPIKey(ConsoleAPIKey{CreatedByUserUUID: &creatorUUID})["created_by"].(map[string]any)
	if !ok || createdBy["id"] != creatorUUID {
		t.Fatalf("created_by = %#v", createdBy)
	}
	if _, exists := createdBy["name"]; exists {
		t.Fatalf("created_by unexpectedly contains name: %#v", createdBy)
	}
	if _, exists := createdBy["email"]; exists {
		t.Fatalf("created_by unexpectedly contains email: %#v", createdBy)
	}
}

func TestResolveSingleConsoleWorkspaceScopeReusesResolvedPrincipal(t *testing.T) {
	const (
		orgUUID      = "00000000-0000-4000-8000-000000000002"
		wsUUID       = "00000000-0000-4000-8000-000000000001"
		wsExternalID = "wrkspc_resolved"
	)
	basePrincipal := auth.Principal{
		CredentialType:      auth.CredentialTypePlatformSession,
		OrganizationUUID:    orgUUID,
		WorkspaceUUID:       wsUUID,
		WorkspaceExternalID: wsExternalID,
		WorkspaceIsDefault:  true,
		UserExternalID:      "actor",
		WorkspaceAccess:     auth.WorkspaceAccess{OrganizationRole: "admin", Role: "workspace_admin", Source: "organization"},
	}

	for _, tc := range []struct {
		name          string
		ref           string
		principal     auth.Principal
		wantDisplayID string
		wantLookups   int
	}{
		{name: "matches external ID", ref: wsExternalID, principal: basePrincipal, wantDisplayID: wsExternalID, wantLookups: 0},
		{name: "matches UUID", ref: wsUUID, principal: basePrincipal, wantDisplayID: wsExternalID, wantLookups: 0},
		{name: "matches default when default", ref: defaultConsoleWorkspaceID, principal: basePrincipal, wantDisplayID: defaultConsoleWorkspaceID, wantLookups: 0},
		{name: "falls back on non-default default ref", ref: defaultConsoleWorkspaceID, principal: func() auth.Principal { p := basePrincipal; p.WorkspaceIsDefault = false; return p }(), wantDisplayID: defaultConsoleWorkspaceID, wantLookups: 1},
		{name: "falls back on different workspace", ref: "wrkspc_other", principal: basePrincipal, wantDisplayID: "wrkspc_other", wantLookups: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &consoleAPIKeyScopeStore{workspaces: []ConsoleWorkspace{
				{UUID: wsUUID, ExternalID: wsExternalID, IsDefault: true},
				{UUID: "00000000-0000-4000-8000-000000000009", ExternalID: "wrkspc_other"},
			}}
			req := consoleWorkspaceAPIKeyTestRequest(tc.ref)
			req = req.WithContext(auth.WithPrincipal(req.Context(), tc.principal))
			rec := httptest.NewRecorder()
			scope, extID, access, ok := resolveSingleConsoleWorkspaceScope(rec, req, store, orgUUID, tc.ref)
			if !ok {
				t.Fatalf("expected ok, status=%d body=%s", rec.Code, rec.Body.String())
			}
			if scope.DisplayID != tc.wantDisplayID || extID == "" || !access.UseResources() {
				t.Fatalf("scope=%+v extID=%q access=%+v", scope, extID, access)
			}
			if store.workspaceLookupCalls != tc.wantLookups {
				t.Fatalf("workspaceLookupCalls = %d, want %d", store.workspaceLookupCalls, tc.wantLookups)
			}
		})
	}
}
