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
	mu     sync.Mutex
	events []workerevents.ExpiredEvent
	purged []string
}

func (b *s1ExpiryBroker) ScanExpired(context.Context, uint64, int, time.Time) ([]workerevents.ExpiredEvent, uint64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]workerevents.ExpiredEvent(nil), b.events...), uint64(len(b.events) + 1), nil
}

func (b *s1ExpiryBroker) PurgeSession(_ context.Context, codeSessionID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.purged = append(b.purged, codeSessionID)
	return nil
}

type s1ExpiryStubDB struct {
	mu          sync.Mutex
	now         time.Time
	status      string
	txStarted   int
	execQueries []string
}

func (s *s1ExpiryStubDB) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *s1ExpiryStubDB) Driver() driver.Driver                        { return nil }
func (s *s1ExpiryStubDB) Prepare(string) (driver.Stmt, error)          { return nil, driver.ErrSkip }
func (s *s1ExpiryStubDB) Close() error                                 { return nil }
func (s *s1ExpiryStubDB) Commit() error                                { return nil }
func (s *s1ExpiryStubDB) Rollback() error                              { return nil }
func (s *s1ExpiryStubDB) Begin() (driver.Tx, error) {
	s.mu.Lock()
	s.txStarted++
	s.mu.Unlock()
	return s, nil
}

func (s *s1ExpiryStubDB) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	s.mu.Lock()
	s.execQueries = append(s.execQueries, query)
	s.mu.Unlock()
	return driver.RowsAffected(1), nil
}

func (s *s1ExpiryStubDB) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if !strings.Contains(query, "UPDATE") && strings.Contains(query, "FROM code_sessions") {
		return &s1ExpiryRows{
			cols: []string{
				"uuid", "external_id", "organization_uuid", "workspace_uuid", "session_uuid", "session_external_id",
				"environment_uuid", "environment_external_id", "work_dir", "permission_mode", "model", "status", "metadata",
				"connection_status", "last_internal_sequence_num", "last_worker_connected_at", "last_worker_activity_at",
				"current_worker_epoch", "worker_lease_expires_at", "worker_registered_at", "worker_last_heartbeat_at",
				"worker_token_session_id", "worker_binding", "worker_status", "worker_turn_started",
				"worker_external_metadata", "worker_requires_action_details", "created_at", "updated_at", "deleted_at",
			},
			row: []driver.Value{
				"cs-uuid-a", "cse_old_a", "org-1", "ws-1", "ses-uuid-1", "ses_1",
				"env-uuid-1", "env_1", "/workspace", "default", "claude", s.status, []byte(`{}`),
				"disconnected", int64(0), nil, nil,
				int64(1), nil, nil, nil,
				nil, []byte(`{}`), "idle", false,
				[]byte(`{}`), []byte(`null`), s.now, s.now, nil,
			},
		}, nil
	}
	s.mu.Lock()
	s.execQueries = append(s.execQueries, query)
	s.mu.Unlock()
	return &s1ExpiryRows{cols: []string{"prev_state"}}, nil
}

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
	stub := &s1ExpiryStubDB{now: now, status: "terminated"}
	broker := &s1ExpiryBroker{
		events: []workerevents.ExpiredEvent{{
			StreamSequence: 10,
			Envelope:       workerevents.EnvelopeV1{EventID: "evt_old_a", CodeSessionID: "cse_old_a", ExpiresAt: now.Add(-time.Minute)},
		}},
	}
	svc := &Service{db: db.NewWithSQLDB(sql.OpenDB(stub), nil), workerEvents: broker, logger: slog.New(slog.DiscardHandler)}
	if err := NewWorkerEventExpiryWorker(svc, slog.New(slog.DiscardHandler)).RunOnce(t.Context()); err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	if stub.txStarted != 0 || len(stub.execQueries) != 0 {
		t.Fatalf("already-terminated code session must not trigger cascade: txStarted=%d execQueries=%v", stub.txStarted, stub.execQueries)
	}
	if len(broker.purged) != 1 || broker.purged[0] != "cse_old_a" {
		t.Fatalf("purged = %v, want [cse_old_a]", broker.purged)
	}
}
