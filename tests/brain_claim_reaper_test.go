//go:build integration || e2e || e2b_integration

package tests

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/riverjobs"
)

func TestBrainClaimReaperRealRiverTickAndAPISaturationIsolation(t *testing.T) {
	app := newPayloadIntegrationApp(t, newFakeStore("brain-claim-reaper-river-tick"))
	ctx := t.Context()

	minOne := int32(1)
	serverDB, err := db.OpenServer(ctx, config.Config{
		Database: config.DatabaseConfig{
			URL:              app.cfg.Database.URL,
			MaxConns:         2,
			MinConns:         &minOne,
			RiverMaxConns:    4,
			RiverMinConns:    &minOne,
			ListenerMaxConns: 2,
		},
	}, nil)
	if err != nil {
		t.Fatalf("OpenServer: %v", err)
	}
	defer serverDB.Close()

	if err := riverjobs.Migrate(ctx, serverDB, nil); err != nil {
		t.Fatalf("riverjobs.Migrate: %v", err)
	}

	agent := createAgent(t, app, `{"model":"claude-opus-4-6","name":"reaper-river-tick"}`)
	t.Cleanup(func() { cleanupAgentRows(t, app.pool, agent.ID) })
	environment := createEnvironment(t, app, `{"name":"reaper-river-tick"}`)
	t.Cleanup(func() { cleanupEnvironmentRows(t, app.pool, environment.ID) })

	const totalSessions = 3
	codeSessionIDs := make([]string, 0, totalSessions)
	for i := range totalSessions {
		sess := createSession(t, app, `{"agent":`+quoteJSON(agent.ID)+`,"environment_id":`+quoteJSON(environment.ID)+`}`)
		t.Cleanup(func() { deleteSession(t, app, sess.ID) })
		codeID := launchLocalCodeSession(t, app, sess.ID)
		codeSessionIDs = append(codeSessionIDs, codeID)
		if _, err := app.pool.Exec(ctx, `
			UPDATE code_sessions
			SET metadata = jsonb_set(COALESCE(metadata, '{}'::jsonb), '{config,worker_transport}', '"claim"'::jsonb, true),
			    worker_claim_requested_at = NULL,
			    worker_lease_expires_at = NOW() - INTERVAL '30 seconds',
			    worker_status = 'running'
			WHERE external_id = $1`, codeID); err != nil {
			t.Fatalf("seed expired claim session %d: %v", i, err)
		}
		if _, err := app.pool.Exec(ctx, `UPDATE sessions SET status = 'running' WHERE external_id = $1`, sess.ID); err != nil {
			t.Fatalf("mark session %d running: %v", i, err)
		}
	}

	for range 2 {
		conn, err := serverDB.SQLDB().Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
	}

	reaper := codesessions.NewBrainClaimReaper(serverDB.RiverDB(), nil, nil)
	workers := river.NewWorkers()
	reaper.Register(workers)
	client, err := riverjobs.NewClient(serverDB, nil, workers, map[string]river.QueueConfig{
		codesessions.BrainClaimReaperQueue: {MaxWorkers: 1},
	}, reaper.PeriodicJob())
	if err != nil {
		t.Fatalf("riverjobs.NewClient: %v", err)
	}
	if err := client.Start(ctx); err != nil {
		t.Fatalf("client.Start: %v", err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = client.Stop(stopCtx)
	}()

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		var requeued int
		if err := serverDB.RiverSQLDB().QueryRowContext(ctx, `
			SELECT count(*)
			FROM code_sessions
			WHERE external_id = ANY($1)
			  AND worker_claim_requested_at IS NOT NULL
			  AND worker_claim_is_recovery = TRUE`, codeSessionIDs).Scan(&requeued); err == nil && requeued == totalSessions {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("River periodic tick did not requeue all %d expired sessions under 100%% API pool saturation (%s)", totalSessions, fmt.Sprint(codeSessionIDs))
}
