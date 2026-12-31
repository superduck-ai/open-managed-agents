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

func testOrgPrincipal(orgRole, workspaceRole, userID string) auth.Principal {
	return auth.Principal{
		OrganizationUUID: "org",
		UserExternalID:   userID,
		WorkspaceAccess:  auth.WorkspaceAccess{OrganizationRole: orgRole, Role: workspaceRole, Source: "organization"},
	}
}

func doAuthedRequest(router http.Handler, principal auth.Principal, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req = req.WithContext(auth.WithPrincipal(req.Context(), principal))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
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

	member := testOrgPrincipal("user", "workspace_user", "user_member")
	admin := testOrgPrincipal("admin", "workspace_admin", "user_admin")

	if rec := doAuthedRequest(router, member, http.MethodPut, "/organizations/org/profile", `{"physical_address":null}`); rec.Code != http.StatusForbidden {
		t.Fatalf("member PUT /profile status = %d, want 403", rec.Code)
	}
	if fixture.updated != 0 {
		t.Fatalf("member PUT /profile mutated store %d times", fixture.updated)
	}

	memberRec := doAuthedRequest(router, member, http.MethodGet, "/organizations/org/profile", "")
	if memberRec.Code != http.StatusOK {
		t.Fatalf("member GET /profile status = %d, want 200", memberRec.Code)
	}
	var memberProfile OrganizationProfile
	if err := json.Unmarshal(memberRec.Body.Bytes(), &memberProfile); err != nil {
		t.Fatalf("decode member profile: %v", err)
	}
	if memberProfile.PhysicalAddress == nil || memberProfile.PhysicalAddress.Line1 != "1 Main St" {
		t.Fatalf("member profile missing address: %+v", memberProfile)
	}
	if memberProfile.TaxID != nil || memberProfile.BillTo != nil {
		t.Fatalf("member profile leaked billing fields: tax_id=%v bill_to=%v", memberProfile.TaxID, memberProfile.BillTo)
	}

	adminRec := doAuthedRequest(router, admin, http.MethodGet, "/organizations/org/profile", "")
	if adminRec.Code != http.StatusOK {
		t.Fatalf("admin GET /profile status = %d, want 200", adminRec.Code)
	}
	var adminProfile OrganizationProfile
	if err := json.Unmarshal(adminRec.Body.Bytes(), &adminProfile); err != nil {
		t.Fatalf("decode admin profile: %v", err)
	}
	if adminProfile.TaxID == nil || adminProfile.BillTo == nil {
		t.Fatalf("admin profile missing billing fields: %+v", adminProfile)
	}

	if rec := doAuthedRequest(router, admin, http.MethodPut, "/organizations/org/profile", `{"physical_address":null}`); rec.Code != http.StatusOK {
		t.Fatalf("admin PUT /profile status = %d, want 200", rec.Code)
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
	member := testOrgPrincipal("user", "workspace_user", "user_member")
	admin := testOrgPrincipal("admin", "workspace_admin", "user_admin")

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
		if rec := doAuthedRequest(memberRouter, member, tc.method, tc.path, tc.body); rec.Code != http.StatusForbidden {
			t.Fatalf("member %s %s status = %d, want 403", tc.method, tc.path, rec.Code)
		}
	}

	if rec := doAuthedRequest(memberRouter, member, http.MethodGet, "/organizations/org/invites?status=pending", ""); rec.Code != http.StatusOK {
		t.Fatalf("member GET /invites?status=pending status = %d, want 200", rec.Code)
	}

	adminRouter := routerFor("admin")
	if rec := doAuthedRequest(adminRouter, admin, http.MethodGet, "/organizations/org/invites", ""); rec.Code != http.StatusOK {
		t.Fatalf("admin GET /invites status = %d, want 200", rec.Code)
	}
	if rec := doAuthedRequest(adminRouter, admin, http.MethodDelete, "/organizations/org/invites/inv_1", ""); rec.Code != http.StatusOK {
		t.Fatalf("admin DELETE /invites status = %d, want 200", rec.Code)
	}
}
