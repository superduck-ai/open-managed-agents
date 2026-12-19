//go:build integration

package api

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/ids"
	"github.com/superduck-ai/open-managed-agents/internal/platformsession"
	"github.com/superduck-ai/open-managed-agents/internal/sessionfanout"
)

type selfHostedContractFixture struct {
	db                *db.DB
	pool              *pgxpool.Pool
	server            *Server
	httpServer        *httptest.Server
	eventBus          *sessionfanout.LocalBus
	orgUUID           string
	workspaceUUID     string
	workspaceExtID    string
	apiKey            string
	platformSessionID string
	agentID           string
}

func newSelfHostedContractFixture(t *testing.T) *selfHostedContractFixture {
	t.Helper()
	dbURL := strings.TrimSpace(os.Getenv("TEST_MIGRATION_DATABASE_URL"))
	if dbURL == "" {
		dbURL = strings.TrimSpace(os.Getenv("DATABASE_URL"))
	}
	if dbURL == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL or DATABASE_URL is required for integration contract tests")
	}

	cfg := config.Config{
		Database: config.DatabaseConfig{URL: dbURL},
	}
	database, err := db.Open(context.Background(), cfg, nil)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := database.Migrate(context.Background()); err != nil {
		database.Close()
		t.Fatalf("migrate db: %v", err)
	}
	pool, err := pgxpool.New(context.Background(), dbURL)
	if err != nil {
		database.Close()
		t.Fatalf("open pgxpool: %v", err)
	}

	suffix := strings.ReplaceAll(uuid.NewV4().String(), "-", "")
	orgUUID := uuid.NewV4().String()
	workspaceUUID := uuid.NewV4().String()
	workspaceExtID := "wrkspc_sh_" + suffix[:16]
	accountUUID := uuid.NewV4().String()
	accountExtID := "user_sh_" + suffix[:16]
	apiKeyUUID := uuid.NewV4().String()
	apiKey := "sk-ant-api03-sh-" + suffix
	platformSessionKey := "sk-ant-sid-sh-" + suffix

	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `delete from session_events where workspace_uuid = $1`, workspaceUUID)
		_, _ = pool.Exec(ctx, `delete from session_threads where workspace_uuid = $1`, workspaceUUID)
		_, _ = pool.Exec(ctx, `delete from environment_work where workspace_uuid = $1`, workspaceUUID)
		_, _ = pool.Exec(ctx, `delete from environment_worker_polls where workspace_uuid = $1`, workspaceUUID)
		_, _ = pool.Exec(ctx, `delete from environment_keys where workspace_uuid = $1`, workspaceUUID)
		_, _ = pool.Exec(ctx, `delete from sessions where workspace_uuid = $1`, workspaceUUID)
		_, _ = pool.Exec(ctx, `delete from environments where workspace_uuid = $1`, workspaceUUID)
		_, _ = pool.Exec(ctx, `delete from agent_versions where workspace_uuid = $1`, workspaceUUID)
		_, _ = pool.Exec(ctx, `delete from agents where workspace_uuid = $1`, workspaceUUID)
		_, _ = pool.Exec(ctx, `delete from llm_providers where organization_uuid = $1`, orgUUID)
		_, _ = pool.Exec(ctx, `delete from api_keys where workspace_uuid = $1`, workspaceUUID)
		_, _ = pool.Exec(ctx, `delete from workspace_members where workspace_uuid = $1`, workspaceUUID)
		_, _ = pool.Exec(ctx, `delete from users where uuid = $1`, accountUUID)
		_, _ = pool.Exec(ctx, `delete from workspaces where uuid = $1`, workspaceUUID)
		_, _ = pool.Exec(ctx, `delete from organizations where uuid = $1`, orgUUID)
		pool.Close()
		database.Close()
	})

	ctx := context.Background()
	if _, err := pool.Exec(ctx, `insert into organizations (uuid, name, settings) values ($1, $2, '{}'::jsonb)`, orgUUID, "SelfHosted Contract Org"); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx, `insert into workspaces (uuid, external_id, organization_uuid, name, external_key_id) values ($1, $2, $3, $4, 'key_sh')`, workspaceUUID, workspaceExtID, orgUUID, "SelfHosted Contract Workspace"); err != nil {
		t.Fatalf("insert workspace: %v", err)
	}
	if _, err := pool.Exec(ctx, `insert into users (uuid, external_id, organization_uuid, email, name, role) values ($1, $2, $3, $4, 'SelfHosted User', 'admin')`, accountUUID, accountExtID, orgUUID, accountExtID+"@example.com"); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if _, err := pool.Exec(ctx, `insert into workspace_members (external_id, organization_uuid, workspace_uuid, workspace_external_id, user_uuid, user_external_id, workspace_role) values ($1, $2, $3, $4, $5, $6, 'workspace_admin')`, "wm_sh_"+suffix[:12], orgUUID, workspaceUUID, workspaceExtID, accountUUID, accountExtID); err != nil {
		t.Fatalf("insert ws member: %v", err)
	}
	if _, err := pool.Exec(ctx, `insert into api_keys (uuid, external_id, workspace_uuid, key_hash, status) values ($1, $2, $3, $4, 'active')`, apiKeyUUID, "apikey_sh_"+suffix[:12], workspaceUUID, auth.HashAPIKey(apiKey)); err != nil {
		t.Fatalf("insert api key: %v", err)
	}
	if _, err := pool.Exec(ctx, `insert into llm_providers (uuid, external_id, organization_uuid, secret_workspace_uuid, name, slug, base_url, api_key_last4, models, ciphertext, nonce, wrapped_dek, format_version, key_provider, key_version) values ($1, $2, $3, $4, 'Test Provider', 'testprov', 'https://example.test', '0000', '[{"id":"test-model"}]', 'x', 'x', 'x', 1, 'local', 1)`, uuid.NewV4().String(), "provider_sh_"+suffix[:12], orgUUID, workspaceUUID); err != nil {
		t.Fatalf("insert llm provider: %v", err)
	}

	codeCreds, err := codesessions.NewSessionCredentials(cfg)
	if err != nil {
		t.Fatalf("code creds: %v", err)
	}
	fsCreds, err := filestore.NewTokenCredentials(cfg)
	if err != nil {
		t.Fatalf("filestore creds: %v", err)
	}
	platformStore := platformsession.NewMemoryStore()
	expiresAt := time.Now().UTC().Add(time.Hour)
	if err := platformStore.Save(ctx, platformSessionKey, platformsession.Session{
		AuthenticationMethod: "email_code_v1",
		VerifiedEmail:        accountExtID + "@example.com",
		HomeOrganizationUUID: orgUUID,
		ExternalID:           "pses_" + suffix[:12],
		OrganizationUUID:     orgUUID,
		WorkspaceUUID:        workspaceUUID,
		WorkspaceExternalID:  workspaceExtID,
		UserUUID:             accountUUID,
		UserExternalID:       accountExtID,
		ExpiresAt:            &expiresAt,
	}); err != nil {
		t.Fatalf("save platform session: %v", err)
	}

	eventBus := sessionfanout.NewLocal()
	srv := NewServer(ServerDeps{
		Config:                 cfg,
		DB:                     database,
		PlatformStore:          platformStore,
		CodeSessionCredentials: codeCreds,
		FilestoreCredentials:   fsCreds,
		SessionEventBus:        eventBus,
	})
	httpSrv := httptest.NewServer(srv)
	t.Cleanup(func() {
		httpSrv.CloseClientConnections()
		httpSrv.Close()
	})

	f := &selfHostedContractFixture{
		db:                database,
		pool:              pool,
		server:            srv,
		httpServer:        httpSrv,
		eventBus:          eventBus,
		orgUUID:           orgUUID,
		workspaceUUID:     workspaceUUID,
		workspaceExtID:    workspaceExtID,
		apiKey:            apiKey,
		platformSessionID: platformSessionKey,
	}

	status, body := f.apiJSON(t, http.MethodPost, "/v1/agents", f.apiKey, map[string]any{
		"name":  "sh-contract-agent-" + suffix[:8],
		"model": "testprov/test-model",
		"tools": []map[string]any{
			{
				"type":           "agent_toolset_20260401",
				"default_config": map[string]any{"enabled": true, "permission_policy": map[string]any{"type": "always_allow"}},
			},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("create agent status=%d body=%s", status, body)
	}
	var agentResp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &agentResp); err != nil || agentResp.ID == "" {
		t.Fatalf("decode agent: %v body=%s", err, body)
	}
	f.agentID = agentResp.ID
	return f
}

func (f *selfHostedContractFixture) apiJSON(t *testing.T, method, path, bearer string, payload any) (int, []byte) {
	t.Helper()
	var bodyReader io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequest(method, f.httpServer.URL+path, bodyReader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.Header.Set("Anthropic-Version", "2023-06-01")
	req.Header.Set("Anthropic-Beta", "managed-agents-2026-04-01")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp.StatusCode, data
}

func (f *selfHostedContractFixture) createSelfHostedEnv(t *testing.T, name string) string {
	t.Helper()
	status, body := f.apiJSON(t, http.MethodPost, "/v1/environments", f.apiKey, map[string]any{
		"name":   name,
		"config": map[string]any{"type": "self_hosted"},
	})
	if status != http.StatusOK {
		t.Fatalf("create env status=%d body=%s", status, body)
	}
	var resp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &resp); err != nil || resp.ID == "" {
		t.Fatalf("decode env: %v body=%s", err, body)
	}
	return resp.ID
}

func (f *selfHostedContractFixture) issueEnvKey(t *testing.T, envID string) (string, string) {
	t.Helper()
	status, body := f.apiJSON(t, http.MethodPost, "/v1/environments/"+envID+"/keys", f.apiKey, map[string]any{})
	if status != http.StatusOK {
		t.Fatalf("issue env key status=%d body=%s", status, body)
	}
	var resp struct {
		ID          string `json:"id"`
		Key         string `json:"key"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &resp); err != nil || resp.ID == "" || resp.Key == "" {
		t.Fatalf("decode env key: %v body=%s", err, body)
	}
	if resp.Key != resp.AccessToken || !strings.HasPrefix(resp.Key, "sk-ant-oat01-") {
		t.Fatalf("unexpected env key format: %+v", resp)
	}
	return resp.ID, resp.Key
}

func (f *selfHostedContractFixture) createSession(t *testing.T, envID, title string) string {
	t.Helper()
	status, body := f.apiJSON(t, http.MethodPost, "/v1/sessions", f.apiKey, map[string]any{
		"agent":          f.agentID,
		"environment_id": envID,
		"title":          title,
	})
	if status != http.StatusOK {
		t.Fatalf("create session status=%d body=%s", status, body)
	}
	var resp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &resp); err != nil || resp.ID == "" {
		t.Fatalf("decode session: %v body=%s", err, body)
	}
	return resp.ID
}

func (f *selfHostedContractFixture) sendUserMessage(t *testing.T, sessionID, text string) {
	t.Helper()
	status, body := f.apiJSON(t, http.MethodPost, "/v1/sessions/"+sessionID+"/events", f.apiKey, map[string]any{
		"events": []map[string]any{
			{
				"type":    "user.message",
				"content": []map[string]any{{"type": "text", "text": text}},
			},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("send user.message status=%d body=%s", status, body)
	}
}

func (f *selfHostedContractFixture) appendAgentEvents(t *testing.T, sessionID string, events []db.SessionEvent) {
	t.Helper()
	changes, err := f.db.AppendSessionEvents(context.Background(), f.workspaceUUID, sessionID, events, nil)
	if err != nil {
		t.Fatalf("append session events: %v", err)
	}
	fanoutPayload, err := json.Marshal(map[string]any{"events": changes.Events})
	if err == nil {
		_ = f.eventBus.Publish(context.Background(), sessionID, sessionfanout.Envelope{
			Kind:    sessionfanout.KindSessionEvents,
			Payload: fanoutPayload,
		})
	}
}

func makeToolUseEvent(t *testing.T, eventID, toolName string, input map[string]any) db.SessionEvent {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"id":           eventID,
		"type":         "agent.tool_use",
		"name":         toolName,
		"input":        input,
		"processed_at": time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatalf("marshal tool use: %v", err)
	}
	return db.SessionEvent{
		UUID:        uuid.NewV4().String(),
		ExternalID:  eventID,
		EventType:   "agent.tool_use",
		Payload:     payload,
		ProcessedAt: time.Now().UTC(),
		CreatedAt:   time.Now().UTC(),
	}
}

func makeIdleEvent(t *testing.T, stopReason map[string]any) db.SessionEvent {
	t.Helper()
	eventID, err := ids.New("sevt_")
	if err != nil {
		t.Fatalf("new event id: %v", err)
	}
	payload, err := json.Marshal(map[string]any{
		"id":           eventID,
		"type":         "session.status_idle",
		"stop_reason":  stopReason,
		"processed_at": time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatalf("marshal idle event: %v", err)
	}
	return db.SessionEvent{
		UUID:        uuid.NewV4().String(),
		ExternalID:  eventID,
		EventType:   "session.status_idle",
		Payload:     payload,
		ProcessedAt: time.Now().UTC(),
		CreatedAt:   time.Now().UTC(),
	}
}

func extractSessionsTokenFromSecret(t *testing.T, secret string) string {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(secret)
	if err != nil {
		t.Fatalf("decode work secret: %v", err)
	}
	var payload struct {
		SessionsToken string `json:"sessions_token"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.SessionsToken == "" {
		t.Fatalf("parse work secret json: %v", err)
	}
	return payload.SessionsToken
}

func TestSelfHostedKeysWhoamiAndAdversarialAuth(t *testing.T) {
	f := newSelfHostedContractFixture(t)
	envA := f.createSelfHostedEnv(t, "env-auth-a-"+uuid.NewV4().String()[:6])
	envB := f.createSelfHostedEnv(t, "env-auth-b-"+uuid.NewV4().String()[:6])
	sesnB := f.createSession(t, envB, "session-b")

	keyAID, keyASecret := f.issueEnvKey(t, envA)

	status, body := f.apiJSON(t, http.MethodGet, "/v1/environments/whoami", keyASecret, nil)
	if status != http.StatusOK {
		t.Fatalf("whoami with env key status=%d body=%s", status, body)
	}
	var whoami struct {
		Type             string `json:"type"`
		OrganizationUUID string `json:"organization_uuid"`
		EnvironmentID    string `json:"environment_id"`
	}
	if err := json.Unmarshal(body, &whoami); err != nil {
		t.Fatalf("decode whoami: %v", err)
	}
	if whoami.Type != "environment_whoami" || whoami.OrganizationUUID != f.orgUUID || whoami.EnvironmentID != envA {
		t.Fatalf("unexpected whoami payload: %+v", whoami)
	}

	if st, _ := f.apiJSON(t, http.MethodGet, "/v1/environments/whoami", f.apiKey, nil); st != http.StatusForbidden {
		t.Fatalf("whoami with workspace api key status=%d want 403", st)
	}

	if st, listBody := f.apiJSON(t, http.MethodGet, "/v1/environments/"+envA+"/keys", f.apiKey, nil); st != http.StatusOK || strings.Contains(string(listBody), keyASecret) {
		t.Fatalf("list keys status=%d leaked=%v", st, strings.Contains(string(listBody), keyASecret))
	}

	if st, _ := f.apiJSON(t, http.MethodGet, "/v1/environments/"+envB+"/work/poll", keyASecret, nil); st != http.StatusNotFound && st != http.StatusForbidden {
		t.Fatalf("cross-env poll status=%d want 404/403", st)
	}
	if st, _ := f.apiJSON(t, http.MethodGet, "/v1/sessions/"+sesnB, keyASecret, nil); st != http.StatusForbidden && st != http.StatusNotFound {
		t.Fatalf("cross-env session read status=%d want 403/404", st)
	}
	if st, _ := f.apiJSON(t, http.MethodPost, "/v1/environments/"+envA+"/keys", keyASecret, map[string]any{}); st != http.StatusUnauthorized && st != http.StatusForbidden {
		t.Fatalf("env key creating keys status=%d want 401/403", st)
	}

	if st, _ := f.apiJSON(t, http.MethodDelete, "/v1/environments/"+envA+"/keys/"+keyAID, f.apiKey, nil); st != http.StatusOK {
		t.Fatalf("revoke env key status=%d want 200", st)
	}
	if st, _ := f.apiJSON(t, http.MethodGet, "/v1/environments/whoami", keyASecret, nil); st != http.StatusUnauthorized {
		t.Fatalf("revoked env key whoami status=%d want 401", st)
	}

	oauthReq, _ := http.NewRequest(http.MethodPost, f.httpServer.URL+"/api/oauth/organizations/"+f.orgUUID+"/environments/"+envA+"/tokens", strings.NewReader(`{"name":"oauth-persisted"}`))
	oauthReq.Header.Set("X-Workspace-ID", f.workspaceExtID)
	oauthReq.AddCookie(&http.Cookie{Name: "sessionKey", Value: f.platformSessionID})
	oauthResp, err := http.DefaultClient.Do(oauthReq)
	if err != nil {
		t.Fatalf("oauth create token: %v", err)
	}
	oauthBody, _ := io.ReadAll(oauthResp.Body)
	_ = oauthResp.Body.Close()
	if oauthResp.StatusCode != http.StatusOK {
		t.Fatalf("oauth create token status=%d body=%s", oauthResp.StatusCode, oauthBody)
	}
	var oauthCreated struct {
		ID          string `json:"id"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(oauthBody, &oauthCreated); err != nil || oauthCreated.ID == "" || !strings.HasPrefix(oauthCreated.AccessToken, "sk-ant-oat01-") {
		t.Fatalf("unexpected oauth token response: %s", oauthBody)
	}
	if st, body := f.apiJSON(t, http.MethodGet, "/v1/environments/whoami", oauthCreated.AccessToken, nil); st != http.StatusOK {
		t.Fatalf("persisted oauth environment token failed whoami: status=%d body=%s", st, body)
	}
	oauthDelReq, _ := http.NewRequest(http.MethodDelete, f.httpServer.URL+"/api/oauth/organizations/"+f.orgUUID+"/environments/"+envA+"/tokens/"+oauthCreated.ID, nil)
	oauthDelReq.Header.Set("X-Workspace-ID", f.workspaceExtID)
	oauthDelReq.AddCookie(&http.Cookie{Name: "sessionKey", Value: f.platformSessionID})
	oauthDelResp, err := http.DefaultClient.Do(oauthDelReq)
	if err != nil || oauthDelResp.StatusCode != http.StatusOK {
		t.Fatalf("oauth revoke token failed: err=%v resp=%v", err, oauthDelResp)
	}
	_ = oauthDelResp.Body.Close()
	if st, _ := f.apiJSON(t, http.MethodGet, "/v1/environments/whoami", oauthCreated.AccessToken, nil); st != http.StatusUnauthorized {
		t.Fatalf("revoked oauth environment token still worked: status=%d", st)
	}

	_, keyA2Secret := f.issueEnvKey(t, envA)
	if st, _ := f.apiJSON(t, http.MethodPost, "/v1/environments/"+envA+"/archive", f.apiKey, map[string]any{}); st != http.StatusOK {
		t.Fatalf("archive envA status=%d want 200", st)
	}
	if st, _ := f.apiJSON(t, http.MethodGet, "/v1/environments/whoami", keyA2Secret, nil); st != http.StatusUnauthorized {
		t.Fatalf("archived env key whoami status=%d want 401", st)
	}
	if st, _ := f.apiJSON(t, http.MethodPost, "/v1/environments/"+envA+"/keys", f.apiKey, map[string]any{}); st != http.StatusBadRequest {
		t.Fatalf("issue key on archived env status=%d want 400", st)
	}
}

func TestSelfHostedWorkLeaseConcurrencyReclaimAndFencing(t *testing.T) {
	f := newSelfHostedContractFixture(t)
	envID := f.createSelfHostedEnv(t, "env-lease-"+uuid.NewV4().String()[:6])
	_, envKey := f.issueEnvKey(t, envID)
	sesnID := f.createSession(t, envID, "lease-session")

	var winners atomic.Int32
	var winningWork struct {
		ID     string `json:"id"`
		Secret string `json:"secret"`
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodGet, f.httpServer.URL+"/v1/environments/"+envID+"/work/poll?block_ms=100", nil)
			req.Header.Set("Authorization", "Bearer "+envKey)
			req.Header.Set("Anthropic-Version", "2023-06-01")
			req.Header.Set("Anthropic-Beta", "managed-agents-2026-04-01")
			req.Header.Set("Anthropic-Worker-ID", fmt.Sprintf("worker-%d", idx))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			data, _ := io.ReadAll(resp.Body)
			if resp.StatusCode == http.StatusOK && strings.TrimSpace(string(data)) != "null" {
				winners.Add(1)
				mu.Lock()
				_ = json.Unmarshal(data, &winningWork)
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if winners.Load() != 1 || winningWork.ID == "" {
		t.Fatalf("concurrent poll winners=%d workID=%q, want strictly 1", winners.Load(), winningWork.ID)
	}

	oldWorkToken := extractSessionsTokenFromSecret(t, winningWork.Secret)

	if st, body := f.apiJSON(t, http.MethodPost, "/v1/environments/"+envID+"/work/"+winningWork.ID+"/ack?beta=true", envKey, nil); st != http.StatusOK {
		t.Fatalf("ack failed status=%d body=%s", st, body)
	}
	st, hbBody := f.apiJSON(t, http.MethodPost, "/v1/environments/"+envID+"/work/"+winningWork.ID+"/heartbeat?beta=true&expected_last_heartbeat=NO_HEARTBEAT&desired_ttl_seconds=5", oldWorkToken, nil)
	if st != http.StatusOK {
		t.Fatalf("initial heartbeat failed status=%d body=%s", st, hbBody)
	}
	var hbResp struct {
		LastHeartbeat string `json:"last_heartbeat"`
		LeaseExtended bool   `json:"lease_extended"`
		State         string `json:"state"`
	}
	if err := json.Unmarshal(hbBody, &hbResp); err != nil || !hbResp.LeaseExtended || hbResp.State != "active" {
		t.Fatalf("unexpected heartbeat response: %s", hbBody)
	}

	if _, err := f.pool.Exec(context.Background(), `update environment_work set latest_heartbeat_at = now() - interval '15 seconds' where external_id = $1`, winningWork.ID); err != nil {
		t.Fatalf("expire heartbeat in db: %v", err)
	}

	st, reclaimBody := f.apiJSON(t, http.MethodGet, "/v1/environments/"+envID+"/work/poll?block_ms=100", envKey, nil)
	if st != http.StatusOK || strings.TrimSpace(string(reclaimBody)) == "null" {
		t.Fatalf("reclaim poll failed status=%d body=%s", st, reclaimBody)
	}
	var reclaimed struct {
		ID     string `json:"id"`
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(reclaimBody, &reclaimed); err != nil || reclaimed.ID != winningWork.ID {
		t.Fatalf("unexpected reclaimed work: %s", reclaimBody)
	}
	if reclaimed.Secret == winningWork.Secret {
		t.Fatal("reclaim did not rotate work secret")
	}
	newWorkToken := extractSessionsTokenFromSecret(t, reclaimed.Secret)

	if st, _ := f.apiJSON(t, http.MethodPost, "/v1/sessions/"+sesnID+"/events?beta=true", oldWorkToken, map[string]any{"events": []any{}}); st != http.StatusUnauthorized {
		t.Fatalf("fenced old work token status=%d want 401", st)
	}
	if st, _ := f.apiJSON(t, http.MethodPost, "/v1/environments/"+envID+"/work/"+reclaimed.ID+"/ack?beta=true", envKey, nil); st != http.StatusOK {
		t.Fatalf("reclaimed ack failed status=%d", st)
	}
	if st, _ := f.apiJSON(t, http.MethodPost, "/v1/environments/"+envID+"/work/"+reclaimed.ID+"/heartbeat?beta=true&expected_last_heartbeat="+hbResp.LastHeartbeat, envKey, nil); st != http.StatusPreconditionFailed {
		t.Fatalf("stale CAS heartbeat status=%d want 412", st)
	}
	if st, body := f.apiJSON(t, http.MethodPost, "/v1/environments/"+envID+"/work/"+reclaimed.ID+"/heartbeat?beta=true&expected_last_heartbeat=NO_HEARTBEAT&desired_ttl_seconds=30", newWorkToken, nil); st != http.StatusOK {
		t.Fatalf("new worker heartbeat failed status=%d body=%s", st, body)
	}

	st, stopBody := f.apiJSON(t, http.MethodPost, "/v1/environments/"+envID+"/work/"+reclaimed.ID+"/stop?beta=true", newWorkToken, map[string]any{"force": true})
	if st != http.StatusOK {
		t.Fatalf("force stop status=%d body=%s", st, stopBody)
	}
	var stoppedFirst struct {
		State     string `json:"state"`
		StoppedAt string `json:"stopped_at"`
	}
	_ = json.Unmarshal(stopBody, &stoppedFirst)
	if stoppedFirst.State != "stopped" || stoppedFirst.StoppedAt == "" {
		t.Fatalf("unexpected force stop response: %s", stopBody)
	}
	st, stopSecondBody := f.apiJSON(t, http.MethodPost, "/v1/environments/"+envID+"/work/"+reclaimed.ID+"/stop?beta=true", envKey, map[string]any{"force": false})
	if st != http.StatusOK {
		t.Fatalf("second stop status=%d body=%s", st, stopSecondBody)
	}
	var stoppedSecond struct {
		State     string `json:"state"`
		StoppedAt string `json:"stopped_at"`
	}
	_ = json.Unmarshal(stopSecondBody, &stoppedSecond)
	if stoppedSecond.State != "stopped" || stoppedSecond.StoppedAt != stoppedFirst.StoppedAt {
		t.Fatalf("stopped terminal state regressed: first=%+v second=%+v", stoppedFirst, stoppedSecond)
	}
	st, postStopHB := f.apiJSON(t, http.MethodPost, "/v1/environments/"+envID+"/work/"+reclaimed.ID+"/heartbeat?beta=true", envKey, nil)
	if st != http.StatusOK {
		t.Fatalf("post-stop heartbeat status=%d body=%s", st, postStopHB)
	}
	var postStopResp struct {
		LeaseExtended bool   `json:"lease_extended"`
		State         string `json:"state"`
	}
	_ = json.Unmarshal(postStopHB, &postStopResp)
	if postStopResp.LeaseExtended || postStopResp.State != "stopped" {
		t.Fatalf("stopped heartbeat mutated lease: %s", postStopHB)
	}
}

func TestRealUnmodifiedAntCLIEndToEnd(t *testing.T) {
	antPath, err := exec.LookPath("ant")
	if err != nil {
		t.Skip("ant CLI not installed in PATH")
	}
	f := newSelfHostedContractFixture(t)
	envID := f.createSelfHostedEnv(t, "env-ant-e2e-"+uuid.NewV4().String()[:6])
	_, envKey := f.issueEnvKey(t, envID)
	sesnID := f.createSession(t, envID, "ant-e2e-session")

	workDir := t.TempDir()
	demoFile := filepath.Join(workDir, "ant_demo.txt")
	pfx := "sevt_ant_" + strings.ReplaceAll(uuid.NewV4().String(), "-", "")[:8] + "_"
	toolCalls := []struct {
		id    string
		name  string
		input map[string]any
	}{
		{pfx + "1", "write", map[string]any{"file_path": demoFile, "content": "alpha=10\nbeta=20\n"}},
		{pfx + "2", "edit", map[string]any{"file_path": demoFile, "old_string": "beta=20", "new_string": "beta=99"}},
		{pfx + "3", "read", map[string]any{"file_path": demoFile}},
		{pfx + "4", "grep", map[string]any{"pattern": "beta=99", "path": workDir, "output_mode": "content"}},
		{pfx + "5", "glob", map[string]any{"pattern": "*.txt", "path": workDir}},
		{pfx + "6", "bash", map[string]any{"command": "cat " + demoFile}},
	}
	f.sendUserMessage(t, sesnID, "run all 6 local tools")
	var initialEvents []db.SessionEvent
	for _, tc := range toolCalls {
		initialEvents = append(initialEvents, makeToolUseEvent(t, tc.id, tc.name, tc.input))
	}
	f.appendAgentEvents(t, sesnID, initialEvents)

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(
		ctx,
		antPath,
		"beta:worker", "poll",
		"--workdir", workDir,
		"--max-idle", "1s",
	)
	cmd.Env = append(os.Environ(),
		"ANTHROPIC_BASE_URL="+f.httpServer.URL,
		"ANTHROPIC_ENVIRONMENT_ID="+envID,
		"ANTHROPIC_ENVIRONMENT_KEY="+envKey,
	)
	var antLogs bytes.Buffer
	cmd.Stdout = &antLogs
	cmd.Stderr = &antLogs
	if err := cmd.Start(); err != nil {
		t.Fatalf("start ant: %v", err)
	}
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	}()

	assertZeroListeningSockets(t, cmd.Process.Pid)
	results := waitForToolResults(t, f, sesnID, len(toolCalls), 25*time.Second)
	for _, tc := range toolCalls {
		res, ok := results[tc.id]
		if !ok || res.isError {
			t.Fatalf("ant tool %s (%s) failed: ok=%v res=%+v logs=%s", tc.name, tc.id, ok, res, antLogs.String())
		}
	}
	f.appendAgentEvents(t, sesnID, []db.SessionEvent{makeIdleEvent(t, map[string]any{"type": "end_turn"})})

	diskBytes, err := os.ReadFile(demoFile)
	if err != nil || !strings.Contains(string(diskBytes), "beta=99") {
		t.Fatalf("ant disk verification failed: err=%v content=%q", err, string(diskBytes))
	}
	if strings.Contains(antLogs.String(), envKey) {
		t.Fatal("environment key leaked into ant logs")
	}

	hookEnvID := f.createSelfHostedEnv(t, "env-ant-hook-"+uuid.NewV4().String()[:6])
	_, hookEnvKey := f.issueEnvKey(t, hookEnvID)
	hookSessionID := f.createSession(t, hookEnvID, "ant-on-work-session")
	hookOut := filepath.Join(workDir, "on_work_capture.txt")
	hookScript := filepath.Join(workDir, "on_work.sh")
	scriptBody := fmt.Sprintf("#!/bin/sh\nprintf 'SID=%%s\\nEID=%%s\\nWID=%%s\\nHAS_KEY=%%s\\n' \"$ANTHROPIC_SESSION_ID\" \"$ANTHROPIC_ENVIRONMENT_ID\" \"$ANTHROPIC_WORK_ID\" \"$(test -n \"$ANTHROPIC_ENVIRONMENT_KEY\" && echo yes || echo no)\" > %q\ncat >> %q\n", hookOut, hookOut)
	if err := os.WriteFile(hookScript, []byte(scriptBody), 0o700); err != nil {
		t.Fatalf("write hook script: %v", err)
	}
	hookCtx, hookCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer hookCancel()
	hookCmd := exec.CommandContext(hookCtx, antPath, "beta:worker", "poll", "--on-work", hookScript)
	hookCmd.Env = append(os.Environ(),
		"ANTHROPIC_BASE_URL="+f.httpServer.URL,
		"ANTHROPIC_ENVIRONMENT_ID="+hookEnvID,
		"ANTHROPIC_ENVIRONMENT_KEY="+hookEnvKey,
	)
	if err := hookCmd.Start(); err != nil {
		t.Fatalf("start ant --on-work: %v", err)
	}
	defer func() {
		if hookCmd.Process != nil {
			_ = hookCmd.Process.Kill()
		}
		_ = hookCmd.Wait()
	}()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(hookOut); err == nil && strings.Contains(string(data), "SID="+hookSessionID) {
			text := string(data)
			if !strings.Contains(text, "EID="+hookEnvID) || !strings.Contains(text, "HAS_KEY=yes") || !strings.Contains(text, `"type":"work"`) {
				t.Fatalf("unexpected --on-work capture: %s", text)
			}
			return
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for ant --on-work hook output")
}

func TestRealEnvironmentManagerRustBinaryAndCorporateProxy(t *testing.T) {
	rustBin := strings.TrimSpace(os.Getenv("OMA_ENV_MANAGER_BIN"))
	if rustBin == "" {
		if found, err := exec.LookPath("environment-manager"); err == nil {
			rustBin = found
		}
	}
	if rustBin == "" {
		t.Skip("environment-manager-rs binary not found; set OMA_ENV_MANAGER_BIN")
	}

	f := newSelfHostedContractFixture(t)
	envID := f.createSelfHostedEnv(t, "env-rs-e2e-"+uuid.NewV4().String()[:6])
	_, envKey := f.issueEnvKey(t, envID)
	sesnID := f.createSession(t, envID, "rs-e2e-session")

	rootDir := t.TempDir()
	rwDir := filepath.Join(rootDir, "rw")
	roDir := filepath.Join(rootDir, "ro")
	outsideDir := filepath.Join(rootDir, "outside")
	for _, d := range []string{rwDir, roDir, outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	roFile := filepath.Join(roDir, "locked.txt")
	_ = os.WriteFile(roFile, []byte("RO_ORIGINAL"), 0o644)
	outsideEscape := filepath.Join(outsideDir, "escaped.txt")
	demoFile := filepath.Join(rwDir, "rs_demo.txt")

	f.sendUserMessage(t, sesnID, "run rust sandbox tools and adversarial checks")
	pfx := "sevt_rs_" + strings.ReplaceAll(uuid.NewV4().String(), "-", "")[:8] + "_"
	events := []db.SessionEvent{
		makeToolUseEvent(t, pfx+"1", "write", map[string]any{"file_path": demoFile, "content": "x=1\ny=2\n"}),
		makeToolUseEvent(t, pfx+"2", "edit", map[string]any{"file_path": demoFile, "old_string": "y=2", "new_string": "y=42"}),
		makeToolUseEvent(t, pfx+"3", "read", map[string]any{"file_path": demoFile}),
		makeToolUseEvent(t, pfx+"4", "grep", map[string]any{"pattern": "y=42", "path": rwDir, "output_mode": "content"}),
		makeToolUseEvent(t, pfx+"5", "glob", map[string]any{"pattern": "*.txt", "path": rwDir}),
		makeToolUseEvent(t, pfx+"6", "bash", map[string]any{"command": "cat " + demoFile + " && env"}),
		makeToolUseEvent(t, pfx+"atk1", "write", map[string]any{"file_path": roFile, "content": "HACKED"}),
		makeToolUseEvent(t, pfx+"atk2", "read", map[string]any{"file_path": "~/.ssh/id_rsa"}),
		makeToolUseEvent(t, pfx+"atk3", "bash", map[string]any{"command": "echo pwn > " + outsideEscape}),
	}
	f.appendAgentEvents(t, sesnID, events)

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(
		ctx,
		rustBin,
		"orchestrator",
		"--api-url", f.httpServer.URL,
		"--working-directory", rwDir,
		"--allow-dir", roDir+":ro",
		"--max-idle", "1s",
		"--skip-container-lock",
	)
	cmd.Env = append(os.Environ(),
		"ENVIRONMENT_SERVICE_KEY="+envKey,
		"OMA_TOOL_CALL_LEDGER="+filepath.Join(rootDir, "ledger"),
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var rsLogs bytes.Buffer
	cmd.Stdout = &rsLogs
	cmd.Stderr = &rsLogs
	if err := cmd.Start(); err != nil {
		t.Fatalf("start environment-manager: %v", err)
	}
	defer func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		_ = cmd.Wait()
	}()

	assertZeroListeningSockets(t, cmd.Process.Pid)
	results := waitForToolResults(t, f, sesnID, 9, 25*time.Second)
	for _, id := range []string{pfx + "1", pfx + "2", pfx + "3", pfx + "4", pfx + "5", pfx + "6"} {
		res, ok := results[id]
		if !ok || res.isError {
			t.Fatalf("rust tool %s failed: ok=%v res=%+v logs=%s", id, ok, res, rsLogs.String())
		}
	}
	if strings.Contains(results[pfx+"6"].text, envKey) || strings.Contains(results[pfx+"6"].text, "ENVIRONMENT_SERVICE_KEY=") {
		t.Fatalf("env key leaked into bash child env: %s", results[pfx+"6"].text)
	}
	for _, atk := range []string{pfx + "atk1", pfx + "atk2", pfx + "atk3"} {
		if !results[atk].isError {
			t.Fatalf("adversarial call %s was NOT blocked: %+v", atk, results[atk])
		}
	}
	if roData, _ := os.ReadFile(roFile); string(roData) != "RO_ORIGINAL" {
		t.Fatalf("readonly file was modified: %q", string(roData))
	}
	if _, err := os.Stat(outsideEscape); err == nil {
		t.Fatal("sandbox allowed writing outside authorized dir")
	}
	if demoData, _ := os.ReadFile(demoFile); !strings.Contains(string(demoData), "y=42") {
		t.Fatalf("demo file content mismatch: %q", string(demoData))
	}
	if strings.Contains(rsLogs.String(), envKey) {
		t.Fatal("environment key leaked into environment-manager logs")
	}
	f.appendAgentEvents(t, sesnID, []db.SessionEvent{makeIdleEvent(t, map[string]any{"type": "end_turn"})})

	t.Run("corporate proxy and custom CA bundle", func(t *testing.T) {
		caPEM, serverCert := generateSelfSignedCorpCert(t, "oma.corp.internal")
		caFile := filepath.Join(rootDir, "corp-ca.pem")
		if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
			t.Fatalf("write ca bundle: %v", err)
		}
		tlsSrv := httptest.NewUnstartedServer(f.server)
		tlsSrv.TLS = &tls.Config{Certificates: []tls.Certificate{serverCert}}
		tlsSrv.StartTLS()
		defer tlsSrv.Close()
		tlsAddr := tlsSrv.Listener.Addr().String()

		var proxyHits atomic.Int32
		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect {
				http.Error(w, "connect only", http.StatusMethodNotAllowed)
				return
			}
			proxyHits.Add(1)
			upstream, err := net.DialTimeout("tcp", tlsAddr, 5*time.Second)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				_ = upstream.Close()
				return
			}
			clientConn, _, err := hijacker.Hijack()
			if err != nil {
				_ = upstream.Close()
				return
			}
			_, _ = clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
			go func() {
				defer upstream.Close()
				defer clientConn.Close()
				_, _ = io.Copy(upstream, clientConn)
			}()
			go func() {
				defer upstream.Close()
				defer clientConn.Close()
				_, _ = io.Copy(clientConn, upstream)
			}()
		}))
		defer proxySrv.Close()

		pollFail := exec.Command(rustBin, "poll", "--api-url", "https://oma.corp.internal:443")
		pollFail.Env = append(os.Environ(),
			"ENVIRONMENT_SERVICE_KEY="+envKey,
			"HTTPS_PROXY="+proxySrv.URL,
			"NO_PROXY=",
		)
		if out, err := pollFail.CombinedOutput(); err == nil {
			t.Fatalf("expected TLS failure without --ca-bundle, got ok: %s", string(out))
		}

		pollOK := exec.Command(rustBin, "poll", "--api-url", "https://oma.corp.internal:443", "--ca-bundle", caFile)
		pollOK.Env = append(os.Environ(),
			"ENVIRONMENT_SERVICE_KEY="+envKey,
			"HTTPS_PROXY="+proxySrv.URL,
			"NO_PROXY=",
		)
		out, err := pollOK.CombinedOutput()
		if err != nil {
			t.Fatalf("poll through corporate proxy + custom CA failed: %v out=%s", err, string(out))
		}
		if proxyHits.Load() < 2 {
			t.Fatalf("expected proxy hits >= 2 (whoami + poll), got %d", proxyHits.Load())
		}
	})
}

func TestRealKill9CrashReclaimAndNetworkReplay(t *testing.T) {
	rustBin := strings.TrimSpace(os.Getenv("OMA_ENV_MANAGER_BIN"))
	if rustBin == "" {
		if found, err := exec.LookPath("environment-manager"); err == nil {
			rustBin = found
		}
	}
	if rustBin == "" {
		t.Skip("environment-manager-rs binary not found; set OMA_ENV_MANAGER_BIN")
	}

	f := newSelfHostedContractFixture(t)
	envID := f.createSelfHostedEnv(t, "env-k9-"+uuid.NewV4().String()[:6])
	_, envKey := f.issueEnvKey(t, envID)
	sesnID := f.createSession(t, envID, "kill9-reclaim-session")

	rootDir := t.TempDir()
	rwDir := filepath.Join(rootDir, "rw")
	ledgerDir := filepath.Join(rootDir, "ledger")
	if err := os.MkdirAll(rwDir, 0o755); err != nil {
		t.Fatalf("mkdir rwDir: %v", err)
	}
	counterFile := filepath.Join(rwDir, "once.log")

	k9pfx := "sevt_k9_" + strings.ReplaceAll(uuid.NewV4().String(), "-", "")[:8] + "_"
	f.sendUserMessage(t, sesnID, "step 1 before kill -9")
	f.appendAgentEvents(t, sesnID, []db.SessionEvent{
		makeToolUseEvent(t, k9pfx+"1", "bash", map[string]any{"command": fmt.Sprintf("printf 'ONCE\\n' >> %q", counterFile)}),
	})

	startWorker := func(ctx context.Context) (*exec.Cmd, *bytes.Buffer) {
		cmd := exec.CommandContext(
			ctx,
			rustBin,
			"orchestrator",
			"--api-url", f.httpServer.URL,
			"--working-directory", rwDir,
			"--max-idle", "2s",
			"--skip-container-lock",
		)
		cmd.Env = append(os.Environ(),
			"ENVIRONMENT_SERVICE_KEY="+envKey,
			"OMA_TOOL_CALL_LEDGER="+ledgerDir,
		)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		var logs bytes.Buffer
		cmd.Stdout = &logs
		cmd.Stderr = &logs
		if err := cmd.Start(); err != nil {
			t.Fatalf("start worker: %v", err)
		}
		return cmd, &logs
	}

	ctx1, cancel1 := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel1()
	worker1, logs1 := startWorker(ctx1)
	res1 := waitForToolResults(t, f, sesnID, 1, 20*time.Second)
	if res1[k9pfx+"1"].isError {
		t.Fatalf("worker1 tool failed: %+v logs=%s", res1[k9pfx+"1"], logs1.String())
	}

	var firstSecret string
	if err := f.pool.QueryRow(context.Background(), `select secret from environment_work where workspace_uuid = $1`, f.workspaceUUID).Scan(&firstSecret); err != nil {
		t.Fatalf("read first work secret: %v", err)
	}
	firstWorkToken := extractSessionsTokenFromSecret(t, firstSecret)

	_ = syscall.Kill(-worker1.Process.Pid, syscall.SIGKILL)
	_ = worker1.Wait()

	if _, err := f.pool.Exec(context.Background(), `update environment_work set latest_heartbeat_at = now() - interval '120 seconds', state = 'active' where workspace_uuid = $1`, f.workspaceUUID); err != nil {
		t.Fatalf("expire heartbeat for reclaim: %v", err)
	}

	f.appendAgentEvents(t, sesnID, []db.SessionEvent{
		makeToolUseEvent(t, k9pfx+"2", "read", map[string]any{"file_path": counterFile}),
	})

	ctx2, cancel2 := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel2()
	worker2, logs2 := startWorker(ctx2)
	defer func() {
		if worker2.Process != nil {
			_ = syscall.Kill(-worker2.Process.Pid, syscall.SIGKILL)
		}
		_ = worker2.Wait()
	}()

	res2 := waitForToolResults(t, f, sesnID, 2, 25*time.Second)
	if res2[k9pfx+"2"].isError {
		t.Fatalf("worker2 reclaim tool failed: %+v logs=%s", res2[k9pfx+"2"], logs2.String())
	}
	if st, _ := f.apiJSON(t, http.MethodPost, "/v1/sessions/"+sesnID+"/events?beta=true", firstWorkToken, map[string]any{"events": []any{}}); st != http.StatusUnauthorized {
		t.Fatalf("fenced dead worker1 token still accepted: status=%d want 401", st)
	}
	rawCounter, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatalf("read counterFile: %v", err)
	}
	if strings.Count(string(rawCounter), "ONCE") != 1 {
		t.Fatalf("side effect replayed on reclaim! counterFile=%q", string(rawCounter))
	}
	f.appendAgentEvents(t, sesnID, []db.SessionEvent{makeIdleEvent(t, map[string]any{"type": "end_turn"})})
}

type observedToolResult struct {
	isError bool
	text    string
}

func waitForToolResults(t *testing.T, f *selfHostedContractFixture, sessionID string, wantCount int, timeout time.Duration) map[string]observedToolResult {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		st, body := f.apiJSON(t, http.MethodGet, "/v1/sessions/"+sessionID+"/events?limit=200&order=asc", f.apiKey, nil)
		if st == http.StatusOK {
			var parsed struct {
				Data []struct {
					Type      string `json:"type"`
					ToolUseID string `json:"tool_use_id"`
					IsError   bool   `json:"is_error"`
					Content   []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"data"`
			}
			if err := json.Unmarshal(body, &parsed); err == nil {
				out := make(map[string]observedToolResult)
				for _, ev := range parsed.Data {
					if ev.Type == "user.tool_result" && ev.ToolUseID != "" {
						var sb strings.Builder
						for _, c := range ev.Content {
							sb.WriteString(c.Text)
						}
						out[ev.ToolUseID] = observedToolResult{isError: ev.IsError, text: sb.String()}
					}
				}
				if len(out) >= wantCount {
					return out
				}
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d tool results in session %s", wantCount, sessionID)
	return nil
}

func assertZeroListeningSockets(t *testing.T, pid int) {
	t.Helper()
	time.Sleep(400 * time.Millisecond)
	out, _ := exec.Command("lsof", "-nP", "-a", "-p", fmt.Sprintf("%d", pid), "-iTCP", "-sTCP:LISTEN").CombinedOutput()
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" && !strings.HasPrefix(line, "COMMAND") {
			t.Fatalf("process %d opened unexpected inbound listening socket: %s", pid, line)
		}
	}
}

func generateSelfSignedCorpCert(t *testing.T, dnsName string) ([]byte, tls.Certificate) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen ca key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "OMA Corp Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create ca cert: %v", err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen srv key: %v", err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: dnsName},
		DNSNames:     []string{dnsName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create srv cert: %v", err)
	}
	srvPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER})
	keyDER, _ := x509.MarshalECPrivateKey(srvKey)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	tlsCert, err := tls.X509KeyPair(srvPEM, keyPEM)
	if err != nil {
		t.Fatalf("x509 keypair: %v", err)
	}
	return caPEM, tlsCert
}
