//go:build integration

package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/platformapi"
	"github.com/superduck-ai/open-managed-agents/internal/platformauth"
	"github.com/superduck-ai/open-managed-agents/internal/platformsession"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"
	localkeys "github.com/superduck-ai/open-managed-agents/internal/secrets/local"
)

func bootstrapCollisionTestDatabase(t *testing.T) (*db.DB, *pgx.Conn) {
	t.Helper()
	address := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if address == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	adminConn, err := pgx.Connect(t.Context(), address)
	if err != nil {
		t.Fatal(err)
	}
	schema := "bootstrap_collision_" + strings.ReplaceAll(uuid.NewV4().String(), "-", "")
	if _, err := adminConn.Exec(t.Context(), "CREATE SCHEMA "+schema); err != nil {
		_ = adminConn.Close(t.Context())
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = adminConn.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		_ = adminConn.Close(context.Background())
	})

	parsed, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()

	schemaConn, err := pgx.Connect(t.Context(), parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = schemaConn.Close(context.Background()) })

	database, err := db.Open(t.Context(), config.Config{Database: config.DatabaseConfig{URL: parsed.String()}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)
	if err := database.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	return database, schemaConn
}

func TestBootstrapAndMagicLinkUserIdentifierCollisionPostgres(t *testing.T) {
	database, schemaConn := bootstrapCollisionTestDatabase(t)
	ctx := t.Context()

	credentials, err := codesessions.NewSessionCredentials(config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	fileCredentials, err := filestore.NewTokenCredentials(config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	keyProvider, err := localkeys.New(localkeys.KeyMaterial{KEK: make([]byte, 32)}, nil)
	if err != nil {
		t.Fatal(err)
	}

	assertBoundToUser1 := func(t *testing.T, label string, account *platformapi.Account, rawBody, wantUUID, wantEmail, wantOrgUUID, forbiddenUUID, forbiddenEmail string) {
		t.Helper()
		if account == nil {
			t.Fatalf("%s: account is nil, body=%s", label, rawBody)
		}
		if account.UUID != wantUUID || account.EmailAddress != wantEmail {
			t.Fatalf("%s: account = (%q, %q), want (%q, %q), body=%s", label, account.UUID, account.EmailAddress, wantUUID, wantEmail, rawBody)
		}
		if account.FullName == nil || *account.FullName != "User One" {
			t.Fatalf("%s: account.full_name = %v, want User One", label, account.FullName)
		}
		if len(account.Memberships) != 1 || account.Memberships[0].Organization["uuid"] != wantOrgUUID || account.Memberships[0].UserUUID != wantUUID || account.Memberships[0].UserID != "user_one" {
			t.Fatalf("%s: memberships = %+v, want single membership for (%s, %s, user_one)", label, account.Memberships, wantOrgUUID, wantUUID)
		}
		if strings.Contains(rawBody, forbiddenUUID) || strings.Contains(rawBody, forbiddenEmail) {
			t.Fatalf("%s: response leaked User 2 identity (%s / %s): %s", label, forbiddenUUID, forbiddenEmail, rawBody)
		}
	}

	cases := []struct {
		name       string
		sameOrg    bool
		t1BeforeT2 bool
	}{
		{name: "same-org/T1<T2", sameOrg: true, t1BeforeT2: true},
		{name: "same-org/T2<T1", sameOrg: true, t1BeforeT2: false},
		{name: "cross-org/T1<T2", sameOrg: false, t1BeforeT2: true},
		{name: "cross-org/T2<T1", sameOrg: false, t1BeforeT2: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			user1UUID := uuid.NewV4().String()
			user2UUID := uuid.NewV4().String()
			user1Email := "user-one-" + user1UUID[:8] + "@example.org"
			user2Email := "user-two-" + user2UUID[:8] + "@example.org"

			var org1UUID, org2UUID string
			if err := database.WithPlatformAuthTx(ctx, func(tx db.PlatformAuthTxStore) error {
				org1, err := tx.InsertOrganization(ctx, db.PlatformAuthOrganizationInput{Name: "Collision Org One"})
				if err != nil {
					return err
				}
				org1UUID = org1.UUID
				org2UUID = org1UUID
				if !tc.sameOrg {
					org2, err := tx.InsertOrganization(ctx, db.PlatformAuthOrganizationInput{Name: "Collision Org Two"})
					if err != nil {
						return err
					}
					org2UUID = org2.UUID
				}
				if _, err := tx.InsertUser(ctx, db.PlatformAuthUserInput{
					UUID:             user1UUID,
					ExternalID:       "user_one",
					OrganizationUUID: org1UUID,
					Email:            user1Email,
					Name:             "User One",
					Role:             "admin",
				}); err != nil {
					return err
				}
				if _, err := tx.InsertUser(ctx, db.PlatformAuthUserInput{
					UUID:             user2UUID,
					ExternalID:       user1UUID,
					OrganizationUUID: org2UUID,
					Email:            user2Email,
					Name:             "User Two",
					Role:             "user",
				}); err != nil {
					return err
				}
				if _, err := tx.InsertWorkspace(ctx, db.PlatformAuthWorkspaceInput{
					UUID:             uuid.NewV4().String(),
					ExternalID:       "wrkspc_org1_" + user1UUID[:8],
					OrganizationUUID: org1UUID,
					Name:             "Default",
				}); err != nil {
					return err
				}
				if !tc.sameOrg {
					if _, err := tx.InsertWorkspace(ctx, db.PlatformAuthWorkspaceInput{
						UUID:             uuid.NewV4().String(),
						ExternalID:       "wrkspc_org2_" + user2UUID[:8],
						OrganizationUUID: org2UUID,
						Name:             "Default",
					}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = schemaConn.Exec(context.Background(), `DELETE FROM users WHERE uuid IN ($1, $2)`, user1UUID, user2UUID)
			})

			baseTime := time.Date(2026, time.January, 10, 12, 0, 0, 0, time.UTC)
			t1, t2 := baseTime, baseTime.Add(time.Hour)
			if !tc.t1BeforeT2 {
				t1, t2 = baseTime.Add(time.Hour), baseTime
			}
			if _, err := schemaConn.Exec(ctx, `UPDATE users SET added_at = $1 WHERE uuid = $2`, t1, user1UUID); err != nil {
				t.Fatal(err)
			}
			if _, err := schemaConn.Exec(ctx, `UPDATE users SET added_at = $1 WHERE uuid = $2`, t2, user2UUID); err != nil {
				t.Fatal(err)
			}

			sessions := platformsession.NewMemoryStore()
			expiresAt := time.Now().UTC().Add(time.Hour)
			sessionKey := "sk-ant-sid-session-key-" + uuid.NewV4().String()
			resolvedSession, err := database.ResolvePlatformSessionIdentity(ctx, platformsession.CreateInput{
				SessionKey: sessionKey,
				UserUUID:   user1UUID,
				OrgUUID:    org1UUID,
				ExpiresAt:  &expiresAt,
			})
			if err != nil {
				t.Fatalf("ResolvePlatformSessionIdentity(user1): %v", err)
			}
			if err := sessions.Save(ctx, sessionKey, resolvedSession); err != nil {
				t.Fatal(err)
			}

			provider := platformauth.New(config.AuthConfig{}, database, nil, nil)
			server := NewServer(ServerDeps{
				VaultSecrets:           secrets.NewService(keyProvider),
				DB:                     database,
				PlatformStore:          sessions,
				PlatformAuth:           provider,
				CodeSessionCredentials: credentials,
				FilestoreCredentials:   fileCredentials,
			})

			t.Run("GET /api/bootstrap", func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/bootstrap", nil)
				req.AddCookie(&http.Cookie{Name: "sessionKey", Value: sessionKey})
				rec := httptest.NewRecorder()
				server.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("GET /api/bootstrap status = %d, want 200: %s", rec.Code, rec.Body.String())
				}
				var body platformapi.BootstrapCompatibilityResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				assertBoundToUser1(t, "GET /api/bootstrap", body.Account, rec.Body.String(), user1UUID, user1Email, org1UUID, user2UUID, user2Email)
			})

			t.Run("GET /api/bootstrap/{orgUuid}/app_start", func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/bootstrap/"+org1UUID+"/app_start", nil)
				req.AddCookie(&http.Cookie{Name: "sessionKey", Value: sessionKey})
				rec := httptest.NewRecorder()
				server.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("GET /api/bootstrap/%s/app_start status = %d, want 200: %s", org1UUID, rec.Code, rec.Body.String())
				}
				var body platformapi.BootstrapCompatibilityResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				assertBoundToUser1(t, "GET /api/bootstrap/{orgUuid}/app_start", body.Account, rec.Body.String(), user1UUID, user1Email, org1UUID, user2UUID, user2Email)
			})

			t.Run("POST /api/auth/verify_magic_link", func(t *testing.T) {
				payload := `{"credentials":{"method":"code","code":"123456","email_address":"` + user1Email + `"}}`
				req := httptest.NewRequest(http.MethodPost, "/api/auth/verify_magic_link", strings.NewReader(payload))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				server.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("POST /api/auth/verify_magic_link status = %d, want 200: %s", rec.Code, rec.Body.String())
				}
				var body platformapi.VerifyResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if !body.Success {
					t.Fatalf("POST /api/auth/verify_magic_link success = false: %s", rec.Body.String())
				}
				assertBoundToUser1(t, "POST /api/auth/verify_magic_link", body.Account, rec.Body.String(), user1UUID, user1Email, org1UUID, user2UUID, user2Email)

				var issuedSessionKey, issuedLastActiveOrg string
				for _, c := range rec.Result().Cookies() {
					switch c.Name {
					case "sessionKey":
						issuedSessionKey = c.Value
					case "lastActiveOrg":
						issuedLastActiveOrg = c.Value
					}
				}
				if issuedSessionKey == "" || issuedLastActiveOrg != org1UUID {
					t.Fatalf("verify_magic_link cookies = (sessionKey=%q, lastActiveOrg=%q), want non-empty and %q", issuedSessionKey, issuedLastActiveOrg, org1UUID)
				}

				followUpReq := httptest.NewRequest(http.MethodGet, "/api/bootstrap", nil)
				followUpReq.AddCookie(&http.Cookie{Name: "sessionKey", Value: issuedSessionKey})
				followUpRec := httptest.NewRecorder()
				server.ServeHTTP(followUpRec, followUpReq)
				if followUpRec.Code != http.StatusOK {
					t.Fatalf("follow-up GET /api/bootstrap status = %d, want 200: %s", followUpRec.Code, followUpRec.Body.String())
				}
				var followUpBody platformapi.BootstrapCompatibilityResponse
				if err := json.Unmarshal(followUpRec.Body.Bytes(), &followUpBody); err != nil {
					t.Fatal(err)
				}
				assertBoundToUser1(t, "follow-up GET /api/bootstrap", followUpBody.Account, followUpRec.Body.String(), user1UUID, user1Email, org1UUID, user2UUID, user2Email)
			})

			t.Run("POST /auth/verify_magic_link", func(t *testing.T) {
				encodedEmail := base64.StdEncoding.EncodeToString([]byte(user1Email))
				payload := `{"credentials":{"method":"code","code":"123456","encoded_email_address":"` + encodedEmail + `"}}`
				req := httptest.NewRequest(http.MethodPost, "/auth/verify_magic_link", strings.NewReader(payload))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				server.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("POST /auth/verify_magic_link status = %d, want 200: %s", rec.Code, rec.Body.String())
				}
				var body platformapi.VerifyResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if !body.Success || body.Secret == nil || *body.Secret == "" || body.State == nil || body.State.Kind != "authenticated" {
					t.Fatalf("POST /auth/verify_magic_link response = %+v, body=%s", body, rec.Body.String())
				}
				assertBoundToUser1(t, "POST /auth/verify_magic_link account", body.Account, rec.Body.String(), user1UUID, user1Email, org1UUID, user2UUID, user2Email)
				assertBoundToUser1(t, "POST /auth/verify_magic_link state.account", body.State.Account, rec.Body.String(), user1UUID, user1Email, org1UUID, user2UUID, user2Email)
			})
		})
	}
}
