//go:build integration

package db

import (
	"errors"
	"github.com/superduck-ai/yourbatis"
	"os"
	"strings"
	"testing"
	"time"
)

func TestEventPayloadBlobsPostgres(t *testing.T) {
	url := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, provider := newIsolatedMigrationTestDatabase(t, url)
	if _, err := provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	store := &DB{mapperDB: yourbatis.NewDB(database, yourbatis.DialectPostgres)}
	mapper := NewEventPayloadBlobMapper(store.mapperDB)
	blob := EventPayloadBlob{UUID: "52000000-0000-0000-0000-000000000090", ExternalID: "epb_test", OrganizationUUID: "52000000-0000-0000-0000-000000000001", WorkspaceUUID: "52000000-0000-0000-0000-000000000002", Bucket: "history", Key: "event/test.json", Size: 32769, SHA256: "digest"}
	if err := store.RegisterEventPayloadBlob(ctx, blob); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetEventPayloadBlob(ctx, blob.WorkspaceUUID, blob.UUID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("pending visible: %v", err)
	}
	if rows, err := mapper.Attach(ctx, blob.OrganizationUUID, blob.UUID); err != nil || rows != 0 {
		t.Fatalf("foreign scope attach: %d %v", rows, err)
	}
	rollback := errors.New("rollback")
	err := store.mapperDB.Transaction(ctx, func(tx yourbatis.Executor) error {
		if err := attachEventPayloadBlob(ctx, tx, blob.WorkspaceUUID, &blob.UUID); err != nil {
			return err
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	if _, err := store.GetEventPayloadBlob(ctx, blob.WorkspaceUUID, blob.UUID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rolled back attach visible: %v", err)
	}
	now := time.Now()
	err = store.mapperDB.Transaction(ctx, func(tx yourbatis.Executor) error {
		if err := attachEventPayloadBlob(ctx, tx, blob.WorkspaceUUID, &blob.UUID); err != nil {
			return err
		}
		_, err := NewSessionEventMapper(tx).Insert(ctx, sessionEventWriteParams{UUID: "52000000-0000-0000-0000-000000000091", ExternalID: "event_test", OrganizationUUID: blob.OrganizationUUID, WorkspaceUUID: blob.WorkspaceUUID, SessionUUID: "52000000-0000-0000-0000-000000000010", SessionExternalID: "session_test", EventType: "user.message", Payload: []byte(`{"type":"user.message","preview":"hello"}`), PayloadBlobUUID: &blob.UUID, ToolUseID: &blob.ExternalID, CreatedAt: now, ProcessedAt: &now})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.GetEventPayloadBlob(ctx, blob.WorkspaceUUID, blob.UUID)
	if err != nil || got != blob {
		t.Fatalf("blob roundtrip: %+v %v", got, err)
	}
	event, err := NewSessionEventMapper(store.mapperDB).FindByExternalID(ctx, blob.WorkspaceUUID, "session_test", "event_test")
	if err != nil || event.PayloadBlobUUID == nil || *event.PayloadBlobUUID != blob.UUID || event.ToolUseID == nil || *event.ToolUseID != blob.ExternalID {
		t.Fatalf("event roundtrip: %+v %v", event, err)
	}
	if err := attachEventPayloadBlob(ctx, store.mapperDB, blob.WorkspaceUUID, &blob.UUID); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("repeated attachment: %v", err)
	}
	if _, err := database.ExecContext(ctx, "update event_payload_blobs set updated_at=now()-interval '2 days'"); err != nil {
		t.Fatal(err)
	}
	if err := store.ScheduleEventPayloadCleanup(ctx, 10); err != nil {
		t.Fatal(err)
	}
	jobs, err := store.LeaseObjectCleanupJobs(ctx, "test", 10)
	if err != nil || len(jobs) != 0 {
		t.Fatalf("live event scheduled for deletion: %+v %v", jobs, err)
	}
	if _, err := NewSessionEventMapper(store.mapperDB).SoftDeleteBySession(ctx, blob.WorkspaceUUID, "session_test"); err != nil {
		t.Fatal(err)
	}
	if err := store.ScheduleEventPayloadCleanup(ctx, 10); err != nil {
		t.Fatal(err)
	}
	jobs, err = store.LeaseObjectCleanupJobs(ctx, "test", 10)
	if err != nil || len(jobs) != 1 || jobs[0].ResourceType != "event_payload" || jobs[0].Key != blob.Key {
		t.Fatalf("deleted event cleanup: %+v %v", jobs, err)
	}
	if err := attachEventPayloadBlob(ctx, store.mapperDB, blob.WorkspaceUUID, &blob.UUID); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("cleanup claimed blob attached: %v", err)
	}
	if err := store.CompleteObjectCleanupJob(ctx, jobs[0].UUID, jobs[0].ResourceType); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(ctx, "update event_payload_blobs set updated_at=now()-interval '2 days'"); err != nil {
		t.Fatal(err)
	}
	if err := store.ScheduleEventPayloadCleanup(ctx, 10); err != nil {
		t.Fatal(err)
	}
	jobs, err = store.LeaseObjectCleanupJobs(ctx, "after-completion", 10)
	if err != nil || len(jobs) != 0 {
		t.Fatalf("completed cleanup scheduled again: %+v %v", jobs, err)
	}
	var count int
	if err := database.QueryRowContext(ctx, "select count(*) from jobs").Scan(&count); err != nil || count != 1 {
		t.Fatalf("cleanup must create exactly one task: %d %v", count, err)
	}
}

func TestEventPayloadBlobCleanupToolCallIndexesPostgres(t *testing.T) {
	url := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, provider := newIsolatedMigrationTestDatabase(t, url)
	if _, err := provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	store := &DB{mapperDB: yourbatis.NewDB(database, yourbatis.DialectPostgres)}
	const (
		orgUUID         = "53000000-0000-0000-0000-000000000001"
		workspaceUUID   = "53000000-0000-0000-0000-000000000002"
		sessionUUID     = "53000000-0000-0000-0000-000000000003"
		codeSessionUUID = "53000000-0000-0000-0000-000000000004"
		envUUID         = "53000000-0000-0000-0000-000000000005"
		agentUUID       = "53000000-0000-0000-0000-000000000006"
		apiKeyUUID      = "53000000-0000-0000-0000-000000000007"
	)
	for _, stmt := range []string{
		`INSERT INTO sessions(uuid,external_id,organization_uuid,workspace_uuid,created_by_api_key_uuid,environment_uuid,environment_external_id,agent_uuid,agent_external_id,agent_version,agent_snapshot) VALUES ('` + sessionUUID + `','sesn_blob_tc','` + orgUUID + `','` + workspaceUUID + `','` + apiKeyUUID + `','` + envUUID + `','env_blob_tc','` + agentUUID + `','agent_blob_tc',1,'{}')`,
		`INSERT INTO code_sessions(uuid,external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,environment_uuid,environment_external_id,status) VALUES ('` + codeSessionUUID + `','cse_blob_tc','` + orgUUID + `','` + workspaceUUID + `','` + sessionUUID + `','sesn_blob_tc','` + envUUID + `','env_blob_tc','active')`,
		`INSERT INTO sandbox_tool_calls(organization_uuid,workspace_uuid,code_session_uuid,external_id,thread_id,worker_epoch,tool_name,state,deadline_at,result_object_key) VALUES ('` + orgUUID + `','` + workspaceUUID + `','` + codeSessionUUID + `','tc_result','primary',1,'bash','succeeded',now(),'tool/result.json')`,
		`INSERT INTO sandbox_tool_calls(organization_uuid,workspace_uuid,code_session_uuid,external_id,thread_id,worker_epoch,tool_name,state,deadline_at,late_result) VALUES ('` + orgUUID + `','` + workspaceUUID + `','` + codeSessionUUID + `','tc_late','primary',1,'bash','expired',now(),'{"object_key":"tool/late.json"}')`,
	} {
		if _, err := database.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	blobs := []EventPayloadBlob{
		{UUID: "53000000-0000-0000-0000-000000000010", ExternalID: "epb_tc_res", OrganizationUUID: orgUUID, WorkspaceUUID: workspaceUUID, Bucket: "history", Key: "tool/result.json", Size: 64, SHA256: "d1"},
		{UUID: "53000000-0000-0000-0000-000000000011", ExternalID: "epb_tc_late", OrganizationUUID: orgUUID, WorkspaceUUID: workspaceUUID, Bucket: "history", Key: "tool/late.json", Size: 64, SHA256: "d2"},
		{UUID: "53000000-0000-0000-0000-000000000012", ExternalID: "epb_tc_free", OrganizationUUID: orgUUID, WorkspaceUUID: workspaceUUID, Bucket: "history", Key: "tool/free.json", Size: 64, SHA256: "d3"},
	}
	for _, blob := range blobs {
		if err := store.RegisterEventPayloadBlob(ctx, blob); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := database.ExecContext(ctx, "UPDATE event_payload_blobs SET updated_at = now() - interval '2 days'"); err != nil {
		t.Fatal(err)
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "SET LOCAL enable_seqscan = off"); err != nil {
		t.Fatal(err)
	}
	bound := buildEventPayloadBlobMapperClaimCleanup(yourbatis.DialectPostgres, 10)
	rows, err := tx.QueryContext(ctx, "EXPLAIN "+bound.SQL, bound.Values()...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = rows.Close()
	}()
	var planLines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		planLines = append(planLines, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	plan := strings.Join(planLines, "\n")
	for _, idxName := range []string{
		"sandbox_tool_calls_result_object_key_v1_idx",
		"sandbox_tool_calls_late_result_object_key_v1_idx",
	} {
		if !strings.Contains(plan, idxName) {
			t.Fatalf("ClaimCleanup plan missing index %s:\n%s", idxName, plan)
		}
	}

	if err := store.ScheduleEventPayloadCleanup(ctx, 10); err != nil {
		t.Fatal(err)
	}
	jobs, err := store.LeaseObjectCleanupJobs(ctx, "live-session", 10)
	if err != nil || len(jobs) != 1 || jobs[0].Key != "tool/free.json" {
		t.Fatalf("live tool call blobs must stay protected: %+v %v", jobs, err)
	}
	if _, err := database.ExecContext(ctx, `UPDATE sessions SET archived_at = now() WHERE uuid = $1`, sessionUUID); err != nil {
		t.Fatal(err)
	}
	if err := store.ScheduleEventPayloadCleanup(ctx, 10); err != nil {
		t.Fatal(err)
	}
	jobs, err = store.LeaseObjectCleanupJobs(ctx, "archived-session", 10)
	if err != nil || len(jobs) != 2 {
		t.Fatalf("archived session tool call blobs must be claimed: %+v %v", jobs, err)
	}
}
