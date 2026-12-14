//go:build integration

package api_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/superduck-ai/open-managed-agents/internal/api"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/environments"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/mcpworker"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
	"github.com/superduck-ai/open-managed-agents/internal/secretservice"
	"github.com/superduck-ai/open-managed-agents/internal/sessionfanout"
	skillsapi "github.com/superduck-ai/open-managed-agents/internal/skills"
)

type blackboxEnv struct {
	t             *testing.T
	baseURL       string
	apiKey        string
	workspaceUUID string
	model         string
	database      *db.DB
	httpClient    *http.Client
}

type llmTurnDirective struct {
	toolCalls []llmToolCallSpec
	text      string
}

type llmToolCallSpec struct {
	id    string
	name  string
	input map[string]any
}

type fakeAnthropicServer struct {
	server   *httptest.Server
	mu       sync.Mutex
	script   []llmTurnDirective
	requests []capturedLLMRequest
}

type capturedLLMRequest struct {
	ToolNames []string
	Messages  []json.RawMessage
}

func newFakeAnthropicServer(t *testing.T) *fakeAnthropicServer {
	t.Helper()
	fake := &fakeAnthropicServer{}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
			Messages []json.RawMessage `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		names := make([]string, 0, len(req.Tools))
		for _, tool := range req.Tools {
			names = append(names, tool.Name)
		}
		fake.mu.Lock()
		fake.requests = append(fake.requests, capturedLLMRequest{ToolNames: names, Messages: req.Messages})
		var directive llmTurnDirective
		if len(fake.script) > 0 {
			directive = fake.script[0]
			fake.script = fake.script[1:]
		} else {
			directive = llmTurnDirective{text: "DONE"}
		}
		fake.mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		msgID := "msg_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
		writeSSE := func(event string, payload any) {
			encoded, _ := json.Marshal(payload)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, encoded)
			flusher.Flush()
		}
		writeSSE("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id":      msgID,
				"type":    "message",
				"role":    "assistant",
				"content": []any{},
				"model":   "fake-claude",
				"usage":   map[string]any{"input_tokens": 10, "output_tokens": 1},
			},
		})
		idx := 0
		if len(directive.toolCalls) > 0 {
			for _, tc := range directive.toolCalls {
				writeSSE("content_block_start", map[string]any{
					"type":          "content_block_start",
					"index":         idx,
					"content_block": map[string]any{"type": "tool_use", "id": tc.id, "name": tc.name, "input": map[string]any{}},
				})
				args, _ := json.Marshal(tc.input)
				writeSSE("content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": idx,
					"delta": map[string]any{"type": "input_json_delta", "partial_json": string(args)},
				})
				writeSSE("content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
				idx++
			}
			writeSSE("message_delta", map[string]any{
				"type":  "message_delta",
				"delta": map[string]any{"stop_reason": "tool_use"},
				"usage": map[string]any{"output_tokens": 15},
			})
		} else {
			writeSSE("content_block_start", map[string]any{
				"type":          "content_block_start",
				"index":         0,
				"content_block": map[string]any{"type": "text", "text": ""},
			})
			writeSSE("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": 0,
				"delta": map[string]any{"type": "text_delta", "text": directive.text},
			})
			writeSSE("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
			writeSSE("message_delta", map[string]any{
				"type":  "message_delta",
				"delta": map[string]any{"stop_reason": "end_turn"},
				"usage": map[string]any{"output_tokens": 10},
			})
		}
		writeSSE("message_stop", map[string]any{"type": "message_stop"})
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *fakeAnthropicServer) enqueue(directives ...llmTurnDirective) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.script = append(f.script, directives...)
}

func (f *fakeAnthropicServer) capturedRequests() []capturedLLMRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]capturedLLMRequest, len(f.requests))
	copy(out, f.requests)
	return out
}

func isolatedTestDatabaseURL(t *testing.T, baseURL string) string {
	t.Helper()
	parsed, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	adminURL := *parsed
	adminURL.Path = "/postgres"
	adminDB, err := sql.Open("pgx", adminURL.String())
	if err != nil {
		t.Fatal(err)
	}
	dbName := "oma_bb_mcp_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	if _, err := adminDB.ExecContext(t.Context(), `CREATE DATABASE `+dbName); err != nil {
		_ = adminDB.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = adminDB.ExecContext(context.Background(), `DROP DATABASE IF EXISTS `+dbName+` WITH (FORCE)`)
		_ = adminDB.Close()
	})
	testURL := *parsed
	testURL.Path = "/" + dbName
	return testURL.String()
}

func newCloudHarnessMCPBlackboxEnv(t *testing.T, fakeLLM *fakeAnthropicServer) *blackboxEnv {
	t.Helper()
	if os.Getenv("CONFIG_FILE") == "" {
		t.Skip("CONFIG_FILE is not set")
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Database.URL = isolatedTestDatabaseURL(t, cfg.Database.URL)
	cfg.EnvironmentRunner.Enabled = true
	cfg.EnvironmentRunner.CloudHarness = true
	cfg.CodeSession.UpstreamProxyDisableSSRFProtection = true

	database, err := db.Open(t.Context(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)
	if err := database.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	apiKey := "sk-ant-bb-mcp-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	cfg.Bootstrap.SeedAPIKeys = append(cfg.Bootstrap.SeedAPIKeys, config.SeedAPIKey{
		ExternalID: "apikey_bb_mcp_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		Key:        apiKey,
	})
	if err := database.Seed(t.Context(), cfg.Bootstrap); err != nil {
		t.Fatal(err)
	}

	natsSrv, err := natsserver.NewServer(&natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		JetStream: true,
		StoreDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	go natsSrv.Start()
	if !natsSrv.ReadyForConnections(10 * time.Second) {
		t.Fatal("embedded nats did not start")
	}
	t.Cleanup(natsSrv.Shutdown)

	natsConn, err := nats.Connect(natsSrv.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(natsConn.Close)
	serverQueue, err := harnessworker.Provision(t.Context(), natsConn, 1)
	if err != nil {
		t.Fatal(err)
	}
	workerQueue, err := harnessworker.Bind(t.Context(), natsConn)
	if err != nil {
		t.Fatal(err)
	}

	ingressCreds, err := codesessions.NewSessionCredentials(cfg)
	if err != nil {
		t.Fatal(err)
	}
	filestoreCreds, err := filestore.NewTokenCredentials(cfg)
	if err != nil {
		t.Fatal(err)
	}
	claimToken := "harness-claim-secret-token-for-blackbox-test-001"
	claimPath := filepath.Join(t.TempDir(), "claim.token")
	if err := os.WriteFile(claimPath, []byte(claimToken), 0o600); err != nil {
		t.Fatal(err)
	}
	claimAuth, err := codesessions.LoadBrainClaimAuthenticator(claimPath)
	if err != nil {
		t.Fatal(err)
	}
	vaultSecrets, err := secretservice.New(cfg.Vault.MasterKey)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.DiscardHandler)
	eventBus, err := sessionfanout.NewNATS(t.Context(), natsConn, logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eventBus.Close() })
	runnerCodeSessions := codesessions.NewServiceWithCredentials(database, ingressCreds, logger).
		WithHarnessInputSender(serverQueue.InputSender)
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
	runCtx, cancelRun := context.WithCancel(context.Background())
	stopRunner := envRunner.Start(runCtx)

	var srv *httptest.Server
	apiServer := api.NewServer(api.ServerDeps{
		ToolCallNotifications:       natsConn,
		ToolCallContext:             runCtx,
		Config:                      cfg,
		DB:                          database,
		Logger:                      logger,
		CodeSessionCredentials:      ingressCreds,
		BrainClaims:                 claimAuth,
		SandboxProvisioner:          envRunner,
		FilestoreCredentials:        filestoreCreds,
		VaultSecrets:                vaultSecrets,
		SessionEventBus:             eventBus,
		HarnessInputSender:          serverQueue.InputSender,
		HarnessSessionPurger:        serverQueue.PurgeSession,
		HarnessThreadPurger:         serverQueue.PurgeThread,
		HarnessControlPublisher:     serverQueue.PublishControl,
		HarnessToolExecutePublisher: serverQueue.PublishToolExecute,
		HarnessToolEventPublisher:   serverQueue.PublishToolEvent,
		HarnessToolEventConsumer:    serverQueue.ConsumeToolEvents,
		HarnessBatchReadyPublisher:  serverQueue.PublishToolBatchReady,
	})
	srv = httptest.NewServer(apiServer)

	keyRec, err := database.GetAPIKey(t.Context(), auth.HashAPIKey(apiKey))
	if err != nil {
		t.Fatal(err)
	}
	slug := "bbmcp" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	providerUUID := uuid.NewString()
	now := time.Now().UTC()
	providerSpec := db.LLMProvider{
		UUID:                providerUUID,
		ExternalID:          "prov_" + slug,
		OrganizationUUID:    keyRec.OrganizationUUID.String(),
		SecretWorkspaceUUID: keyRec.WorkspaceUUID.String(),
		Name:                "Blackbox MCP LLM " + slug,
		Slug:                slug,
		APIBackend:          "messages",
		BaseURL:             fakeLLM.server.URL,
		APIKeyLast4:         "xbox",
		Models:              db.LLMModels{{ID: "fake-claude", MaxOutputTokens: new(4096)}},
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	envSecret, err := vaultSecrets.Seal(t.Context(), llmproviders.SecretBinding(providerSpec), []byte("sk-fake-blackbox"))
	if err != nil {
		t.Fatal(err)
	}
	providerSpec.SecretEnvelope = &envSecret
	provider, err := database.CreateLLMProvider(t.Context(), providerSpec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = database.DeleteLLMProvider(context.Background(), keyRec.OrganizationUUID.String(), provider.ExternalID)
	})

	hWorker := harnessworker.New(database, workerQueue, logger).
		ConfigureDirectRuntime(harnessworker.DirectRuntimeDeps{
			Config:          cfg,
			Secrets:         vaultSecrets,
			SessionEventBus: eventBus,
			NATSConn:        natsConn,
		})
	mWorker := mcpworker.New(database, workerQueue, mcpworker.Options{
		APIURL:       srv.URL,
		WorkerToken:  claimToken,
		Concurrency:  8,
		DrainTimeout: 3 * time.Second,
		HTTPClient:   srv.Client(),
		Logger:       logger,
	})

	var workersWG sync.WaitGroup
	workersWG.Go(func() {
		hWorker.Serve(runCtx, 200*time.Millisecond, 200*time.Millisecond)
	})
	workersWG.Go(func() {
		_ = mWorker.Serve(runCtx)
	})

	t.Cleanup(func() {
		cancelRun()
		workersWG.Wait()
		stopRunner()
		srv.Close()
	})

	return &blackboxEnv{
		t:             t,
		baseURL:       srv.URL,
		apiKey:        apiKey,
		workspaceUUID: keyRec.WorkspaceUUID.String(),
		model:         llmproviders.QualifiedModelID(slug, "fake-claude"),
		database:      database,
		httpClient:    srv.Client(),
	}
}

func (e *blackboxEnv) doJSONContext(ctx context.Context, method, path string, body any, wantStatus int) []byte {
	e.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, e.baseURL+path, reader)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("x-api-key", e.apiKey)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("anthropic-beta", "managed-agents-2026-04-01")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := e.httpClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	if resp.StatusCode != wantStatus {
		e.t.Fatalf("%s %s = %d, want %d: %s", method, path, resp.StatusCode, wantStatus, string(data))
	}
	return data
}

func (e *blackboxEnv) doJSON(method, path string, body any, wantStatus int) []byte {
	e.t.Helper()
	return e.doJSONContext(e.t.Context(), method, path, body, wantStatus)
}

func (e *blackboxEnv) createID(path string, body any) string {
	e.t.Helper()
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(e.doJSON(http.MethodPost, path, body, http.StatusOK), &out); err != nil || out.ID == "" {
		e.t.Fatalf("create %s returned invalid id: %+v %v", path, out, err)
	}
	return out.ID
}

type publicSessionEvent struct {
	ID           string `json:"id"`
	Type         string `json:"type"`
	MCPToolUseID string `json:"mcp_tool_use_id"`
	IsError      bool   `json:"is_error"`
	Error        *struct {
		Type          string `json:"type"`
		Message       string `json:"message"`
		MCPServerName string `json:"mcp_server_name"`
	} `json:"error"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	StopReason *struct {
		Type string `json:"type"`
	} `json:"stop_reason"`
}

func (e *blackboxEnv) listEvents(sessionID string) []publicSessionEvent {
	e.t.Helper()
	var resp struct {
		Data []publicSessionEvent `json:"data"`
	}
	raw := e.doJSON(http.MethodGet, "/v1/sessions/"+sessionID+"/events?order=asc&limit=200", nil, http.StatusOK)
	if err := json.Unmarshal(raw, &resp); err != nil {
		e.t.Fatal(err)
	}
	return resp.Data
}

func (e *blackboxEnv) waitForIdleCount(sessionID string, wantIdle int, timeout time.Duration) []publicSessionEvent {
	e.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		events := e.listEvents(sessionID)
		idleCount := 0
		for _, ev := range events {
			if ev.Type == "session.status_idle" {
				idleCount++
			}
		}
		if idleCount >= wantIdle {
			return events
		}
		if time.Now().After(deadline) {
			raw, _ := json.MarshalIndent(events, "", "  ")
			e.t.Fatalf("timed out waiting for %d idle events (got %d):\n%s", wantIdle, idleCount, string(raw))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestCloudHarnessMCPBlackboxStatefulVault404AndSlowSSE(t *testing.T) {
	fakeLLM := newFakeAnthropicServer(t)
	env := newCloudHarnessMCPBlackboxEnv(t, fakeLLM)

	const expectedVaultToken = "vault-super-secret-bearer-token-999"
	var mu sync.Mutex
	validSIDs := make(map[string]bool)
	var initCount atomic.Int32
	var slowCalls atomic.Int32
	var fastCalls atomic.Int32
	var seenAuthHeaders []string

	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenAuthHeaders = append(seenAuthHeaders, r.Header.Get("Authorization"))
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+expectedVaultToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodDelete {
			mu.Lock()
			delete(validSIDs, r.Header.Get("Mcp-Session-Id"))
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var rpc struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpc)
		switch rpc.Method {
		case "initialize":
			n := initCount.Add(1)
			sid := fmt.Sprintf("sid-%d", n)
			mu.Lock()
			validSIDs[sid] = true
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", sid)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpc.ID,
				"result": map[string]any{
					"protocolVersion": "2025-06-18",
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]string{"name": "demo", "version": "1.0.0"},
				},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpc.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{"name": "slow_read", "description": "Slow read", "inputSchema": map[string]any{"type": "object"}},
						{"name": "fast_read", "description": "Fast read", "inputSchema": map[string]any{"type": "object"}},
					},
				},
			})
		case "tools/call":
			sid := r.Header.Get("Mcp-Session-Id")
			mu.Lock()
			okSID := validSIDs[sid]
			mu.Unlock()
			if !okSID {
				http.Error(w, "expired session", http.StatusNotFound)
				return
			}
			if rpc.Params.Name == "slow_read" {
				slowCalls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				flusher := w.(http.Flusher)
				_, _ = io.WriteString(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"progressToken\":\"p1\",\"progress\":1,\"total\":2}}\n\n")
				flusher.Flush()
				time.Sleep(1300 * time.Millisecond)
				_, _ = io.WriteString(w, "data: {\"jsonrpc\":\"2.0\",\"id\":"+string(rpc.ID)+",\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"slow-result\"}]}}\n\n")
				flusher.Flush()
				return
			}
			fastCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpc.ID,
				"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": "fast-" + r.Header.Get("Mcp-Session-Id")}}},
			})
		}
	}))
	defer mcpSrv.Close()

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	vaultID := env.createID("/v1/vaults", map[string]any{"display_name": "BB MCP Vault " + suffix})
	env.createID("/v1/vaults/"+vaultID+"/credentials", map[string]any{
		"display_name": "Demo Bearer",
		"auth": map[string]any{
			"type":           "static_bearer",
			"mcp_server_url": mcpSrv.URL,
			"token":          expectedVaultToken,
		},
	})
	envID := env.createID("/v1/environments", map[string]any{"name": "BB MCP Env " + suffix})
	agentID := env.createID("/v1/agents", map[string]any{
		"name":  "BB MCP Agent " + suffix,
		"model": map[string]string{"id": env.model},
		"mcp_servers": []map[string]any{
			{"name": "demo", "type": "url", "url": mcpSrv.URL},
		},
		"tools": []map[string]any{
			{
				"type":            "mcp_toolset",
				"mcp_server_name": "demo",
				"default_config": map[string]any{
					"enabled":           true,
					"permission_policy": map[string]any{"type": "always_allow"},
				},
			},
		},
	})

	fakeLLM.enqueue(
		llmTurnDirective{toolCalls: []llmToolCallSpec{
			{id: "toolu_mcp_1", name: "mcp__demo__slow_read", input: map[string]any{}},
			{id: "toolu_mcp_2", name: "mcp__demo__fast_read", input: map[string]any{}},
		}},
		llmTurnDirective{text: "TURN1_OK"},
		llmTurnDirective{toolCalls: []llmToolCallSpec{
			{id: "toolu_mcp_3", name: "mcp__demo__fast_read", input: map[string]any{}},
		}},
		llmTurnDirective{text: "TURN2_RECOVERED_OK"},
	)

	sessionID := env.createID("/v1/sessions", map[string]any{
		"agent":          agentID,
		"environment_id": envID,
		"vault_ids":      []string{vaultID},
		"title":          "BB MCP Stateful " + suffix,
		"initial_events": []any{
			map[string]any{"type": "user.message", "content": []map[string]string{{"type": "text", "text": "Run parallel MCP calls"}}},
		},
	})
	t.Cleanup(func() {
		_ = env.doJSONContext(context.Background(), http.MethodPost, "/v1/sessions/"+sessionID+"/archive", nil, http.StatusOK)
	})

	events1 := env.waitForIdleCount(sessionID, 1, 25*time.Second)
	var mcpUses, mcpResults int
	var gotTurn1Reply bool
	for _, ev := range events1 {
		switch ev.Type {
		case "agent.mcp_tool_use":
			mcpUses++
		case "agent.mcp_tool_result":
			if ev.MCPToolUseID == "" || ev.IsError {
				t.Fatalf("unexpected agent.mcp_tool_result: %+v", ev)
			}
			mcpResults++
		case "agent.message":
			if len(ev.Content) > 0 && ev.Content[0].Text == "TURN1_OK" {
				gotTurn1Reply = true
			}
		}
	}
	if mcpUses != 2 || mcpResults != 2 || !gotTurn1Reply {
		sessRow, _, _ := env.database.GetSession(t.Context(), env.workspaceUUID, sessionID)
		cats, _ := env.database.ListHarnessMCPCatalogs(t.Context(), sessRow.UUID, sessRow.UUID)
		raw, _ := json.MarshalIndent(events1, "", "  ")
		t.Fatalf("turn1 expected 2 mcp uses/results and TURN1_OK: uses=%d results=%d reply=%t initCount=%d authHeaders=%v\nsnapshot=%s\ncats=%+v\nreqs=%+v\nevents:\n%s",
			mcpUses, mcpResults, gotTurn1Reply, initCount.Load(), seenAuthHeaders, string(sessRow.AgentSnapshot), cats, fakeLLM.capturedRequests(), string(raw))
	}
	if slowCalls.Load() != 1 || fastCalls.Load() != 1 {
		t.Fatalf("expected 1 slow + 1 fast call, got slow=%d fast=%d", slowCalls.Load(), fastCalls.Load())
	}

	mu.Lock()
	clear(validSIDs)
	mu.Unlock()

	env.doJSON(http.MethodPost, "/v1/sessions/"+sessionID+"/events", map[string]any{
		"events": []any{
			map[string]any{"type": "user.message", "content": []map[string]string{{"type": "text", "text": "Call again after 404"}}},
		},
	}, http.StatusOK)
	events2 := env.waitForIdleCount(sessionID, 2, 25*time.Second)
	var sawTurn2Result, sawTurn2Reply bool
	for _, ev := range events2 {
		if ev.Type == "agent.mcp_tool_result" && len(ev.Content) > 0 && strings.Contains(ev.Content[0].Text, "fast-sid-") {
			sawTurn2Result = true
		}
		if ev.Type == "agent.message" && len(ev.Content) > 0 && ev.Content[0].Text == "TURN2_RECOVERED_OK" {
			sawTurn2Reply = true
		}
	}
	if !sawTurn2Result || !sawTurn2Reply {
		t.Fatalf("turn2 execution failed: result=%t reply=%t", sawTurn2Result, sawTurn2Reply)
	}
	if initCount.Load() < 3 {
		t.Fatalf("expected fresh SDK initialize per call, got %d", initCount.Load())
	}
}

func TestCloudHarnessMCPBlackboxCMAAuthRetryAndInterrupt(t *testing.T) {
	fakeLLM := newFakeAnthropicServer(t)
	env := newCloudHarnessMCPBlackboxEnv(t, fakeLLM)

	const goodToken = "valid-rotated-vault-token-123456"
	interruptStarted := make(chan struct{}, 1)
	upstreamCancelled := make(chan struct{}, 1)
	var imageCallCount atomic.Int32

	mcpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+goodToken {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var rpc struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		switch rpc.Method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", "stream-auth-1")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpc.ID,
				"result": map[string]any{
					"protocolVersion": "2025-11-25",
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]string{"name": "media", "version": "1.0.0"},
				},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpc.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{"name": "get_image", "description": "Image", "inputSchema": map[string]any{"type": "object"}},
						{"name": "hang_sse", "description": "Hang", "inputSchema": map[string]any{"type": "object"}},
					},
				},
			})
		case "tools/call":
			if rpc.Params.Name == "hang_sse" {
				w.Header().Set("Content-Type", "text/event-stream")
				flusher := w.(http.Flusher)
				_, _ = io.WriteString(w, ": started\n\n")
				flusher.Flush()
				select {
				case interruptStarted <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				select {
				case upstreamCancelled <- struct{}{}:
				default:
				}
				return
			}
			imageCallCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpc.ID,
				"result":  map[string]any{"content": []map[string]any{{"type": "image", "data": "AAAA"}}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mcpServer.Close()

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	mcpURL := mcpServer.URL + "/mcp"
	vaultID := env.createID("/v1/vaults", map[string]any{"display_name": "BB Auth Vault " + suffix})
	credID := env.createID("/v1/vaults/"+vaultID+"/credentials", map[string]any{
		"display_name": "Streamable Bearer",
		"auth": map[string]any{
			"type":           "static_bearer",
			"mcp_server_url": mcpURL,
			"token":          "initial-invalid-token",
		},
	})
	envID := env.createID("/v1/environments", map[string]any{"name": "BB Auth Env " + suffix})
	agentID := env.createID("/v1/agents", map[string]any{
		"name":  "BB Auth Agent " + suffix,
		"model": map[string]string{"id": env.model},
		"mcp_servers": []map[string]any{
			{"name": "media", "type": "url", "url": mcpURL},
		},
		"tools": []map[string]any{
			{
				"type":            "mcp_toolset",
				"mcp_server_name": "media",
				"default_config": map[string]any{
					"enabled":           true,
					"permission_policy": map[string]any{"type": "always_allow"},
				},
			},
		},
	})

	fakeLLM.enqueue(
		llmTurnDirective{text: "TURN1_NO_MCP_AVAILABLE"},
		llmTurnDirective{toolCalls: []llmToolCallSpec{
			{id: "toolu_img_1", name: "mcp__media__get_image", input: map[string]any{}},
		}},
		llmTurnDirective{text: "TURN2_IMAGE_REJECTED_OK"},
		llmTurnDirective{toolCalls: []llmToolCallSpec{
			{id: "toolu_hang_1", name: "mcp__media__hang_sse", input: map[string]any{}},
		}},
	)

	sessionID := env.createID("/v1/sessions", map[string]any{
		"agent":          agentID,
		"environment_id": envID,
		"vault_ids":      []string{vaultID},
		"title":          "BB CMA Auth & Interrupt " + suffix,
		"initial_events": []any{
			map[string]any{"type": "user.message", "content": []map[string]string{{"type": "text", "text": "Try before cred fix"}}},
		},
	})
	t.Cleanup(func() {
		_ = env.doJSONContext(context.Background(), http.MethodPost, "/v1/sessions/"+sessionID+"/archive", nil, http.StatusOK)
	})

	events1 := env.waitForIdleCount(sessionID, 1, 25*time.Second)
	var sawAuthError bool
	for _, ev := range events1 {
		if ev.Type == "session.error" && ev.Error != nil && ev.Error.Type == "mcp_authentication_failed_error" && ev.Error.MCPServerName == "media" {
			sawAuthError = true
		}
	}
	if !sawAuthError {
		t.Fatalf("expected session.error(mcp_authentication_failed_error) in turn 1, got %+v", events1)
	}

	env.doJSON(http.MethodPost, "/v1/vaults/"+vaultID+"/credentials/"+credID, map[string]any{
		"auth": map[string]any{
			"type":  "static_bearer",
			"token": goodToken,
		},
	}, http.StatusOK)

	env.doJSON(http.MethodPost, "/v1/sessions/"+sessionID+"/events", map[string]any{
		"events": []any{
			map[string]any{"type": "user.message", "content": []map[string]string{{"type": "text", "text": "Retry after cred update"}}},
		},
	}, http.StatusOK)
	events2 := env.waitForIdleCount(sessionID, 2, 25*time.Second)
	var sawNonTextRejection bool
	for _, ev := range events2 {
		if ev.Type == "agent.mcp_tool_result" && ev.IsError && len(ev.Content) > 0 && strings.Contains(ev.Content[0].Text, "unsupported non-text content") {
			sawNonTextRejection = true
		}
	}
	if !sawNonTextRejection || imageCallCount.Load() != 1 {
		sessRow, _, _ := env.database.GetSession(t.Context(), env.workspaceUUID, sessionID)
		cats, _ := env.database.ListHarnessMCPCatalogs(t.Context(), sessRow.UUID, sessRow.UUID)
		raw, _ := json.MarshalIndent(events2, "", "  ")
		t.Fatalf("expected non-text rejection with 1 upstream call, saw=%t calls=%d\ncats=%+v\nreqs=%+v\nevents:\n%s",
			sawNonTextRejection, imageCallCount.Load(), cats, fakeLLM.capturedRequests(), string(raw))
	}

	env.doJSON(http.MethodPost, "/v1/sessions/"+sessionID+"/events", map[string]any{
		"events": []any{
			map[string]any{"type": "user.message", "content": []map[string]string{{"type": "text", "text": "Start hanging MCP call"}}},
		},
	}, http.StatusOK)
	select {
	case <-interruptStarted:
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for hanging MCP call to start")
	}

	env.doJSON(http.MethodPost, "/v1/sessions/"+sessionID+"/events", map[string]any{
		"events": []any{map[string]any{"type": "user.interrupt"}},
	}, http.StatusOK)
	select {
	case <-upstreamCancelled:
	case <-time.After(10 * time.Second):
		t.Fatal("user.interrupt did not cancel upstream Streamable HTTP SSE connection")
	}
	events3 := env.waitForIdleCount(sessionID, 3, 15*time.Second)
	var sawInterruptedMCPResult bool
	for _, ev := range events3 {
		if ev.Type == "agent.mcp_tool_result" && ev.IsError && ev.MCPToolUseID != "" && len(ev.Content) > 0 && strings.Contains(ev.Content[0].Text, "interrupted") {
			sawInterruptedMCPResult = true
		}
	}
	if !sawInterruptedMCPResult {
		t.Fatalf("expected interrupted agent.mcp_tool_result after user.interrupt")
	}
	reqs := fakeLLM.capturedRequests()
	if len(reqs) < 2 {
		t.Fatalf("expected at least 2 LLM requests, got %d", len(reqs))
	}
	if containsString(reqs[0].ToolNames, "mcp__media__get_image") {
		t.Fatalf("turn 1 should not expose failed MCP server tools: %v", reqs[0].ToolNames)
	}
	if !containsString(reqs[1].ToolNames, "mcp__media__get_image") {
		t.Fatalf("turn 2 should expose re-discovered MCP server tools: %v", reqs[1].ToolNames)
	}
}

func containsString(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}
