//go:build integration

package api_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/superduck-ai/open-managed-agents/internal/api"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/environments"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
	"github.com/superduck-ai/open-managed-agents/internal/secretservice"
	skillsapi "github.com/superduck-ai/open-managed-agents/internal/skills"
)

func TestCloudHarnessSessionSyncInitWithoutRunnerPolling(t *testing.T) {
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Database.URL = isolatedTestDatabaseURL(t, cfg.Database.URL)
	cfg.EnvironmentRunner.Enabled = false
	cfg.EnvironmentRunner.CloudHarness = true

	database, err := db.Open(t.Context(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)
	if err := database.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	apiKey := "sk-ant-sync-init-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	cfg.Bootstrap.SeedAPIKeys = append(cfg.Bootstrap.SeedAPIKeys, config.SeedAPIKey{
		ExternalID: "apikey_sync_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		Key:        apiKey,
	})
	if err := database.Seed(t.Context(), cfg.Bootstrap); err != nil {
		t.Fatal(err)
	}

	logger := slog.New(slog.DiscardHandler)
	ingressCreds, err := codesessions.NewSessionCredentials(cfg)
	if err != nil {
		t.Fatal(err)
	}
	filestoreCreds, err := filestore.NewTokenCredentials(cfg)
	if err != nil {
		t.Fatal(err)
	}
	vaultSecrets, err := secretservice.New(cfg.Vault.MasterKey)
	if err != nil {
		t.Fatal(err)
	}
	runnerCodeSessions := codesessions.NewServiceWithCredentials(database, ingressCreds, logger)
	envRunner, err := environments.NewRunner(environments.RunnerDependencies{
		DB:              database,
		Provider:        e2bruntime.NewProvider(cfg.E2B),
		Config:          cfg,
		CodeSessions:    runnerCodeSessions,
		Skills:          skillsapi.NewRuntimeResolver(database),
		FilestoreTokens: filestoreCreds,
		Logger:          logger,
	})
	if err != nil {
		t.Fatal(err)
	}

	apiServer := api.NewServer(api.ServerDeps{
		Config:                  cfg,
		DB:                      database,
		Logger:                  logger,
		CodeSessionCredentials:  ingressCreds,
		SandboxProvisioner:      envRunner,
		CloudHarnessInitializer: envRunner,
		FilestoreCredentials:    filestoreCreds,
		VaultSecrets:            vaultSecrets,
	})
	srv := httptest.NewServer(apiServer)
	t.Cleanup(srv.Close)

	postJSON := func(path string, payload map[string]any) (int, map[string]any) {
		t.Helper()
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+path, bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("x-api-key", apiKey)
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("anthropic-beta", "managed-agents-2026-04-01")
		req.Header.Set("Content-Type", "application/json")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		_ = json.Unmarshal(body, &out)
		return resp.StatusCode, out
	}

	keyRec, err := database.GetAPIKey(t.Context(), auth.HashAPIKey(apiKey))
	if err != nil {
		t.Fatal(err)
	}
	workspaceUUID := keyRec.WorkspaceUUID.String()
	slug := "sync" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	now := time.Now().UTC()
	providerSpec := db.LLMProvider{
		UUID:                uuid.NewString(),
		ExternalID:          "prov_" + slug,
		OrganizationUUID:    keyRec.OrganizationUUID.String(),
		SecretWorkspaceUUID: workspaceUUID,
		Name:                "Sync Init LLM " + slug,
		Slug:                slug,
		APIBackend:          "messages",
		BaseURL:             "http://127.0.0.1:1",
		APIKeyLast4:         "sync",
		Models:              db.LLMModels{{ID: "fake-claude", MaxOutputTokens: new(4096)}},
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	envSecret, err := vaultSecrets.Seal(t.Context(), llmproviders.SecretBinding(providerSpec), []byte("sk-fake-sync"))
	if err != nil {
		t.Fatal(err)
	}
	providerSpec.SecretEnvelope = &envSecret
	if _, err := database.CreateLLMProvider(t.Context(), providerSpec); err != nil {
		t.Fatal(err)
	}

	status, envResp := postJSON("/v1/environments", map[string]any{
		"name":   "sync-init-env",
		"config": map[string]any{"type": "cloud"},
	})
	if status != http.StatusOK {
		t.Fatalf("create environment status=%d body=%v", status, envResp)
	}
	envID, _ := envResp["id"].(string)

	status, agentResp := postJSON("/v1/agents", map[string]any{
		"name":  "sync-init-agent",
		"model": slug + "/fake-claude",
	})
	if status != http.StatusOK {
		t.Fatalf("create agent status=%d body=%v", status, agentResp)
	}
	agentID, _ := agentResp["id"].(string)

	status, sessResp := postJSON("/v1/sessions", map[string]any{
		"agent":          agentID,
		"environment_id": envID,
		"title":          "sync init session",
	})
	if status != http.StatusOK {
		t.Fatalf("create session status=%d body=%v", status, sessResp)
	}
	sessionID, _ := sessResp["id"].(string)
	if sessionID == "" {
		t.Fatalf("missing session id in response: %v", sessResp)
	}

	session, found, err := database.GetSession(t.Context(), workspaceUUID, sessionID)
	if err != nil || !found {
		t.Fatalf("GetSession err=%v found=%t", err, found)
	}
	if _, err := database.GetLatestEnvironmentWorkForSession(t.Context(), workspaceUUID, envID, session.UUID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("GetLatestEnvironmentWorkForSession = %v, want db.ErrNotFound", err)
	}

	var storedMeta map[string]any
	if err := json.Unmarshal(session.Metadata, &storedMeta); err != nil {
		t.Fatalf("unmarshal session metadata: %v", err)
	}
	codeSessionID, _ := storedMeta["claude_code_session_id"].(string)
	if codeSessionID == "" {
		t.Fatalf("missing claude_code_session_id in session metadata: %v", storedMeta)
	}
	codeSession, found, err := database.GetCodeSession(t.Context(), codeSessionID)
	if err != nil || !found {
		t.Fatalf("GetCodeSession(%q) = (%t, %v)", codeSessionID, found, err)
	}
	if codeSession.Status != "active" || codeSession.SessionUUID != session.UUID {
		t.Fatalf("codeSession = (status=%q, session=%q), want (active, %q)", codeSession.Status, codeSession.SessionUUID, session.UUID)
	}

	polled, err := database.PollNextEnvironmentWork(t.Context(), "test-poller", 5*time.Second)
	if err != nil {
		t.Fatalf("PollNextEnvironmentWork: %v", err)
	}
	if polled != nil {
		t.Fatalf("expected PollNextEnvironmentWork to return nil, got work=%s state=%s", polled.ExternalID, polled.State)
	}
}
