package platformapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/platform"
)

type orgProfileFixture struct {
	profile OrganizationProfile
	updated int
}

func (f *orgProfileFixture) GetOrganizationProfile(context.Context, string) (OrganizationProfile, error) {
	return f.profile, nil
}

func (f *orgProfileFixture) UpdateOrganizationProfile(_ context.Context, _ string, profile OrganizationProfile) (OrganizationProfile, error) {
	f.updated++
	f.profile = profile
	return profile, nil
}

type consoleInviteRouteFixture struct {
	OrganizationStore
	actorRole string
}

func (f consoleInviteRouteFixture) GetAdminUser(context.Context, string, string) (db.AdminUser, error) {
	return db.AdminUser{Role: f.actorRole}, nil
}

func (f consoleInviteRouteFixture) ListConsoleInvites(context.Context, string, string, int) ([]ConsoleInvite, error) {
	return []ConsoleInvite{{
		ID:        "inv_1",
		Email:     "pending@example.com",
		Role:      "user",
		Status:    "pending",
		InvitedAt: time.Now().UTC(),
		ExpiresAt: time.Now().UTC().Add(24 * time.Hour),
	}}, nil
}

func (f consoleInviteRouteFixture) CreateConsoleInvite(context.Context, CreateConsoleInviteInput) (ConsoleInvite, error) {
	return ConsoleInvite{ID: "inv_new"}, nil
}

func (f consoleInviteRouteFixture) ResendConsoleInvite(context.Context, string, string) (ConsoleInvite, error) {
	return ConsoleInvite{ID: "inv_1"}, nil
}

func (f consoleInviteRouteFixture) DeleteConsoleInvite(context.Context, string, string) (ConsoleInvite, error) {
	return ConsoleInvite{ID: "inv_1"}, nil
}

func TestOrganizationProfileAuthorization(t *testing.T) {
	billTo := "Billing Corp"
	fixture := &orgProfileFixture{
		profile: OrganizationProfile{
			PhysicalAddress: &platform.OrganizationPhysicalAddress{Line1: "1 Main St", Country: "US", State: "CA", City: "SF", PostalCode: "94105"},
			TaxID:           &platform.OrganizationTaxID{Type: "us_ein", Value: "12-3456789"},
			BillTo:          &billTo,
		},
	}
	router := chi.NewRouter()
	router.Route("/organizations/{orgUuid}", func(r chi.Router) {
		RegisterOrganizationProfileRoutes(r, fixture)
	})

	memberPrincipal := auth.Principal{
		OrganizationUUID: "org",
		UserExternalID:   "user_member",
		WorkspaceAccess:  auth.WorkspaceAccess{OrganizationRole: "user", Role: "workspace_user", Source: "organization"},
	}
	adminPrincipal := auth.Principal{
		OrganizationUUID: "org",
		UserExternalID:   "user_admin",
		WorkspaceAccess:  auth.WorkspaceAccess{OrganizationRole: "admin", Role: "workspace_admin", Source: "organization"},
	}

	memberPut := httptest.NewRequest(http.MethodPut, "/organizations/org/profile", strings.NewReader(`{"physical_address":null}`))
	memberPut = memberPut.WithContext(auth.WithPrincipal(memberPut.Context(), memberPrincipal))
	memberPutRec := httptest.NewRecorder()
	router.ServeHTTP(memberPutRec, memberPut)
	if memberPutRec.Code != http.StatusForbidden {
		t.Fatalf("member PUT /profile status = %d, want 403", memberPutRec.Code)
	}
	if fixture.updated != 0 {
		t.Fatalf("member PUT /profile mutated store %d times", fixture.updated)
	}

	getReq := httptest.NewRequest(http.MethodGet, "/organizations/org/profile", nil)
	getReq = getReq.WithContext(auth.WithPrincipal(getReq.Context(), memberPrincipal))
	getRec := httptest.NewRecorder()
	router.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("member GET /profile status = %d, want 200", getRec.Code)
	}
	var memberProfile OrganizationProfile
	if err := json.Unmarshal(getRec.Body.Bytes(), &memberProfile); err != nil {
		t.Fatalf("decode member profile: %v", err)
	}
	if memberProfile.PhysicalAddress == nil || memberProfile.PhysicalAddress.Line1 != "1 Main St" {
		t.Fatalf("member profile missing address: %+v", memberProfile)
	}
	if memberProfile.TaxID != nil || memberProfile.BillTo != nil {
		t.Fatalf("member profile leaked billing fields: tax_id=%v bill_to=%v", memberProfile.TaxID, memberProfile.BillTo)
	}

	adminGet := httptest.NewRequest(http.MethodGet, "/organizations/org/profile", nil)
	adminGet = adminGet.WithContext(auth.WithPrincipal(adminGet.Context(), adminPrincipal))
	adminGetRec := httptest.NewRecorder()
	router.ServeHTTP(adminGetRec, adminGet)
	if adminGetRec.Code != http.StatusOK {
		t.Fatalf("admin GET /profile status = %d, want 200", adminGetRec.Code)
	}
	var adminProfile OrganizationProfile
	if err := json.Unmarshal(adminGetRec.Body.Bytes(), &adminProfile); err != nil {
		t.Fatalf("decode admin profile: %v", err)
	}
	if adminProfile.TaxID == nil || adminProfile.BillTo == nil {
		t.Fatalf("admin profile missing billing fields: %+v", adminProfile)
	}

	adminPut := httptest.NewRequest(http.MethodPut, "/organizations/org/profile", strings.NewReader(`{"physical_address":null}`))
	adminPut = adminPut.WithContext(auth.WithPrincipal(adminPut.Context(), adminPrincipal))
	adminPutRec := httptest.NewRecorder()
	router.ServeHTTP(adminPutRec, adminPut)
	if adminPutRec.Code != http.StatusOK {
		t.Fatalf("admin PUT /profile status = %d, want 200", adminPutRec.Code)
	}
	if fixture.updated != 1 {
		t.Fatalf("admin PUT /profile updated = %d, want 1", fixture.updated)
	}
}

func TestConsoleInviteRoutesAuthorization(t *testing.T) {
	routerFor := func(actorRole string) *chi.Mux {
		router := chi.NewRouter()
		router.Route("/organizations/{orgUuid}", func(r chi.Router) {
			RegisterConsoleOrganizationInviteRoutes(r, consoleInviteRouteFixture{actorRole: actorRole}, nil)
		})
		return router
	}
	memberPrincipal := auth.Principal{
		OrganizationUUID: "org",
		UserExternalID:   "user_member",
		WorkspaceAccess:  auth.WorkspaceAccess{OrganizationRole: "user", Role: "workspace_user", Source: "organization"},
	}
	adminPrincipal := auth.Principal{
		OrganizationUUID: "org",
		UserExternalID:   "user_admin",
		WorkspaceAccess:  auth.WorkspaceAccess{OrganizationRole: "admin", Role: "workspace_admin", Source: "organization"},
	}

	memberRouter := routerFor("user")
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/organizations/org/invites", ""},
		{http.MethodGet, "/organizations/org/invites?status=deleted", ""},
		{http.MethodGet, "/organizations/org/invites?status=expired", ""},
		{http.MethodGet, "/organizations/org/invites?status=accepted", ""},
		{http.MethodPost, "/organizations/org/invites", `{"email":"new@example.com","role":"user"}`},
		{http.MethodPut, "/organizations/org/invites/inv_1", ""},
		{http.MethodDelete, "/organizations/org/invites/inv_1", ""},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req = req.WithContext(auth.WithPrincipal(req.Context(), memberPrincipal))
		rec := httptest.NewRecorder()
		memberRouter.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("member %s %s status = %d, want 403", tc.method, tc.path, rec.Code)
		}
	}

	listReq := httptest.NewRequest(http.MethodGet, "/organizations/org/invites?status=pending", nil)
	listReq = listReq.WithContext(auth.WithPrincipal(listReq.Context(), memberPrincipal))
	listRec := httptest.NewRecorder()
	memberRouter.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("member GET /invites?status=pending status = %d, want 200", listRec.Code)
	}

	adminRouter := routerFor("admin")
	adminListReq := httptest.NewRequest(http.MethodGet, "/organizations/org/invites", nil)
	adminListReq = adminListReq.WithContext(auth.WithPrincipal(adminListReq.Context(), adminPrincipal))
	adminListRec := httptest.NewRecorder()
	adminRouter.ServeHTTP(adminListRec, adminListReq)
	if adminListRec.Code != http.StatusOK {
		t.Fatalf("admin GET /invites status = %d, want 200", adminListRec.Code)
	}

	delReq := httptest.NewRequest(http.MethodDelete, "/organizations/org/invites/inv_1", nil)
	delReq = delReq.WithContext(auth.WithPrincipal(delReq.Context(), adminPrincipal))
	delRec := httptest.NewRecorder()
	adminRouter.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("admin DELETE /invites status = %d, want 200", delRec.Code)
	}
}
