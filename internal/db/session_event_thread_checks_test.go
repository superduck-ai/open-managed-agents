package db

import (
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestHistoryThreadChecks(t *testing.T) {
	s := Session{UUID: "session", WorkspaceUUID: "workspace", Status: "running", ExecutionRuntime: sessioncontract.CloudHarnessRuntime}
	primary := SessionThread{UUID: "primary-uuid", ExternalID: "primary", Status: "running", SessionUUID: s.UUID, WorkspaceUUID: s.WorkspaceUUID}
	if historyThreadChecks(1, s.ExecutionRuntime, primary.Status).primaryStatus != "" || historyThreadChecks(0, "other", primary.Status).primaryStatus != "" {
		t.Fatal("primary status reused outside the initial cloud history event")
	}
	for _, idle := range []bool{false, true} {
		checks := eventThreadChecks{usageIdle: &idle}
		write, err := checks.shouldWriteSessionStatus(t.Context(), nil, s, primary, SessionEvent{EventType: "session.status_idle"})
		if err != nil || write != idle || checks.usageIdle != nil {
			t.Fatalf("usage idle %t: %t %v", idle, write, err)
		}
	}
	checks := historyThreadChecks(0, s.ExecutionRuntime, primary.Status)
	write, err := checks.shouldWriteSessionStatus(t.Context(), nil, s, primary, SessionEvent{EventType: "session.thread_status_running", StatusThreadID: primary.ExternalID})
	if err != nil || write || checks.primaryStatus != "" {
		t.Fatalf("duplicate running: %t %v", write, err)
	}
	for _, kind := range []string{"agent.message", "session.thread_status_idle"} {
		checks = eventThreadChecks{primaryStatus: "running"}
		event := SessionEvent{EventType: kind}
		got, write, err := checks.prepareSessionEventTx(t.Context(), nil, &s, primary, event, nil)
		if err != nil || !write || got.ThreadUUID == nil || *got.ThreadUUID != primary.UUID {
			t.Fatalf("%s: %+v %t %v", kind, got, write, err)
		}
	}
}

func TestHistoryChildChecksAreLocalToOneEvent(t *testing.T) {
	session := Session{UUID: "session", WorkspaceUUID: "workspace", ExecutionRuntime: sessioncontract.CloudHarnessRuntime, Status: "running"}
	primary := SessionThread{UUID: "root", ExternalID: "primary", Status: "running"}
	child := SessionThread{UUID: "child", ExternalID: "other", Status: "running", SessionUUID: session.UUID, WorkspaceUUID: session.WorkspaceUUID}
	checks := historyThreadChecks(0, session.ExecutionRuntime, primary.Status)
	checks.child = &child
	status, err := checks.sessionStatusAfterSourceTx(t.Context(), nil, session, child, "session.thread_status_idle", "idle")
	if err != nil || status != "running" {
		t.Fatalf("session status=%s err=%v", status, err)
	}
	write, err := checks.shouldWriteSessionStatus(t.Context(), nil, session, primary, SessionEvent{EventType: "session.thread_status_running", StatusThreadID: child.ExternalID})
	if err != nil || write || checks.child != nil {
		t.Fatalf("duplicate child running write=%t err=%v", write, err)
	}
}
