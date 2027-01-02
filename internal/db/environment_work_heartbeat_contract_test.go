package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

type heartbeatStubConn struct {
	now               time.Time
	updatedAt         time.Time
	state             string
	latestHeartbeatAt *time.Time
	heartbeatTTL      *int
	updateCalls       int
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
	var latest driver.Value
	var ttl driver.Value
	rowState := c.state
	updatedAt := c.updatedAt
	switch {
	case strings.Contains(query, "UPDATE environment_work"):
		c.updateCalls++
		latest = c.now
		ttl = int64(120)
		updatedAt = c.now
		if rowState == "queued" || rowState == "starting" {
			rowState = "active"
		}
	case strings.Contains(query, "FROM environment_work"):
		if c.latestHeartbeatAt != nil {
			latest = *c.latestHeartbeatAt
		}
		if c.heartbeatTTL != nil {
			ttl = int64(*c.heartbeatTTL)
		}
	default:
		return nil, fmt.Errorf("unexpected query: %s", query)
	}
	return &mapperTestRows{columns: heartbeatWorkCols, rows: [][]driver.Value{{
		workID, "work_hb", orgID, wsID, envID, "env_hb", sesID, "sesn_hb",
		[]byte(`{}`), nil, rowState, nil, nil, c.now, c.now, latest, ttl,
		c.now, nil, c.now, updatedAt, nil, c.now, nil,
	}}}, nil
}

func TestHeartbeatEnvironmentWorkStopStatePreconditionContract(t *testing.T) {
	now := time.Date(2026, time.December, 31, 0, 0, 0, 0, time.UTC)
	prev := now.Add(-5 * time.Second)
	prevTTL := 45
	format := func(ts time.Time) string { return ts.UTC().Format(time.RFC3339) }

	for _, tc := range []struct {
		name      string
		state     string
		expected  string
		latest    *time.Time
		ttl       *int
		wantErr   error
		wantTTL   int
		wantLease bool
		wantUpd   int
		wantState string
		wantLast  string
	}{
		{name: "stopping_mismatched", state: "stopping", expected: "NO_HEARTBEAT", latest: &prev, ttl: &prevTTL, wantTTL: prevTTL, wantState: "stopping", wantLast: format(prev)},
		{name: "stopping_matching", state: "stopping", expected: format(prev), latest: &prev, ttl: &prevTTL, wantTTL: prevTTL, wantState: "stopping", wantLast: format(prev)},
		{name: "stopped_mismatched", state: "stopped", expected: "NO_HEARTBEAT", latest: &prev, ttl: &prevTTL, wantTTL: prevTTL, wantState: "stopped", wantLast: format(prev)},
		{name: "stopped_matching", state: "stopped", expected: format(prev), latest: &prev, ttl: &prevTTL, wantTTL: prevTTL, wantState: "stopped", wantLast: format(prev)},
		{name: "stopped_no_prior_heartbeat", state: "stopped", expected: "", wantTTL: 0, wantState: "stopped", wantLast: ""},
		{name: "active_mismatched", state: "active", expected: "NO_HEARTBEAT", latest: &prev, ttl: &prevTTL, wantErr: ErrPreconditionFailed},
		{name: "queued_mismatched", state: "queued", expected: "NO_HEARTBEAT", latest: &prev, ttl: &prevTTL, wantErr: ErrPreconditionFailed},
		{name: "starting_mismatched", state: "starting", expected: "NO_HEARTBEAT", latest: &prev, ttl: &prevTTL, wantErr: ErrPreconditionFailed},
		{name: "active_matching", state: "active", expected: format(prev), latest: &prev, ttl: &prevTTL, wantTTL: 120, wantLease: true, wantUpd: 1, wantState: "active", wantLast: format(now)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &heartbeatStubConn{now: now, updatedAt: prev, state: tc.state, latestHeartbeatAt: tc.latest, heartbeatTTL: tc.ttl}
			store := NewWithSQLDB(sql.OpenDB(conn), nil)
			t.Cleanup(store.Close)
			res, err := store.HeartbeatEnvironmentWork(t.Context(), "ws", "env_hb", "work_hb", tc.expected, 120, format)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if conn.updateCalls != tc.wantUpd {
				t.Fatalf("updateCalls = %d, want %d", conn.updateCalls, tc.wantUpd)
			}
			if tc.wantErr != nil {
				return
			}
			if res.Work.State != tc.wantState || res.LeaseExtended != tc.wantLease || res.TTLSeconds != tc.wantTTL || res.LastHeartbeat != tc.wantLast {
				t.Fatalf("got (state=%s, leaseExtended=%v, ttl=%d, last=%q), want (%s, %v, %d, %q)",
					res.Work.State, res.LeaseExtended, res.TTLSeconds, res.LastHeartbeat, tc.wantState, tc.wantLease, tc.wantTTL, tc.wantLast)
			}
			if !tc.wantLease {
				if !res.Work.UpdatedAt.Equal(prev) {
					t.Fatalf("UpdatedAt = %v, want unchanged %v", res.Work.UpdatedAt, prev)
				}
				if tc.latest != nil && (res.Work.LatestHeartbeatAt == nil || !res.Work.LatestHeartbeatAt.Equal(*tc.latest)) {
					t.Fatalf("LatestHeartbeatAt = %v, want unchanged %v", res.Work.LatestHeartbeatAt, *tc.latest)
				}
				if tc.ttl != nil && (res.Work.HeartbeatTTLSeconds == nil || *res.Work.HeartbeatTTLSeconds != *tc.ttl) {
					t.Fatalf("HeartbeatTTLSeconds = %v, want unchanged %d", res.Work.HeartbeatTTLSeconds, *tc.ttl)
				}
			}
		})
	}
}
