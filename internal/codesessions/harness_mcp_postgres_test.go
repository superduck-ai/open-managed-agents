//go:build integration

package codesessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

type harnessMCPPostgresEnv struct {
	ctx        context.Context
	sqlDB      *sql.DB
	database   *db.DB
	cfg        config.Config
	orgUUID    string
	wsUUID     string
	keyUUID    string
	envUUID    string
	agentUUID  string
	workerAuth BrainClaimAuthenticator
	workerTok  string
}

func newHarnessMCPPostgresEnv(t *testing.T) *harnessMCPPostgresEnv {
	t.Helper()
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
	dbName := "oma_cs_mcp_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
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
	cfg.Database.URL = testURL.String()
	cfg.CodeSession.UpstreamProxyDisableSSRFProtection = true

	rawSQL, err := sql.Open("pgx", cfg.Database.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rawSQL.Close() })

	database, err := db.Open(t.Context(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)
	if err := database.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	apiKey := "sk-ant-cs-mcp-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	cfg.Bootstrap.SeedAPIKeys = append(cfg.Bootstrap.SeedAPIKeys, config.SeedAPIKey{
		ExternalID: "apikey_cs_mcp_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		Key:        apiKey,
	})
	if err := database.Seed(t.Context(), cfg.Bootstrap); err != nil {
		t.Fatal(err)
	}
	keyRec, err := database.GetAPIKey(t.Context(), auth.HashAPIKey(apiKey))
	if err != nil {
		t.Fatal(err)
	}

	orgUUID := keyRec.OrganizationUUID.String()
	wsUUID := keyRec.WorkspaceUUID.String()
	keyUUID := keyRec.UUID.String()
	envUUID := "53000000-0000-0000-0000-000000000003"
	agentUUID := "53000000-0000-0000-0000-000000000005"

	for _, q := range []string{
		`INSERT INTO environments (uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid, name, config) VALUES ('` + envUUID + `', 'env_cs_mcp', '` + orgUUID + `', '` + wsUUID + `', '` + keyUUID + `', 'CS MCP Env', '{"type":"cloud","networking":{"type":"unrestricted"}}'::jsonb)`,
		`INSERT INTO agents (uuid, external_id, workspace_uuid, created_by_api_key_uuid, name, model) VALUES ('` + agentUUID + `', 'agent_cs_mcp', '` + wsUUID + `', '` + keyUUID + `', 'CS MCP Agent', '"claude-sonnet-4-5"')`,
	} {
		if _, err := rawSQL.ExecContext(t.Context(), q); err != nil {
			t.Fatalf("seed base row failed: %v", err)
		}
	}

	tok := "cs-mcp-worker-secret-token-with-32-chars-minimum"
	tokPath := filepath.Join(t.TempDir(), "worker.token")
	if err := os.WriteFile(tokPath, []byte(tok), 0o600); err != nil {
		t.Fatal(err)
	}
	authz, err := LoadBrainClaimAuthenticator(tokPath)
	if err != nil {
		t.Fatal(err)
	}

	return &harnessMCPPostgresEnv{
		ctx:        t.Context(),
		sqlDB:      rawSQL,
		database:   database,
		cfg:        cfg,
		orgUUID:    orgUUID,
		wsUUID:     wsUUID,
		keyUUID:    keyUUID,
		envUUID:    envUUID,
		agentUUID:  agentUUID,
		workerAuth: authz,
		workerTok:  tok,
	}
}

func (e *harnessMCPPostgresEnv) createClaimedTurn(t *testing.T, snapshot json.RawMessage) (string, string, db.HarnessTurnClaim) {
	t.Helper()
	sessionUUID := uuid.NewString()
	sessionExt := "sesn_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	codeExt := "cse_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	threadExt := "sthr_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]

	if _, err := e.sqlDB.ExecContext(e.ctx, `
		INSERT INTO sessions (
			uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid,
			environment_uuid, environment_external_id, agent_uuid, agent_external_id,
			agent_version, agent_snapshot, status, execution_runtime
		) VALUES ($1, $2, $3, $4, $5, $6, 'env_cs_mcp', $7, 'agent_cs_mcp', 1, $8::jsonb, 'running', $9)`,
		sessionUUID, sessionExt, e.orgUUID, e.wsUUID, e.keyUUID, e.envUUID, e.agentUUID, string(snapshot), sessioncontract.CloudHarnessRuntime,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := e.sqlDB.ExecContext(e.ctx, `
		INSERT INTO session_threads (
			uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, agent_snapshot, status
		) VALUES ($1, $2, $3, $4, $1, $5, $6::jsonb, 'running')`,
		sessionUUID, threadExt, e.orgUUID, e.wsUUID, sessionExt, string(snapshot),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := e.sqlDB.ExecContext(e.ctx, `
		INSERT INTO code_sessions (
			external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
			environment_uuid, environment_external_id, status, metadata, current_worker_epoch
		) VALUES ($1, $2, $3, $4, $5, $6, 'env_cs_mcp', 'active',
			jsonb_build_object('config', jsonb_build_object('worker_transport', $7::text)), 1)`,
		codeExt, e.orgUUID, e.wsUUID, sessionUUID, sessionExt, e.envUUID, sessioncontract.CloudHarnessRuntime,
	); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	inputEv := db.SessionEvent{
		UUID:        uuid.NewString(),
		ExternalID:  "sevt_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		EventType:   "user.message",
		Payload:     json.RawMessage(`{"type":"user.message","content":[{"type":"text","text":"run"}]}`),
		CreatedAt:   now,
		ProcessedAt: now,
	}
	if _, err := e.database.AppendSessionUserEvents(e.ctx, e.wsUUID, sessionExt, []db.SessionEvent{inputEv}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	ref := db.HarnessTurnRef{
		UUID:             inputEv.UUID,
		OrganizationUUID: e.orgUUID,
		WorkspaceUUID:    e.wsUUID,
		SessionUUID:      sessionUUID,
		ThreadUUID:       sessionUUID,
	}
	claim, err := e.database.ClaimHarnessTurn(e.ctx, ref, db.HarnessTurnDelivery{}, "tok-hash-"+sessionExt, time.Now().Add(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	return sessionExt, codeExt, claim
}

func TestHarnessMCPProxyServerBindingAndSubagentRootTurnPostgres(t *testing.T) {
	env := newHarnessMCPPostgresEnv(t)

	var seenAuthA, seenAuthB string
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuthA = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	}))
	defer srvA.Close()
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuthB = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	}))
	defer srvB.Close()

	snapshot, _ := json.Marshal(map[string]any{
		"mcp_servers": []map[string]any{
			{"name": "server_a", "type": "url", "url": srvA.URL + "/mcp"},
			{"name": "server_b", "type": "url", "url": srvB.URL + "/mcp"},
		},
		"tools": []map[string]any{
			{
				"type":            "mcp_toolset",
				"mcp_server_name": "server_a",
				"default_config": map[string]any{
					"enabled":           true,
					"permission_policy": map[string]any{"type": "always_allow"},
				},
				"configs": []map[string]any{{"name": "blocked_op", "enabled": false}},
			},
		},
	})
	_, codeExt, rootClaim := env.createClaimedTurn(t, snapshot)

	deniedCall := harness.ToolCall{ID: "mcptoolu_denied", Name: "mcp__server_a__blocked_op", Arguments: `{}`}
	allowedCall := harness.ToolCall{ID: "mcptoolu_allowed", Name: "mcp__server_a__ping", Arguments: `{}`}
	if _, err := env.database.RecordHarnessModelEvents(env.ctx, rootClaim.Lease, rootClaim.CodeSession, db.HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := env.database.RecordHarnessModelEvents(env.ctx, rootClaim.Lease, rootClaim.CodeSession, db.HarnessModelEnd, nil, &db.HarnessModelCompletion{
		UserText: "run tools",
		Message: harness.NewAssistantMessage([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(deniedCall), harness.ToolCallAssistantBlock(allowedCall)},
		),

		Pending: harness.ToolWork{Calls: []harness.ToolCall{deniedCall, allowedCall}},
	}); err != nil {
		t.Fatal(err)
	}

	creds, err := NewSessionCredentials(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	svc := NewServiceWithCredentials(env.database, creds, slog.New(slog.DiscardHandler))
	svc.harnessToolExecutePublisher = func(context.Context, db.HarnessToolExecution) error { return nil }
	handler := NewHandler(env.cfg, svc, nil, slog.New(slog.DiscardHandler))
	handler.brainClaims = env.workerAuth
	handler.mcpProxyTransport = http.DefaultTransport
	handler.wrapMCPVaultTransport = func(_ context.Context, _ SessionCredentialClaims, target *url.URL, base http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			clone := req.Clone(req.Context())
			clone.Header.Set("Authorization", "Bearer vault-"+target.Host)
			return base.RoundTrip(clone)
		})
	}

	items, err := env.database.ListDispatchableHarnessToolExecutions(env.ctx, 16)
	if err != nil || len(items) != 2 {
		t.Fatalf("dispatchable = %+v, %v", items, err)
	}
	if err := handler.publishDispatchableHarnessToolExecutions(env.ctx); err != nil {
		t.Fatal(err)
	}

	if _, allowed, err := ResolveHarnessMCPExecutionTarget(snapshot, items[0].ToolName, items[0].Decision, items[0].Arguments); err != nil || allowed {
		t.Fatalf("expected denied tool rejected, allowed=%t err=%v", allowed, err)
	}
	if updated, err := env.database.FailQueuedHarnessMCPToolCall(env.ctx, items[0].Turn, items[0].ToolUUID, HarnessMCPDeniedToolText); err != nil || !updated {
		t.Fatalf("FailQueuedHarnessMCPToolCall = (%t, %v)", updated, err)
	}

	status, err := env.database.DispatchHarnessMCPToolCall(env.ctx, db.HarnessMCPToolCallSubmission{
		Turn:           items[1].Turn,
		ToolUUID:       items[1].ToolUUID,
		ServerName:     "server_a",
		WorkerUUID:     uuid.NewString(),
		LeaseExpiresAt: time.Now().UTC().Add(time.Minute),
		DeadlineAt:     time.Now().UTC().Add(3 * time.Minute),
	})
	if err != nil || status != db.HarnessToolExecutionReady {
		t.Fatalf("allowed dispatch = (%q, %v)", status, err)
	}

	router := chi.NewRouter()
	router.Route("/v2", handler.RegisterV2Routes)

	crossReq := httptest.NewRequest(http.MethodPost, "/v2/ccr-sessions/"+codeExt+"/mcp?mcp_url="+url.QueryEscape(srvB.URL+"/mcp"), strings.NewReader(`{}`))
	crossReq.Header.Set("Authorization", "Bearer "+env.workerTok)
	crossReq.Header.Set(sessioncontract.HeaderHarnessMCPCallID, items[1].ToolUUID)
	crossRec := httptest.NewRecorder()
	router.ServeHTTP(crossRec, crossReq)
	if crossRec.Code != http.StatusForbidden || seenAuthB != "" {
		t.Fatalf("cross-server proxy status=%d seenAuthB=%q, want 403 without credential leak", crossRec.Code, seenAuthB)
	}

	sameReq := httptest.NewRequest(http.MethodPost, "/v2/ccr-sessions/"+codeExt+"/mcp?mcp_url="+url.QueryEscape(srvA.URL+"/mcp"), strings.NewReader(`{}`))
	sameReq.Header.Set("Authorization", "Bearer "+env.workerTok)
	sameReq.Header.Set(sessioncontract.HeaderHarnessMCPCallID, items[1].ToolUUID)
	sameRec := httptest.NewRecorder()
	router.ServeHTTP(sameRec, sameReq)
	if sameRec.Code != http.StatusOK || seenAuthA == "" {
		t.Fatalf("bound-server proxy status=%d seenAuthA=%q, want 200 with server_a credential", sameRec.Code, seenAuthA)
	}

	_, _, parentClaim := env.createClaimedTurn(t, snapshot)
	subCall := harness.ToolCall{ID: "toolu_sub_root", Name: "subagent", Arguments: `{}`}
	if _, err := env.database.RecordHarnessModelEvents(env.ctx, parentClaim.Lease, parentClaim.CodeSession, db.HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := env.database.RecordHarnessModelEvents(env.ctx, parentClaim.Lease, parentClaim.CodeSession, db.HarnessModelEnd, nil, &db.HarnessModelCompletion{
		UserText: "delegate",
		Message: harness.NewAssistantMessage([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(subCall)}),

		Pending: harness.ToolWork{Calls: []harness.ToolCall{subCall}},
	}); err != nil {
		t.Fatal(err)
	}
	task, _, err := env.database.HarnessTurnTask(env.ctx, parentClaim.Lease.Ref)
	if err != nil {
		t.Fatal(err)
	}
	delegatingClaim, err := env.database.ClaimHarnessTurn(env.ctx, parentClaim.Lease.Ref, db.HarnessTurnDelivery{
		TaskUUID: task.UUID, ToolUUID: task.ToolUUID, Kind: task.Kind,
	}, "tok-parent-tool", time.Now().Add(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	subTool, err := env.database.ActiveHarnessTool(env.ctx, parentClaim.Lease.Ref, delegatingClaim.Task.UUID, delegatingClaim.Lease.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.database.StartHarnessSubagent(env.ctx, delegatingClaim.Lease, delegatingClaim.CodeSession, subTool, db.HarnessDelegation{
		AgentSnapshot: snapshot,
		Prompt:        "subagent work",
	}); err != nil {
		t.Fatal(err)
	}
	var childThreadUUID, childTurnUUID string
	if err := env.sqlDB.QueryRowContext(env.ctx,
		`SELECT thread_uuid, turn_uuid FROM harness_turns WHERE session_uuid = $1 AND thread_uuid <> session_uuid`,
		parentClaim.Lease.Ref.SessionUUID,
	).Scan(&childThreadUUID, &childTurnUUID); err != nil {
		t.Fatal(err)
	}
	childClaim, err := env.database.ClaimHarnessTurn(env.ctx, db.HarnessTurnRef{
		UUID:             childTurnUUID,
		OrganizationUUID: env.orgUUID,
		WorkspaceUUID:    env.wsUUID,
		SessionUUID:      parentClaim.Lease.Ref.SessionUUID,
		ThreadUUID:       childThreadUUID,
	}, db.HarnessTurnDelivery{}, "tok-child", time.Now().Add(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if gotRoot, err := env.database.HarnessTurnRootUUID(env.ctx, childClaim.Lease.Ref); err != nil || gotRoot != parentClaim.Lease.Ref.UUID {
		t.Fatalf("child RootTurnUUID = (%q, %v), want parent turn %q", gotRoot, err, parentClaim.Lease.Ref.UUID)
	}
}
