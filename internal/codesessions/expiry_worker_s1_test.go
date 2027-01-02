package codesessions

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/workerevents"
)

type s1ExpiryBroker struct {
	workerevents.Broker
	mu         sync.Mutex
	events     []workerevents.ExpiredEvent
	purged     []string
	purgeErr   error
}

func (b *s1ExpiryBroker) ScanExpired(context.Context, uint64, int, time.Time) ([]workerevents.ExpiredEvent, uint64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]workerevents.ExpiredEvent, len(b.events))
	copy(out, b.events)
	return out, uint64(len(out) + 1), nil
}

func (b *s1ExpiryBroker) PurgeSession(_ context.Context, codeSessionID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.purged = append(b.purged, codeSessionID)
	return b.purgeErr
}

type s1ExpiryStubState struct {
	mu           sync.Mutex
	status       string
	txStarted    int
	execQueries  []string
}

type s1ExpiryStubConnector struct {
	state *s1ExpiryStubState
	now   time.Time
}

func (c s1ExpiryStubConnector) Connect(context.Context) (driver.Conn, error) {
	return s1ExpiryStubConn(c), nil
}

func (c s1ExpiryStubConnector) Driver() driver.Driver { return nil }

type s1ExpiryStubConn struct {
	state *s1ExpiryStubState
	now   time.Time
}

func (c s1ExpiryStubConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (c s1ExpiryStubConn) Close() error                        { return nil }
func (c s1ExpiryStubConn) Begin() (driver.Tx, error) {
	c.state.mu.Lock()
	c.state.txStarted++
	c.state.mu.Unlock()
	return s1ExpiryStubTx{}, nil
}

func (c s1ExpiryStubConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.state.mu.Lock()
	c.state.execQueries = append(c.state.execQueries, query)
	c.state.mu.Unlock()
	return driver.RowsAffected(1), nil
}

func (c s1ExpiryStubConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if !strings.Contains(query, "UPDATE") && strings.Contains(query, "FROM code_sessions") {
		c.state.mu.Lock()
		status := c.state.status
		c.state.mu.Unlock()
		return &s1ExpiryRows{
			cols: []string{
				"uuid", "external_id", "organization_uuid", "workspace_uuid",
				"session_uuid", "session_external_id", "environment_uuid", "environment_external_id",
				"work_dir", "permission_mode", "model", "status", "metadata",
				"connection_status", "last_internal_sequence_num",
				"last_worker_connected_at", "last_worker_activity_at",
				"current_worker_epoch", "worker_lease_expires_at", "worker_registered_at",
				"worker_last_heartbeat_at", "worker_token_session_id", "worker_binding",
				"worker_status", "worker_turn_started", "worker_external_metadata",
				"worker_requires_action_details", "created_at", "updated_at", "deleted_at",
			},
			row: []driver.Value{
				"cs-uuid-a", "cse_old_a", "org-1", "ws-1",
				"ses-uuid-1", "ses_1", "env-uuid-1", "env_1",
				"/workspace", "default", "claude", status, []byte(`{}`),
				"disconnected", int64(0),
				nil, nil,
				int64(1), nil, nil,
				nil, nil, []byte(`{}`),
				"idle", false, []byte(`{}`),
				[]byte(`null`), c.now, c.now, nil,
			},
		}, nil
	}
	c.state.mu.Lock()
	c.state.execQueries = append(c.state.execQueries, query)
	c.state.mu.Unlock()
	return &s1ExpiryRows{cols: []string{"prev_state"}}, nil
}

type s1ExpiryStubTx struct{}

func (s1ExpiryStubTx) Commit() error   { return nil }
func (s1ExpiryStubTx) Rollback() error { return nil }

type s1ExpiryRows struct {
	cols []string
	row  []driver.Value
	done bool
}

func (r *s1ExpiryRows) Columns() []string { return r.cols }
func (r *s1ExpiryRows) Close() error      { return nil }
func (r *s1ExpiryRows) Next(dest []driver.Value) error {
	if r.done || len(r.row) == 0 {
		return io.EOF
	}
	r.done = true
	copy(dest, r.row)
	return nil
}

func TestS1ExpiryWorkerAlreadyTerminatedCodeSessionPurgesWithoutCascade(t *testing.T) {
	now := time.Now().UTC()
	state := &s1ExpiryStubState{status: "terminated"}
	database := db.NewWithSQLDB(sql.OpenDB(s1ExpiryStubConnector{state: state, now: now}), nil)
	broker := &s1ExpiryBroker{
		events: []workerevents.ExpiredEvent{{
			StreamSequence: 10,
			Envelope: workerevents.EnvelopeV1{
				EventID:       "evt_old_a",
				CodeSessionID: "cse_old_a",
				ExpiresAt:     now.Add(-time.Minute),
			},
		}},
	}
	svc := &Service{
		db:           database,
		workerEvents: broker,
		logger:       slog.New(slog.DiscardHandler),
	}
	worker := NewWorkerEventExpiryWorker(svc, slog.New(slog.DiscardHandler))
	if err := worker.RunOnce(t.Context()); err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	state.mu.Lock()
	txStarted := state.txStarted
	execQueries := append([]string(nil), state.execQueries...)
	state.mu.Unlock()
	if txStarted != 0 || len(execQueries) != 0 {
		t.Fatalf("already-terminated code session must not trigger termination cascade: txStarted=%d execQueries=%v", txStarted, execQueries)
	}
	broker.mu.Lock()
	purged := append([]string(nil), broker.purged...)
	broker.mu.Unlock()
	if len(purged) != 1 || purged[0] != "cse_old_a" {
		t.Fatalf("purged = %v, want [cse_old_a]", purged)
	}
}
