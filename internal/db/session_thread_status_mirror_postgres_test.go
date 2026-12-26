//go:build integration

package db

import (
	"database/sql"
	"testing"
	"time"
)

func TestChildStatusMirrorSurvivesAppliedStatePostgres(t *testing.T) {
	ctx, _, store := newCodeSessionClaimTestStore(t)
	tx, err := store.mapperDB.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	const org = "88000000-0000-0000-0000-000000000001"
	const workspace = "88000000-0000-0000-0000-000000000002"
	const sid = "88000000-0000-0000-0000-000000000003"
	primary := SessionThread{UUID: "88000000-0000-0000-0000-000000000004", ExternalID: "primary"}
	child := SessionThread{UUID: "88000000-0000-0000-0000-000000000005", ExternalID: "child"}
	for _, thread := range []SessionThread{primary, child} {
		var parentUUID *string
		if thread.UUID == child.UUID {
			parentUUID = &primary.UUID
		}
		execMapperFixtureSQL(t, ctx, tx, `INSERT INTO session_threads(uuid,external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,parent_thread_uuid,agent_snapshot,status,usage,stats,created_at,updated_at) VALUES($1,$2,$3,$4,$5,'own-session',$6,'{}','idle','{}','{}',NOW(),NOW())`, thread.UUID, thread.ExternalID, org, workspace, sid, parentUUID)
	}
	session := Session{UUID: sid, ExternalID: "own-session", OrganizationUUID: org, WorkspaceUUID: workspace, Status: "idle"}
	payload := []byte(`{"id":"original-status","type":"session.thread_status_idle","session_thread_id":"child","agent_name":"worker","stop_reason":{"type":"end_turn"}}`)
	now := time.Now().UTC()
	source := SessionEvent{UUID: "88000000-0000-0000-0000-000000000006", ExternalID: "original-status", EventType: "session.thread_status_idle", StatusThreadID: child.ExternalID, ThreadExternalID: &primary.ExternalID, Payload: payload, ProcessedAt: now, CreatedAt: now}
	execMapperFixtureSQL(t, ctx, tx, `INSERT INTO session_events(uuid,external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,thread_uuid,thread_external_id,event_type,payload,processed_at,created_at) VALUES($1,$2,$3,$4,$5,'own-session',$6,'primary','session.thread_status_idle',CAST($7 AS jsonb),$8,$8)`, source.UUID, source.ExternalID, org, workspace, sid, primary.UUID, string(payload), now)
	var checks eventThreadChecks
	ordinary, err := checks.shouldWriteSessionStatus(ctx, tx, session, primary, source)
	if err != nil || ordinary {
		t.Fatal("ordinary duplicate status suppression changed", err)
	}
	copies, err := sessionThreadStatusCopies(source, primary, child)
	if err != nil || len(copies) != 2 {
		t.Fatal(err)
	}
	write, err := checks.insertSessionEventIfAbsentTx(ctx, tx, &session, &primary, copies[1], nil)
	if err != nil || !write.Inserted || write.Event.ThreadExternalID == nil || *write.Event.ThreadExternalID != child.ExternalID {
		t.Fatal("own lifecycle mirror filtered after state transition", err)
	}
	again, err := checks.insertSessionEventIfAbsentTx(ctx, tx, &session, &primary, copies[1], nil)
	if err != nil || again.Inserted {
		t.Fatal("replayed mirror duplicated", err)
	}
	var own, parent int
	if err := tx.SQLTx().QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE thread_external_id='child'),count(*) FILTER(WHERE thread_external_id='primary') FROM session_events`).Scan(&own, &parent); err != nil || own != 1 || parent != 1 {
		t.Fatal("missing or duplicate stream history", err)
	}
	if session.Status != "idle" {
		t.Fatal("mirror changed session state")
	}
}

func TestSessionEventThreadActivityPostgres(t *testing.T) {
	ctx, _, store := newCodeSessionClaimTestStore(t)
	tx, err := store.mapperDB.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	mapper := NewSessionThreadMapper(tx)
	s := Session{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, UUID: "88000000-0000-0000-0000-000000000003", ExternalID: "ses_scope", Status: "running"}
	primary := SessionThread{UUID: "88000000-0000-0000-0000-000000000004", ExternalID: "primary", OrganizationUUID: s.OrganizationUUID, WorkspaceUUID: s.WorkspaceUUID, SessionUUID: s.UUID, SessionExternalID: s.ExternalID, Status: "idle", AgentSnapshot: []byte(`{"name":"root"}`), Usage: []byte("{}"), Stats: []byte("{}"), CreatedAt: time.Now().UTC()}
	child := primary
	child.UUID = "88000000-0000-0000-0000-000000000005"
	child.ExternalID = "child"
	child.ParentThreadUUID = &primary.UUID
	child.ParentThreadExternalID = &primary.ExternalID
	child.Status = "running"
	for _, thread := range []SessionThread{primary, child} {
		if _, err = mapper.Insert(ctx, sessionThreadWriteParameters(thread)); err != nil {
			t.Fatal(err)
		}
	}
	for _, scope := range [][2]string{{s.WorkspaceUUID, child.UUID}, {child.UUID, s.UUID}} {
		if active, err := mapper.HasActiveThread(ctx, scope[0], scope[1]); err != nil || active {
			t.Fatal(active, err)
		}
	}
	root, err := mapper.FindEventPrimary(ctx, s.WorkspaceUUID, s.UUID)
	if err != nil || root.UUID != primary.UUID {
		t.Fatal(root, err)
	}
	check := func(want bool) {
		t.Helper()
		for _, kind := range []string{"session.usage", "session.status_idle"} {
			ok, err := new(eventThreadChecks).shouldWriteSessionStatus(ctx, tx, s, primary, SessionEvent{EventType: kind})
			if err != nil || ok != want {
				t.Fatalf("%s allowed = %t, want %t: %v", kind, ok, want, err)
			}
		}
	}
	check(false)
	for _, status := range []string{"rescheduling", "idle", "running", "terminated"} {
		if n, err := mapper.SetStatus(ctx, s.WorkspaceUUID, s.ExternalID, child.ExternalID, status); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		check(status == "idle" || status == "terminated")
	}
	if n, err := mapper.SetStatus(ctx, s.WorkspaceUUID, s.ExternalID, primary.ExternalID, "running"); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if ok, err := new(eventThreadChecks).shouldWriteSessionStatus(ctx, tx, s, primary, SessionEvent{EventType: "session.thread_status_running"}); err != nil || ok {
		t.Fatalf("stale primary status reused: %t, %v", ok, err)
	}
}
