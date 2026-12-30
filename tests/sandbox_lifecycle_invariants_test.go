//go:build integration || e2e || e2b_integration

package tests

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/environments"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
	skillsapi "github.com/superduck-ai/open-managed-agents/internal/skills"
	"github.com/superduck-ai/open-managed-agents/internal/workerevents"
)

type fakeE2BControlServer struct {
	server    *httptest.Server
	provider  *e2bruntime.E2BProvider
	mu        sync.Mutex
	failKill  bool
	killCalls map[string]int
}

func newFakeE2BControlServer(t *testing.T) *fakeE2BControlServer {
	t.Helper()
	ctrl := &fakeE2BControlServer{killCalls: make(map[string]int)}
	ctrl.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/sandboxes/") {
			id := strings.TrimPrefix(r.URL.Path, "/sandboxes/")
			ctrl.mu.Lock()
			ctrl.killCalls[id]++
			fail := ctrl.failKill
			ctrl.mu.Unlock()
			if fail {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"message":"transient provider error"}`))
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(ctrl.server.Close)
	provider := e2bruntime.NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         ctrl.server.URL,
		SandboxTimeout: 20 * time.Second,
	})
	ctrl.provider = provider
	return ctrl
}

func (c *fakeE2BControlServer) setFailKill(fail bool) {
	c.mu.Lock()
	c.failKill = fail
	c.mu.Unlock()
}

func (c *fakeE2BControlServer) killsFor(id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.killCalls[id]
}

type poolableMockProvider struct {
	mu          sync.Mutex
	app         *testApp
	nextID      int
	created     []string
	paused      []string
	killed      []string
	setTimeouts []string
	sanitized   []string
	payloads    map[string][]byte
	failKill    bool
	failStart   bool
}

func (p *poolableMockProvider) Resolve(env db.Environment, _ *db.EnvironmentWork) (e2bruntime.Resolution, error) {
	return e2bruntime.Resolution{
		Template:            "pool-test-template",
		AllowInternetAccess: true,
	}, nil
}

func (p *poolableMockProvider) Create(_ context.Context, _ db.Environment, _ *db.EnvironmentWork, _ e2bruntime.Resolution) (e2bruntime.Sandbox, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextID++
	id := fmt.Sprintf("sbx_pool_%d", p.nextID)
	p.created = append(p.created, id)
	return e2bruntime.Sandbox{ID: id}, nil
}

func (p *poolableMockProvider) SetTimeout(_ context.Context, sandboxID string, _ time.Duration) error {
	p.mu.Lock()
	p.setTimeouts = append(p.setTimeouts, sandboxID)
	p.mu.Unlock()
	return nil
}

func (p *poolableMockProvider) Pause(_ context.Context, sandboxID string) error {
	p.mu.Lock()
	p.paused = append(p.paused, sandboxID)
	p.mu.Unlock()
	return nil
}

func (p *poolableMockProvider) Kill(_ context.Context, sandboxID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.killed = append(p.killed, sandboxID)
	if p.failKill {
		return fmt.Errorf("provider kill failed for %s", sandboxID)
	}
	return nil
}

func (p *poolableMockProvider) WriteFile(_ context.Context, sandboxID, path string, data []byte) error {
	if strings.Contains(path, "oma-em-") && strings.HasSuffix(path, ".json") {
		p.mu.Lock()
		if p.payloads == nil {
			p.payloads = make(map[string][]byte)
		}
		p.payloads[sandboxID] = append([]byte(nil), data...)
		p.mu.Unlock()
	}
	return nil
}

func (p *poolableMockProvider) WriteFileFrom(_ context.Context, _ string, _ string, reader io.Reader) error {
	_, err := io.ReadAll(reader)
	return err
}

func (*poolableMockProvider) FileExists(_ context.Context, _ string, path string) (bool, error) {
	return strings.Contains(path, "ready"), nil
}

func (p *poolableMockProvider) RunCommand(_ context.Context, sandboxID string, request e2bruntime.CommandRequest) (e2bruntime.CommandResult, error) {
	if strings.Contains(request.Command, "fusermount -u") {
		p.mu.Lock()
		p.sanitized = append(p.sanitized, sandboxID)
		p.mu.Unlock()
	}
	return e2bruntime.CommandResult{ExitCode: 0}, nil
}

func (p *poolableMockProvider) StartBackgroundCommand(ctx context.Context, sandboxID, command string, stdin []byte) error {
	p.mu.Lock()
	fail := p.failStart
	if len(stdin) == 0 && strings.Contains(command, "oma-em-") {
		stdin = p.payloads[sandboxID]
	}
	p.mu.Unlock()
	if fail {
		return fmt.Errorf("simulated manager start failure on %s", sandboxID)
	}
	if len(stdin) == 0 {
		return nil
	}
	var payload struct {
		Auth []struct {
			Token string `json:"token"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(stdin, &payload); err != nil || len(payload.Auth) == 0 {
		return nil
	}
	claims, err := p.app.credentials.VerifySandbox(payload.Auth[0].Token)
	if err != nil {
		return err
	}
	_, err = p.app.db.ClaimSandboxToolCalls(ctx, db.SandboxToolCallScope{
		OrganizationUUID: claims.OrganizationUUID,
		WorkspaceUUID:    claims.WorkspaceUUID,
		CodeSessionID:    claims.SessionID,
		SandboxUUID:      claims.SandboxUUID,
	}, 0)
	if errors.Is(err, db.ErrToolCallSandboxPreparing) {
		return nil
	}
	return err
}

func TestSandboxOrphanCounterexamples(t *testing.T) {
	ctx := t.Context()
	app := newPayloadIntegrationApp(t, newFakeStore("orphan-counterexamples"))
	ctrl := newFakeE2BControlServer(t)

	agent := createAgent(t, app, `{"model":"claude-opus-4-6","name":"orphan-agent"}`)
	env := createEnvironment(t, app, `{"name":"orphan-env","config":{"type":"cloud","networking":{"type":"unrestricted"}}}`)

	newWorkAndSandbox := func(state, providerID string) (db.CodeSession, db.EnvironmentWork, db.EnvironmentSandbox) {
		session := createSession(t, app, `{"agent":`+quoteJSON(agent.ID)+`,"environment_id":`+quoteJSON(env.ID)+`}`)
		codeID := launchLocalCodeSession(t, app, session.ID)
		code, err := getCodeSession(app, ctx, codeID)
		if err != nil {
			t.Fatal(err)
		}
		var workUUID, workExternalID string
		if err := app.pool.QueryRow(ctx, `SELECT uuid, external_id FROM environment_work WHERE session_uuid = $1 ORDER BY created_at DESC LIMIT 1`, code.SessionUUID).Scan(&workUUID, &workExternalID); err != nil {
			t.Fatal(err)
		}
		if _, err := app.pool.Exec(ctx, `DELETE FROM environment_sandboxes WHERE work_uuid = $1`, workUUID); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		sbx, err := app.db.CreateEnvironmentSandbox(ctx, db.EnvironmentSandbox{
			UUID:                  uuid.NewString(),
			ExternalID:            "envsbx_" + uuid.NewString()[:12],
			OrganizationUUID:      code.OrganizationUUID,
			WorkspaceUUID:         code.WorkspaceUUID,
			EnvironmentUUID:       code.EnvironmentUUID,
			EnvironmentExternalID: code.EnvironmentExternalID,
			WorkUUID:              &workUUID,
			WorkExternalID:        &workExternalID,
			Provider:              "e2b",
			Template:              "test",
			ProviderSandboxID:     &providerID,
			State:                 state,
			Metadata:              []byte(`{}`),
			CreatedAt:             now,
			UpdatedAt:             now,
		})
		if err != nil {
			t.Fatal(err)
		}
		work := db.EnvironmentWork{
			UUID:                  workUUID,
			ExternalID:            workExternalID,
			OrganizationUUID:      code.OrganizationUUID,
			WorkspaceUUID:         code.WorkspaceUUID,
			EnvironmentUUID:       code.EnvironmentUUID,
			EnvironmentExternalID: code.EnvironmentExternalID,
			SessionUUID:           code.SessionUUID,
			SessionExternalID:     code.SessionExternalID,
		}
		return code, work, sbx
	}

	t.Run("CE1_deleted_session_cannot_transition_to_running", func(t *testing.T) {
		code, _, sbx := newWorkAndSandbox("creating", "sbx_ce1_deleted")
		if _, err := app.pool.Exec(ctx, `UPDATE sessions SET deleted_at = NOW() WHERE uuid = $1`, code.SessionUUID); err != nil {
			t.Fatal(err)
		}
		pid := "sbx_ce1_deleted"
		if err := app.db.UpdateEnvironmentSandboxState(ctx, sbx.WorkspaceUUID, sbx.ExternalID, "running", &pid, nil, nil); err != nil {
			t.Fatal(err)
		}
		var state string
		if err := app.pool.QueryRow(ctx, `SELECT state FROM environment_sandboxes WHERE uuid = $1`, sbx.UUID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state == "running" {
			t.Fatalf("deleted session sandbox transitioned to running")
		}
	})

	t.Run("CE2_CE3_failed_kill_stays_stopping_and_sweep_recovers", func(t *testing.T) {
		_, _, sbx := newWorkAndSandbox("running", "sbx_ce2_fail_kill")
		pid := "sbx_ce2_fail_kill"
		if _, err := app.db.MarkEnvironmentSandboxStopping(ctx, sbx.WorkspaceUUID, sbx.ExternalID, "work_stopped", &pid, nil); err != nil {
			t.Fatal(err)
		}
		ctrl.setFailKill(true)
		lifecycle := environments.NewSandboxLifecycle(app.db, ctrl.provider, config.SandboxLifecycleConfig{
			Enabled:     true,
			DryRun:      false,
			IdleTimeout: 15 * time.Minute,
		}, nil)
		target := db.SandboxReclaimTarget{
			OrganizationUUID:  sbx.OrganizationUUID,
			WorkspaceUUID:     sbx.WorkspaceUUID,
			SandboxUUID:       sbx.UUID,
			ProviderSandboxID: pid,
			Reclaiming:        true,
		}
		if err := lifecycle.Reclaim(ctx, target); err == nil {
			t.Fatal("expected Reclaim to fail while provider Kill returns 500")
		}
		var state string
		if err := app.pool.QueryRow(ctx, `SELECT state FROM environment_sandboxes WHERE uuid = $1`, sbx.UUID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != "stopping" {
			t.Fatalf("sandbox state after failed Kill = %q, want stopping", state)
		}

		ctrl.setFailKill(false)
		if err := lifecycle.Reclaim(ctx, target); err != nil {
			t.Fatalf("retry Reclaim failed: %v", err)
		}
		if err := app.pool.QueryRow(ctx, `SELECT state FROM environment_sandboxes WHERE uuid = $1`, sbx.UUID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != "stopped" {
			t.Fatalf("sandbox state after retry Kill = %q, want stopped", state)
		}
	})

	t.Run("CE4_stale_creating_orphan_reclaimed_even_when_dry_run_true", func(t *testing.T) {
		_, _, sbx := newWorkAndSandbox("creating", "sbx_ce4_stale_creating")
		if _, err := app.pool.Exec(ctx, `UPDATE environment_sandboxes SET created_at = NOW() - interval '10 minutes' WHERE uuid = $1`, sbx.UUID); err != nil {
			t.Fatal(err)
		}
		candidates, err := app.db.ListSandboxReclaimCandidates(ctx, time.Now().UTC().Add(-15*time.Minute), "", 50, false)
		if err != nil {
			t.Fatal(err)
		}
		var matched *db.SandboxReclaimTarget
		for i := range candidates {
			if candidates[i].SandboxUUID == sbx.UUID {
				matched = &candidates[i]
				break
			}
		}
		if matched == nil || !matched.Orphan {
			t.Fatalf("stale creating sandbox not surfaced as orphan candidate: %+v", candidates)
		}
		lifecycle := environments.NewSandboxLifecycle(app.db, ctrl.provider, config.SandboxLifecycleConfig{
			Enabled:     true,
			DryRun:      true,
			IdleTimeout: 15 * time.Minute,
		}, nil)
		if err := lifecycle.Reclaim(ctx, *matched); err != nil {
			t.Fatalf("orphan reclaim under dry_run failed: %v", err)
		}
		if ctrl.killsFor("sbx_ce4_stale_creating") != 1 {
			t.Fatalf("kills = %d, want 1", ctrl.killsFor("sbx_ce4_stale_creating"))
		}
		var state string
		if err := app.pool.QueryRow(ctx, `SELECT state FROM environment_sandboxes WHERE uuid = $1`, sbx.UUID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != "stopped" {
			t.Fatalf("stale creating orphan state = %q, want stopped", state)
		}
	})

	t.Run("CE5_code_session_termination_marks_sandbox_stopping_in_same_tx", func(t *testing.T) {
		code, _, sbx := newWorkAndSandbox("running", "sbx_ce5_terminated")
		if err := app.db.TerminateManagedAgentCodeSession(ctx, code.OrganizationUUID, code.WorkspaceUUID, code.ExternalID); err != nil {
			t.Fatal(err)
		}
		var state, stopReason string
		if err := app.pool.QueryRow(ctx, `SELECT state, COALESCE(stop_reason, '') FROM environment_sandboxes WHERE uuid = $1`, sbx.UUID).Scan(&state, &stopReason); err != nil {
			t.Fatal(err)
		}
		if state != "stopping" || stopReason != "code_session_terminated" {
			t.Fatalf("state=%q stop_reason=%q, want stopping/code_session_terminated", state, stopReason)
		}
		lifecycle := environments.NewSandboxLifecycle(app.db, ctrl.provider, config.SandboxLifecycleConfig{
			Enabled:     true,
			DryRun:      false,
			IdleTimeout: 15 * time.Minute,
		}, nil)
		if err := lifecycle.Reclaim(ctx, db.SandboxReclaimTarget{
			OrganizationUUID:  sbx.OrganizationUUID,
			WorkspaceUUID:     sbx.WorkspaceUUID,
			SandboxUUID:       sbx.UUID,
			ProviderSandboxID: "sbx_ce5_terminated",
			Reclaiming:        true,
		}); err != nil {
			t.Fatal(err)
		}
		if ctrl.killsFor("sbx_ce5_terminated") != 1 {
			t.Fatalf("kills = %d, want 1", ctrl.killsFor("sbx_ce5_terminated"))
		}
	})
}

type trackingQuiesceProvisioner struct {
	db      *db.DB
	quiesce atomic.Int32
}

func (p *trackingQuiesceProvisioner) EnsureSessionSandbox(ctx context.Context, code db.CodeSession) (db.EnvironmentSandbox, time.Time, error) {
	sbx, err := p.db.GetResumableEnvironmentSandboxForCodeSession(ctx, code.ExternalID)
	return sbx, time.Now(), err
}

func (p *trackingQuiesceProvisioner) QuiesceSessionSandbox(_ context.Context, _ db.CodeSession) error {
	p.quiesce.Add(1)
	return nil
}

func TestSandboxBrainHeartbeatZeroRenewalAndToolDrivenLease(t *testing.T) {
	ctx := t.Context()
	app := newPayloadIntegrationApp(t, newFakeStore("brain-heartbeat-zero-renew"))
	worker, _ := newPayloadIntegrationSessionWithAgent(t, app, `{"model":"claude-opus-4-6","name":"brain-hb-test"}`)
	if _, err := app.pool.Exec(ctx, `UPDATE code_sessions SET metadata=jsonb_set(metadata,'{config}',COALESCE(metadata->'config','{}') || '{"worker_transport":"claim"}') WHERE external_id=$1`, worker.ExternalID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	work, err := app.db.CreateEnvironmentWork(ctx, db.EnvironmentWork{
		UUID: uuid.NewString(), ExternalID: "work_hb_" + uuid.NewString(),
		OrganizationUUID: worker.OrganizationUUID, WorkspaceUUID: worker.WorkspaceUUID,
		EnvironmentUUID: worker.EnvironmentUUID, EnvironmentExternalID: worker.EnvironmentExternalID,
		SessionUUID: worker.SessionUUID, SessionExternalID: worker.SessionExternalID,
		State: "active", Metadata: []byte(`{}`), CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	providerID := "provider-brain-hb"
	sbx, err := app.db.CreateEnvironmentSandbox(ctx, db.EnvironmentSandbox{
		UUID: uuid.NewString(), ExternalID: "sbx_hb_" + uuid.NewString(),
		OrganizationUUID: worker.OrganizationUUID, WorkspaceUUID: worker.WorkspaceUUID,
		EnvironmentUUID: worker.EnvironmentUUID, EnvironmentExternalID: worker.EnvironmentExternalID,
		WorkUUID: &work.UUID, WorkExternalID: &work.ExternalID,
		Provider: "e2b", Template: "test", ProviderSandboxID: &providerID,
		State: "running", Metadata: []byte(`{}`), CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}

	provisioner := &trackingQuiesceProvisioner{db: app.db}
	app.cfg.E2B.SandboxTimeout = 150 * time.Millisecond
	service := newCodeSessionService(app, nil, nil).WithSandboxProvisioner(provisioner)
	handler := codesessions.NewHandler(app.cfg, service, app.sandboxTimeouts, nil)
	router := chi.NewRouter()
	router.Route("/v1", handler.RegisterV1Routes)
	router.Route("/v2", handler.RegisterV2Routes)
	gateway := httptest.NewServer(router)
	t.Cleanup(gateway.Close)
	app.baseURL = gateway.URL

	claimed, err := registerTaskTestWorker(t, app, worker)
	if err != nil {
		t.Fatal(err)
	}
	token := codeSessionIngressToken(t, app, worker.ExternalID)

	for range 5 {
		body := fmt.Sprintf(`{"session_id":%q,"worker_epoch":%d}`, worker.ExternalID, claimed.CurrentWorkerEpoch)
		resp := doSessionRequest(t, app, http.MethodPost, "/v1/code/sessions/"+worker.ExternalID+"/worker/heartbeat", strings.NewReader(body), token, false)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("heartbeat status = %d", resp.StatusCode)
		}
	}
	if calls := len(app.sandboxTimeouts.calls); calls != 0 {
		t.Fatalf("brain worker heartbeat renewed sandbox %d times, want 0", calls)
	}

	submitEndpoint := "/v2/ccr-sessions/" + worker.ExternalID + "/threads/root/tool-calls"
	submitResp := doSessionRequest(t, app, http.MethodPost, submitEndpoint, strings.NewReader(`{"call_id":"call_1","tool":"bash","input":{"command":"echo ok"}}`), token, false)
	var submitted struct {
		CallUUID string `json:"call_uuid"`
	}
	decodeJSON(t, submitResp.Body, &submitted)
	submitResp.Body.Close()
	if submitResp.StatusCode != http.StatusAccepted {
		t.Fatalf("submit status = %d", submitResp.StatusCode)
	}
	if calls := len(app.sandboxTimeouts.calls); calls != 0 {
		t.Fatalf("duplicate SetTimeout on submit = %d, want 0", calls)
	}

	sandboxToken, err := app.credentials.IssueSandbox(codesessions.SessionCredentialIdentity{
		SessionID:        worker.ExternalID,
		PublicSessionID:  worker.SessionExternalID,
		AgentID:          "agent_test",
		AgentVersion:     1,
		OrganizationUUID: worker.OrganizationUUID,
		WorkspaceUUID:    worker.WorkspaceUUID,
		AccountEmail:     "sandbox@test.local",
	}, sbx.UUID)
	if err != nil {
		t.Fatal(err)
	}
	claimResp := doSessionRequest(t, app, http.MethodPost, "/v1/code/sandbox/tool-calls/claims?max=1&block_ms=0", nil, sandboxToken, false)
	claimResp.Body.Close()
	if claimResp.StatusCode != http.StatusOK {
		t.Fatalf("claim status = %d", claimResp.StatusCode)
	}

	time.Sleep(80 * time.Millisecond)
	eventResp := doSessionRequest(t, app, http.MethodPost, "/v1/code/sandbox/tool-calls/"+submitted.CallUUID+"/events", strings.NewReader(`{"attempt":1,"event":"started"}`), sandboxToken, false)
	eventResp.Body.Close()
	if eventResp.StatusCode != http.StatusOK {
		t.Fatalf("started event status = %d", eventResp.StatusCode)
	}
	if calls := len(app.sandboxTimeouts.calls); calls != 1 {
		t.Fatalf("tool started renewal calls = %d, want 1", calls)
	}
	latest, err := app.db.GetEnvironmentSandboxByUUID(ctx, sbx.OrganizationUUID, sbx.WorkspaceUUID, sbx.UUID)
	if err != nil {
		t.Fatal(err)
	}
	if latest.PhaseState != db.SandboxPhaseToolExecuting || latest.LeaseExpiresAt == nil {
		t.Fatalf("phase=%q lease=%v, want tool_executing and non-nil lease", latest.PhaseState, latest.LeaseExpiresAt)
	}

	resultPayload := []byte(`{"isError":false,"content":[{"type":"text","text":"ok"}]}`)
	sum := sha256.Sum256(resultPayload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, app.baseURL+"/v1/code/sandbox/tool-calls/"+submitted.CallUUID+"/result", strings.NewReader(string(resultPayload)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+sandboxToken)
	req.Header.Set("Oma-Tool-Call-Attempt", "1")
	req.Header.Set("Oma-Result-Status", "succeeded")
	req.Header.Set("Oma-Result-Sha256", hex.EncodeToString(sum[:]))
	resResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resResp.Body.Close()
	if resResp.StatusCode != http.StatusOK {
		t.Fatalf("result status = %d", resResp.StatusCode)
	}

	deadline := time.Now().Add(3 * time.Second)
	for provisioner.quiesce.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if provisioner.quiesce.Load() != 1 {
		t.Fatalf("QuiesceSessionSandbox calls after final tool completion = %d, want 1", provisioner.quiesce.Load())
	}
}

func TestSandboxPoolMultiTenantIsolationAndFilestoreRevocation(t *testing.T) {
	ctx := t.Context()
	app := newPayloadIntegrationApp(t, newFakeStore("pool-isolation"))
	cfg := app.cfg
	cfg.EnvironmentRunner.AgentMode = "brain"
	cfg.CodeSession.SandboxAPIBaseURL = "http://sandbox.example.test"
	cfg.SandboxLifecycle.Enabled = true
	cfg.SandboxLifecycle.DryRun = false
	cfg.SandboxLifecycle.IdlePauseEnabled = true
	cfg.SandboxLifecycle.PoolEnabled = true
	cfg.SandboxLifecycle.PoolMaxIdlePerEnv = 4
	cfg.SandboxLifecycle.PoolIdleTTL = 5 * time.Minute

	agent := createAgent(t, app, `{"model":"claude-opus-4-6","name":"pool-agent"}`)
	envA := createEnvironment(t, app, `{"name":"pool-env-a","config":{"type":"cloud","networking":{"type":"unrestricted"}}}`)
	envB := createEnvironment(t, app, `{"name":"pool-env-b","config":{"type":"cloud","networking":{"type":"unrestricted"}}}`)

	provider := &poolableMockProvider{app: app}
	service := codesessions.NewServiceWithCredentials(app.db, app.credentials, slog.New(slog.NewTextHandler(io.Discard, nil))).
		WithWorkerEventBroker(workerevents.NewMemory())
	runner, err := environments.NewRunner(environments.RunnerDependencies{
		DB:                            app.db,
		Provider:                      provider,
		Config:                        cfg,
		CodeSessions:                  service,
		Skills:                        skillsapi.NewRuntimeResolver(app.db),
		FilestoreTokens:               app.filestoreCredentials,
		UpstreamProxyCACertificatePEM: runnerUpstreamProxyCAPEM(t, cfg),
		Logger:                        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}

	key, err := app.db.GetAPIKey(ctx, auth.HashAPIKey(defaultTestKey))
	if err != nil {
		t.Fatal(err)
	}
	var wsExternalID, accountUUID string
	if err := app.pool.QueryRow(ctx, `SELECT w.external_id, u.uuid FROM workspaces w JOIN users u ON u.organization_uuid = w.organization_uuid WHERE w.uuid = $1 LIMIT 1`, key.WorkspaceUUID.String()).Scan(&wsExternalID, &accountUUID); err != nil {
		t.Fatalf("workspace lookup: %v", err)
	}

	const totalSessions = 20
	createEnvASession := func() db.CodeSession {
		sess := createSession(t, app, `{"agent":`+quoteJSON(agent.ID)+`,"environment_id":`+quoteJSON(envA.ID)+`}`)
		sendSessionEvents(t, app, sess.ID, `{"events":[{"type":"user.message","content":[{"type":"text","text":"work"}]}]}`, defaultTestKey)
		if _, err := runner.RunOnce(ctx, "dispatch"); err != nil {
			t.Fatal(err)
		}
		code, err := app.db.GetCodeSessionBySessionExternalID(ctx, key.WorkspaceUUID.String(), sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		return code
	}

	codes := make([]db.CodeSession, totalSessions)
	codes[0] = createEnvASession()

	firstSandbox, _, err := runner.EnsureSessionSandbox(ctx, codes[0])
	if err != nil {
		t.Fatalf("session 0 EnsureSessionSandbox error = %v", err)
	}
	var firstFilesystemID string
	if err := app.pool.QueryRow(ctx, `SELECT external_id FROM filestore_filesystems WHERE session_uuid = $1 AND deleted_at IS NULL LIMIT 1`, codes[0].SessionUUID).Scan(&firstFilesystemID); err != nil {
		t.Fatalf("load session 0 filestore filesystem: %v", err)
	}
	if _, err := app.db.ResolveFilestoreTokenScope(ctx, codes[0].OrganizationUUID, accountUUID, key.WorkspaceUUID.String(), wsExternalID, wsExternalID, firstFilesystemID, firstSandbox.UUID); err != nil {
		t.Fatalf("expected active sandbox filestore token to resolve: %v", err)
	}
	if err := runner.QuiesceSessionSandbox(ctx, codes[0]); err != nil {
		t.Fatalf("session 0 QuiesceSessionSandbox error = %v", err)
	}
	provider.mu.Lock()
	sanitizedAfterQuiesce := len(provider.sanitized)
	pausedAfterQuiesce := len(provider.paused)
	provider.mu.Unlock()
	if pausedAfterQuiesce != 1 {
		t.Fatalf("same-session quiesce must execute a real pause, got paused=%d", pausedAfterQuiesce)
	}
	if sanitizedAfterQuiesce != 0 {
		t.Fatalf("same-session quiesce must pause in-place without sanitizing/returning to pool, got sanitized=%d", sanitizedAfterQuiesce)
	}
	resumed, _, err := runner.EnsureSessionSandbox(ctx, codes[0])
	if err != nil {
		t.Fatalf("session 0 second round EnsureSessionSandbox error = %v", err)
	}
	if resumed.UUID != firstSandbox.UUID || *resumed.ProviderSandboxID != *firstSandbox.ProviderSandboxID {
		t.Fatalf("same-session second round replaced sandbox: got %s/%s want %s/%s", resumed.UUID, *resumed.ProviderSandboxID, firstSandbox.UUID, *firstSandbox.ProviderSandboxID)
	}
	if returned, err := runner.ReleaseSandboxToPool(ctx, firstSandbox); err != nil || returned {
		t.Fatalf("active-turn ReleaseSandboxToPool returned=%v err=%v, want false/nil", returned, err)
	}
	markSessionIdle := func(code db.CodeSession) {
		t.Helper()
		if _, err := app.pool.Exec(ctx, `UPDATE sessions SET status = 'idle' WHERE uuid = $1`, code.SessionUUID); err != nil {
			t.Fatal(err)
		}
		if _, err := app.pool.Exec(ctx, `UPDATE code_sessions SET worker_status = 'idle' WHERE uuid = $1`, code.UUID); err != nil {
			t.Fatal(err)
		}
	}
	markSessionIdle(codes[0])
	if returned, err := runner.ReleaseSandboxToPool(ctx, firstSandbox); err != nil || !returned {
		t.Fatalf("session 0 ReleaseSandboxToPool returned=%v err=%v", returned, err)
	}

	for i := 1; i < totalSessions; i++ {
		codes[i] = createEnvASession()
	}
	var lastSandbox db.EnvironmentSandbox
	for i := 1; i < totalSessions; i++ {
		sbx, _, err := runner.EnsureSessionSandbox(ctx, codes[i])
		if err != nil {
			t.Fatalf("session %d EnsureSessionSandbox error = %v", i, err)
		}
		lastSandbox = sbx
		markSessionIdle(codes[i])
		if err := runner.QuiesceSessionSandbox(ctx, codes[i]); err != nil {
			t.Fatalf("session %d QuiesceSessionSandbox error = %v", i, err)
		}
		if i == 1 {
			provider.mu.Lock()
			sanitizedAfterFirstAuto := len(provider.sanitized)
			provider.mu.Unlock()
			if sanitizedAfterFirstAuto < 2 {
				t.Fatalf("expected automatic pool return via QuiesceSessionSandbox for session 1, sanitized=%d", sanitizedAfterFirstAuto)
			}
		}
	}
	if returned, err := runner.ReleaseSandboxToPool(ctx, lastSandbox); err != nil || !returned {
		t.Fatalf("last session ReleaseSandboxToPool returned=%v err=%v", returned, err)
	}

	provider.mu.Lock()
	createdCount := len(provider.created)
	sanitizedCount := len(provider.sanitized)
	provider.mu.Unlock()
	if createdCount > 2 {
		t.Fatalf("created %d underlying sandboxes for %d sessions, want <= 2 (10:1 reuse)", createdCount, totalSessions)
	}
	if sanitizedCount != totalSessions {
		t.Fatalf("sanitized %d times, want %d", sanitizedCount, totalSessions)
	}

	if _, err := app.db.ResolveFilestoreTokenScope(ctx, codes[0].OrganizationUUID, accountUUID, key.WorkspaceUUID.String(), wsExternalID, wsExternalID, firstFilesystemID, firstSandbox.UUID); err == nil {
		t.Fatal("returned sandbox UUID must be revoked from Filestore token scope immediately")
	}

	foreignEnvSession := createSession(t, app, `{"agent":`+quoteJSON(agent.ID)+`,"environment_id":`+quoteJSON(envB.ID)+`}`)
	sendSessionEvents(t, app, foreignEnvSession.ID, `{"events":[{"type":"user.message","content":[{"type":"text","text":"envB"}]}]}`, defaultTestKey)
	if _, err := runner.RunOnce(ctx, "dispatch-env-b"); err != nil {
		t.Fatal(err)
	}
	foreignCode, err := app.db.GetCodeSessionBySessionExternalID(ctx, key.WorkspaceUUID.String(), foreignEnvSession.ID)
	if err != nil {
		t.Fatal(err)
	}
	foreignSbx, _, err := runner.EnsureSessionSandbox(ctx, foreignCode)
	if err != nil {
		t.Fatal(err)
	}
	if *foreignSbx.ProviderSandboxID == *firstSandbox.ProviderSandboxID {
		t.Fatalf("cross-environment pool contamination: envB reused envA sandbox %s", *foreignSbx.ProviderSandboxID)
	}

	poolKey := db.SandboxPoolKey{
		OrganizationUUID:  codes[0].OrganizationUUID,
		WorkspaceUUID:     codes[0].WorkspaceUUID,
		EnvironmentUUID:   codes[0].EnvironmentUUID,
		Template:          "pool-test-template",
		NetworkPolicyHash: environments.NetworkPolicyHash(e2bruntime.Resolution{Template: "pool-test-template", AllowInternetAccess: true}),
	}
	var idlePoolCount int
	if err := app.pool.QueryRow(ctx, `SELECT count(*) FROM environment_sandbox_pool WHERE organization_uuid = $1 AND workspace_uuid = $2 AND environment_uuid = $3 AND template = $4 AND network_policy_hash = $5 AND state = 'idle_paused'`,
		poolKey.OrganizationUUID, poolKey.WorkspaceUUID, poolKey.EnvironmentUUID, poolKey.Template, poolKey.NetworkPolicyHash).Scan(&idlePoolCount); err != nil {
		t.Fatal(err)
	}
	if idlePoolCount == 0 {
		t.Fatal("expected at least one idle_paused pool entry before multi-tenant isolation assertions")
	}
	createCreatingSandbox := func(t *testing.T, k db.SandboxPoolKey) string {
		t.Helper()
		now := time.Now().UTC()
		sbx, err := app.db.CreateEnvironmentSandbox(ctx, db.EnvironmentSandbox{
			UUID:                  uuid.NewString(),
			ExternalID:            "envsbx_iso_" + uuid.NewString()[:8],
			OrganizationUUID:      k.OrganizationUUID,
			WorkspaceUUID:         k.WorkspaceUUID,
			EnvironmentUUID:       k.EnvironmentUUID,
			EnvironmentExternalID: envA.ID,
			Provider:              "e2b",
			Template:              k.Template,
			State:                 "creating",
			Metadata:              []byte(`{}`),
			CreatedAt:             now,
			UpdatedAt:             now,
		})
		if err != nil {
			t.Fatalf("create creating sandbox for isolation test: %v", err)
		}
		return sbx.UUID
	}
	for _, mismatch := range []struct {
		name string
		key  db.SandboxPoolKey
	}{
		{"different_org", db.SandboxPoolKey{OrganizationUUID: uuid.NewString(), WorkspaceUUID: poolKey.WorkspaceUUID, EnvironmentUUID: poolKey.EnvironmentUUID, Template: poolKey.Template, NetworkPolicyHash: poolKey.NetworkPolicyHash}},
		{"different_workspace", db.SandboxPoolKey{OrganizationUUID: poolKey.OrganizationUUID, WorkspaceUUID: uuid.NewString(), EnvironmentUUID: poolKey.EnvironmentUUID, Template: poolKey.Template, NetworkPolicyHash: poolKey.NetworkPolicyHash}},
		{"different_environment", db.SandboxPoolKey{OrganizationUUID: poolKey.OrganizationUUID, WorkspaceUUID: poolKey.WorkspaceUUID, EnvironmentUUID: uuid.NewString(), Template: poolKey.Template, NetworkPolicyHash: poolKey.NetworkPolicyHash}},
		{"different_template", db.SandboxPoolKey{OrganizationUUID: poolKey.OrganizationUUID, WorkspaceUUID: poolKey.WorkspaceUUID, EnvironmentUUID: poolKey.EnvironmentUUID, Template: "other-template", NetworkPolicyHash: poolKey.NetworkPolicyHash}},
		{"different_network_policy", db.SandboxPoolKey{OrganizationUUID: poolKey.OrganizationUUID, WorkspaceUUID: poolKey.WorkspaceUUID, EnvironmentUUID: poolKey.EnvironmentUUID, Template: poolKey.Template, NetworkPolicyHash: "different-net-hash"}},
	} {
		t.Run(mismatch.name, func(t *testing.T) {
			candidateUUID := createCreatingSandbox(t, mismatch.key)
			_, hit, err := app.db.AcquirePooledSandbox(ctx, mismatch.key, candidateUUID)
			if err != nil {
				t.Fatal(err)
			}
			if hit {
				t.Fatalf("multi-tenant isolation violated for %s", mismatch.name)
			}
		})
	}
	t.Run("exact_5tuple_match_acquires_idle_sandbox", func(t *testing.T) {
		matchingUUID := createCreatingSandbox(t, poolKey)
		entry, hit, err := app.db.AcquirePooledSandbox(ctx, poolKey, matchingUUID)
		if err != nil {
			t.Fatal(err)
		}
		if !hit || entry.ProviderSandboxID == "" {
			t.Fatalf("expected exact 5-tuple match to acquire idle sandbox, got hit=%v entry=%+v", hit, entry)
		}
	})
}

func TestSandboxMillisecondAttributionIdentity(t *testing.T) {
	ctx := t.Context()
	app := newPayloadIntegrationApp(t, newFakeStore("attribution-identity"))
	agent := createAgent(t, app, `{"model":"claude-opus-4-6","name":"attr-agent"}`)
	env := createEnvironment(t, app, `{"name":"attr-env","config":{"type":"cloud","networking":{"type":"unrestricted"}}}`)
	sess := createSession(t, app, `{"agent":`+quoteJSON(agent.ID)+`,"environment_id":`+quoteJSON(env.ID)+`}`)
	codeID := launchLocalCodeSession(t, app, sess.ID)
	code, err := getCodeSession(app, ctx, codeID)
	if err != nil {
		t.Fatal(err)
	}
	var workUUID, workExternalID string
	if err := app.pool.QueryRow(ctx, `SELECT uuid, external_id FROM environment_work WHERE session_uuid = $1 LIMIT 1`, code.SessionUUID).Scan(&workUUID, &workExternalID); err != nil {
		t.Fatal(err)
	}
	if _, err := app.pool.Exec(ctx, `DELETE FROM environment_sandboxes WHERE work_uuid = $1`, workUUID); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	pid := "sbx_attr_identity"
	sbx, err := app.db.CreateEnvironmentSandbox(ctx, db.EnvironmentSandbox{
		UUID: uuid.NewString(), ExternalID: "envsbx_attr_" + uuid.NewString()[:8],
		OrganizationUUID: code.OrganizationUUID, WorkspaceUUID: code.WorkspaceUUID,
		EnvironmentUUID: code.EnvironmentUUID, EnvironmentExternalID: code.EnvironmentExternalID,
		WorkUUID: &workUUID, WorkExternalID: &workExternalID,
		Provider: "e2b", Template: "test", ProviderSandboxID: &pid,
		State: "creating", Metadata: []byte(`{}`), CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}

	steps := []struct {
		wait      time.Duration
		state     string
		phase     string
		withLease bool
	}{
		{40 * time.Millisecond, "running", db.SandboxPhaseIdleRunning, true},
		{35 * time.Millisecond, "running", db.SandboxPhaseToolExecuting, true},
		{35 * time.Millisecond, "running", db.SandboxPhasePortServing, true},
		{35 * time.Millisecond, "running", db.SandboxPhaseIdleRunning, true},
		{35 * time.Millisecond, "paused", db.SandboxPhasePaused, false},
		{35 * time.Millisecond, "stopping", db.SandboxPhaseStopping, false},
		{35 * time.Millisecond, "stopped", db.SandboxPhaseTerminal, false},
	}

	toolCallUUID := uuid.NewString()
	var totalDelta db.SandboxPhaseDelta
	for _, step := range steps {
		time.Sleep(step.wait)
		if step.phase == db.SandboxPhaseToolExecuting {
			if _, err := app.pool.Exec(ctx, `INSERT INTO sandbox_tool_calls (uuid, organization_uuid, workspace_uuid, code_session_uuid, sandbox_uuid, external_id, thread_id, worker_epoch, attempt, tool_name, input, state, deadline_at) VALUES ($1, $2, $3, $4, $5, 'tc_attr_1', 'root', 1, 1, 'bash', '{}'::jsonb, 'running', NOW() + interval '5 minutes')`, toolCallUUID, sbx.OrganizationUUID, sbx.WorkspaceUUID, code.UUID, sbx.UUID); err != nil {
				t.Fatal(err)
			}
		} else if step.phase == db.SandboxPhasePortServing {
			if _, err := app.pool.Exec(ctx, `UPDATE sandbox_tool_calls SET state = 'succeeded', finished_at = NOW() WHERE uuid = $1`, toolCallUUID); err != nil {
				t.Fatal(err)
			}
		}
		tr := db.SandboxPhaseTransition{
			OrganizationUUID: sbx.OrganizationUUID,
			WorkspaceUUID:    sbx.WorkspaceUUID,
			SandboxUUID:      sbx.UUID,
			NextState:        step.state,
			NextPhase:        step.phase,
		}
		if step.withLease {
			exp := time.Now().UTC().Add(20 * time.Second)
			tr.LeaseExpiresAt = &exp
		}
		delta, err := app.db.TransitionSandboxPhase(ctx, tr)
		if err != nil {
			t.Fatalf("transition to %s/%s failed: %v", step.state, step.phase, err)
		}
		totalDelta.PreparingMS += delta.PreparingMS
		totalDelta.ToolExecutingMS += delta.ToolExecutingMS
		totalDelta.PortServingMS += delta.PortServingMS
		totalDelta.IdleRunningMS += delta.IdleRunningMS
		totalDelta.PausedMS += delta.PausedMS
		totalDelta.StoppingMS += delta.StoppingMS
	}

	latest, err := app.db.GetEnvironmentSandboxByUUID(ctx, sbx.OrganizationUUID, sbx.WorkspaceUUID, sbx.UUID)
	if err != nil {
		t.Fatal(err)
	}
	if latest.StoppedAt == nil {
		t.Fatal("expected stopped_at to be populated on terminal transition")
	}
	if totalDelta.PreparingMS <= 0 || totalDelta.ToolExecutingMS <= 0 || totalDelta.PortServingMS <= 0 || totalDelta.IdleRunningMS <= 0 || totalDelta.PausedMS <= 0 || totalDelta.StoppingMS <= 0 {
		t.Fatalf("expected all 6 attribution buckets > 0, got %+v", totalDelta)
	}
	wallMS := latest.StoppedAt.Sub(latest.CreatedAt).Milliseconds()
	diff := wallMS - totalDelta.TotalMS()
	if diff < -10 || diff > 10 {
		t.Fatalf("attribution identity drift too large: wall_ms=%d attributed_total_ms=%d diff=%d delta=%+v", wallMS, totalDelta.TotalMS(), diff, totalDelta)
	}
}

func TestSandboxPoolReturnAndPauseRejectActiveToolCallRace(t *testing.T) {
	ctx := t.Context()
	app := newPayloadIntegrationApp(t, newFakeStore("pool-return-race"))
	agent := createAgent(t, app, `{"model":"claude-opus-4-6","name":"race-agent"}`)
	env := createEnvironment(t, app, `{"name":"race-env","config":{"type":"cloud","networking":{"type":"unrestricted"}}}`)
	sess := createSession(t, app, `{"agent":`+quoteJSON(agent.ID)+`,"environment_id":`+quoteJSON(env.ID)+`}`)
	codeID := launchLocalCodeSession(t, app, sess.ID)
	code, err := getCodeSession(app, ctx, codeID)
	if err != nil {
		t.Fatal(err)
	}
	var workUUID, workExternalID string
	if err := app.pool.QueryRow(ctx, `SELECT uuid, external_id FROM environment_work WHERE session_uuid = $1 LIMIT 1`, code.SessionUUID).Scan(&workUUID, &workExternalID); err != nil {
		t.Fatal(err)
	}
	if _, err := app.pool.Exec(ctx, `DELETE FROM environment_sandboxes WHERE work_uuid = $1`, workUUID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	pid := "sbx_race_guard"
	sbx, err := app.db.CreateEnvironmentSandbox(ctx, db.EnvironmentSandbox{
		UUID: uuid.NewString(), ExternalID: "envsbx_race_" + uuid.NewString()[:8],
		OrganizationUUID: code.OrganizationUUID, WorkspaceUUID: code.WorkspaceUUID,
		EnvironmentUUID: code.EnvironmentUUID, EnvironmentExternalID: code.EnvironmentExternalID,
		WorkUUID: &workUUID, WorkExternalID: &workExternalID,
		Provider: "e2b", Template: "test",
		State: "creating", Metadata: []byte(`{}`), CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	poolKey := db.SandboxPoolKey{
		OrganizationUUID: code.OrganizationUUID, WorkspaceUUID: code.WorkspaceUUID,
		EnvironmentUUID: code.EnvironmentUUID, Template: "test", NetworkPolicyHash: "net",
	}
	if reserved, _, err := app.db.TryReservePoolCreate(ctx, poolKey, sbx.UUID, 1, 1); err != nil || !reserved {
		t.Fatalf("reserve: %v %v", reserved, err)
	}
	if _, err := app.db.RegisterLeasedPoolSandbox(ctx, poolKey, pid, sbx.UUID); err != nil {
		t.Fatal(err)
	}
	if err := app.db.UpdateEnvironmentSandboxState(ctx, sbx.WorkspaceUUID, sbx.ExternalID, "running", &pid, nil, nil); err != nil {
		t.Fatal(err)
	}
	toolScope := db.SandboxToolCallScope{
		OrganizationUUID: code.OrganizationUUID,
		WorkspaceUUID:    code.WorkspaceUUID,
		CodeSessionID:    code.ExternalID,
		ThreadID:         "root",
		CallID:           "tool_race_1",
		WorkerEpoch:      code.CurrentWorkerEpoch,
	}
	if _, err := app.db.SubmitSandboxToolCall(ctx, db.SandboxToolCallSubmission{
		Scope:        toolScope,
		Tool:         "bash",
		Input:        []byte(`{"command":"sleep 1"}`),
		Timeout:      30 * time.Second,
		QueueTimeout: 30 * time.Second,
	}); err != nil {
		t.Fatalf("SubmitSandboxToolCall: %v", err)
	}

	if _, _, paused, err := app.db.TryPauseSandboxIfIdle(ctx, sbx.OrganizationUUID, sbx.WorkspaceUUID, sbx.UUID); err != nil || paused {
		t.Fatalf("TryPauseSandboxIfIdle must refuse while active tool call exists: paused=%v err=%v", paused, err)
	}
	if _, began, err := app.db.BeginSandboxPoolReturn(ctx, sbx.OrganizationUUID, sbx.WorkspaceUUID, sbx.UUID); err != nil || began {
		t.Fatalf("BeginSandboxPoolReturn must refuse while active tool call exists: began=%v err=%v", began, err)
	}
	if _, _, released, err := app.db.RetractAndReleaseSandboxToPool(ctx, sbx.OrganizationUUID, sbx.WorkspaceUUID, sbx.UUID, 4); err != nil || released {
		t.Fatalf("RetractAndReleaseSandboxToPool must refuse while active tool call exists: released=%v err=%v", released, err)
	}
	if _, err := app.db.CancelSandboxToolCall(ctx, toolScope); err != nil {
		t.Fatalf("CancelSandboxToolCall: %v", err)
	}
	if _, began, err := app.db.BeginSandboxPoolReturn(ctx, sbx.OrganizationUUID, sbx.WorkspaceUUID, sbx.UUID); err != nil || !began {
		t.Fatalf("BeginSandboxPoolReturn should succeed once tool calls complete: began=%v err=%v", began, err)
	}
	if _, _, released, err := app.db.RetractAndReleaseSandboxToPool(ctx, sbx.OrganizationUUID, sbx.WorkspaceUUID, sbx.UUID, 4); err != nil || !released {
		t.Fatalf("RetractAndReleaseSandboxToPool should succeed from pool_returning: released=%v err=%v", released, err)
	}
}

func TestSandboxAttributionAllPathsAndObserverParity(t *testing.T) {
	ctx := t.Context()
	app := newPayloadIntegrationApp(t, newFakeStore("attribution-all-paths"))

	var observerMu sync.Mutex
	var observed db.SandboxPhaseDelta
	var ignoreObserver atomic.Bool
	app.db.SetSandboxPhaseObserver(func(_ context.Context, delta db.SandboxPhaseDelta) {
		if ignoreObserver.Load() {
			return
		}
		observerMu.Lock()
		observed.PreparingMS += delta.PreparingMS
		observed.ToolExecutingMS += delta.ToolExecutingMS
		observed.PortServingMS += delta.PortServingMS
		observed.IdleRunningMS += delta.IdleRunningMS
		observed.PausedMS += delta.PausedMS
		observed.StoppingMS += delta.StoppingMS
		observerMu.Unlock()
	})
	defer app.db.SetSandboxPhaseObserver(nil)

	agent := createAgent(t, app, `{"model":"claude-opus-4-6","name":"attr-all-agent"}`)
	env := createEnvironment(t, app, `{"name":"attr-all-env","config":{"type":"cloud","networking":{"type":"unrestricted"}}}`)

	newSandbox := func(tag string, initialState string) (string, db.CodeSession, db.EnvironmentSandbox) {
		ignoreObserver.Store(true)
		sess := createSession(t, app, `{"agent":`+quoteJSON(agent.ID)+`,"environment_id":`+quoteJSON(env.ID)+`}`)
		codeID := launchLocalCodeSession(t, app, sess.ID)
		code, err := getCodeSession(app, ctx, codeID)
		if err != nil {
			t.Fatal(err)
		}
		var workUUID, workExternalID string
		if err := app.pool.QueryRow(ctx, `SELECT uuid, external_id FROM environment_work WHERE session_uuid = $1 LIMIT 1`, code.SessionUUID).Scan(&workUUID, &workExternalID); err != nil {
			t.Fatal(err)
		}
		if _, err := app.pool.Exec(ctx, `DELETE FROM environment_sandboxes WHERE work_uuid = $1`, workUUID); err != nil {
			t.Fatal(err)
		}
		ignoreObserver.Store(false)
		now := time.Now().UTC()
		pid := "sbx_" + tag + "_" + uuid.NewString()[:6]
		sbx, err := app.db.CreateEnvironmentSandbox(ctx, db.EnvironmentSandbox{
			UUID: uuid.NewString(), ExternalID: "envsbx_" + tag + "_" + uuid.NewString()[:6],
			OrganizationUUID: code.OrganizationUUID, WorkspaceUUID: code.WorkspaceUUID,
			EnvironmentUUID: code.EnvironmentUUID, EnvironmentExternalID: code.EnvironmentExternalID,
			WorkUUID: &workUUID, WorkExternalID: &workExternalID,
			Provider: "e2b", Template: "test", ProviderSandboxID: &pid,
			State: "creating", Metadata: []byte(`{}`), CreatedAt: now, UpdatedAt: now,
		})
		if err != nil {
			t.Fatal(err)
		}
		if initialState == "running" {
			time.Sleep(25 * time.Millisecond)
			if err := app.db.UpdateEnvironmentSandboxState(ctx, sbx.WorkspaceUUID, sbx.ExternalID, "running", &pid, nil, nil); err != nil {
				t.Fatal(err)
			}
		}
		return sess.ID, code, sbx
	}

	snapshotObserved := func() db.SandboxPhaseDelta {
		observerMu.Lock()
		defer observerMu.Unlock()
		return observed
	}

	_, _, sbxFail := newSandbox("fail", "creating")
	beforeFail := snapshotObserved()
	time.Sleep(40 * time.Millisecond)
	failMsg := "creation timed out"
	failedAt := time.Now().UTC()
	if err := app.db.UpdateEnvironmentSandboxState(ctx, sbxFail.WorkspaceUUID, sbxFail.ExternalID, "failed", sbxFail.ProviderSandboxID, &failMsg, &failedAt); err != nil {
		t.Fatal(err)
	}
	failRow, err := app.db.GetEnvironmentSandboxByUUID(ctx, sbxFail.OrganizationUUID, sbxFail.WorkspaceUUID, sbxFail.UUID)
	if err != nil {
		t.Fatal(err)
	}
	afterFail := snapshotObserved()
	if failRow.PhaseState != db.SandboxPhaseTerminal || afterFail.PreparingMS-beforeFail.PreparingMS < 30 {
		t.Fatalf("creating->failed lost preparing attribution: phase=%q delta=%d", failRow.PhaseState, afterFail.PreparingMS-beforeFail.PreparingMS)
	}

	sessDelID, _, sbxDel := newSandbox("del", "running")
	beforeDel := snapshotObserved()
	time.Sleep(40 * time.Millisecond)
	if _, err := app.db.DeleteSession(ctx, sbxDel.WorkspaceUUID, sessDelID); err != nil {
		t.Fatal(err)
	}
	midDelRow, err := app.db.GetEnvironmentSandboxByUUID(ctx, sbxDel.OrganizationUUID, sbxDel.WorkspaceUUID, sbxDel.UUID)
	if err != nil {
		t.Fatal(err)
	}
	midDelObserved := snapshotObserved()
	if midDelRow.PhaseState != db.SandboxPhaseStopping || midDelObserved.IdleRunningMS-beforeDel.IdleRunningMS < 30 {
		t.Fatalf("DeleteSession BeginRemovalStop must settle prior phase and enter stopping: phase=%q idle_delta=%d", midDelRow.PhaseState, midDelObserved.IdleRunningMS-beforeDel.IdleRunningMS)
	}
	time.Sleep(35 * time.Millisecond)
	if completed, err := app.db.CompleteSandboxReclamation(ctx, db.SandboxReclaimTarget{
		OrganizationUUID: sbxDel.OrganizationUUID, WorkspaceUUID: sbxDel.WorkspaceUUID, SandboxUUID: sbxDel.UUID,
	}); err != nil || !completed {
		t.Fatalf("CompleteSandboxReclamation del: completed=%v err=%v", completed, err)
	}
	delRow, err := app.db.GetEnvironmentSandboxByUUID(ctx, sbxDel.OrganizationUUID, sbxDel.WorkspaceUUID, sbxDel.UUID)
	if err != nil {
		t.Fatal(err)
	}
	afterDel := snapshotObserved()
	if delRow.PhaseState != db.SandboxPhaseTerminal || afterDel.StoppingMS-midDelObserved.StoppingMS < 25 {
		t.Fatalf("DeleteSession->FinishStop lost stopping attribution: phase=%q stopping_delta=%d", delRow.PhaseState, afterDel.StoppingMS-midDelObserved.StoppingMS)
	}

	_, codeTerm, sbxTerm := newSandbox("term", "running")
	beforeTerm := snapshotObserved()
	time.Sleep(40 * time.Millisecond)
	if err := app.db.TerminateManagedAgentCodeSession(ctx, codeTerm.OrganizationUUID, codeTerm.WorkspaceUUID, codeTerm.ExternalID); err != nil {
		t.Fatal(err)
	}
	midTermRow, err := app.db.GetEnvironmentSandboxByUUID(ctx, sbxTerm.OrganizationUUID, sbxTerm.WorkspaceUUID, sbxTerm.UUID)
	if err != nil {
		t.Fatal(err)
	}
	midTermObserved := snapshotObserved()
	if midTermRow.PhaseState != db.SandboxPhaseStopping || midTermObserved.IdleRunningMS-beforeTerm.IdleRunningMS < 30 {
		t.Fatalf("TerminateManagedAgentCodeSession must settle prior phase and enter stopping: phase=%q idle_delta=%d", midTermRow.PhaseState, midTermObserved.IdleRunningMS-beforeTerm.IdleRunningMS)
	}
	time.Sleep(35 * time.Millisecond)
	if completed, err := app.db.CompleteSandboxReclamation(ctx, db.SandboxReclaimTarget{
		OrganizationUUID: sbxTerm.OrganizationUUID, WorkspaceUUID: sbxTerm.WorkspaceUUID, SandboxUUID: sbxTerm.UUID,
	}); err != nil || !completed {
		t.Fatalf("CompleteSandboxReclamation term: completed=%v err=%v", completed, err)
	}
	termRow, err := app.db.GetEnvironmentSandboxByUUID(ctx, sbxTerm.OrganizationUUID, sbxTerm.WorkspaceUUID, sbxTerm.UUID)
	if err != nil {
		t.Fatal(err)
	}
	afterTerm := snapshotObserved()
	if termRow.PhaseState != db.SandboxPhaseTerminal || afterTerm.StoppingMS-midTermObserved.StoppingMS < 25 {
		t.Fatalf("Terminate->FinishStop lost stopping attribution: phase=%q stopping_delta=%d", termRow.PhaseState, afterTerm.StoppingMS-midTermObserved.StoppingMS)
	}

	wallTotal := failRow.StoppedAt.Sub(failRow.CreatedAt).Milliseconds() + delRow.StoppedAt.Sub(delRow.CreatedAt).Milliseconds() + termRow.StoppedAt.Sub(termRow.CreatedAt).Milliseconds()
	observedTotal := afterTerm.TotalMS()
	if diff := wallTotal - observedTotal; diff < -30 || diff > 30 {
		t.Fatalf("OTel observer total (%d ms) drifted from wall total (%d ms, diff=%d): observed=%+v", observedTotal, wallTotal, diff, afterTerm)
	}
}
