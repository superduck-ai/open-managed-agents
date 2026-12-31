//go:build integration

package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/platformapi"
	"github.com/superduck-ai/open-managed-agents/internal/platformauth"
	"github.com/superduck-ai/open-managed-agents/internal/platformsession"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"
	localkeys "github.com/superduck-ai/open-managed-agents/internal/secrets/local"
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

func TestBootstrapAndMagicLinkCrossOrgCollisionPostgres(t *testing.T) {
	database := platformAdminAPIDatabase(t)
	ctx := t.Context()

	user1UUID, user2UUID := uuid.NewV4().String(), uuid.NewV4().String()
	user1Email := "user-one-" + user1UUID[:8] + "@example.org"
	user2Email := "user-two-" + user2UUID[:8] + "@example.org"
	var org1UUID string
	if err := database.WithPlatformAuthTx(ctx, func(tx db.PlatformAuthTxStore) error {
		org1, err := tx.InsertOrganization(ctx, db.PlatformAuthOrganizationInput{Name: "Collision Org One"})
		if err != nil {
			return err
		}
		org1UUID = org1.UUID
		org2, err := tx.InsertOrganization(ctx, db.PlatformAuthOrganizationInput{Name: "Collision Org Two"})
		if err != nil {
			return err
		}
		for _, u := range []db.PlatformAuthUserInput{
			{UUID: user1UUID, ExternalID: "user_one", OrganizationUUID: org1.UUID, Email: user1Email, Name: "User One", Role: "admin"},
			{UUID: user2UUID, ExternalID: user1UUID, OrganizationUUID: org2.UUID, Email: user2Email, Name: "User Two", Role: "user"},
		} {
			if _, err := tx.InsertUser(ctx, u); err != nil {
				return err
			}
		}
		for i, orgID := range []string{org1.UUID, org2.UUID} {
			if _, err := tx.InsertWorkspace(ctx, db.PlatformAuthWorkspaceInput{
				UUID: uuid.NewV4().String(), ExternalID: "wrkspc_col_" + string(rune('1'+i)) + "_" + user1UUID[:8], OrganizationUUID: orgID, Name: "Default",
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	baseTime := time.Date(2026, time.January, 10, 12, 0, 0, 0, time.UTC)
	if _, err := database.SQLDB().ExecContext(ctx, `UPDATE users SET added_at = $1 WHERE uuid = $2`, baseTime.Add(time.Hour), user1UUID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.SQLDB().ExecContext(ctx, `UPDATE users SET added_at = $1 WHERE uuid = $2`, baseTime, user2UUID); err != nil {
		t.Fatal(err)
	}

	expiresAt := time.Now().UTC().Add(time.Hour)
	sessionKey := "sk-ant-sid-session-key-" + uuid.NewV4().String()
	sess, err := database.ResolvePlatformSessionIdentity(ctx, platformsession.CreateInput{
		SessionKey: sessionKey, UserUUID: "user_one", OrgUUID: org1UUID, ExpiresAt: &expiresAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	sessions := platformsession.NewMemoryStore()
	if err := sessions.Save(ctx, sessionKey, sess); err != nil {
		t.Fatal(err)
	}
	creds, err := codesessions.NewSessionCredentials(config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	fileCreds, err := filestore.NewTokenCredentials(config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	keyProvider, err := localkeys.New(localkeys.KeyMaterial{KEK: make([]byte, 32)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(ServerDeps{
		VaultSecrets: secrets.NewService(keyProvider), DB: database, PlatformStore: sessions,
		PlatformAuth:           platformauth.New(config.AuthConfig{}, database, nil, nil),
		CodeSessionCredentials: creds, FilestoreCredentials: fileCreds,
	})

	assertUser1 := func(t *testing.T, label string, account *platformapi.Account, raw string) {
		t.Helper()
		if account == nil || account.UUID != user1UUID || account.EmailAddress != user1Email || account.FullName == nil || *account.FullName != "User One" {
			t.Fatalf("%s: account = %+v, want User One (%s, %s); body=%s", label, account, user1UUID, user1Email, raw)
		}
		if strings.Contains(raw, user2UUID) || strings.Contains(raw, user2Email) || strings.Contains(raw, "User Two") {
			t.Fatalf("%s: leaked cross-org User Two: %s", label, raw)
		}
	}

	for _, path := range []string{"/api/bootstrap", "/api/bootstrap/" + org1UUID + "/app_start"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(&http.Cookie{Name: "sessionKey", Value: sessionKey})
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		var body platformapi.BootstrapCompatibilityResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
			t.Fatalf("GET %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		assertUser1(t, "GET "+path, body.Account, rec.Body.String())
	}

	encodedEmail := base64.StdEncoding.EncodeToString([]byte(user1Email))
	for _, tc := range []struct{ path, payload string }{
		{"/api/auth/verify_magic_link", `{"credentials":{"method":"code","code":"123456","email_address":"` + user1Email + `"}}`},
		{"/auth/verify_magic_link", `{"credentials":{"method":"code","code":"123456","encoded_email_address":"` + encodedEmail + `"}}`},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		var body platformapi.VerifyResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil || !body.Success {
			t.Fatalf("POST %s status=%d body=%s", tc.path, rec.Code, rec.Body.String())
		}
		assertUser1(t, "POST "+tc.path, body.Account, rec.Body.String())
		if body.State != nil {
			assertUser1(t, "POST "+tc.path+" state", body.State.Account, rec.Body.String())
		}
	}
}
