//go:build integration

package environments

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/sandboxruntime"
)

type pauseRaceProvider struct {
	schedulingProvider
	pause func() error
	renew func() error
}

func (p *pauseRaceProvider) Pause(context.Context, string) error { return p.pause() }
func (p *pauseRaceProvider) SetTimeout(context.Context, string, time.Duration) error {
	return p.renew()
}

func pauseFixture(t *testing.T, pooled bool) (*Runner, *pauseRaceProvider, db.CodeSession, db.EnvironmentSandbox) {
	t.Helper()
	database := preparationTestDatabase(t)
	work := preparationTestWork(t, database)
	ctx := t.Context()
	code := db.CodeSession{ExternalID: "cse_pause", OrganizationUUID: work.OrganizationUUID, WorkspaceUUID: work.WorkspaceUUID, SessionUUID: work.SessionUUID, EnvironmentExternalID: work.EnvironmentExternalID}
	if _, err := database.SQLDB().ExecContext(ctx, `INSERT INTO code_sessions(external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,environment_uuid,environment_external_id,worker_status) SELECT $1,organization_uuid,workspace_uuid,uuid,external_id,environment_uuid,environment_external_id,'running' FROM sessions WHERE uuid=$2`, code.ExternalID, work.SessionUUID); err != nil {
		t.Fatal(err)
	}
	p := new(pauseRaceProvider)
	r := schedulingRunner(database, &p.schedulingProvider, 1)
	r.provider = p
	r.cfg.SandboxLifecycle.PoolEnabled = pooled
	sandbox := createPreparationRecord(t, database, work, nil)
	if err := scheduleSandbox(ctx, r, work, &sandbox); err != nil {
		t.Fatal(err)
	}
	return r, p, code, sandbox
}

func TestPauseKillFailureRemainsReclaimable(t *testing.T) {
	for _, pooled := range []bool{false, true} {
		r, p, code, sandbox := pauseFixture(t, pooled)
		p.pause = func() error { return sandboxruntime.ErrSandboxNotFound }
		p.killErr = errors.New("temporary kill failure")
		ctx := t.Context()
		if err := r.QuiesceSessionSandbox(ctx, code); err == nil {
			t.Error("expected failed pause")
		}
		latest, err := r.db.GetEnvironmentSandboxByUUID(ctx, code.OrganizationUUID, code.WorkspaceUUID, sandbox.UUID)
		if err != nil || latest.State != "stopping" || latest.StopReason == nil || *latest.StopReason != "pause_failed" || len(p.kills) != 1 {
			t.Errorf("pooled=%t state=%s kills=%d err=%v", pooled, latest.State, len(p.kills), err)
			continue
		}
		if _, err := r.db.GetResumableEnvironmentSandboxForCodeSession(ctx, code.ExternalID); !errors.Is(err, db.ErrNotFound) {
			t.Fatalf("resumable: %v", err)
		}
		if pooled {
			entry, _, err := r.db.GetSandboxPoolEntryByUUID(ctx, code.OrganizationUUID, code.WorkspaceUUID, *sandbox.PoolEntryUUID)
			if err != nil || entry.State != "draining" || entry.LeasedSandboxUUID != nil {
				t.Fatalf("pool=%s err=%v", entry.State, err)
			}
		}
		target, ok, err := r.db.BeginSandboxReclamation(ctx, db.SandboxReclaimTarget{OrganizationUUID: code.OrganizationUUID, WorkspaceUUID: code.WorkspaceUUID, SandboxUUID: sandbox.UUID}, time.Now(), false)
		if err != nil || !ok {
			t.Fatalf("retry: %t %v", ok, err)
		}
		p.killErr = nil
		if err := p.Kill(ctx, target.ProviderSandboxID); err != nil {
			t.Fatal(err)
		}
		if done, err := r.db.CompleteSandboxReclamation(ctx, target); err != nil || !done {
			t.Fatalf("complete: %t %v", done, err)
		}
	}
}

func TestRenewRetriesAfterConcurrentPause(t *testing.T) {
	r, p, code, sandbox := pauseFixture(t, true)
	frozen := false
	calls := 0
	p.pause = func() error { frozen = true; return nil }
	p.renew = func() error {
		calls++
		frozen = false
		if calls == 1 {
			return r.QuiesceSessionSandbox(t.Context(), code)
		}
		return nil
	}
	if _, err := r.renewSessionSandbox(t.Context(), &sandbox); err != nil {
		t.Fatal(err)
	}
	latest, err := r.db.GetResumableEnvironmentSandboxForCodeSession(t.Context(), code.ExternalID)
	if err != nil || frozen || calls != 2 || latest.State != "running" || latest.LeaseExpiresAt == nil {
		t.Fatalf("state=%s frozen=%t calls=%d err=%v", latest.State, frozen, calls, err)
	}
}

func TestPauseFailureRechecksOwnershipAndActivity(t *testing.T) {
	for _, scenario := range []string{"running", "stopping", "stopped", "pending tool", "new pause", "lost lease"} {
		t.Run(scenario, func(t *testing.T) {
			r, p, code, sandbox := pauseFixture(t, true)
			ctx := t.Context()
			called := false
			p.pause = func() error {
				called = true
				var err error
				switch scenario {
				case "pending tool":
					_, err = r.db.SQLDB().ExecContext(ctx, `INSERT INTO sandbox_tool_calls(organization_uuid,workspace_uuid,code_session_uuid,external_id,thread_id,worker_epoch,tool_name,state,deadline_at,sandbox_uuid)
					   SELECT organization_uuid,workspace_uuid,uuid,'call_race','root',1,'bash','pending',NOW()+interval '1 minute',$2 FROM code_sessions WHERE external_id=$1`, code.ExternalID, sandbox.UUID)
				case "new pause":
					_, err = r.db.SQLDB().ExecContext(ctx, `UPDATE environment_sandboxes SET phase_started_at=phase_started_at+interval '1 second' WHERE uuid=$1`, sandbox.UUID)
				case "lost lease":
					_, err = r.db.SQLDB().ExecContext(ctx, `UPDATE environment_sandbox_pool SET leased_sandbox_uuid=gen_random_uuid() WHERE uuid=$1`, *sandbox.PoolEntryUUID)
				default:
					_, err = r.db.SQLDB().ExecContext(ctx, `UPDATE environment_sandboxes SET state=$1, pause_pending_until=NULL WHERE uuid=$2`, scenario, sandbox.UUID)
				}
				if err != nil {
					t.Fatal(err)
				}
				return sandboxruntime.ErrSandboxNotFound
			}
			err := r.QuiesceSessionSandbox(ctx, code)
			if scenario == "pending tool" {
				if !errors.Is(err, sandboxruntime.ErrSandboxNotFound) || !called || len(p.kills) != 1 {
					t.Fatalf("pause=%t kills=%v err=%v", called, p.kills, err)
				}
				entry, found, err := r.db.GetSandboxPoolEntryByUUID(ctx, code.OrganizationUUID, code.WorkspaceUUID, *sandbox.PoolEntryUUID)
				if err != nil || !found || entry.State != "destroyed" {
					t.Fatalf("state=%s err=%v", entry.State, err)
				}
				row, err := r.db.GetEnvironmentSandboxByUUID(ctx, code.OrganizationUUID, code.WorkspaceUUID, sandbox.UUID)
				if err != nil || row.State != "stopped" || row.StopReason == nil || *row.StopReason != "pause_failed" || row.PausePending {
					t.Fatalf("state=%s reason=%v pending=%t err=%v", row.State, row.StopReason, row.PausePending, err)
				}
				return
			}
			if err != nil || !called || len(p.kills) != 0 {
				t.Fatalf("pause=%t kills=%v err=%v", called, p.kills, err)
			}
			entry, found, err := r.db.GetSandboxPoolEntryByUUID(ctx, code.OrganizationUUID, code.WorkspaceUUID, *sandbox.PoolEntryUUID)
			if err != nil || !found || entry.State != "leased" {
				t.Fatalf("state=%s err=%v", entry.State, err)
			}
			row, err := r.db.GetEnvironmentSandboxByUUID(ctx, code.OrganizationUUID, code.WorkspaceUUID, sandbox.UUID)
			if err != nil || row.StopReason != nil || row.PausePending != (scenario == "new pause") {
				t.Fatalf("state=%s reason=%v pending=%t err=%v", row.State, row.StopReason, row.PausePending, err)
			}
		})
	}
}

func TestRenewDuringPauseCannotRecordFalseLease(t *testing.T) {
	r, p, code, sandbox := pauseFixture(t, true)
	ctx := t.Context()
	wakeErr := errors.New("wake failed")
	calls := 0
	p.renew = func() error { calls++; return wakeErr }
	p.pause = func() error {
		current, err := r.db.GetResumableEnvironmentSandboxForCodeSession(ctx, code.ExternalID)
		if err != nil || !current.PausePending {
			t.Fatalf("pause pending=%t err=%v", current.PausePending, err)
		}
		if ok, err := r.ReleaseSandboxToPool(ctx, current); ok || err != nil {
			t.Fatalf("return during pause: %t %v", ok, err)
		}
		if ok, err := r.db.BeginSandboxDestruction(ctx, current, "pool_evicted"); ok || err != nil {
			t.Fatalf("eviction during pause: %t %v", ok, err)
		}
		short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		if _, err := r.renewSessionSandbox(short, &current); !errors.Is(err, context.DeadlineExceeded) || calls != 0 {
			t.Fatalf("early wake calls=%d err=%v", calls, err)
		}
		return nil
	}
	if err := r.QuiesceSessionSandbox(ctx, code); err != nil {
		t.Fatal(err)
	}
	current, err := r.db.GetResumableEnvironmentSandboxForCodeSession(ctx, code.ExternalID)
	if err != nil || current.PausePending {
		t.Fatalf("pause pending=%t err=%v", current.PausePending, err)
	}
	if _, err := r.renewSessionSandbox(ctx, &current); !errors.Is(err, wakeErr) || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	after, err := r.db.GetEnvironmentSandboxByUUID(ctx, code.OrganizationUUID, code.WorkspaceUUID, sandbox.UUID)
	if err != nil || after.State != "paused" || after.LeaseExpiresAt != nil {
		t.Fatalf("state=%s lease=%v err=%v", after.State, after.LeaseExpiresAt, err)
	}
}

func TestRenewAfterAbandonedPause(t *testing.T) {
	r, p, code, sandbox := pauseFixture(t, false)
	ctx := t.Context()
	if _, _, paused, err := r.db.TryPauseSandboxIfIdle(ctx, code.OrganizationUUID, code.WorkspaceUUID, sandbox.UUID); err != nil || !paused {
		t.Fatalf("pause %t %v", paused, err)
	}
	pending, err := r.db.GetResumableEnvironmentSandboxForCodeSession(ctx, code.ExternalID)
	if err != nil || !pending.PausePending {
		t.Fatalf("pending %t %v", pending.PausePending, err)
	}
	if _, err := r.db.SQLDB().ExecContext(ctx, `UPDATE environment_sandboxes SET pause_pending_until=NOW()-interval '1 second' WHERE uuid=$1`, sandbox.UUID); err != nil {
		t.Fatal(err)
	}
	calls := 0
	p.renew = func() error { calls++; return nil }
	renewedAt, err := r.renewSessionSandbox(ctx, &pending)
	if err != nil || calls != 1 || pending.State != "running" || pending.PausePending || pending.LeaseExpiresAt == nil || !pending.LeaseExpiresAt.Equal(renewedAt.Add(r.sandboxTimeout())) {
		t.Fatalf("returned lease: state=%s pending=%t expires=%v calls=%d err=%v", pending.State, pending.PausePending, pending.LeaseExpiresAt, calls, err)
	}
	row, err := r.db.GetResumableEnvironmentSandboxForCodeSession(ctx, code.ExternalID)
	if err != nil || row.State != "running" || row.LeaseExpiresAt == nil {
		t.Fatalf("state=%s lease=%v err=%v", row.State, row.LeaseExpiresAt, err)
	}
}

func TestPauseDestructionRollsBackWhenDrainMisses(t *testing.T) {
	r, p, code, sandbox := pauseFixture(t, true)
	ctx := t.Context()
	started, _, ok, err := r.db.TryPauseSandboxIfIdle(ctx, code.OrganizationUUID, code.WorkspaceUUID, sandbox.UUID)
	if err != nil || !ok {
		t.Fatalf("pause: %t %v", ok, err)
	}
	sandbox.PhaseStartedAt = started
	sandbox.ProviderSandboxID = new("stale-provider")
	if claimed, err := r.destroyPoolSandbox(ctx, sandbox, db.SandboxPoolKey{}, "pause_failed"); err != nil || claimed || len(p.kills) != 0 {
		t.Fatalf("claimed=%t kills=%v err=%v", claimed, p.kills, err)
	}
	row, err := r.db.GetResumableEnvironmentSandboxForCodeSession(ctx, code.ExternalID)
	if err != nil || row.State != "paused" || row.StopReason != nil || !row.PausePending {
		t.Fatalf("state=%s reason=%v pending=%t err=%v", row.State, row.StopReason, row.PausePending, err)
	}
}

func TestTransientPauseFailureKeepsActiveSandboxWithoutKilling(t *testing.T) {
	r, p, code, sandbox := pauseFixture(t, true)
	ctx := t.Context()
	transientErr := errors.New("provider 503 unavailable")
	p.pause = func() error { return transientErr }
	p.renew = func() error { return nil }

	err := r.QuiesceSessionSandbox(ctx, code)
	if !errors.Is(err, transientErr) {
		t.Fatalf("QuiesceSessionSandbox() err = %v, want %v", err, transientErr)
	}
	if len(p.kills) != 0 {
		t.Fatalf("unexpected kills on transient pause failure: %v", p.kills)
	}
	entry, found, err := r.db.GetSandboxPoolEntryByUUID(ctx, code.OrganizationUUID, code.WorkspaceUUID, *sandbox.PoolEntryUUID)
	if err != nil || !found || entry.State != "leased" || entry.LeasedSandboxUUID == nil || *entry.LeasedSandboxUUID != sandbox.UUID {
		t.Fatalf("pool entry = (%+v, %t, %v), want leased to %s", entry, found, err, sandbox.UUID)
	}
	row, err := r.db.GetResumableEnvironmentSandboxForCodeSession(ctx, code.ExternalID)
	if err != nil || row.State != "paused" || row.StopReason != nil || row.PausePending {
		t.Fatalf("sandbox = state=%s reason=%v pending=%t err=%v", row.State, row.StopReason, row.PausePending, err)
	}
	if _, err := r.renewSessionSandbox(ctx, &row); err != nil {
		t.Fatalf("renewSessionSandbox() after transient pause failure err = %v", err)
	}
	recovered, err := r.db.GetResumableEnvironmentSandboxForCodeSession(ctx, code.ExternalID)
	if err != nil || recovered.State != "running" || recovered.LeaseExpiresAt == nil {
		t.Fatalf("recovered = state=%s lease=%v err=%v", recovered.State, recovered.LeaseExpiresAt, err)
	}
}

func TestDryRunReclaimStillDestroysDrainingPoolEntries(t *testing.T) {
	r, _, code, sandbox := pauseFixture(t, true)
	ctx := t.Context()
	if _, err := r.db.SQLDB().ExecContext(ctx, `UPDATE environment_sandboxes SET lease_expires_at = NOW() - INTERVAL '2 minutes' WHERE uuid = $1`, sandbox.UUID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.SQLDB().ExecContext(ctx, `INSERT INTO environment_sandbox_pool(organization_uuid,workspace_uuid,environment_uuid,template,network_policy_hash,provider_sandbox_id,state)
		SELECT organization_uuid,workspace_uuid,environment_uuid,template,'hash_drain','prov_draining_dryrun','draining' FROM environment_sandboxes WHERE uuid=$1`, sandbox.UUID); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var killed []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodDelete && req.URL.Path == "/sandboxes/prov_draining_dryrun" {
			mu.Lock()
			killed = append(killed, "prov_draining_dryrun")
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, req)
	}))
	defer server.Close()
	provider := e2bruntime.NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         server.URL,
		SandboxURL:     server.URL,
		RequestTimeout: 5 * time.Second,
		SandboxTimeout: 20 * time.Second,
	})
	lifecycle := NewSandboxLifecycle(r.db, provider, config.SandboxLifecycleConfig{
		Enabled:          true,
		DryRun:           true,
		IdlePauseEnabled: false,
		PoolEnabled:      false,
		IdleTimeout:      time.Hour,
		PoolIdleTTL:      time.Minute,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := lifecycle.reclaimPooledSandboxes(ctx); err != nil {
		t.Fatalf("reclaimPooledSandboxes() error = %v", err)
	}
	mu.Lock()
	gotKilled := append([]string(nil), killed...)
	mu.Unlock()
	if len(gotKilled) != 1 || gotKilled[0] != "prov_draining_dryrun" {
		t.Fatalf("kills = %v, want [prov_draining_dryrun]", gotKilled)
	}
	var poolState string
	if err := r.db.SQLDB().QueryRowContext(ctx, `SELECT state FROM environment_sandbox_pool WHERE provider_sandbox_id = 'prov_draining_dryrun'`).Scan(&poolState); err != nil || poolState != "destroyed" {
		t.Fatalf("draining entry state = %q err = %v, want destroyed", poolState, err)
	}
	row, err := r.db.GetEnvironmentSandboxByUUID(ctx, code.OrganizationUUID, code.WorkspaceUUID, sandbox.UUID)
	if err != nil || row.State != "running" {
		t.Fatalf("expired running sandbox state = %q err = %v, want running under dry_run", row.State, err)
	}
}
