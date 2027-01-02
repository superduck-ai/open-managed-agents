//go:build integration || e2e || e2b_integration

package tests

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/environments"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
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
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(ctrl.server.Close)
	ctrl.provider = e2bruntime.NewProvider(config.E2BConfig{
		APIKey: "e2b_0000000000000000000000000000000000000000", APIURL: ctrl.server.URL, SandboxTimeout: 20 * time.Second,
	})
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

func createTestWorkSandbox(t *testing.T, ctx context.Context, app *testApp, agentID, envID, state, providerID string) (string, db.CodeSession, db.EnvironmentSandbox) {
	t.Helper()
	sess := createSession(t, app, `{"agent":`+quoteJSON(agentID)+`,"environment_id":`+quoteJSON(envID)+`}`)
	code, err := getCodeSession(app, ctx, launchLocalCodeSession(t, app, sess.ID))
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
		UUID: uuid.NewString(), ExternalID: "envsbx_" + uuid.NewString()[:12],
		OrganizationUUID: code.OrganizationUUID, WorkspaceUUID: code.WorkspaceUUID,
		EnvironmentUUID: code.EnvironmentUUID, EnvironmentExternalID: code.EnvironmentExternalID,
		WorkUUID: &workUUID, WorkExternalID: &workExternalID,
		Provider: "e2b", Template: "test", ProviderSandboxID: &providerID,
		State: state, Metadata: []byte(`{}`), CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	return sess.ID, code, sbx
}

func querySandboxStateAndReason(t *testing.T, ctx context.Context, app *testApp, sandboxUUID string) (string, string) {
	t.Helper()
	var state, reason string
	if err := app.pool.QueryRow(ctx, `SELECT state, COALESCE(stop_reason, '') FROM environment_sandboxes WHERE uuid = $1`, sandboxUUID).Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	return state, reason
}

func addPhaseDelta(dst *db.SandboxPhaseDelta, src db.SandboxPhaseDelta) {
	dst.PreparingMS += src.PreparingMS
	dst.ToolExecutingMS += src.ToolExecutingMS
	dst.PortServingMS += src.PortServingMS
	dst.IdleRunningMS += src.IdleRunningMS
	dst.PausedMS += src.PausedMS
	dst.StoppingMS += src.StoppingMS
}

func TestSandboxOrphanCounterexamples(t *testing.T) {
	ctx := t.Context()
	app := newPayloadIntegrationApp(t, newFakeStore("orphan-counterexamples"))
	ctrl := newFakeE2BControlServer(t)
	agent := createAgent(t, app, `{"model":"claude-opus-4-6","name":"orphan-agent"}`)
	env := createEnvironment(t, app, `{"name":"orphan-env","config":{"type":"cloud","networking":{"type":"unrestricted"}}}`)
	newLifecycle := func(dryRun bool) *environments.SandboxLifecycle {
		return environments.NewSandboxLifecycle(app.db, ctrl.provider, config.SandboxLifecycleConfig{Enabled: true, DryRun: dryRun, IdleTimeout: 15 * time.Minute}, nil)
	}

	t.Run("CE1_deleted_session_cannot_transition_to_running", func(t *testing.T) {
		_, code, sbx := createTestWorkSandbox(t, ctx, app, agent.ID, env.ID, "creating", "sbx_ce1_deleted")
		if _, err := app.pool.Exec(ctx, `UPDATE sessions SET deleted_at = NOW() WHERE uuid = $1`, code.SessionUUID); err != nil {
			t.Fatal(err)
		}
		if err := app.db.UpdateEnvironmentSandboxState(ctx, sbx.WorkspaceUUID, sbx.ExternalID, "running", sbx.ProviderSandboxID, nil, nil); err != nil {
			t.Fatal(err)
		}
		if state, _ := querySandboxStateAndReason(t, ctx, app, sbx.UUID); state == "running" {
			t.Fatal("deleted session sandbox transitioned to running")
		}
	})

	t.Run("CE2_CE3_failed_kill_stays_stopping_and_sweep_recovers", func(t *testing.T) {
		_, _, sbx := createTestWorkSandbox(t, ctx, app, agent.ID, env.ID, "running", "sbx_ce2_fail_kill")
		if _, err := app.db.MarkEnvironmentSandboxStopping(ctx, sbx.WorkspaceUUID, sbx.ExternalID, "work_stopped", sbx.ProviderSandboxID, nil); err != nil {
			t.Fatal(err)
		}
		ctrl.setFailKill(true)
		lifecycle := newLifecycle(false)
		target := db.SandboxReclaimTarget{OrganizationUUID: sbx.OrganizationUUID, WorkspaceUUID: sbx.WorkspaceUUID, SandboxUUID: sbx.UUID, ProviderSandboxID: *sbx.ProviderSandboxID, Reclaiming: true}
		if err := lifecycle.Reclaim(ctx, target); err == nil {
			t.Fatal("expected Reclaim to fail while provider Kill returns 500")
		}
		if state, _ := querySandboxStateAndReason(t, ctx, app, sbx.UUID); state != "stopping" {
			t.Fatalf("state after failed Kill = %q, want stopping", state)
		}
		ctrl.setFailKill(false)
		if err := lifecycle.Reclaim(ctx, target); err != nil {
			t.Fatalf("retry Reclaim failed: %v", err)
		}
		if state, _ := querySandboxStateAndReason(t, ctx, app, sbx.UUID); state != "stopped" {
			t.Fatalf("state after retry Kill = %q, want stopped", state)
		}
	})

	t.Run("CE4_stale_creating_orphan_reclaimed_even_when_dry_run_true", func(t *testing.T) {
		_, _, sbx := createTestWorkSandbox(t, ctx, app, agent.ID, env.ID, "creating", "sbx_ce4_stale_creating")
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
		if err := newLifecycle(true).Reclaim(ctx, *matched); err != nil {
			t.Fatalf("orphan reclaim under dry_run failed: %v", err)
		}
		if state, _ := querySandboxStateAndReason(t, ctx, app, sbx.UUID); ctrl.killsFor("sbx_ce4_stale_creating") != 1 || state != "stopped" {
			t.Fatalf("kills=%d state=%q, want 1/stopped", ctrl.killsFor("sbx_ce4_stale_creating"), state)
		}
	})

	t.Run("CE5_code_session_termination_marks_sandbox_stopping_in_same_tx", func(t *testing.T) {
		_, code, sbx := createTestWorkSandbox(t, ctx, app, agent.ID, env.ID, "running", "sbx_ce5_terminated")
		if err := app.db.TerminateManagedAgentCodeSession(ctx, code.OrganizationUUID, code.WorkspaceUUID, code.ExternalID); err != nil {
			t.Fatal(err)
		}
		if state, reason := querySandboxStateAndReason(t, ctx, app, sbx.UUID); state != "stopping" || reason != "code_session_terminated" {
			t.Fatalf("state=%q stop_reason=%q, want stopping/code_session_terminated", state, reason)
		}
		if err := newLifecycle(false).Reclaim(ctx, db.SandboxReclaimTarget{
			OrganizationUUID: sbx.OrganizationUUID, WorkspaceUUID: sbx.WorkspaceUUID, SandboxUUID: sbx.UUID, ProviderSandboxID: "sbx_ce5_terminated", Reclaiming: true,
		}); err != nil || ctrl.killsFor("sbx_ce5_terminated") != 1 {
			t.Fatalf("reclaim err=%v kills=%d", err, ctrl.killsFor("sbx_ce5_terminated"))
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
	handler := codesessions.NewHandler(app.cfg, newCodeSessionService(app, nil, nil).WithSandboxProvisioner(provisioner), app.sandboxTimeouts, nil)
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

	submitResp := doSessionRequest(t, app, http.MethodPost, "/v2/ccr-sessions/"+worker.ExternalID+"/threads/root/tool-calls", strings.NewReader(`{"call_id":"call_1","tool":"bash","input":{"command":"echo ok"}}`), token, false)
	var submitted struct {
		CallUUID string `json:"call_uuid"`
	}
	decodeJSON(t, submitResp.Body, &submitted)
	submitResp.Body.Close()
	if submitResp.StatusCode != http.StatusAccepted || len(app.sandboxTimeouts.calls) != 0 {
		t.Fatalf("submit status=%d calls=%d, want 202/0", submitResp.StatusCode, len(app.sandboxTimeouts.calls))
	}

	sandboxToken, err := app.credentials.IssueSandbox(codesessions.SessionCredentialIdentity{
		SessionID: worker.ExternalID, PublicSessionID: worker.SessionExternalID, AgentID: "agent_test", AgentVersion: 1,
		OrganizationUUID: worker.OrganizationUUID, WorkspaceUUID: worker.WorkspaceUUID, AccountEmail: "sandbox@test.local",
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
	if eventResp.StatusCode != http.StatusOK || len(app.sandboxTimeouts.calls) != 1 {
		t.Fatalf("started status=%d calls=%d, want 200/1", eventResp.StatusCode, len(app.sandboxTimeouts.calls))
	}
	latest, err := app.db.GetEnvironmentSandboxByUUID(ctx, sbx.OrganizationUUID, sbx.WorkspaceUUID, sbx.UUID)
	if err != nil || latest.PhaseState != db.SandboxPhaseToolExecuting || latest.LeaseExpiresAt == nil {
		t.Fatalf("phase=%q lease=%v err=%v", latest.PhaseState, latest.LeaseExpiresAt, err)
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
	for deadline := time.Now().Add(3 * time.Second); provisioner.quiesce.Load() == 0 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if provisioner.quiesce.Load() != 1 {
		t.Fatalf("QuiesceSessionSandbox calls = %d, want 1", provisioner.quiesce.Load())
	}
}

func TestSandboxMillisecondAttributionIdentity(t *testing.T) {
	ctx := t.Context()
	app := newPayloadIntegrationApp(t, newFakeStore("attribution-identity"))
	agent := createAgent(t, app, `{"model":"claude-opus-4-6","name":"attr-agent"}`)
	env := createEnvironment(t, app, `{"name":"attr-env","config":{"type":"cloud","networking":{"type":"unrestricted"}}}`)
	_, code, sbx := createTestWorkSandbox(t, ctx, app, agent.ID, env.ID, "creating", "sbx_attr_identity")

	toolCallUUID := uuid.NewString()
	var totalDelta db.SandboxPhaseDelta
	for _, step := range []struct {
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
	} {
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
		tr := db.SandboxPhaseTransition{OrganizationUUID: sbx.OrganizationUUID, WorkspaceUUID: sbx.WorkspaceUUID, SandboxUUID: sbx.UUID, NextState: step.state, NextPhase: step.phase}
		if step.withLease {
			exp := time.Now().UTC().Add(20 * time.Second)
			tr.LeaseExpiresAt = &exp
		}
		delta, err := app.db.TransitionSandboxPhase(ctx, tr)
		if err != nil {
			t.Fatalf("transition %s/%s: %v", step.state, step.phase, err)
		}
		addPhaseDelta(&totalDelta, delta)
	}

	latest, err := app.db.GetEnvironmentSandboxByUUID(ctx, sbx.OrganizationUUID, sbx.WorkspaceUUID, sbx.UUID)
	if err != nil || latest.StoppedAt == nil {
		t.Fatalf("latest=%+v err=%v", latest, err)
	}
	if totalDelta.PreparingMS <= 0 || totalDelta.ToolExecutingMS <= 0 || totalDelta.PortServingMS <= 0 || totalDelta.IdleRunningMS <= 0 || totalDelta.PausedMS <= 0 || totalDelta.StoppingMS <= 0 {
		t.Fatalf("expected all 6 attribution buckets > 0, got %+v", totalDelta)
	}
	wallMS := latest.StoppedAt.Sub(latest.CreatedAt).Milliseconds()
	if diff := wallMS - totalDelta.TotalMS(); diff < -10 || diff > 10 {
		t.Fatalf("attribution drift: wall_ms=%d total_ms=%d diff=%d delta=%+v", wallMS, totalDelta.TotalMS(), diff, totalDelta)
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
		addPhaseDelta(&observed, delta)
		observerMu.Unlock()
	})
	defer app.db.SetSandboxPhaseObserver(nil)

	agent := createAgent(t, app, `{"model":"claude-opus-4-6","name":"attr-all-agent"}`)
	env := createEnvironment(t, app, `{"name":"attr-all-env","config":{"type":"cloud","networking":{"type":"unrestricted"}}}`)
	newSandbox := func(tag string, startRunning bool) (string, db.CodeSession, db.EnvironmentSandbox) {
		ignoreObserver.Store(true)
		sessID, code, sbx := createTestWorkSandbox(t, ctx, app, agent.ID, env.ID, "creating", "sbx_"+tag+"_"+uuid.NewString()[:6])
		ignoreObserver.Store(false)
		if startRunning {
			time.Sleep(25 * time.Millisecond)
			if err := app.db.UpdateEnvironmentSandboxState(ctx, sbx.WorkspaceUUID, sbx.ExternalID, "running", sbx.ProviderSandboxID, nil, nil); err != nil {
				t.Fatal(err)
			}
		}
		return sessID, code, sbx
	}
	snapshot := func() db.SandboxPhaseDelta {
		observerMu.Lock()
		defer observerMu.Unlock()
		return observed
	}

	_, _, sbxFail := newSandbox("fail", false)
	beforeFail := snapshot()
	time.Sleep(40 * time.Millisecond)
	failMsg, failedAt := "creation timed out", time.Now().UTC()
	if err := app.db.UpdateEnvironmentSandboxState(ctx, sbxFail.WorkspaceUUID, sbxFail.ExternalID, "failed", sbxFail.ProviderSandboxID, &failMsg, &failedAt); err != nil {
		t.Fatal(err)
	}
	failRow, err := app.db.GetEnvironmentSandboxByUUID(ctx, sbxFail.OrganizationUUID, sbxFail.WorkspaceUUID, sbxFail.UUID)
	if err != nil || failRow.PhaseState != db.SandboxPhaseTerminal || snapshot().PreparingMS-beforeFail.PreparingMS < 30 {
		t.Fatalf("creating->failed attribution: phase=%q delta=%d err=%v", failRow.PhaseState, snapshot().PreparingMS-beforeFail.PreparingMS, err)
	}
	wallTotal := failRow.StoppedAt.Sub(failRow.CreatedAt).Milliseconds()

	for _, tc := range []struct {
		tag    string
		action func(sessID string, code db.CodeSession, sbx db.EnvironmentSandbox) error
	}{
		{"del", func(sessID string, _ db.CodeSession, sbx db.EnvironmentSandbox) error {
			_, err := app.db.DeleteSession(ctx, sbx.WorkspaceUUID, sessID)
			return err
		}},
		{"term", func(_ string, code db.CodeSession, _ db.EnvironmentSandbox) error {
			return app.db.TerminateManagedAgentCodeSession(ctx, code.OrganizationUUID, code.WorkspaceUUID, code.ExternalID)
		}},
	} {
		sessID, code, sbx := newSandbox(tc.tag, true)
		before := snapshot()
		time.Sleep(40 * time.Millisecond)
		if err := tc.action(sessID, code, sbx); err != nil {
			t.Fatal(err)
		}
		midRow, err := app.db.GetEnvironmentSandboxByUUID(ctx, sbx.OrganizationUUID, sbx.WorkspaceUUID, sbx.UUID)
		midObs := snapshot()
		if err != nil || midRow.PhaseState != db.SandboxPhaseStopping || midObs.IdleRunningMS-before.IdleRunningMS < 30 {
			t.Fatalf("%s stop attribution: phase=%q idle=%d err=%v", tc.tag, midRow.PhaseState, midObs.IdleRunningMS-before.IdleRunningMS, err)
		}
		time.Sleep(35 * time.Millisecond)
		if completed, err := app.db.CompleteSandboxReclamation(ctx, db.SandboxReclaimTarget{
			OrganizationUUID: sbx.OrganizationUUID, WorkspaceUUID: sbx.WorkspaceUUID, SandboxUUID: sbx.UUID,
		}); err != nil || !completed {
			t.Fatalf("%s CompleteSandboxReclamation: completed=%v err=%v", tc.tag, completed, err)
		}
		finalRow, err := app.db.GetEnvironmentSandboxByUUID(ctx, sbx.OrganizationUUID, sbx.WorkspaceUUID, sbx.UUID)
		if err != nil || finalRow.PhaseState != db.SandboxPhaseTerminal || snapshot().StoppingMS-midObs.StoppingMS < 25 {
			t.Fatalf("%s finish attribution: phase=%q stopping=%d err=%v", tc.tag, finalRow.PhaseState, snapshot().StoppingMS-midObs.StoppingMS, err)
		}
		wallTotal += finalRow.StoppedAt.Sub(finalRow.CreatedAt).Milliseconds()
	}

	if obs := snapshot(); wallTotal-obs.TotalMS() < -30 || wallTotal-obs.TotalMS() > 30 {
		t.Fatalf("OTel observer total (%d ms) drifted from wall total (%d ms): observed=%+v", obs.TotalMS(), wallTotal, obs)
	}
}
