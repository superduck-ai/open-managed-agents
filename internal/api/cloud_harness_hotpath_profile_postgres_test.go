//go:build integration

package api_test

import (
	"bufio"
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
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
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
	"github.com/superduck-ai/open-managed-agents/internal/redisclient"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
	"github.com/superduck-ai/open-managed-agents/internal/secretservice"
	"github.com/superduck-ai/open-managed-agents/internal/sessionfanout"
	skillsapi "github.com/superduck-ai/open-managed-agents/internal/skills"
)

type tracedSQL struct {
	Time      time.Time
	Phase     string
	Statement string
	Duration  time.Duration
	Err       string
}

type sqlTraceRecorder struct {
	mu      sync.Mutex
	phase   string
	enabled bool
	entries []tracedSQL
}

func (r *sqlTraceRecorder) SetPhase(phase string) {
	r.mu.Lock()
	r.phase = phase
	r.enabled = phase != ""
	r.mu.Unlock()
}

func (r *sqlTraceRecorder) Snapshot(phase string) []tracedSQL {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []tracedSQL
	for _, e := range r.entries {
		if e.Phase == phase {
			out = append(out, e)
		}
	}
	return out
}

func (r *sqlTraceRecorder) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelDebug
}

func (r *sqlTraceRecorder) Handle(_ context.Context, rec slog.Record) error {
	if !strings.HasPrefix(rec.Message, "yourbatis statement") {
		return nil
	}
	r.mu.Lock()
	if !r.enabled {
		r.mu.Unlock()
		return nil
	}
	phase := r.phase
	r.mu.Unlock()

	entry := tracedSQL{
		Time:  rec.Time,
		Phase: phase,
	}
	rec.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "statement":
			entry.Statement = a.Value.String()
		case "duration":
			entry.Duration = a.Value.Duration()
		case "error", "err":
			entry.Err = a.Value.String()
		}
		return true
	})
	r.mu.Lock()
	r.entries = append(r.entries, entry)
	r.mu.Unlock()
	return nil
}

func (r *sqlTraceRecorder) WithAttrs(_ []slog.Attr) slog.Handler { return r }
func (r *sqlTraceRecorder) WithGroup(_ string) slog.Handler      { return r }

func dumpPGLogsForDB(dbName string, since time.Time) []string {
	cmd := exec.Command("docker", "logs", "--since", since.UTC().Format(time.RFC3339Nano), "oma-18c9-postgres-1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return []string{"[docker logs error: " + err.Error() + "]"}
	}
	var lines []string
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 1024*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if strings.Contains(line, "statement:") || strings.Contains(line, "duration:") || strings.Contains(line, "execute ") {
			lines = append(lines, line)
		}
	}
	return lines
}

func printPhaseReport(t *testing.T, title string, wall time.Duration, entries []tracedSQL) {
	t.Helper()
	var totalSQL time.Duration
	for _, e := range entries {
		totalSQL += e.Duration
	}
	fmt.Printf("\n================ %s ================\n", title)
	fmt.Printf("Wall: %v | SQL count: %d | Sum(SQL dur): %v\n", wall.Round(time.Microsecond), len(entries), totalSQL.Round(time.Microsecond))
	for i, e := range entries {
		errSuffix := ""
		if e.Err != "" {
			errSuffix = " ERR=" + e.Err
		}
		fmt.Printf("  %2d. %-55s %8v%s\n", i+1, e.Statement, e.Duration.Round(time.Microsecond), errSuffix)
	}
}

func TestProfileHotPaths1And2(t *testing.T) {
	if os.Getenv("CONFIG_FILE") == "" {
		t.Skip("CONFIG_FILE is not set")
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(cfg.Database.URL)
	if err != nil {
		t.Fatal(err)
	}
	adminURL := *parsed
	adminURL.Path = "/postgres"
	adminDB, err := sql.Open("pgx", adminURL.String())
	if err != nil {
		t.Fatal(err)
	}
	dbName := "oma_prof_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	if _, err := adminDB.ExecContext(t.Context(), `CREATE DATABASE `+dbName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = adminDB.ExecContext(context.Background(), `DROP DATABASE IF EXISTS `+dbName+` WITH (FORCE)`)
		_ = adminDB.Close()
	})
	testURL := *parsed
	testURL.Path = "/" + dbName
	cfg.Database.URL = testURL.String()
	cfg.EnvironmentRunner.Enabled = true
	cfg.EnvironmentRunner.CloudHarness = true
	cfg.CodeSession.UpstreamProxyDisableSSRFProtection = true

	recorder := &sqlTraceRecorder{}
	sqlLogger := slog.New(recorder)
	database, err := db.Open(t.Context(), cfg, sqlLogger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)
	if err := database.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	apiKey := "sk-ant-prof-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	cfg.Bootstrap.SeedAPIKeys = append(cfg.Bootstrap.SeedAPIKeys, config.SeedAPIKey{
		ExternalID: "apikey_prof_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		Key:        apiKey,
	})
	if err := database.Seed(t.Context(), cfg.Bootstrap); err != nil {
		t.Fatal(err)
	}

	// Enable PG log_statement/log_duration on the isolated DB AFTER migration & seed
	if _, err := adminDB.ExecContext(t.Context(), fmt.Sprintf(`ALTER DATABASE %s SET log_statement = 'all'`, dbName)); err != nil {
		t.Logf("warn ALTER DATABASE log_statement: %v", err)
	}
	if _, err := adminDB.ExecContext(t.Context(), fmt.Sprintf(`ALTER DATABASE %s SET log_duration = 'on'`, dbName)); err != nil {
		t.Logf("warn ALTER DATABASE log_duration: %v", err)
	}
	// Re-open pool so new connections inherit ALTER DATABASE settings
	database.Close()
	database, err = db.Open(t.Context(), cfg, sqlLogger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)

	redisClient, err := redisclient.Open(t.Context(), cfg.Redis.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = redisClient.Close() })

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
	serverQueue.WithAffinityStore(harnessworker.NewRedisAffinityStore(redisClient))
	workerQueue, err := harnessworker.Bind(t.Context(), natsConn)
	if err != nil {
		t.Fatal(err)
	}
	workerQueue.WithAffinityStore(harnessworker.NewRedisAffinityStore(redisClient))

	ingressCreds, err := codesessions.NewSessionCredentials(cfg)
	if err != nil {
		t.Fatal(err)
	}
	filestoreCreds, err := filestore.NewTokenCredentials(cfg)
	if err != nil {
		t.Fatal(err)
	}
	claimToken := "harness-claim-secret-token-for-profile-001"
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
	quietLogger := slog.New(slog.DiscardHandler)
	eventBus, err := sessionfanout.NewNATS(t.Context(), natsConn, quietLogger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eventBus.Close() })

	runnerCodeSessions := codesessions.NewServiceWithCredentials(database, ingressCreds, quietLogger).
		WithHarnessInputSender(serverQueue.InputSender)
	envRunner, err := environments.NewRunner(environments.RunnerDependencies{
		DB:              database,
		Provider:        e2bruntime.NewProvider(cfg.E2B),
		Config:          cfg,
		CodeSessions:    runnerCodeSessions,
		Skills:          skillsapi.NewRuntimeResolver(database),
		FilestoreTokens: filestoreCreds,
		Logger:          quietLogger,
	})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancelRun := context.WithCancel(context.Background())
	stopRunner := envRunner.Start(runCtx)
	t.Cleanup(func() {
		cancelRun()
		stopRunner()
	})

	apiServer := api.NewServer(api.ServerDeps{
		ToolCallNotifications:       natsConn,
		ToolCallContext:             runCtx,
		Config:                      cfg,
		DB:                          database,
		Redis:                       redisClient,
		Logger:                      quietLogger,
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
	srv := httptest.NewServer(apiServer)
	t.Cleanup(srv.Close)

	fakeLLM := newFakeAnthropicServer(t)
	keyRec, err := database.GetAPIKey(t.Context(), auth.HashAPIKey(apiKey))
	if err != nil {
		t.Fatal(err)
	}
	slug := "prof" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	now := time.Now().UTC()
	providerSpec := db.LLMProvider{
		UUID:                uuid.NewString(),
		ExternalID:          "prov_" + slug,
		OrganizationUUID:    keyRec.OrganizationUUID.String(),
		SecretWorkspaceUUID: keyRec.WorkspaceUUID.String(),
		Name:                "Profile LLM " + slug,
		Slug:                slug,
		APIBackend:          "messages",
		BaseURL:             fakeLLM.server.URL,
		APIKeyLast4:         "prof",
		Models:              db.LLMModels{{ID: "fake-claude", MaxOutputTokens: new(4096)}},
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	envSecret, err := vaultSecrets.Seal(t.Context(), llmproviders.SecretBinding(providerSpec), []byte("sk-fake-prof"))
	if err != nil {
		t.Fatal(err)
	}
	providerSpec.SecretEnvelope = &envSecret
	if _, err := database.CreateLLMProvider(t.Context(), providerSpec); err != nil {
		t.Fatal(err)
	}

	historyCache := harnessworker.NewConversationCache(harnessworker.HistoryCacheOptions{
		DiskDir: t.TempDir(),
		Logger:  quietLogger,
	})
	hWorker := harnessworker.New(database, workerQueue, quietLogger).
		WithHistoryCache(historyCache).
		ConfigureDirectRuntime(harnessworker.DirectRuntimeDeps{
			Config:          cfg,
			Secrets:         vaultSecrets,
			SessionEventBus: eventBus,
			NATSConn:        natsConn,
			Redis:           redisClient,
		})

	env := &blackboxEnv{
		t:             t,
		baseURL:       srv.URL,
		apiKey:        apiKey,
		workspaceUUID: keyRec.WorkspaceUUID.String(),
		model:         llmproviders.QualifiedModelID(slug, "fake-claude"),
		database:      database,
		httpClient:    srv.Client(),
	}

	// Setup Agent & Environment (not profiled)
	envBody := env.doJSON(http.MethodPost, "/v1/environments", map[string]any{
		"name":   "prof-env",
		"config": map[string]any{"type": "cloud"},
	}, http.StatusOK)
	var envResp struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(envBody, &envResp)

	agentBody := env.doJSON(http.MethodPost, "/v1/agents", map[string]any{
		"name":  "prof-agent",
		"model": env.model,
	}, http.StatusOK)
	var agentResp struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(agentBody, &agentResp)

	// Warm up auth / caches? No, let's profile cold Session create first!
	// ---------------- PATH 1A: POST /v1/sessions (Sync Init, no initial_events) ----------------
	pgStart1A := time.Now()
	recorder.SetPhase("P1A_CreateSession")
	t0 := time.Now()
	sessBody := env.doJSON(http.MethodPost, "/v1/sessions", map[string]any{
		"agent":             agentResp.ID,
		"environment_id":    envResp.ID,
		"execution_runtime": "cloud_harness",
	}, http.StatusOK)
	wall1A := time.Since(t0)
	recorder.SetPhase("")
	var sessResp struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(sessBody, &sessResp)
	printPhaseReport(t, "Path 1A: POST /v1/sessions (Sync Cloud Harness Init)", wall1A, recorder.Snapshot("P1A_CreateSession"))
	pgLogs1A := dumpPGLogsForDB(dbName, pgStart1A)
	fmt.Printf("  [PG Tx count in 1A] BEGINs=%d COMMITs=%d\n", countSubstr(pgLogs1A, "statement: begin"), countSubstr(pgLogs1A, "statement: commit"))

	// ---------------- PATH 1B: POST /v1/sessions/{id}/events (No Worker Affinity -> JetStream Global Fallback) ----------------
	// Notice hWorker is NOT started yet, so we isolate pure Ingress + JetStream publish!
	pgStart1B := time.Now()
	recorder.SetPhase("P1B_PostEvent_GlobalJS")
	t0 = time.Now()
	_ = env.doJSON(http.MethodPost, "/v1/sessions/"+sessResp.ID+"/events", map[string]any{
		"events": []map[string]any{{
			"type":    "user.message",
			"content": []map[string]any{{"type": "text", "text": "hello turn 1"}},
		}},
	}, http.StatusOK)
	wall1B := time.Since(t0)
	recorder.SetPhase("")
	printPhaseReport(t, "Path 1B: POST /v1/sessions/{id}/events (Global JetStream Fallback)", wall1B, recorder.Snapshot("P1B_PostEvent_GlobalJS"))
	pgLogs1B := dumpPGLogsForDB(dbName, pgStart1B)
	fmt.Printf("  [PG Tx count in 1B] BEGINs=%d COMMITs=%d\n", countSubstr(pgLogs1B, "statement: begin"), countSubstr(pgLogs1B, "statement: commit"))

	// ---------------- PATH 2A: Turn 1 LLM Execution (Cold L1/L2 -> Claim -> ModelStart -> Stream -> Observe -> ModelEnd) ----------------
	fakeLLM.enqueue(llmTurnDirective{text: "Hello from turn 1!"})
	pgStart2A := time.Now()
	recorder.SetPhase("P2A_Turn1_Cold")
	t0 = time.Now()
	claimed, err := hWorker.RunOnce(t.Context(), 5*time.Second, 30*time.Second)
	wall2A := time.Since(t0)
	recorder.SetPhase("")
	if err != nil || !claimed {
		t.Fatalf("RunOnce turn 1: claimed=%v err=%v", claimed, err)
	}
	printPhaseReport(t, "Path 2A: LLM Turn 1 (Cold L1/L2, Global Queue)", wall2A, recorder.Snapshot("P2A_Turn1_Cold"))
	pgLogs2A := dumpPGLogsForDB(dbName, pgStart2A)
	fmt.Printf("  [PG Tx count in 2A] BEGINs=%d COMMITs=%d\n", countSubstr(pgLogs2A, "statement: begin"), countSubstr(pgLogs2A, "statement: commit"))

	// Now start hWorker in Serve mode so Redis Affinity + Sticky Direct is active!
	workerCtx, cancelWorker := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() {
		hWorker.Serve(workerCtx, 200*time.Millisecond, 200*time.Millisecond)
	})
	t.Cleanup(func() {
		cancelWorker()
		wg.Wait()
	})
	time.Sleep(150 * time.Millisecond)

	// Run Turn 2 first so this Serve worker records its incarnation in Redis Affinity!
	fakeLLM.enqueue(llmTurnDirective{text: "Hello from turn 2!"})
	_ = env.doJSON(http.MethodPost, "/v1/sessions/"+sessResp.ID+"/events", map[string]any{
		"events": []map[string]any{{
			"type":    "user.message",
			"content": []map[string]any{{"type": "text", "text": "hello turn 2"}},
		}},
	}, http.StatusOK)
	waitSessionIdle(t, env, sessResp.ID, 2)
	// Wait briefly for async Redis affinity write
	time.Sleep(100 * time.Millisecond)

	// ---------------- PATH 1C + 2B: Turn 3 (Sticky Direct + L1 Exact Hit!) ----------------
	fakeLLM.enqueue(llmTurnDirective{text: "Hello from turn 3!"})
	pgStart2B := time.Now()
	recorder.SetPhase("P1C_P2B_Turn3_Sticky_L1Hit")
	t0 = time.Now()
	_ = env.doJSON(http.MethodPost, "/v1/sessions/"+sessResp.ID+"/events", map[string]any{
		"events": []map[string]any{{
			"type":    "user.message",
			"content": []map[string]any{{"type": "text", "text": "hello turn 3"}},
		}},
	}, http.StatusOK)
	postWall := time.Since(t0)
	waitSessionIdle(t, env, sessResp.ID, 3)
	totalTurnWall := time.Since(t0)
	recorder.SetPhase("")
	fmt.Printf("\n[Turn 3 Sticky+L1Hit] POST wall=%v, End-to-End Turn wall=%v\n", postWall.Round(time.Microsecond), totalTurnWall.Round(time.Microsecond))
	printPhaseReport(t, "Path 1C + 2B: Turn 3 (Sticky Direct + L1 Exact Hit + Idle Poll)", totalTurnWall, recorder.Snapshot("P1C_P2B_Turn3_Sticky_L1Hit"))
	pgLogs2B := dumpPGLogsForDB(dbName, pgStart2B)
	fmt.Printf("  [PG Tx count in 1C+2B] BEGINs=%d COMMITs=%d\n", countSubstr(pgLogs2B, "statement: begin"), countSubstr(pgLogs2B, "statement: commit"))
	_ = io.Discard
	_ = mcpworker.Options{}
}

func countSubstr(lines []string, sub string) int {
	n := 0
	for _, l := range lines {
		if strings.Contains(strings.ToLower(l), sub) {
			n++
		}
	}
	return n
}

func waitSessionIdle(t *testing.T, env *blackboxEnv, sessionID string, wantAssistantCount int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		body := env.doJSON(http.MethodGet, "/v1/sessions/"+sessionID+"/events?limit=100", nil, http.StatusOK)
		var resp struct {
			Data []struct {
				Type string `json:"type"`
			} `json:"data"`
		}
		_ = json.Unmarshal(body, &resp)
		msgs := 0
		idles := 0
		for _, ev := range resp.Data {
			if ev.Type == "agent.message" {
				msgs++
			}
			if ev.Type == "session.status_idle" {
				idles++
			}
		}
		if msgs >= wantAssistantCount && idles >= wantAssistantCount {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d assistant messages on session %s", wantAssistantCount, sessionID)
}

func TestProfileHotPaths3And4(t *testing.T) {
	if os.Getenv("CONFIG_FILE") == "" {
		t.Skip("CONFIG_FILE is not set")
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(cfg.Database.URL)
	if err != nil {
		t.Fatal(err)
	}
	adminURL := *parsed
	adminURL.Path = "/postgres"
	adminDB, err := sql.Open("pgx", adminURL.String())
	if err != nil {
		t.Fatal(err)
	}
	dbName := "oma_prof34_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	if _, err := adminDB.ExecContext(t.Context(), `CREATE DATABASE `+dbName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = adminDB.ExecContext(context.Background(), `DROP DATABASE IF EXISTS `+dbName+` WITH (FORCE)`)
		_ = adminDB.Close()
	})
	testURL := *parsed
	testURL.Path = "/" + dbName
	cfg.Database.URL = testURL.String()
	cfg.EnvironmentRunner.Enabled = true
	cfg.EnvironmentRunner.CloudHarness = true
	cfg.CodeSession.UpstreamProxyDisableSSRFProtection = true

	recorder := &sqlTraceRecorder{}
	sqlLogger := slog.New(recorder)
	database, err := db.Open(t.Context(), cfg, sqlLogger)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	apiKey := "sk-ant-prof34-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	cfg.Bootstrap.SeedAPIKeys = append(cfg.Bootstrap.SeedAPIKeys, config.SeedAPIKey{
		ExternalID: "apikey_prof34_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		Key:        apiKey,
	})
	if err := database.Seed(t.Context(), cfg.Bootstrap); err != nil {
		t.Fatal(err)
	}
	_, _ = adminDB.ExecContext(t.Context(), fmt.Sprintf(`ALTER DATABASE %s SET log_statement = 'all'`, dbName))
	_, _ = adminDB.ExecContext(t.Context(), fmt.Sprintf(`ALTER DATABASE %s SET log_duration = 'on'`, dbName))
	database.Close()
	database, err = db.Open(t.Context(), cfg, sqlLogger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)

	redisClient, err := redisclient.Open(t.Context(), cfg.Redis.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = redisClient.Close() })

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
	serverQueue.WithAffinityStore(harnessworker.NewRedisAffinityStore(redisClient))
	workerQueue, err := harnessworker.Bind(t.Context(), natsConn)
	if err != nil {
		t.Fatal(err)
	}
	workerQueue.WithAffinityStore(harnessworker.NewRedisAffinityStore(redisClient))

	ingressCreds, err := codesessions.NewSessionCredentials(cfg)
	if err != nil {
		t.Fatal(err)
	}
	filestoreCreds, err := filestore.NewTokenCredentials(cfg)
	if err != nil {
		t.Fatal(err)
	}
	claimToken := "harness-claim-secret-token-for-profile-34"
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
	quietLogger := slog.New(slog.DiscardHandler)
	eventBus, err := sessionfanout.NewNATS(t.Context(), natsConn, quietLogger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eventBus.Close() })

	runnerCodeSessions := codesessions.NewServiceWithCredentials(database, ingressCreds, quietLogger).
		WithHarnessInputSender(serverQueue.InputSender)
	envRunner, err := environments.NewRunner(environments.RunnerDependencies{
		DB:              database,
		Provider:        e2bruntime.NewProvider(cfg.E2B),
		Config:          cfg,
		CodeSessions:    runnerCodeSessions,
		Skills:          skillsapi.NewRuntimeResolver(database),
		FilestoreTokens: filestoreCreds,
		Logger:          quietLogger,
	})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancelRun := context.WithCancel(context.Background())
	stopRunner := envRunner.Start(runCtx)
	t.Cleanup(func() {
		cancelRun()
		stopRunner()
	})

	apiServer := api.NewServer(api.ServerDeps{
		ToolCallNotifications:       natsConn,
		ToolCallContext:             runCtx,
		Config:                      cfg,
		DB:                          database,
		Redis:                       redisClient,
		Logger:                      quietLogger,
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
	srv := httptest.NewServer(apiServer)
	t.Cleanup(srv.Close)

	fakeLLM := newFakeAnthropicServer(t)
	keyRec, err := database.GetAPIKey(t.Context(), auth.HashAPIKey(apiKey))
	if err != nil {
		t.Fatal(err)
	}
	slug := "prof34" + strings.ReplaceAll(uuid.NewString(), "-", "")[:6]
	now := time.Now().UTC()
	providerSpec := db.LLMProvider{
		UUID:                uuid.NewString(),
		ExternalID:          "prov_" + slug,
		OrganizationUUID:    keyRec.OrganizationUUID.String(),
		SecretWorkspaceUUID: keyRec.WorkspaceUUID.String(),
		Name:                "Profile34 LLM " + slug,
		Slug:                slug,
		APIBackend:          "messages",
		BaseURL:             fakeLLM.server.URL,
		APIKeyLast4:         "pr34",
		Models:              db.LLMModels{{ID: "fake-claude", MaxOutputTokens: new(4096)}},
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	envSecret, err := vaultSecrets.Seal(t.Context(), llmproviders.SecretBinding(providerSpec), []byte("sk-fake-pr34"))
	if err != nil {
		t.Fatal(err)
	}
	providerSpec.SecretEnvelope = &envSecret
	if _, err := database.CreateLLMProvider(t.Context(), providerSpec); err != nil {
		t.Fatal(err)
	}

	// Fake MCP server with fast_read (0ms) and slow_read (1250ms)
	const bearerToken = "vault-token-prof34"
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+bearerToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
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
		_ = json.NewDecoder(r.Body).Decode(&rpc)
		switch rpc.Method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", "sid-prof34")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": rpc.ID,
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
				"jsonrpc": "2.0", "id": rpc.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{"name": "fast_read", "description": "Fast read", "inputSchema": map[string]any{"type": "object"}, "annotations": map[string]any{"readOnlyHint": true}},
						{"name": "slow_read", "description": "Slow read", "inputSchema": map[string]any{"type": "object"}, "annotations": map[string]any{"readOnlyHint": true}},
					},
				},
			})
		case "tools/call":
			if rpc.Params.Name == "slow_read" {
				time.Sleep(1250 * time.Millisecond)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": rpc.ID,
				"result": map[string]any{"content": []map[string]any{{"type": "text", "text": "ok-" + rpc.Params.Name}}},
			})
		}
	}))
	t.Cleanup(mcpSrv.Close)

	historyCache := harnessworker.NewConversationCache(harnessworker.HistoryCacheOptions{
		DiskDir: t.TempDir(),
		Logger:  quietLogger,
	})
	hWorker := harnessworker.New(database, workerQueue, quietLogger).
		WithHistoryCache(historyCache).
		ConfigureDirectRuntime(harnessworker.DirectRuntimeDeps{
			Config:          cfg,
			Secrets:         vaultSecrets,
			SessionEventBus: eventBus,
			NATSConn:        natsConn,
			Redis:           redisClient,
		})
	mWorker := mcpworker.New(database, workerQueue, mcpworker.Options{
		APIURL:       srv.URL,
		WorkerToken:  claimToken,
		Concurrency:  8,
		DrainTimeout: 3 * time.Second,
		HTTPClient:   srv.Client(),
		Logger:       quietLogger,
	})

	var wg sync.WaitGroup
	wg.Go(func() { hWorker.Serve(runCtx, 200*time.Millisecond, 200*time.Millisecond) })
	wg.Go(func() { _ = mWorker.Serve(runCtx) })
	t.Cleanup(func() {
		cancelRun()
		wg.Wait()
	})
	time.Sleep(150 * time.Millisecond)

	env := &blackboxEnv{
		t:             t,
		baseURL:       srv.URL,
		apiKey:        apiKey,
		workspaceUUID: keyRec.WorkspaceUUID.String(),
		model:         llmproviders.QualifiedModelID(slug, "fake-claude"),
		database:      database,
		httpClient:    srv.Client(),
	}

	vaultID := env.createID("/v1/vaults", map[string]any{"display_name": "Prof34 Vault"})
	env.createID("/v1/vaults/"+vaultID+"/credentials", map[string]any{
		"display_name": "Prof34 Bearer",
		"auth":         map[string]any{"type": "static_bearer", "mcp_server_url": mcpSrv.URL, "token": bearerToken},
	})
	envID := env.createID("/v1/environments", map[string]any{"name": "prof34-env", "config": map[string]any{"type": "cloud"}})
	agentID := env.createID("/v1/agents", map[string]any{
		"name":  "prof34-agent",
		"model": map[string]string{"id": env.model},
		"mcp_servers": []map[string]any{
			{"name": "demo", "type": "url", "url": mcpSrv.URL},
		},
		"tools": []map[string]any{{
			"type": "mcp_toolset", "mcp_server_name": "demo",
			"default_config": map[string]any{"enabled": true, "permission_policy": map[string]any{"type": "always_allow"}},
		}},
	})
	sessID := env.createID("/v1/sessions", map[string]any{
		"agent": agentID, "environment_id": envID, "vault_ids": []string{vaultID}, "execution_runtime": "cloud_harness",
	})

	// Warm up Turn 1 (discovers MCP catalog and populates L1 + Redis affinity)
	fakeLLM.enqueue(llmTurnDirective{text: "warmup ok"})
	_ = env.doJSON(http.MethodPost, "/v1/sessions/"+sessID+"/events", map[string]any{
		"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "warmup"}}}},
	}, http.StatusOK)
	waitSessionIdle(t, env, sessID, 1)
	time.Sleep(100 * time.Millisecond)

	// ---------------- PATH 3A: GET /v1/sessions/{id}/events (History Read) ----------------
	pgStart3A := time.Now()
	recorder.SetPhase("P3A_ListEvents")
	t0 := time.Now()
	listBody := env.doJSON(http.MethodGet, "/v1/sessions/"+sessID+"/events?limit=50", nil, http.StatusOK)
	wall3A := time.Since(t0)
	recorder.SetPhase("")
	var listResp struct {
		Data []json.RawMessage `json:"data"`
	}
	_ = json.Unmarshal(listBody, &listResp)
	printPhaseReport(t, fmt.Sprintf("Path 3A: GET /v1/sessions/{id}/events (%d events)", len(listResp.Data)), wall3A, recorder.Snapshot("P3A_ListEvents"))
	pgLogs3A := dumpPGLogsForDB(dbName, pgStart3A)
	fmt.Printf("  [PG Tx count in 3A] BEGINs=%d COMMITs=%d\n", countSubstr(pgLogs3A, "statement: begin"), countSubstr(pgLogs3A, "statement: commit"))

	// ---------------- PATH 3B: GET /v1/sessions/{id}/events/stream (SSE Connect + Replay) ----------------
	pgStart3B := time.Now()
	recorder.SetPhase("P3B_SSE_Connect")
	sseCtx, sseCancel := context.WithCancel(t.Context())
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, srv.URL+"/v1/sessions/"+sessID+"/events/stream", nil)
	sseReq.Header.Set("x-api-key", apiKey)
	sseReq.Header.Set("anthropic-version", "2023-06-01")
	sseReq.Header.Set("anthropic-beta", "managed-agents-2026-04-01")
	t0 = time.Now()
	sseResp, err := srv.Client().Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()
	sseReader := bufio.NewScanner(sseResp.Body)
	sseReader.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	// Read initial replayed events until we see the first session.status_idle
	replayed := 0
	for sseReader.Scan() {
		line := sseReader.Text()
		if strings.HasPrefix(line, "data:") {
			replayed++
			if strings.Contains(line, `"session.status_idle"`) {
				break
			}
		}
	}
	wall3B := time.Since(t0)
	recorder.SetPhase("")
	printPhaseReport(t, fmt.Sprintf("Path 3B: GET /events/stream (Connect + Replay %d frames)", replayed), wall3B, recorder.Snapshot("P3B_SSE_Connect"))
	pgLogs3B := dumpPGLogsForDB(dbName, pgStart3B)
	fmt.Printf("  [PG Tx count in 3B] BEGINs=%d COMMITs=%d\n", countSubstr(pgLogs3B, "statement: begin"), countSubstr(pgLogs3B, "statement: commit"))

	// Helper to read SSE until next session.status_idle (ZERO polling SQL!)
	waitSSEIdle := func() (int, time.Duration) {
		start := time.Now()
		frames := 0
		for sseReader.Scan() {
			line := sseReader.Text()
			if strings.HasPrefix(line, "data:") {
				frames++
				if strings.Contains(line, `"session.status_idle"`) {
					return frames, time.Since(start)
				}
			}
		}
		t.Fatal("SSE closed before session.status_idle")
		return 0, 0
	}

	// ---------------- PATH 4A: Async MCP Tool Fast Path (1s short-wait inline resume) ----------------
	fakeLLM.enqueue(
		llmTurnDirective{toolCalls: []llmToolCallSpec{{id: "toolu_fast_1", name: "mcp__demo__fast_read", input: map[string]any{}}}},
		llmTurnDirective{text: "FAST_TOOL_DONE"},
	)
	pgStart4A := time.Now()
	recorder.SetPhase("P4A_MCP_Fast_ShortWait")
	t0 = time.Now()
	_ = env.doJSON(http.MethodPost, "/v1/sessions/"+sessID+"/events", map[string]any{
		"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "run fast mcp"}}}},
	}, http.StatusOK)
	frames4A, _ := waitSSEIdle()
	wall4A := time.Since(t0)
	recorder.SetPhase("")
	printPhaseReport(t, fmt.Sprintf("Path 4A: Async MCP Fast Path (Short-Wait Inline Resume, %d SSE frames)", frames4A), wall4A, recorder.Snapshot("P4A_MCP_Fast_ShortWait"))
	pgLogs4A := dumpPGLogsForDB(dbName, pgStart4A)
	fmt.Printf("  [PG Tx count in 4A] BEGINs=%d COMMITs=%d\n", countSubstr(pgLogs4A, "statement: begin"), countSubstr(pgLogs4A, "statement: commit"))

	// ---------------- PATH 4B: Async MCP Tool Slow Path (>1s Park + Resume Continuation) ----------------
	fakeLLM.enqueue(
		llmTurnDirective{toolCalls: []llmToolCallSpec{{id: "toolu_slow_1", name: "mcp__demo__slow_read", input: map[string]any{}}}},
		llmTurnDirective{text: "SLOW_TOOL_DONE"},
	)
	pgStart4B := time.Now()
	recorder.SetPhase("P4B_MCP_Slow_ParkResume")
	t0 = time.Now()
	_ = env.doJSON(http.MethodPost, "/v1/sessions/"+sessID+"/events", map[string]any{
		"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "run slow mcp"}}}},
	}, http.StatusOK)
	frames4B, _ := waitSSEIdle()
	wall4B := time.Since(t0)
	recorder.SetPhase("")
	printPhaseReport(t, fmt.Sprintf("Path 4B: Async MCP Slow Path (>1s Park + Resume, %d SSE frames)", frames4B), wall4B, recorder.Snapshot("P4B_MCP_Slow_ParkResume"))
	pgLogs4B := dumpPGLogsForDB(dbName, pgStart4B)
	fmt.Printf("  [PG Tx count in 4B] BEGINs=%d COMMITs=%d\n", countSubstr(pgLogs4B, "statement: begin"), countSubstr(pgLogs4B, "statement: commit"))
}

func TestProfilePath1ABaseline(t *testing.T) {
	if os.Getenv("CONFIG_FILE") == "" {
		t.Skip("CONFIG_FILE is not set")
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(cfg.Database.URL)
	if err != nil {
		t.Fatal(err)
	}
	adminURL := *parsed
	adminURL.Path = "/postgres"
	adminDB, err := sql.Open("pgx", adminURL.String())
	if err != nil {
		t.Fatal(err)
	}
	dbName := "oma_p1a_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	if _, err := adminDB.ExecContext(t.Context(), `CREATE DATABASE `+dbName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = adminDB.ExecContext(context.Background(), `DROP DATABASE IF EXISTS `+dbName+` WITH (FORCE)`)
		_ = adminDB.Close()
	})
	testURL := *parsed
	testURL.Path = "/" + dbName
	cfg.Database.URL = testURL.String()
	cfg.EnvironmentRunner.Enabled = true
	cfg.EnvironmentRunner.CloudHarness = true
	cfg.CodeSession.UpstreamProxyDisableSSRFProtection = true

	recorder := &sqlTraceRecorder{}
	sqlLogger := slog.New(recorder)
	database, err := db.Open(t.Context(), cfg, sqlLogger)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	apiKey := "sk-ant-p1a-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	cfg.Bootstrap.SeedAPIKeys = append(cfg.Bootstrap.SeedAPIKeys, config.SeedAPIKey{
		ExternalID: "apikey_p1a_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		Key:        apiKey,
	})
	if err := database.Seed(t.Context(), cfg.Bootstrap); err != nil {
		t.Fatal(err)
	}
	_, _ = adminDB.ExecContext(t.Context(), fmt.Sprintf(`ALTER DATABASE %s SET log_statement = 'all'`, dbName))
	_, _ = adminDB.ExecContext(t.Context(), fmt.Sprintf(`ALTER DATABASE %s SET log_duration = 'on'`, dbName))
	database.Close()
	database, err = db.Open(t.Context(), cfg, sqlLogger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)

	redisClient, err := redisclient.Open(t.Context(), cfg.Redis.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = redisClient.Close() })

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
	serverQueue.WithAffinityStore(harnessworker.NewRedisAffinityStore(redisClient))

	ingressCreds, err := codesessions.NewSessionCredentials(cfg)
	if err != nil {
		t.Fatal(err)
	}
	filestoreCreds, err := filestore.NewTokenCredentials(cfg)
	if err != nil {
		t.Fatal(err)
	}
	claimPath := filepath.Join(t.TempDir(), "claim.token")
	if err := os.WriteFile(claimPath, []byte("harness-claim-secret-token-p1a-baseline-0001"), 0o600); err != nil {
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
	quietLogger := slog.New(slog.DiscardHandler)
	eventBus, err := sessionfanout.NewNATS(t.Context(), natsConn, quietLogger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eventBus.Close() })

	runnerCodeSessions := codesessions.NewServiceWithCredentials(database, ingressCreds, quietLogger).
		WithHarnessInputSender(serverQueue.InputSender)
	envRunner, err := environments.NewRunner(environments.RunnerDependencies{
		DB:              database,
		Provider:        e2bruntime.NewProvider(cfg.E2B),
		Config:          cfg,
		CodeSessions:    runnerCodeSessions,
		Skills:          skillsapi.NewRuntimeResolver(database),
		FilestoreTokens: filestoreCreds,
		Logger:          quietLogger,
	})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancelRun := context.WithCancel(context.Background())
	stopRunner := envRunner.Start(runCtx)
	t.Cleanup(func() {
		cancelRun()
		stopRunner()
	})

	apiServer := api.NewServer(api.ServerDeps{
		ToolCallNotifications:       natsConn,
		ToolCallContext:             runCtx,
		Config:                      cfg,
		DB:                          database,
		Redis:                       redisClient,
		Logger:                      quietLogger,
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
	srv := httptest.NewServer(apiServer)
	t.Cleanup(srv.Close)

	keyRec, err := database.GetAPIKey(t.Context(), auth.HashAPIKey(apiKey))
	if err != nil {
		t.Fatal(err)
	}
	fakeLLM := newFakeAnthropicServer(t)
	slug := "p1a" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	now := time.Now().UTC()
	providerSpec := db.LLMProvider{
		UUID:                uuid.NewString(),
		ExternalID:          "prov_" + slug,
		OrganizationUUID:    keyRec.OrganizationUUID.String(),
		SecretWorkspaceUUID: keyRec.WorkspaceUUID.String(),
		Name:                "P1A LLM " + slug,
		Slug:                slug,
		APIBackend:          "messages",
		BaseURL:             fakeLLM.server.URL,
		APIKeyLast4:         "p1a0",
		Models:              db.LLMModels{{ID: "fake-claude", MaxOutputTokens: new(4096)}},
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	envSecret, err := vaultSecrets.Seal(t.Context(), llmproviders.SecretBinding(providerSpec), []byte("sk-fake-p1a"))
	if err != nil {
		t.Fatal(err)
	}
	providerSpec.SecretEnvelope = &envSecret
	if _, err := database.CreateLLMProvider(t.Context(), providerSpec); err != nil {
		t.Fatal(err)
	}

	env := &blackboxEnv{
		t:             t,
		baseURL:       srv.URL,
		apiKey:        apiKey,
		workspaceUUID: keyRec.WorkspaceUUID.String(),
		model:         llmproviders.QualifiedModelID(slug, "fake-claude"),
		database:      database,
		httpClient:    srv.Client(),
	}
	envID := env.createID("/v1/environments", map[string]any{"name": "p1a-env", "config": map[string]any{"type": "cloud"}})
	agentID := env.createID("/v1/agents", map[string]any{"name": "p1a-agent", "model": env.model})

	const warmupRounds = 3
	const measureRounds = 20
	for i := 0; i < warmupRounds; i++ {
		_ = env.createID("/v1/sessions", map[string]any{
			"agent": agentID, "environment_id": envID, "execution_runtime": "cloud_harness",
		})
	}

	createWalls := make([]time.Duration, 0, measureRounds)
	createSQLSums := make([]time.Duration, 0, measureRounds)
	getWalls := make([]time.Duration, 0, measureRounds)
	getSQLSums := make([]time.Duration, 0, measureRounds)
	var sampleCreate []tracedSQL
	var sampleGet []tracedSQL
	var sampleCreateTx int
	var sampleGetTx int

	for i := 0; i < measureRounds; i++ {
		cPhase := fmt.Sprintf("P1A_Create_%d", i)
		pgStart := time.Now()
		recorder.SetPhase(cPhase)
		t0 := time.Now()
		sessID := env.createID("/v1/sessions", map[string]any{
			"agent": agentID, "environment_id": envID, "execution_runtime": "cloud_harness",
		})
		wall := time.Since(t0)
		recorder.SetPhase("")
		entries := recorder.Snapshot(cPhase)
		var sqlSum time.Duration
		for _, e := range entries {
			sqlSum += e.Duration
		}
		createWalls = append(createWalls, wall)
		createSQLSums = append(createSQLSums, sqlSum)
		if i == 0 {
			sampleCreate = entries
			sampleCreateTx = countSubstr(dumpPGLogsForDB(dbName, pgStart), "statement: begin")
		}

		gPhase := fmt.Sprintf("P1A_Get_%d", i)
		pgStartG := time.Now()
		recorder.SetPhase(gPhase)
		t0 = time.Now()
		_ = env.doJSON(http.MethodGet, "/v1/sessions/"+sessID, nil, http.StatusOK)
		gWall := time.Since(t0)
		recorder.SetPhase("")
		gEntries := recorder.Snapshot(gPhase)
		var gSQLSum time.Duration
		for _, e := range gEntries {
			gSQLSum += e.Duration
		}
		getWalls = append(getWalls, gWall)
		getSQLSums = append(getSQLSums, gSQLSum)
		if i == 0 {
			sampleGet = gEntries
			sampleGetTx = countSubstr(dumpPGLogsForDB(dbName, pgStartG), "statement: begin")
		}
	}

	sortDur := func(in []time.Duration) []time.Duration {
		cp := append([]time.Duration(nil), in...)
		for i := 1; i < len(cp); i++ {
			for j := i; j > 0 && cp[j] < cp[j-1]; j-- {
				cp[j], cp[j-1] = cp[j-1], cp[j]
			}
		}
		return cp
	}
	meanDur := func(in []time.Duration) time.Duration {
		var s time.Duration
		for _, d := range in {
			s += d
		}
		return s / time.Duration(len(in))
	}
	cw := sortDur(createWalls)
	cs := sortDur(createSQLSums)
	gw := sortDur(getWalls)
	gs := sortDur(getSQLSums)

	fmt.Printf("\n=== PATH 1A BENCHMARK (warmup=%d, N=%d) ===\n", warmupRounds, measureRounds)
	fmt.Printf("POST /v1/sessions: SQL=%d Tx=%d | Wall: P50=%v P95=%v Mean=%v | SQLSum: P50=%v P95=%v Mean=%v\n",
		len(sampleCreate), sampleCreateTx,
		cw[len(cw)/2].Round(time.Microsecond), cw[(len(cw)*95)/100].Round(time.Microsecond), meanDur(cw).Round(time.Microsecond),
		cs[len(cs)/2].Round(time.Microsecond), cs[(len(cs)*95)/100].Round(time.Microsecond), meanDur(cs).Round(time.Microsecond))
	fmt.Printf("GET  /v1/sessions/{id} (immediately after POST): SQL=%d Tx=%d | Wall: P50=%v P95=%v Mean=%v | SQLSum: P50=%v P95=%v Mean=%v\n",
		len(sampleGet), sampleGetTx,
		gw[len(gw)/2].Round(time.Microsecond), gw[(len(gw)*95)/100].Round(time.Microsecond), meanDur(gw).Round(time.Microsecond),
		gs[len(gs)/2].Round(time.Microsecond), gs[(len(gs)*95)/100].Round(time.Microsecond), meanDur(gs).Round(time.Microsecond))

	printPhaseReport(t, "Sample POST /v1/sessions (Round 0)", createWalls[0], sampleCreate)
	printPhaseReport(t, "Sample GET /v1/sessions/{id} (Round 0)", getWalls[0], sampleGet)
}

func TestProfilePath1BBaseline(t *testing.T) {
	if os.Getenv("CONFIG_FILE") == "" {
		t.Skip("CONFIG_FILE is not set")
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(cfg.Database.URL)
	if err != nil {
		t.Fatal(err)
	}
	adminURL := *parsed
	adminURL.Path = "/postgres"
	adminDB, err := sql.Open("pgx", adminURL.String())
	if err != nil {
		t.Fatal(err)
	}
	dbName := "oma_p1b_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	if _, err := adminDB.ExecContext(t.Context(), `CREATE DATABASE `+dbName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = adminDB.ExecContext(context.Background(), `DROP DATABASE IF EXISTS `+dbName+` WITH (FORCE)`)
		_ = adminDB.Close()
	})
	testURL := *parsed
	testURL.Path = "/" + dbName
	cfg.Database.URL = testURL.String()
	cfg.EnvironmentRunner.Enabled = true
	cfg.EnvironmentRunner.CloudHarness = true
	cfg.CodeSession.UpstreamProxyDisableSSRFProtection = true

	recorder := &sqlTraceRecorder{}
	sqlLogger := slog.New(recorder)
	database, err := db.Open(t.Context(), cfg, sqlLogger)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	apiKey := "sk-ant-p1b-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	cfg.Bootstrap.SeedAPIKeys = append(cfg.Bootstrap.SeedAPIKeys, config.SeedAPIKey{
		ExternalID: "apikey_p1b_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		Key:        apiKey,
	})
	if err := database.Seed(t.Context(), cfg.Bootstrap); err != nil {
		t.Fatal(err)
	}
	_, _ = adminDB.ExecContext(t.Context(), fmt.Sprintf(`ALTER DATABASE %s SET log_statement = 'all'`, dbName))
	_, _ = adminDB.ExecContext(t.Context(), fmt.Sprintf(`ALTER DATABASE %s SET log_duration = 'on'`, dbName))
	database.Close()
	database, err = db.Open(t.Context(), cfg, sqlLogger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)

	redisClient, err := redisclient.Open(t.Context(), cfg.Redis.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = redisClient.Close() })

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
	serverQueue.WithAffinityStore(harnessworker.NewRedisAffinityStore(redisClient))

	ingressCreds, err := codesessions.NewSessionCredentials(cfg)
	if err != nil {
		t.Fatal(err)
	}
	filestoreCreds, err := filestore.NewTokenCredentials(cfg)
	if err != nil {
		t.Fatal(err)
	}
	claimPath := filepath.Join(t.TempDir(), "claim.token")
	if err := os.WriteFile(claimPath, []byte("harness-claim-secret-token-p1b-baseline-0001"), 0o600); err != nil {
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
	quietLogger := slog.New(slog.DiscardHandler)
	eventBus, err := sessionfanout.NewNATS(t.Context(), natsConn, quietLogger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eventBus.Close() })

	runnerCodeSessions := codesessions.NewServiceWithCredentials(database, ingressCreds, quietLogger).
		WithHarnessInputSender(serverQueue.InputSender)
	envRunner, err := environments.NewRunner(environments.RunnerDependencies{
		DB:              database,
		Provider:        e2bruntime.NewProvider(cfg.E2B),
		Config:          cfg,
		CodeSessions:    runnerCodeSessions,
		Skills:          skillsapi.NewRuntimeResolver(database),
		FilestoreTokens: filestoreCreds,
		Logger:          quietLogger,
	})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancelRun := context.WithCancel(context.Background())
	stopRunner := envRunner.Start(runCtx)
	t.Cleanup(func() {
		cancelRun()
		stopRunner()
	})

	apiServer := api.NewServer(api.ServerDeps{
		ToolCallNotifications:       natsConn,
		ToolCallContext:             runCtx,
		Config:                      cfg,
		DB:                          database,
		Redis:                       redisClient,
		Logger:                      quietLogger,
		CodeSessionCredentials:      ingressCreds,
		BrainClaims:                 claimAuth,
		SandboxProvisioner:          envRunner,
		CloudHarnessInitializer:     envRunner,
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
	srv := httptest.NewServer(apiServer)
	t.Cleanup(srv.Close)

	keyRec, err := database.GetAPIKey(t.Context(), auth.HashAPIKey(apiKey))
	if err != nil {
		t.Fatal(err)
	}
	fakeLLM := newFakeAnthropicServer(t)
	slug := "p1b" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	now := time.Now().UTC()
	providerSpec := db.LLMProvider{
		UUID:                uuid.NewString(),
		ExternalID:          "prov_" + slug,
		OrganizationUUID:    keyRec.OrganizationUUID.String(),
		SecretWorkspaceUUID: keyRec.WorkspaceUUID.String(),
		Name:                "P1B LLM " + slug,
		Slug:                slug,
		APIBackend:          "messages",
		BaseURL:             fakeLLM.server.URL,
		APIKeyLast4:         "p1b0",
		Models:              db.LLMModels{{ID: "fake-claude", MaxOutputTokens: new(4096)}},
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	envSecret, err := vaultSecrets.Seal(t.Context(), llmproviders.SecretBinding(providerSpec), []byte("sk-fake-p1b"))
	if err != nil {
		t.Fatal(err)
	}
	providerSpec.SecretEnvelope = &envSecret
	if _, err := database.CreateLLMProvider(t.Context(), providerSpec); err != nil {
		t.Fatal(err)
	}

	env := &blackboxEnv{
		t:             t,
		baseURL:       srv.URL,
		apiKey:        apiKey,
		workspaceUUID: keyRec.WorkspaceUUID.String(),
		model:         llmproviders.QualifiedModelID(slug, "fake-claude"),
		database:      database,
		httpClient:    srv.Client(),
	}
	envID := env.createID("/v1/environments", map[string]any{"name": "p1b-env", "config": map[string]any{"type": "cloud"}})
	agentID := env.createID("/v1/agents", map[string]any{"name": "p1b-agent", "model": env.model})

	const warmupRounds = 3
	const measureRounds = 20
	sessionIDs := make([]string, warmupRounds+measureRounds)
	for i := range sessionIDs {
		sessionIDs[i] = env.createID("/v1/sessions", map[string]any{
			"agent": agentID, "environment_id": envID, "execution_runtime": "cloud_harness",
		})
	}
	for i := 0; i < warmupRounds; i++ {
		_ = env.doJSON(http.MethodPost, "/v1/sessions/"+sessionIDs[i]+"/events", map[string]any{
			"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "warmup"}}}},
		}, http.StatusOK)
	}

	walls := make([]time.Duration, 0, measureRounds)
	sqlSums := make([]time.Duration, 0, measureRounds)
	var sample []tracedSQL
	var sampleTx int

	for i := 0; i < measureRounds; i++ {
		sid := sessionIDs[warmupRounds+i]
		phase := fmt.Sprintf("P1B_Post_%d", i)
		pgStart := time.Now()
		recorder.SetPhase(phase)
		t0 := time.Now()
		_ = env.doJSON(http.MethodPost, "/v1/sessions/"+sid+"/events", map[string]any{
			"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": fmt.Sprintf("hello %d", i)}}}},
		}, http.StatusOK)
		wall := time.Since(t0)
		recorder.SetPhase("")
		entries := recorder.Snapshot(phase)
		var sqlSum time.Duration
		for _, e := range entries {
			sqlSum += e.Duration
		}
		walls = append(walls, wall)
		sqlSums = append(sqlSums, sqlSum)
		if i == 0 {
			sample = entries
			sampleTx = countSubstr(dumpPGLogsForDB(dbName, pgStart), "statement: begin")
		}
	}

	sortDur := func(in []time.Duration) []time.Duration {
		cp := append([]time.Duration(nil), in...)
		for i := 1; i < len(cp); i++ {
			for j := i; j > 0 && cp[j] < cp[j-1]; j-- {
				cp[j], cp[j-1] = cp[j-1], cp[j]
			}
		}
		return cp
	}
	meanDur := func(in []time.Duration) time.Duration {
		var s time.Duration
		for _, d := range in {
			s += d
		}
		return s / time.Duration(len(in))
	}
	sw := sortDur(walls)
	ss := sortDur(sqlSums)
	fmt.Printf("\n=== PATH 1B BENCHMARK (warmup=%d, N=%d) ===\n", warmupRounds, measureRounds)
	fmt.Printf("POST /v1/sessions/{id}/events (idle->running): SQL=%d Tx=%d | Wall: P50=%v P95=%v Mean=%v | SQLSum: P50=%v P95=%v Mean=%v\n",
		len(sample), sampleTx,
		sw[len(sw)/2].Round(time.Microsecond), sw[(len(sw)*95)/100].Round(time.Microsecond), meanDur(sw).Round(time.Microsecond),
		ss[len(ss)/2].Round(time.Microsecond), ss[(len(ss)*95)/100].Round(time.Microsecond), meanDur(ss).Round(time.Microsecond))
	printPhaseReport(t, "Sample POST /v1/sessions/{id}/events (Round 0)", walls[0], sample)
}
