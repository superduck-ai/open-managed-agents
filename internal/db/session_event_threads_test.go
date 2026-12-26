package db

import (
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	"github.com/superduck-ai/yourbatis"
)

func TestEventThreadIdentity(t *testing.T) {
	session := Session{WorkspaceUUID: "workspace", UUID: "session", ExternalID: "ses_main"}
	primary := SessionThread{UUID: "root-uuid", ExternalID: "root", WorkspaceUUID: "workspace", SessionUUID: "session"}
	for _, thread := range []SessionThread{
		{UUID: primary.UUID, ExternalID: primary.ExternalID, WorkspaceUUID: "foreign", SessionUUID: "session"},
		{UUID: primary.UUID, ExternalID: primary.ExternalID, WorkspaceUUID: "workspace", SessionUUID: "foreign"},
	} {
		executor := newMapperTestExecutor(t, mapperTestResponse{columns: []string{"uuid", "external_id", "status", "agent_snapshot", "activity_running_since", "activity_closed_micros"}})
		if _, _, err := new(eventThreadChecks).prepareSessionEventTx(t.Context(), executor, &session, thread, SessionEvent{EventType: "agent.message"}, nil); !errors.Is(err, ErrNotFound) {
			t.Fatalf("foreign identity reused: %v", err)
		}
	}
	executor := newMapperTestExecutor(t, mapperTestResponse{})
	for _, target := range []*string{nil, &primary.ExternalID} {
		event, ok, err := new(eventThreadChecks).prepareSessionEventTx(t.Context(), executor, &session, primary, SessionEvent{EventType: "agent.message", ThreadExternalID: target}, nil)
		if err != nil || !ok || event.ThreadUUID == nil || *event.ThreadUUID != primary.UUID || executor.queryCallCount != 0 {
			t.Fatalf("primary identity not reused: %+v %v", event, err)
		}
	}
}

func TestEventThreadBindings(t *testing.T) {
	const scope = "workspace_uuid = $1 AND session_uuid = $2 AND deleted_at IS NULL"
	args := []any{"workspace", "session"}
	response := mapperTestResponse{columns: []string{"uuid", "external_id", "status", "agent_snapshot", "activity_running_since", "activity_closed_micros"}, rows: [][]driver.Value{{"uuid", "thread", "running", []byte(`{"name":"worker"}`), nil, int64(0)}}}
	root := newMapperTestExecutor(t, response)
	primary, err := NewSessionThreadMapper(root).FindEventPrimary(t.Context(), "workspace", "session")
	if err != nil || primary.UUID != "uuid" || primary.Status != "running" || string(primary.AgentSnapshot) != `{"name":"worker"}` {
		t.Fatal(primary, err)
	}
	assertMapperTestExecution(t, root, "SessionThreadMapper.FindEventPrimary", yourbatis.StatementSelect, args, scope, "parent_thread_uuid IS NULL", "ORDER BY created_at ASC, uuid ASC LIMIT 1")
	target := newMapperTestExecutor(t, response)
	row, err := NewSessionThreadMapper(target).FindEventThread(t.Context(), "workspace", "session", "thread")
	if err != nil || row.ExternalID != "thread" {
		t.Fatal(row, err)
	}
	assertMapperTestExecution(t, target, "SessionThreadMapper.FindEventThread", yourbatis.StatementSelect, append(args, "thread"), scope, "external_id = $3")
	for _, sql := range []string{root.bound.SQL, target.bound.SQL} {
		if strings.Contains(sql, "oma_session_activity_projection") {
			t.Fatal(sql)
		}
	}
	for _, active := range []bool{false, true} {
		e := newMapperTestExecutor(t, mapperTestResponse{columns: []string{"active"}, rows: [][]driver.Value{{active}}})
		got, err := NewSessionThreadMapper(e).HasActiveThread(t.Context(), "workspace", "session")
		if err != nil || got != active {
			t.Fatal(got, err)
		}
		assertMapperTestExecution(t, e, "SessionThreadMapper.HasActiveThread", yourbatis.StatementSelect, args, "SELECT EXISTS", scope, "status IN ('running', 'rescheduling')")
	}
}
