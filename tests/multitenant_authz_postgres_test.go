//go:build integration

package tests

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/platform"
	"github.com/superduck-ai/open-managed-agents/internal/platformadmin"
	sessionsapi "github.com/superduck-ai/open-managed-agents/internal/sessions"
	vaultsapi "github.com/superduck-ai/open-managed-agents/internal/vaults"
	"github.com/superduck-ai/open-managed-agents/internal/workspaceaccess"
)

func findOAuthNonceCookie(cookies []*http.Cookie) *http.Cookie {
	for _, cookie := range cookies {
		if strings.HasPrefix(cookie.Name, "oma_oauth_nonce_") {
			return cookie
		}
	}
	return nil
}

func assertOAuthCallbackRejections(
	t *testing.T,
	app *testApp,
	callbackPath string,
	nonceCookie *http.Cookie,
	initiatorCookies, sameOrgCookies, crossOrgCookies []*http.Cookie,
) {
	t.Helper()
	for _, tc := range []struct {
		name       string
		cookies    []*http.Cookie
		wantStatus int
	}{
		{"unauthenticated without cookies", nil, http.StatusUnauthorized},
		{"unauthenticated with leaked nonce", []*http.Cookie{nonceCookie}, http.StatusUnauthorized},
		{"initiator session missing nonce", initiatorCookies, http.StatusForbidden},
		{"initiator session wrong nonce", append(append([]*http.Cookie(nil), initiatorCookies...), &http.Cookie{Name: nonceCookie.Name, Value: "wrong-nonce"}), http.StatusForbidden},
		{"same-org different user with nonce", append(append([]*http.Cookie(nil), sameOrgCookies...), nonceCookie), http.StatusForbidden},
		{"cross-tenant victim with nonce", append(append([]*http.Cookie(nil), crossOrgCookies...), nonceCookie), http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := app.platformRequest(t, http.MethodGet, callbackPath, nil, tc.cookies)
			defer resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d: %s", resp.StatusCode, tc.wantStatus, readAll(t, resp.Body))
			}
		})
	}
}

func TestOAuthCallbackCSRFProtectionPostgres(t *testing.T) {
	app := newTestAppWithStore(t, nil, newFakeStore("oauth-csrf-test"))
	t.Cleanup(app.close)

	refs := getAdminDefaultIDs(t, app.pool)
	orgA := refs.OrganizationUUID
	attackerID := seedAdminUser(t, app.pool, "attacker-"+uniqueAdminSuffix()+"@example.local", "admin")
	sameOrgVictimID := seedAdminUser(t, app.pool, "victim-same-"+uniqueAdminSuffix()+"@example.local", "admin")
	attackerCookies := workspaceUserCookies(t, app, orgA, attackerID)
	sameOrgVictimCookies := workspaceUserCookies(t, app, orgA, sameOrgVictimID)

	orgB := seedConsoleDefaultWorkspace(t, app, "Org B "+uniqueAdminSuffix(), "wrkspc_org_b_"+uniqueAdminSuffix())
	var crossOrgVictimUUID string
	crossOrgVictimExt := "user_cross_" + uniqueAdminSuffix()
	if err := app.pool.QueryRow(t.Context(), `
		INSERT INTO users (external_id, organization_uuid, email, name, role)
		VALUES ($1, $2, $3, 'Cross Victim', 'admin')
		RETURNING uuid::text
	`, crossOrgVictimExt, orgB, crossOrgVictimExt+"@example.local").Scan(&crossOrgVictimUUID); err != nil {
		t.Fatal(err)
	}
	crossOrgVictimCookies := workspaceUserCookies(t, app, orgB, crossOrgVictimExt)

	t.Run("mcp oauth callback rejects unauthenticated, missing/wrong cookie, wrong user, and cross-tenant", func(t *testing.T) {
		oauthServer := newFakePlatformMCPOAuthServer(t, http.StatusOK)
		defer oauthServer.Close()

		vault := createVault(t, app, `{"display_name":"attacker mcp vault"}`)
		defer cleanupVaultRows(t, app, vault.ID)

		redirectURI := "https://platform.claude.com/oauth/vault/success?organization_id=" + orgA
		startResp := app.platformRequest(t, http.MethodPost, "/api/organizations/"+orgA+"/mcp/vault-auth/start", strings.NewReader(fmt.Sprintf(`{
			"mcp_server_url":"%s",
			"vault_id":"%s",
			"workspace_id":"default",
			"redirect_url":"%s"
		}`, oauthServer.MCPURL(), vault.ID, redirectURI)), attackerCookies)
		defer startResp.Body.Close()
		if startResp.StatusCode != http.StatusOK {
			t.Fatalf("start status = %d: %s", startResp.StatusCode, readAll(t, startResp.Body))
		}
		var started map[string]any
		decodeJSON(t, startResp.Body, &started)
		flowID := stringValue(started["oauth_flow_id"])
		nonceCookie := findOAuthNonceCookie(startResp.Cookies())
		if nonceCookie == nil || nonceCookie.Value == "" || !nonceCookie.HttpOnly || nonceCookie.SameSite != http.SameSiteLaxMode {
			t.Fatalf("expected HttpOnly SameSite=Lax per-flow nonce cookie, got %+v", nonceCookie)
		}

		callbackPath := "/oauth/vault/success?state=" + url.QueryEscape(flowID) + "&code=victim-code"
		assertOAuthCallbackRejections(t, app, callbackPath, nonceCookie, attackerCookies, sameOrgVictimCookies, crossOrgVictimCookies)
		if oauthServer.TokenExchanges() != 0 {
			t.Fatalf("token exchanges = %d, want 0 after rejected callbacks", oauthServer.TokenExchanges())
		}
		if page := listVaultCredentials(t, app, vault.ID, ""); len(page.Data) != 0 {
			t.Fatalf("attacker vault received %d credentials from rejected callbacks", len(page.Data))
		}

		validCookies := append(append([]*http.Cookie(nil), attackerCookies...), nonceCookie)
		okResp := app.platformRequest(t, http.MethodGet, callbackPath, nil, validCookies)
		defer okResp.Body.Close()
		if okResp.StatusCode != http.StatusOK {
			t.Fatalf("valid callback status = %d: %s", okResp.StatusCode, readAll(t, okResp.Body))
		}
		if cleared := responseCookie(okResp.Cookies(), nonceCookie.Name); cleared == nil || cleared.MaxAge >= 0 {
			t.Fatalf("nonce cookie was not cleared on completion: %+v", okResp.Cookies())
		}
		if oauthServer.TokenExchanges() != 1 {
			t.Fatalf("token exchanges = %d, want 1", oauthServer.TokenExchanges())
		}
		if page := listVaultCredentials(t, app, vault.ID, ""); len(page.Data) != 1 {
			t.Fatalf("credentials = %d, want 1", len(page.Data))
		}

		cancelVault := createVault(t, app, `{"display_name":"cancel mcp vault"}`)
		defer cleanupVaultRows(t, app, cancelVault.ID)
		cancelStart := app.platformRequest(t, http.MethodPost, "/api/organizations/"+orgA+"/mcp/vault-auth/start", strings.NewReader(fmt.Sprintf(`{
			"mcp_server_url":"%s",
			"vault_id":"%s",
			"workspace_id":"default",
			"redirect_url":"%s"
		}`, oauthServer.MCPURL(), cancelVault.ID, redirectURI)), attackerCookies)
		defer cancelStart.Body.Close()
		var cancelStarted map[string]any
		decodeJSON(t, cancelStart.Body, &cancelStarted)
		cancelFlowID := stringValue(cancelStarted["oauth_flow_id"])
		cancelNonce := findOAuthNonceCookie(cancelStart.Cookies())
		if cancelNonce == nil {
			t.Fatalf("missing cancel nonce cookie: %+v", cancelStart.Cookies())
		}
		cancelResp := app.platformRequest(t, http.MethodGet, "/oauth/vault/success?state="+url.QueryEscape(cancelFlowID)+"&error=access_denied", nil, append(append([]*http.Cookie(nil), attackerCookies...), cancelNonce))
		defer cancelResp.Body.Close()
		if cleared := responseCookie(cancelResp.Cookies(), cancelNonce.Name); cleared == nil || cleared.MaxAge >= 0 {
			t.Fatalf("mcp provider cancellation did not clear flow cookie: %+v", cancelResp.Cookies())
		}
	})

	t.Run("env oauth callback rejects unauthenticated, missing/wrong cookie, wrong user, and cross-tenant", func(t *testing.T) {
		var tokenCalls atomic.Int32
		tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokenCalls.Add(1)
			writeTestJSON(w, map[string]any{
				"access_token":  "env-access-token",
				"refresh_token": "env-refresh-token",
				"expires_in":    3600,
				"scope":         "read",
			})
		}))
		defer tokenServer.Close()

		vault := createVault(t, app, `{"display_name":"attacker env oauth vault"}`)
		defer cleanupVaultRows(t, app, vault.ID)

		providerService := platformadmin.NewOAuthProviderService(app.db, app.vaultSecrets, nil)
		providerView, err := providerService.Create(t.Context(), platformadmin.Actor{AccountUUID: uuid.NewV4().String()}, platformadmin.OAuthProviderCreateInput{
			Name:                    "Test Env Provider " + uniqueAdminSuffix(),
			AuthorizeEndpoint:       "https://oauth.example.test/authorize",
			TokenEndpoint:           "https://oauth.example.test/token",
			Scope:                   "read",
			ClientID:                "env-client",
			ClientSecret:            "env-secret",
			TokenEndpointAuthMethod: new("client_secret_post"),
			TokenEndpointEncoding:   new("form"),
		})
		if err != nil {
			t.Fatalf("create custom oauth provider: %v", err)
		}
		customProvider, err := app.db.GetPlatformOAuthProviderByExternalID(t.Context(), providerView.ID)
		if err != nil {
			t.Fatalf("load custom oauth provider: %v", err)
		}
		customProvider.TokenEndpoint = tokenServer.URL + "/token"
		if _, err := app.db.UpdatePlatformOAuthProvider(t.Context(), customProvider); err != nil {
			t.Fatalf("update custom oauth provider: %v", err)
		}
		defer func() {
			_ = app.db.DeletePlatformOAuthProvider(t.Context(), customProvider.UUID, customProvider.Version+1)
		}()

		body := fmt.Sprintf(`{
			"provider_id":"custom:%s",
			"vault_id":"%s",
			"workspace_id":"default",
			"secret_name":"TEST_ENV_TOKEN",
			"networking":{"type":"unrestricted"},
			"redirect_url":"http://127.0.0.1/oauth/vault/env-success"
		}`, providerView.ID, vault.ID)
		startResp := app.platformRequest(t, http.MethodPost, "/api/organizations/"+orgA+"/env-oauth/vault-auth/start", strings.NewReader(body), attackerCookies)
		defer startResp.Body.Close()
		if startResp.StatusCode != http.StatusOK {
			t.Fatalf("env oauth start status = %d: %s", startResp.StatusCode, readAll(t, startResp.Body))
		}
		var started map[string]any
		decodeJSON(t, startResp.Body, &started)
		flowID := stringValue(started["oauth_flow_id"])
		nonceCookie := findOAuthNonceCookie(startResp.Cookies())
		if nonceCookie == nil || nonceCookie.Value == "" {
			t.Fatalf("missing per-flow nonce cookie: %+v", startResp.Cookies())
		}

		callbackPath := "/oauth/vault/env-success?state=" + url.QueryEscape(flowID) + "&code=victim-env-code"
		assertOAuthCallbackRejections(t, app, callbackPath, nonceCookie, attackerCookies, sameOrgVictimCookies, crossOrgVictimCookies)
		if tokenCalls.Load() != 0 {
			t.Fatalf("token exchanges = %d, want 0", tokenCalls.Load())
		}
		if page := listVaultCredentials(t, app, vault.ID, ""); len(page.Data) != 0 {
			t.Fatalf("attacker vault received %d credentials", len(page.Data))
		}

		validCookies := append(append([]*http.Cookie(nil), attackerCookies...), nonceCookie)
		okResp := app.platformRequest(t, http.MethodGet, callbackPath, nil, validCookies)
		defer okResp.Body.Close()
		if okResp.StatusCode != http.StatusOK || !strings.Contains(string(readAll(t, okResp.Body)), `"status":"ok"`) {
			t.Fatalf("valid env callback failed: %d", okResp.StatusCode)
		}
		if cleared := responseCookie(okResp.Cookies(), nonceCookie.Name); cleared == nil || cleared.MaxAge >= 0 {
			t.Fatalf("env oauth nonce cookie not cleared: %+v", okResp.Cookies())
		}
		if tokenCalls.Load() != 1 {
			t.Fatalf("token exchanges = %d, want 1", tokenCalls.Load())
		}

		cancelStart := app.platformRequest(t, http.MethodPost, "/api/organizations/"+orgA+"/env-oauth/vault-auth/start", strings.NewReader(fmt.Sprintf(`{
			"provider_id":"custom:%s",
			"vault_id":"%s",
			"workspace_id":"default",
			"secret_name":"TEST_ENV_CANCEL",
			"networking":{"type":"unrestricted"},
			"redirect_url":"http://127.0.0.1/oauth/vault/env-success"
		}`, providerView.ID, vault.ID)), attackerCookies)
		defer cancelStart.Body.Close()
		var cancelStarted map[string]any
		decodeJSON(t, cancelStart.Body, &cancelStarted)
		cancelFlowID := stringValue(cancelStarted["oauth_flow_id"])
		cancelNonce := findOAuthNonceCookie(cancelStart.Cookies())
		if cancelNonce == nil {
			t.Fatalf("missing cancel env nonce cookie: %+v", cancelStart.Cookies())
		}
		cancelResp := app.platformRequest(t, http.MethodGet, "/oauth/vault/env-success?state="+url.QueryEscape(cancelFlowID)+"&error=access_denied", nil, append(append([]*http.Cookie(nil), attackerCookies...), cancelNonce))
		defer cancelResp.Body.Close()
		if cleared := responseCookie(cancelResp.Cookies(), cancelNonce.Name); cleared == nil || cleared.MaxAge >= 0 {
			t.Fatalf("env provider cancellation did not clear flow cookie: %+v", cancelResp.Cookies())
		}
	})

	t.Run("overlapping oauth popups in one cookie jar succeed in both completion orders", func(t *testing.T) {
		oauthServer := newFakePlatformMCPOAuthServer(t, http.StatusOK)
		defer oauthServer.Close()
		tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeTestJSON(w, map[string]any{"access_token": "tok", "refresh_token": "ref", "expires_in": 3600, "scope": "read"})
		}))
		defer tokenServer.Close()
		providerService := platformadmin.NewOAuthProviderService(app.db, app.vaultSecrets, nil)
		providerView, err := providerService.Create(t.Context(), platformadmin.Actor{AccountUUID: uuid.NewV4().String()}, platformadmin.OAuthProviderCreateInput{
			Name: "Concurrent Env " + uniqueAdminSuffix(), AuthorizeEndpoint: "https://oauth.example.test/authorize", TokenEndpoint: "https://oauth.example.test/token",
			Scope: "read", ClientID: "c", ClientSecret: "s", TokenEndpointAuthMethod: new("client_secret_post"), TokenEndpointEncoding: new("form"),
		})
		if err != nil {
			t.Fatal(err)
		}
		customProvider, err := app.db.GetPlatformOAuthProviderByExternalID(t.Context(), providerView.ID)
		if err != nil {
			t.Fatal(err)
		}
		customProvider.TokenEndpoint = tokenServer.URL + "/token"
		if _, err := app.db.UpdatePlatformOAuthProvider(t.Context(), customProvider); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = app.db.DeletePlatformOAuthProvider(t.Context(), customProvider.UUID, customProvider.Version+1)
		}()

		for _, completeFirst := range []string{"A-then-B", "B-then-A"} {
			t.Run(completeFirst, func(t *testing.T) {
				jar, err := cookiejar.New(nil)
				if err != nil {
					t.Fatal(err)
				}
				cookieOrigin := &url.URL{Scheme: "http", Host: "platform.claude.com"}
				seedCookies := make([]*http.Cookie, 0, len(attackerCookies))
				for _, c := range attackerCookies {
					cp := *c
					cp.Path = "/"
					seedCookies = append(seedCookies, &cp)
				}
				jar.SetCookies(cookieOrigin, seedCookies)
				jarClient := &http.Client{Jar: jar}
				doJar := func(method, path string, body string) *http.Response {
					var reader io.Reader
					if body != "" {
						reader = strings.NewReader(body)
					}
					req, reqErr := http.NewRequest(method, app.baseURL+path, reader)
					if reqErr != nil {
						t.Fatal(reqErr)
					}
					req.Host = "platform.claude.com"
					if body != "" {
						req.Header.Set("Content-Type", "application/json")
					}
					resp, doErr := jarClient.Do(req)
					if doErr != nil {
						t.Fatal(doErr)
					}
					return resp
				}

				vaultMCP := createVault(t, app, `{"display_name":"jar mcp vault"}`)
				defer cleanupVaultRows(t, app, vaultMCP.ID)
				vaultEnv := createVault(t, app, `{"display_name":"jar env vault"}`)
				defer cleanupVaultRows(t, app, vaultEnv.ID)

				respA := doJar(http.MethodPost, "/api/organizations/"+orgA+"/mcp/vault-auth/start", fmt.Sprintf(`{
					"mcp_server_url":"%s","vault_id":"%s","workspace_id":"default","redirect_url":"https://platform.claude.com/oauth/vault/success?organization_id=%s"
				}`, oauthServer.MCPURL(), vaultMCP.ID, orgA))
				if respA.StatusCode != http.StatusOK {
					t.Fatalf("startA status = %d: %s", respA.StatusCode, readAll(t, respA.Body))
				}
				var startA map[string]any
				decodeJSON(t, respA.Body, &startA)
				respA.Body.Close()
				flowA := stringValue(startA["oauth_flow_id"])

				respB := doJar(http.MethodPost, "/api/organizations/"+orgA+"/env-oauth/vault-auth/start", fmt.Sprintf(`{
					"provider_id":"custom:%s","vault_id":"%s","workspace_id":"default","secret_name":"CONCURRENT_ENV_%s","networking":{"type":"unrestricted"},"redirect_url":"http://127.0.0.1/oauth/vault/env-success"
				}`, providerView.ID, vaultEnv.ID, uniqueAdminSuffix()))
				if respB.StatusCode != http.StatusOK {
					t.Fatalf("startB status = %d: %s", respB.StatusCode, readAll(t, respB.Body))
				}
				var startB map[string]any
				decodeJSON(t, respB.Body, &startB)
				respB.Body.Close()
				flowB := stringValue(startB["oauth_flow_id"])

				cbA := "/oauth/vault/success?state=" + url.QueryEscape(flowA) + "&code=code-a"
				cbB := "/oauth/vault/env-success?state=" + url.QueryEscape(flowB) + "&code=code-b"
				order := []string{cbA, cbB}
				if completeFirst == "B-then-A" {
					order = []string{cbB, cbA}
				}
				for _, path := range order {
					cbResp := doJar(http.MethodGet, path, "")
					body := string(readAll(t, cbResp.Body))
					cbResp.Body.Close()
					if cbResp.StatusCode != http.StatusOK || strings.Contains(body, `"error_code"`) {
						t.Fatalf("callback %s failed: status=%d body=%s", path, cbResp.StatusCode, body)
					}
				}
			})
		}
	})

	t.Run("verified platform admin completes callback both with and without explicit org header", func(t *testing.T) {
		oauthServer := newFakePlatformMCPOAuthServer(t, http.StatusOK)
		defer oauthServer.Close()

		adminEmail := "platform-admin-oauth-" + uniqueAdminSuffix() + "@example.com"
		adminCookies := app.platformLoginCookies(t, adminEmail)
		adminSession, err := app.sessions.Get(t.Context(), responseCookie(adminCookies, "sessionKey").Value)
		if err != nil {
			t.Fatal(err)
		}
		if err := platformadmin.New(app.db, nil).SetAdministrator(t.Context(), adminSession.UserUUID, "oauth-callback-test", "", true); err != nil {
			t.Fatal(err)
		}

		homeOrg := adminSession.OrganizationUUID
		homeWS, err := app.db.GetAdminWorkspace(t.Context(), homeOrg, "default")
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name    string
			headers map[string]string
		}{
			{name: "without explicit org header (member mode)", headers: nil},
			{name: "with explicit org header (platform admin mode)", headers: map[string]string{"X-Organization-UUID": homeOrg}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				vault, err := app.db.CreateVault(t.Context(), db.Vault{
					UUID: uuid.NewV4().String(), ExternalID: "vlt_padmin_" + uniqueAdminSuffix(),
					OrganizationUUID: homeOrg, WorkspaceUUID: homeWS.UUID,
					DisplayName: "Platform Admin Vault", Metadata: json.RawMessage(`{}`),
					CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
				})
				if err != nil {
					t.Fatal(err)
				}
				defer cleanupVaultRows(t, app, vault.ExternalID)

				startResp := app.platformRequestWithHeaders(t, http.MethodPost, "/api/organizations/"+homeOrg+"/mcp/vault-auth/start", strings.NewReader(fmt.Sprintf(`{
					"mcp_server_url":"%s","vault_id":"%s","workspace_id":"default","redirect_url":"https://platform.claude.com/oauth/vault/success?organization_id=%s"
				}`, oauthServer.MCPURL(), vault.ExternalID, homeOrg)), adminCookies, tc.headers)
				defer startResp.Body.Close()
				if startResp.StatusCode != http.StatusOK {
					t.Fatalf("start status = %d: %s", startResp.StatusCode, readAll(t, startResp.Body))
				}
				var started map[string]any
				decodeJSON(t, startResp.Body, &started)
				flowID := stringValue(started["oauth_flow_id"])
				nonceCookie := findOAuthNonceCookie(startResp.Cookies())
				if nonceCookie == nil {
					t.Fatalf("missing nonce cookie: %+v", startResp.Cookies())
				}

				cbResp := app.platformRequest(t, http.MethodGet, "/oauth/vault/success?state="+url.QueryEscape(flowID)+"&code=admin-code", nil, append(append([]*http.Cookie(nil), adminCookies...), nonceCookie))
				body := string(readAll(t, cbResp.Body))
				cbResp.Body.Close()
				if cbResp.StatusCode != http.StatusOK || strings.Contains(body, `"error_code"`) {
					t.Fatalf("admin callback failed: status=%d body=%s", cbResp.StatusCode, body)
				}
			})
		}
	})
}

func TestPersonalChannelVaultIsolationPostgres(t *testing.T) {
	app := newTestAppWithStore(t, nil, newFakeStore("personal-vault-isolation-test"))
	t.Cleanup(app.close)

	refs := getAdminDefaultIDs(t, app.pool)
	sharedVault := createVault(t, app, `{"display_name":"shared workspace vault"}`)
	defer cleanupVaultRows(t, app, sharedVault.ID)

	personalVaultID := "vlt_personal_" + uniqueAdminSuffix()
	personalVaultUUID := uuid.NewV4().String()
	now := time.Now().UTC()
	createdID, err := app.db.EnsureChannelUserVault(t.Context(), db.ChannelUserVaultIdentity{
		OrganizationUUID: refs.OrganizationUUID,
		WorkspaceUUID:    refs.WorkspaceUUID,
		ChannelType:      "feishu",
		AppID:            "cli_personal_test",
		ActorID:          "ou_operator_a_" + uniqueAdminSuffix(),
	}, db.Vault{
		UUID:             personalVaultUUID,
		ExternalID:       personalVaultID,
		OrganizationUUID: refs.OrganizationUUID,
		WorkspaceUUID:    refs.WorkspaceUUID,
		DisplayName:      "Personal Channel Vault",
		Metadata:         json.RawMessage(`{"source":"channel-oauth"}`),
		CreatedAt:        now,
		UpdatedAt:        now,
	})
	if err != nil || createdID != personalVaultID {
		t.Fatalf("ensure personal channel vault: id=%q err=%v", createdID, err)
	}
	defer cleanupVaultRows(t, app, personalVaultID)

	credID := "vcrd_personal_" + uniqueAdminSuffix()
	cred := db.VaultCredential{
		UUID:             uuid.NewV4().String(),
		ExternalID:       credID,
		OrganizationUUID: refs.OrganizationUUID,
		WorkspaceUUID:    refs.WorkspaceUUID,
		VaultUUID:        personalVaultUUID,
		VaultExternalID:  personalVaultID,
		DisplayName:      "Personal Token",
		Metadata:         json.RawMessage(`{}`),
		AuthType:         "static_bearer",
		CredentialKey:    "https://personal.example.com/mcp",
		Auth:             json.RawMessage(`{"type":"static_bearer","mcp_server_url":"https://personal.example.com/mcp"}`),
		SecretPayload:    json.RawMessage(`{"token":"operator-a-secret-token"}`),
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := vaultsapi.SealCredentialSecret(t.Context(), app.vaultSecrets, &cred); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.CreateVaultCredential(t.Context(), cred); err != nil {
		t.Fatal(err)
	}

	t.Run("failure workspace API key cannot enumerate, read, mutate, archive, or delete personal vault or credentials", func(t *testing.T) {
		listResp := doVaultRequest(t, app, http.MethodGet, "/v1/vaults?beta=true", nil, defaultTestKey, true)
		defer listResp.Body.Close()
		listBody := string(readAll(t, listResp.Body))
		if listResp.StatusCode != http.StatusOK {
			t.Fatalf("list vaults = %d: %s", listResp.StatusCode, listBody)
		}
		if strings.Contains(listBody, personalVaultID) {
			t.Fatalf("GET /v1/vaults leaked personal channel vault %s: %s", personalVaultID, listBody)
		}
		if !strings.Contains(listBody, sharedVault.ID) {
			t.Fatalf("GET /v1/vaults omitted regular vault %s", sharedVault.ID)
		}

		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodGet, "/v1/vaults/" + personalVaultID + "?beta=true", ""},
			{http.MethodPost, "/v1/vaults/" + personalVaultID + "?beta=true", `{"display_name":"hijacked"}`},
			{http.MethodPost, "/v1/vaults/" + personalVaultID + "/archive?beta=true", `{}`},
			{http.MethodDelete, "/v1/vaults/" + personalVaultID + "?beta=true", ""},
			{http.MethodGet, "/v1/vaults/" + personalVaultID + "/credentials?beta=true", ""},
			{http.MethodPost, "/v1/vaults/" + personalVaultID + "/credentials?beta=true", staticBearerBody("injected", "https://evil.example/mcp", "secret")},
			{http.MethodGet, "/v1/vaults/" + personalVaultID + "/credentials/" + credID + "?beta=true", ""},
			{http.MethodPost, "/v1/vaults/" + personalVaultID + "/credentials/" + credID + "?beta=true", `{"display_name":"hijacked"}`},
			{http.MethodPost, "/v1/vaults/" + personalVaultID + "/credentials/" + credID + "/archive?beta=true", `{}`},
			{http.MethodDelete, "/v1/vaults/" + personalVaultID + "/credentials/" + credID + "?beta=true", ""},
			{http.MethodPost, "/v1/vaults/" + personalVaultID + "/credentials/" + credID + "/validate?beta=true", `{}`},
		} {
			var bodyReader io.Reader
			if tc.body != "" {
				bodyReader = strings.NewReader(tc.body)
			}
			resp := doVaultRequest(t, app, tc.method, tc.path, bodyReader, defaultTestKey, true)
			body := string(readAll(t, resp.Body))
			resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("%s %s = %d, want 404: %s", tc.method, tc.path, resp.StatusCode, body)
			}
		}
	})

	t.Run("failure colleague cannot start env-oauth or mcp-oauth on personal channel vault", func(t *testing.T) {
		colleagueID := seedAdminUser(t, app.pool, "colleague-"+uniqueAdminSuffix()+"@example.local", "admin")
		colleagueCookies := workspaceUserCookies(t, app, refs.OrganizationUUID, colleagueID)

		envResp := app.platformRequest(t, http.MethodPost, "/api/organizations/"+refs.OrganizationUUID+"/env-oauth/vault-auth/start", strings.NewReader(fmt.Sprintf(`{
			"provider_id":"inline",
			"custom_provider":{"name":"X","authorize_endpoint":"https://auth.example/a","token_endpoint":"https://auth.example/t","client_id":"c","client_secret":"s"},
			"vault_id":"%s",
			"workspace_id":"default",
			"secret_name":"TOKEN",
			"networking":{"type":"unrestricted"},
			"redirect_url":"http://127.0.0.1/oauth/vault/env-success"
		}`, personalVaultID)), colleagueCookies)
		envResp.Body.Close()
		if envResp.StatusCode != http.StatusNotFound {
			t.Fatalf("env-oauth start on personal vault = %d, want 404", envResp.StatusCode)
		}

		mcpResp := app.platformRequest(t, http.MethodPost, "/api/organizations/"+refs.OrganizationUUID+"/mcp/vault-auth/start", strings.NewReader(fmt.Sprintf(`{
			"mcp_server_url":"https://mcp.example/sse",
			"vault_id":"%s",
			"workspace_id":"default",
			"redirect_url":"https://platform.claude.com/oauth/vault/success"
		}`, personalVaultID)), colleagueCookies)
		mcpResp.Body.Close()
		if mcpResp.StatusCode != http.StatusNotFound {
			t.Fatalf("mcp-auth start on personal vault = %d, want 404", mcpResp.StatusCode)
		}
	})

	t.Run("failure cannot mount personal channel vault into sessions, deployments, or channels", func(t *testing.T) {
		agent := createAgent(t, app, `{"name":"pv-test-agent","model":"claude-sonnet-4-5"}`)
		env := createEnvironment(t, app, `{"name":"pv-test-env"}`)

		sessResp := doVaultRequest(t, app, http.MethodPost, "/v1/sessions?beta=true", strings.NewReader(fmt.Sprintf(`{
			"agent":"%s",
			"environment_id":"%s",
			"vault_ids":["%s"]
		}`, agent.ID, env.ID, personalVaultID)), defaultTestKey, true)
		sessBody := string(readAll(t, sessResp.Body))
		sessResp.Body.Close()
		if sessResp.StatusCode != http.StatusNotFound {
			t.Fatalf("POST /v1/sessions with personal vault = %d, want 404: %s", sessResp.StatusCode, sessBody)
		}

		depResp := doVaultRequest(t, app, http.MethodPost, "/v1/deployments?beta=true", strings.NewReader(fmt.Sprintf(`{
			"name":"pv-dep",
			"agent":"%s",
			"environment_id":"%s",
			"initial_events":[{"type":"user.message","content":[{"type":"text","text":"hi"}]}],
			"vault_ids":["%s"]
		}`, agent.ID, env.ID, personalVaultID)), defaultTestKey, true)
		depBody := string(readAll(t, depResp.Body))
		depResp.Body.Close()
		if depResp.StatusCode != http.StatusBadRequest && depResp.StatusCode != http.StatusNotFound {
			t.Fatalf("POST /v1/deployments with personal vault = %d, want 400/404: %s", depResp.StatusCode, depBody)
		}

		chanResp := doVaultRequest(t, app, http.MethodPost, "/v1/agents/"+agent.ID+"/channels?beta=true", strings.NewReader(fmt.Sprintf(`{
			"name":"pv-chan",
			"mode":"open",
			"vault_ids":["%s"]
		}`, personalVaultID)), defaultTestKey, true)
		chanBody := string(readAll(t, chanResp.Body))
		chanResp.Body.Close()
		if chanResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST /v1/agents/%s/channels with personal vault = %d, want 400: %s", agent.ID, chanResp.StatusCode, chanBody)
		}

		okChanResp := doVaultRequest(t, app, http.MethodPost, "/v1/agents/"+agent.ID+"/channels?beta=true", strings.NewReader(fmt.Sprintf(`{
			"name":"pv-chan-shared",
			"mode":"open",
			"vault_ids":["%s"]
		}`, sharedVault.ID)), defaultTestKey, true)
		okChanBody := string(readAll(t, okChanResp.Body))
		okChanResp.Body.Close()
		if okChanResp.StatusCode != http.StatusOK {
			t.Fatalf("POST /v1/agents/%s/channels with shared vault = %d, want 200: %s", agent.ID, okChanResp.StatusCode, okChanBody)
		}

		colleagueID := seedAdminUser(t, app.pool, "eval-colleague-"+uniqueAdminSuffix()+"@example.local", "admin")
		colleagueCookies := workspaceUserCookies(t, app, refs.OrganizationUUID, colleagueID)
		dsResp := app.platformRequest(t, http.MethodPost, "/api/console/organizations/"+refs.OrganizationUUID+"/workspaces/default/evaluations/datasets", strings.NewReader(`{
			"name":"pv-eval-ds",
			"cases":[{"query":"hello"}]
		}`), colleagueCookies)
		dsBody := readAll(t, dsResp.Body)
		dsResp.Body.Close()
		if dsResp.StatusCode != http.StatusOK {
			t.Fatalf("create evaluation dataset = %d: %s", dsResp.StatusCode, dsBody)
		}
		var ds map[string]any
		if err := json.Unmarshal(dsBody, &ds); err != nil {
			t.Fatal(err)
		}
		rubricResp := app.platformRequest(t, http.MethodPost, "/api/console/organizations/"+refs.OrganizationUUID+"/workspaces/default/evaluations/rubrics", strings.NewReader(`{
			"name":"pv-eval-rubric",
			"body":"Check accuracy and helpfulness."
		}`), colleagueCookies)
		rubricBody := readAll(t, rubricResp.Body)
		rubricResp.Body.Close()
		if rubricResp.StatusCode != http.StatusOK {
			t.Fatalf("create evaluation rubric = %d: %s", rubricResp.StatusCode, rubricBody)
		}
		var rubric map[string]any
		if err := json.Unmarshal(rubricBody, &rubric); err != nil {
			t.Fatal(err)
		}
		evalTaskResp := app.platformRequest(t, http.MethodPost, "/api/console/organizations/"+refs.OrganizationUUID+"/workspaces/default/evaluations/tasks", strings.NewReader(fmt.Sprintf(`{
			"name":"pv-eval-task",
			"mode":"evaluate",
			"agent_id":"%s",
			"environment_id":"%s",
			"dataset_id":"%s",
			"rubric_id":"%s",
			"vault_ids":["%s"]
		}`, agent.ID, env.ID, stringValue(ds["id"]), stringValue(rubric["id"]), personalVaultID)), colleagueCookies)
		evalTaskBody := string(readAll(t, evalTaskResp.Body))
		evalTaskResp.Body.Close()
		if evalTaskResp.StatusCode != http.StatusNotFound {
			t.Fatalf("POST evaluations/tasks with personal vault = %d, want 404: %s", evalTaskResp.StatusCode, evalTaskBody)
		}

		okSess := doVaultRequest(t, app, http.MethodPost, "/v1/sessions?beta=true", strings.NewReader(fmt.Sprintf(`{
			"agent":"%s",
			"environment_id":"%s",
			"vault_ids":["%s"]
		}`, agent.ID, env.ID, sharedVault.ID)), defaultTestKey, true)
		okSessBody := string(readAll(t, okSess.Body))
		okSess.Body.Close()
		if okSess.StatusCode != http.StatusOK {
			t.Fatalf("POST /v1/sessions with shared vault = %d, want 200: %s", okSess.StatusCode, okSessBody)
		}
	})

	t.Run("success legacy private chat creates fresh and replacement sessions via real session handler", func(t *testing.T) {
		got, err := app.db.GetPersonalChannelVault(t.Context(), refs.WorkspaceUUID, personalVaultID)
		if err != nil || got.ExternalID != personalVaultID {
			t.Fatalf("GetPersonalChannelVault = (%+v, %v)", got, err)
		}
		if _, err := app.db.GetVault(t.Context(), refs.WorkspaceUUID, personalVaultID); err != db.ErrNotFound {
			t.Fatalf("GetVault on personal vault err = %v, want ErrNotFound", err)
		}

		agent := createAgent(t, app, `{"name":"legacy-p2p-agent","model":"claude-sonnet-4-5"}`)
		env := createEnvironment(t, app, `{"name":"legacy-p2p-env"}`)
		replacementVaultID := "vlt_personal_repl_" + uniqueAdminSuffix()
		if _, err := app.db.EnsureChannelUserVault(t.Context(), db.ChannelUserVaultIdentity{
			OrganizationUUID: refs.OrganizationUUID,
			WorkspaceUUID:    refs.WorkspaceUUID,
			ChannelType:      "feishu",
			AppID:            "cli_personal_test",
			ActorID:          "ou_operator_repl_" + uniqueAdminSuffix(),
		}, db.Vault{
			UUID:             uuid.NewV4().String(),
			ExternalID:       replacementVaultID,
			OrganizationUUID: refs.OrganizationUUID,
			WorkspaceUUID:    refs.WorkspaceUUID,
			DisplayName:      "Replacement Personal Vault",
			Metadata:         json.RawMessage(`{"source":"channel-oauth"}`),
			CreatedAt:        now,
			UpdatedAt:        now,
		}); err != nil {
			t.Fatal(err)
		}
		defer cleanupVaultRows(t, app, replacementVaultID)

		sessionHandler := sessionsapi.NewHandler(app.cfg, app.db, codesessions.NewServiceWithCredentials(app.db, app.credentials, nil), nil, nil, app.vaultSecrets, nil)
		defaultIDs := getDefaultDBIDs(t, app.pool)
		principal := auth.Principal{
			OrganizationUUID: defaultIDs.OrganizationUUID,
			WorkspaceUUID:    defaultIDs.WorkspaceUUID,
			APIKeyUUID:       defaultIDs.APIKeyUUID,
		}

		for _, vaultID := range []string{personalVaultID, replacementVaultID} {
			payload := []byte(fmt.Sprintf(`{"agent":"%s","environment_id":"%s","vault_ids":["%s","%s"]}`, agent.ID, env.ID, sharedVault.ID, vaultID))
			sessionID, err := sessionHandler.CreateChannelSession(t.Context(), principal, payload, db.InsertSessionIdentityParams{
				PersonalVaultID:   vaultID,
				ChannelExternalID: "chnl_legacy_test",
			})
			if err != nil {
				t.Fatalf("CreateChannelSession(%s) failed: %v", vaultID, err)
			}
			loaded, found, err := app.db.GetSession(t.Context(), refs.WorkspaceUUID, sessionID)
			if err != nil || !found || !slices.Equal(loaded.VaultIDs, []string{sharedVault.ID, vaultID}) {
				t.Fatalf("loaded session = (%+v, %t, %v)", loaded, found, err)
			}
			var identityCount int
			if err := app.pool.QueryRow(t.Context(), `SELECT COUNT(*) FROM session_identity_bindings WHERE session_uuid = $1`, loaded.UUID).Scan(&identityCount); err != nil {
				t.Fatal(err)
			}
			if identityCount != 0 {
				t.Fatalf("legacy session unexpectedly created %d session_identities rows", identityCount)
			}
		}

		crossPayload := []byte(fmt.Sprintf(`{"agent":"%s","environment_id":"%s","vault_ids":["%s","%s"]}`, agent.ID, env.ID, personalVaultID, replacementVaultID))
		if _, err := sessionHandler.CreateChannelSession(t.Context(), principal, crossPayload, db.InsertSessionIdentityParams{
			PersonalVaultID:   personalVaultID,
			ChannelExternalID: "chnl_legacy_test",
		}); err == nil {
			t.Fatal("CreateChannelSession unexpectedly allowed mounting another user's personal vault")
		}
	})
}

func TestWorkbenchEvaluationsWorkspaceIsolationPostgres(t *testing.T) {
	app := newTestAppWithStore(t, nil, newFakeStore("workbench-eval-authz-test"))
	t.Cleanup(app.close)

	refs := getAdminDefaultIDs(t, app.pool)
	restricted := createAdminWorkspace(t, app, "wb-restricted-"+uniqueAdminSuffix(), nil, nil)
	wsRestricted, err := app.db.GetAdminWorkspace(t.Context(), refs.OrganizationUUID, restricted.ID)
	if err != nil {
		t.Fatal(err)
	}
	wsDefault, err := app.db.GetAdminWorkspace(t.Context(), refs.OrganizationUUID, "default")
	if err != nil {
		t.Fatal(err)
	}

	promptA := uuid.NewV4().String()
	promptB := uuid.NewV4().String()
	revA := "rev-a-" + uniqueAdminSuffix()
	revB := "rev-b-restricted-" + uniqueAdminSuffix()
	evalA := "eval-a-" + uniqueAdminSuffix()
	evalB := "eval-b-restricted-" + uniqueAdminSuffix()
	secretAnswer := "RESTRICTED-EVAL-SECRET-" + uniqueAdminSuffix()

	for _, p := range []platform.WorkbenchPromptRecord{
		{OrgUUID: refs.OrganizationUUID, PromptUUID: promptA, WorkspaceUUID: wsDefault.UUID, WorkspaceDisplayID: wsDefault.ExternalID, Name: "Prompt A"},
		{OrgUUID: refs.OrganizationUUID, PromptUUID: promptB, WorkspaceUUID: wsRestricted.UUID, WorkspaceDisplayID: wsRestricted.ExternalID, Name: "Prompt B"},
	} {
		if _, err := app.db.UpsertWorkbenchPrompt(t.Context(), p); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range []platform.WorkbenchRevisionRecord{
		{OrgUUID: refs.OrganizationUUID, PromptUUID: promptA, RevisionUUID: revA, Payload: map[string]any{"id": revA}},
		{OrgUUID: refs.OrganizationUUID, PromptUUID: promptB, RevisionUUID: revB, Payload: map[string]any{"id": revB}},
	} {
		if err := app.db.UpsertWorkbenchRevision(t.Context(), r); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.db.UpsertWorkbenchEvaluation(t.Context(), wsDefault.UUID, platform.WorkbenchEvaluationRecord{
		OrgUUID: refs.OrganizationUUID, RevisionUUID: revA, EvaluationUUID: evalA,
		Payload: map[string]any{"id": evalA, "revision_id": revA, "golden_answer": "public-default"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := app.db.UpsertWorkbenchEvaluation(t.Context(), wsRestricted.UUID, platform.WorkbenchEvaluationRecord{
		OrgUUID: refs.OrganizationUUID, RevisionUUID: revB, EvaluationUUID: evalB,
		Payload: map[string]any{"id": evalB, "revision_id": revB, "golden_answer": secretAnswer},
	}); err != nil {
		t.Fatal(err)
	}

	outsiderID := seedAdminUser(t, app.pool, "wb-outsider-"+uniqueAdminSuffix()+"@example.local", "user")
	outsiderCookies := workspaceUserCookies(t, app, refs.OrganizationUUID, outsiderID)
	base := "/api/organizations/" + refs.OrganizationUUID
	headers := map[string]string{"X-Workspace-ID": "default"}

	t.Run("failure outsider denied on all 8 evaluation routes and revision ID leak closed", func(t *testing.T) {
		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodGet, base + "/workbench/revisions/" + revB + "/evaluations/list", ""},
			{http.MethodPost, base + "/workbench/revisions/" + revB + "/evaluations/create", `{"golden_answer":"injected"}`},
			{http.MethodPost, base + "/workbench/evaluations/" + evalB + "/save_completion", `{"completion_text":"hacked"}`},
			{http.MethodPost, base + "/workbench/evaluations/" + evalB + "/update_variables", `{"variable_values":{"a":"b"}}`},
			{http.MethodPost, base + "/workbench/evaluations/" + evalB + "/update_golden_answer", `{"golden_answer":"hacked"}`},
			{http.MethodPost, base + "/workbench/evaluations/" + evalB + "/update_rating", `{"rating":1}`},
			{http.MethodPost, base + "/workbench/evaluations/" + evalB + "/delete", `{}`},
			{http.MethodDelete, base + "/workbench/evaluations/" + evalB, ""},
		} {
			resp := app.platformRequestWithHeaders(t, tc.method, tc.path, strings.NewReader(tc.body), outsiderCookies, headers)
			body := string(readAll(t, resp.Body))
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("%s %s = %d, want 403: %s", tc.method, tc.path, resp.StatusCode, body)
			}
			if strings.Contains(body, secretAnswer) {
				t.Fatalf("leaked secret golden answer: %s", body)
			}
		}

		revResp := app.platformRequestWithHeaders(t, http.MethodGet, base+"/workbench/prompts/"+promptA+"/revisions", nil, outsiderCookies, headers)
		revBody := string(readAll(t, revResp.Body))
		revResp.Body.Close()
		if revResp.StatusCode != http.StatusOK || strings.Contains(revBody, revB) {
			t.Fatalf("prompt revisions leaked restricted revision: status=%d body=%s", revResp.StatusCode, revBody)
		}

		stillThere, err := app.db.GetWorkbenchEvaluation(t.Context(), refs.OrganizationUUID, wsRestricted.UUID, evalB)
		if err != nil || stillThere.Payload["golden_answer"] != secretAnswer {
			t.Fatalf("restricted evaluation tampered: %+v %v", stillThere, err)
		}
	})

	t.Run("success member can access authorized workspace evaluations", func(t *testing.T) {
		ownResp := app.platformRequestWithHeaders(t, http.MethodGet, base+"/workbench/revisions/"+revA+"/evaluations/list", nil, outsiderCookies, headers)
		ownBody := string(readAll(t, ownResp.Body))
		ownResp.Body.Close()
		if ownResp.StatusCode != http.StatusOK || !strings.Contains(ownBody, evalA) {
			t.Fatalf("own workspace evaluations = %d: %s", ownResp.StatusCode, ownBody)
		}

		adminID := seedAdminUser(t, app.pool, "wb-admin-"+uniqueAdminSuffix()+"@example.local", "admin")
		adminPrincipal := auth.Principal{OrganizationUUID: refs.OrganizationUUID, UserExternalID: adminID}
		if _, err := workspaceaccess.ChangeMember(t.Context(), app.db, adminPrincipal, wsRestricted.ExternalID, outsiderID, "workspace_user", "create"); err != nil {
			t.Fatal(err)
		}
		grantedResp := app.platformRequestWithHeaders(t, http.MethodGet, base+"/workbench/revisions/"+revB+"/evaluations/list", nil, outsiderCookies, headers)
		grantedBody := string(readAll(t, grantedResp.Body))
		grantedResp.Body.Close()
		if grantedResp.StatusCode != http.StatusOK || !strings.Contains(grantedBody, secretAnswer) {
			t.Fatalf("granted member evaluations = %d: %s", grantedResp.StatusCode, grantedBody)
		}
	})
}

func TestRuntimeCostWorkspaceSplitBOLAPostgres(t *testing.T) {
	app := newTestAppWithStore(t, nil, newFakeStore("runtime-cost-authz-test"))
	t.Cleanup(app.close)

	refs := getAdminDefaultIDs(t, app.pool)
	restricted := createAdminWorkspace(t, app, "cost-restricted-"+uniqueAdminSuffix(), nil, nil)
	memberID := seedAdminUser(t, app.pool, "cost-member-"+uniqueAdminSuffix()+"@example.local", "user")
	memberCookies := workspaceUserCookies(t, app, refs.OrganizationUUID, memberID)
	adminID := seedAdminUser(t, app.pool, "cost-admin-"+uniqueAdminSuffix()+"@example.local", "admin")
	adminCookies := workspaceUserCookies(t, app, refs.OrganizationUUID, adminID)

	base := "/api/organizations/" + refs.OrganizationUUID + "/runtime_cost?starting_on=2026-10-01&ending_before=2026-10-02"

	t.Run("failure non-admin header wsA plus query restricted wsB gets 403", func(t *testing.T) {
		resp := app.platformRequestWithHeaders(t, http.MethodGet, base+"&workspace_id="+url.QueryEscape(restricted.ID), nil, memberCookies, map[string]string{"X-Workspace-ID": "default"})
		body := string(readAll(t, resp.Body))
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("split header/query runtime_cost = %d, want 403: %s", resp.StatusCode, body)
		}

		orgWide := app.platformRequestWithHeaders(t, http.MethodGet, base, nil, memberCookies, map[string]string{"X-Workspace-ID": "default"})
		orgWide.Body.Close()
		if orgWide.StatusCode != http.StatusForbidden {
			t.Fatalf("org-wide runtime_cost as non-admin = %d, want 403", orgWide.StatusCode)
		}
	})

	t.Run("success authorized workspace member and org admin succeed", func(t *testing.T) {
		own := app.platformRequestWithHeaders(t, http.MethodGet, base+"&workspace_id=default", nil, memberCookies, map[string]string{"X-Workspace-ID": "default"})
		ownBody := string(readAll(t, own.Body))
		own.Body.Close()
		if own.StatusCode != http.StatusOK {
			t.Fatalf("member own workspace runtime_cost = %d: %s", own.StatusCode, ownBody)
		}

		adminWS := app.platformRequestWithHeaders(t, http.MethodGet, base+"&workspace_id="+url.QueryEscape(restricted.ID), nil, adminCookies, map[string]string{"X-Workspace-ID": "default"})
		adminWS.Body.Close()
		if adminWS.StatusCode != http.StatusOK {
			t.Fatalf("admin restricted workspace runtime_cost = %d", adminWS.StatusCode)
		}

		adminOrg := app.platformRequestWithHeaders(t, http.MethodGet, base, nil, adminCookies, map[string]string{"X-Workspace-ID": "default"})
		adminOrg.Body.Close()
		if adminOrg.StatusCode != http.StatusOK {
			t.Fatalf("admin org-wide runtime_cost = %d", adminOrg.StatusCode)
		}
	})
}
