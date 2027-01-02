package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

type heartbeatStubConn struct {
	now               time.Time
	state             string
	latestHeartbeatAt *time.Time
}

func (c *heartbeatStubConn) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c *heartbeatStubConn) Driver() driver.Driver                        { return c }
func (*heartbeatStubConn) Open(string) (driver.Conn, error)               { return nil, errors.New("use OpenDB") }
func (*heartbeatStubConn) Prepare(string) (driver.Stmt, error)            { return nil, errors.New("unsupported") }
func (*heartbeatStubConn) Close() error                                   { return nil }
func (*heartbeatStubConn) Begin() (driver.Tx, error)                      { return heartbeatStubTx{}, nil }
func (*heartbeatStubConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return heartbeatStubTx{}, nil
}

type heartbeatStubTx struct{}

func (heartbeatStubTx) Commit() error   { return nil }
func (heartbeatStubTx) Rollback() error { return nil }

var heartbeatWorkCols = strings.Split("uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,session_external_id,metadata,secret,state,claimed_by_worker_id,claim_expires_at,acknowledged_at,started_at,latest_heartbeat_at,heartbeat_ttl_seconds,stop_requested_at,stopped_at,created_at,updated_at,deleted_at,queued_at,trace_parent", ",")

func (c *heartbeatStubConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	const (
		orgID, wsID, envID, workID, sesID = "00000000-0000-0000-0000-000000000001", "00000000-0000-0000-0000-000000000002", "00000000-0000-0000-0000-000000000003", "00000000-0000-0000-0000-000000000004", "00000000-0000-0000-0000-000000000005"
	)
	switch {
	case strings.Contains(query, "UPDATE environment_work"):
		return &heartbeatStubRows{columns: heartbeatWorkCols, rows: [][]driver.Value{{
			workID, "work_hb", orgID, wsID, envID, "env_hb", sesID, "sesn_hb",
			[]byte(`{}`), nil, c.state, nil, nil, c.now, c.now, c.now, int64(60),
			c.now, nil, c.now, c.now, nil, c.now, nil,
		}}}, nil
	case strings.Contains(query, "FROM environment_work"):
		var latest driver.Value
		if c.latestHeartbeatAt != nil {
			latest = *c.latestHeartbeatAt
		}
		return &heartbeatStubRows{columns: heartbeatWorkCols, rows: [][]driver.Value{{
			workID, "work_hb", orgID, wsID, envID, "env_hb", sesID, "sesn_hb",
			[]byte(`{}`), nil, c.state, nil, nil, c.now, c.now, latest, int64(60),
			c.now, nil, c.now, c.now, nil, c.now, nil,
		}}}, nil
	default:
		return nil, fmt.Errorf("unexpected query: %s", query)
	}
}

type heartbeatStubRows struct {
	columns []string
	rows    [][]driver.Value
	index   int
}

func (r *heartbeatStubRows) Columns() []string { return r.columns }
func (r *heartbeatStubRows) Close() error      { return nil }
func (r *heartbeatStubRows) Next(dest []driver.Value) error {
	if r.index >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.index])
	r.index++
	return nil
}

func TestHeartbeatEnvironmentWorkSkipsPreconditionWhenStoppingOrStopped(t *testing.T) {
	now := time.Date(2026, time.December, 31, 0, 0, 0, 0, time.UTC)
	prev := now.Add(-5 * time.Second)
	format := func(ts time.Time) string { return ts.UTC().Format(time.RFC3339) }

	for _, state := range []string{"stopping", "stopped"} {
		t.Run(state, func(t *testing.T) {
			store := NewWithSQLDB(sql.OpenDB(&heartbeatStubConn{now: now, state: state, latestHeartbeatAt: &prev}), nil)
			res, err := store.HeartbeatEnvironmentWork(t.Context(), "ws", "env_hb", "work_hb", "NO_HEARTBEAT", 60, format)
			if err != nil {
				t.Fatalf("HeartbeatEnvironmentWork(state=%s) err = %v, want nil", state, err)
			}
			if res.Work.State != state || res.LeaseExtended {
				t.Fatalf("HeartbeatEnvironmentWork(state=%s) = (%s, leaseExtended=%v), want (%s, false)", state, res.Work.State, res.LeaseExtended, state)
			}
		})
	}

	t.Run("active mismatch still fails precondition", func(t *testing.T) {
		store := NewWithSQLDB(sql.OpenDB(&heartbeatStubConn{now: now, state: "active", latestHeartbeatAt: &prev}), nil)
		_, err := store.HeartbeatEnvironmentWork(t.Context(), "ws", "env_hb", "work_hb", "NO_HEARTBEAT", 60, format)
		if !errors.Is(err, ErrPreconditionFailed) {
			t.Fatalf("HeartbeatEnvironmentWork(state=active) err = %v, want ErrPreconditionFailed", err)
		}
	})
}
