//go:build integration

package db

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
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

func TestEventPayloadBlobCleanupMultiReplicaLockAndRacePostgres(t *testing.T) {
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
		orgUUID  = "52000000-0000-0000-0000-000000000001"
		wsUUID   = "52000000-0000-0000-0000-000000000002"
		envUUID  = "52000000-0000-0000-0000-000000000003"
		keyUUID  = "52000000-0000-0000-0000-000000000004"
		agtUUID  = "52000000-0000-0000-0000-000000000005"
		sessUUID = "52000000-0000-0000-0000-000000000010"
		csUUID   = "52000000-0000-0000-0000-000000000020"
	)
	for _, stmt := range []string{
		`INSERT INTO sessions (uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid, environment_uuid, environment_external_id, agent_uuid, agent_external_id, agent_version, agent_snapshot)
		 VALUES ('` + sessUUID + `', 'sesn_race', '` + orgUUID + `', '` + wsUUID + `', '` + keyUUID + `', '` + envUUID + `', 'env_race', '` + agtUUID + `', 'agent_race', 1, '{}')`,
		`INSERT INTO code_sessions (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, environment_uuid, environment_external_id)
		 VALUES ('` + csUUID + `', 'csess_race', '` + orgUUID + `', '` + wsUUID + `', '` + sessUUID + `', 'sesn_race', '` + envUUID + `', 'env_race')`,
	} {
		if _, err := database.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	blobs := []EventPayloadBlob{
		{UUID: "52000000-0000-0000-0009-000000000001", ExternalID: "epb_race_live_tc_result", OrganizationUUID: orgUUID, WorkspaceUUID: wsUUID, Bucket: "history", Key: "event/tc-result.json", Size: 40000, SHA256: "d1"},
		{UUID: "52000000-0000-0000-0009-000000000002", ExternalID: "epb_race_live_tc_late", OrganizationUUID: orgUUID, WorkspaceUUID: wsUUID, Bucket: "history", Key: "event/tc-late.json", Size: 40000, SHA256: "d2"},
		{UUID: "52000000-0000-0000-0009-000000000003", ExternalID: "epb_race_locked_attach", OrganizationUUID: orgUUID, WorkspaceUUID: wsUUID, Bucket: "history", Key: "event/locked.json", Size: 40000, SHA256: "d3"},
		{UUID: "52000000-0000-0000-0009-000000000004", ExternalID: "epb_race_orphan_1", OrganizationUUID: orgUUID, WorkspaceUUID: wsUUID, Bucket: "history", Key: "event/orphan-1.json", Size: 40000, SHA256: "d4"},
		{UUID: "52000000-0000-0000-0009-000000000005", ExternalID: "epb_race_orphan_2", OrganizationUUID: orgUUID, WorkspaceUUID: wsUUID, Bucket: "history", Key: "event/orphan-2.json", Size: 40000, SHA256: "d5"},
	}
	for i, blob := range blobs {
		if err := store.RegisterEventPayloadBlob(ctx, blob); err != nil {
			t.Fatal(err)
		}
		if _, err := database.ExecContext(ctx, `UPDATE event_payload_blobs SET updated_at = now() - interval '3 days' + ($1 * interval '1 minute') WHERE uuid = $2`, i, blob.UUID); err != nil {
			t.Fatal(err)
		}
	}
	for _, stmt := range []string{
		`INSERT INTO sandbox_tool_calls (uuid, organization_uuid, workspace_uuid, code_session_uuid, external_id, thread_id, worker_epoch, tool_name, state, deadline_at, result_object_key)
		 VALUES ('52000000-0000-0000-0010-000000000001', '` + orgUUID + `', '` + wsUUID + `', '` + csUUID + `', 'stc_1', 'thr', 1, 'bash', 'succeeded', now(), 'event/tc-result.json')`,
		`INSERT INTO sandbox_tool_calls (uuid, organization_uuid, workspace_uuid, code_session_uuid, external_id, thread_id, worker_epoch, tool_name, state, deadline_at, late_result)
		 VALUES ('52000000-0000-0000-0010-000000000002', '` + orgUUID + `', '` + wsUUID + `', '` + csUUID + `', 'stc_2', 'thr', 1, 'bash', 'succeeded', now(), '{"object_key":"event/tc-late.json"}'::jsonb)`,
	} {
		if _, err := database.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}

	holderTx, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var locked bool
	if err := holderTx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('event_payload_blobs_cleanup', 0))`).Scan(&locked); err != nil || !locked {
		_ = holderTx.Rollback()
		t.Fatalf("acquire holder advisory lock: locked=%t err=%v", locked, err)
	}
	start := time.Now()
	skipped, err := store.ScheduleEventPayloadCleanupBatch(ctx, nil, 10, 10)
	elapsed := time.Since(start)
	_ = holderTx.Rollback()
	if err != nil || skipped.LockAcquired || skipped.Claimed != 0 || elapsed > time.Second {
		t.Fatalf("replica lock exclusion failed: result=%+v elapsed=%v err=%v", skipped, elapsed, err)
	}

	attachTx, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var lockedUUID string
	if err := attachTx.QueryRowContext(ctx, `SELECT uuid FROM event_payload_blobs WHERE uuid = $1 FOR UPDATE`, blobs[2].UUID).Scan(&lockedUUID); err != nil {
		_ = attachTx.Rollback()
		t.Fatal(err)
	}
	firstBatch, err := store.ScheduleEventPayloadCleanupBatch(ctx, nil, 3, 1)
	if err != nil || !firstBatch.LockAcquired || firstBatch.Scanned != 3 || firstBatch.Claimed != 0 || firstBatch.Done || firstBatch.NextCursor == nil {
		_ = attachTx.Rollback()
		t.Fatalf("first bounded batch unexpected: %+v err=%v", firstBatch, err)
	}
	secondBatch, err := store.ScheduleEventPayloadCleanupBatch(ctx, firstBatch.NextCursor, 2, 1)
	if err != nil || !secondBatch.LockAcquired || secondBatch.Scanned != 2 || secondBatch.Claimed != 1 || secondBatch.Done || secondBatch.NextCursor == nil {
		_ = attachTx.Rollback()
		t.Fatalf("second bounded batch unexpected: %+v err=%v", secondBatch, err)
	}
	thirdBatch, err := store.ScheduleEventPayloadCleanupBatch(ctx, secondBatch.NextCursor, 2, 1)
	if err != nil || !thirdBatch.LockAcquired || thirdBatch.Scanned != 1 || thirdBatch.Claimed != 1 || !thirdBatch.Done {
		_ = attachTx.Rollback()
		t.Fatalf("third bounded batch unexpected: %+v err=%v", thirdBatch, err)
	}
	_ = attachTx.Rollback()

	jobs, err := store.LeaseObjectCleanupJobs(ctx, "race-verifier", 10)
	if err != nil || len(jobs) != 2 {
		t.Fatalf("leased orphan jobs = %d, err = %v; want exactly 2 orphans", len(jobs), err)
	}
	gotKeys := []string{jobs[0].Key, jobs[1].Key}
	slices.Sort(gotKeys)
	wantKeys := []string{"event/orphan-1.json", "event/orphan-2.json"}
	if !slices.Equal(gotKeys, wantKeys) {
		t.Fatalf("claimed keys = %v, want %v", gotKeys, wantKeys)
	}
	var protectedCount int
	if err := database.QueryRowContext(ctx, `SELECT count(*) FROM event_payload_blobs WHERE uuid IN ($1, $2, $3) AND state <> 'deleting'`, blobs[0].UUID, blobs[1].UUID, blobs[2].UUID).Scan(&protectedCount); err != nil || protectedCount != 3 {
		t.Fatalf("protected blobs = %d, err = %v; want 3", protectedCount, err)
	}
}

func TestEventPayloadBlobCleanupScaleAndExplainPostgres(t *testing.T) {
	url := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, provider := newIsolatedMigrationTestDatabase(t, url)
	if _, err := provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	store := &DB{mapperDB: yourbatis.NewDB(database, yourbatis.DialectPostgres)}

	eventRows := 100000
	blobRows := 18095
	internalRows := 20000
	toolCallRows := 20000
	if os.Getenv("SUP165_FULL_SCALE") == "1" {
		eventRows = 751444
		internalRows = 50000
	}
	const (
		orgUUID  = "52000000-0000-0000-0000-000000000001"
		wsUUID   = "52000000-0000-0000-0000-000000000002"
		envUUID  = "52000000-0000-0000-0000-000000000003"
		keyUUID  = "52000000-0000-0000-0000-000000000004"
		agtUUID  = "52000000-0000-0000-0000-000000000005"
		sessUUID = "52000000-0000-0000-0000-000000000010"
		csUUID   = "52000000-0000-0000-0000-000000000020"
	)
	seedStmts := []string{
		`SET synchronous_commit = off`,
		`INSERT INTO sessions (uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid, environment_uuid, environment_external_id, agent_uuid, agent_external_id, agent_version, agent_snapshot)
		 VALUES ('` + sessUUID + `', 'sesn_scale', '` + orgUUID + `', '` + wsUUID + `', '` + keyUUID + `', '` + envUUID + `', 'env_scale', '` + agtUUID + `', 'agent_scale', 1, '{}')`,
		`INSERT INTO code_sessions (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, environment_uuid, environment_external_id)
		 VALUES ('` + csUUID + `', 'csess_scale', '` + orgUUID + `', '` + wsUUID + `', '` + sessUUID + `', 'sesn_scale', '` + envUUID + `', 'env_scale')`,
		fmt.Sprintf(`INSERT INTO event_payload_blobs (uuid, external_id, organization_uuid, workspace_uuid, bucket, object_key, size_bytes, sha256, state, created_at, updated_at)
		 SELECT
		   ('52000000-0000-0000-0001-' || lpad(to_hex(g), 12, '0'))::uuid,
		   'epb_live_' || g,
		   '%s'::uuid, '%s'::uuid, 'history', 'event-payload/live-' || g || '.json', 40000, 'h' || g, 'attached',
		   now() - interval '10 days' + (g * interval '1 second'),
		   now() - interval '10 days' + (g * interval '1 second')
		 FROM generate_series(1, %d) AS g`, orgUUID, wsUUID, blobRows),
		fmt.Sprintf(`INSERT INTO event_payload_blobs (uuid, external_id, organization_uuid, workspace_uuid, bucket, object_key, size_bytes, sha256, state, created_at, updated_at)
		 SELECT
		   ('52000000-0000-0000-0002-' || lpad(to_hex(g), 12, '0'))::uuid,
		   'epb_del_' || g,
		   '%s'::uuid, '%s'::uuid, 'history', 'event-payload/del-' || g || '.json', 40000, 'd' || g, 'deleting',
		   now() - interval '20 days' + (g * interval '1 second'),
		   now() - interval '20 days' + (g * interval '1 second')
		 FROM generate_series(1, 5000) AS g`, orgUUID, wsUUID),
		fmt.Sprintf(`INSERT INTO session_events (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, event_type, payload, payload_blob_uuid, created_at)
		 SELECT
		   ('52000000-0000-0003-0000-' || lpad(to_hex(g), 12, '0'))::uuid,
		   'evt_s_' || g,
		   '%s'::uuid, '%s'::uuid, '%s'::uuid, 'sesn_scale', 'agent.message', '{"type":"agent.message"}'::jsonb,
		   CASE WHEN g <= 10000 THEN ('52000000-0000-0000-0001-' || lpad(to_hex(g), 12, '0'))::uuid ELSE NULL END,
		   now() - interval '5 days'
		 FROM generate_series(1, %d) AS g`, orgUUID, wsUUID, sessUUID, eventRows),
		fmt.Sprintf(`INSERT INTO code_session_internal_events (uuid, external_id, organization_uuid, workspace_uuid, code_session_uuid, code_session_external_id, sequence_num, event_type, payload_uuid, payload, payload_hash, payload_blob_uuid, created_at)
		 SELECT
		   ('52000000-0000-0004-0000-' || lpad(to_hex(g), 12, '0'))::uuid,
		   'ievt_s_' || g,
		   '%s'::uuid, '%s'::uuid, '%s'::uuid, 'csess_scale', g, 'assistant', 'p_' || g, '{"type":"assistant"}'::jsonb, 'ph' || g,
		   CASE WHEN g <= 6000 THEN ('52000000-0000-0000-0001-' || lpad(to_hex(10000 + g), 12, '0'))::uuid ELSE NULL END,
		   now() - interval '5 days'
		 FROM generate_series(1, %d) AS g`, orgUUID, wsUUID, csUUID, internalRows),
		fmt.Sprintf(`INSERT INTO sandbox_tool_calls (uuid, organization_uuid, workspace_uuid, code_session_uuid, external_id, thread_id, worker_epoch, tool_name, state, deadline_at, result_object_key, late_result)
		 SELECT
		   ('52000000-0000-0005-0000-' || lpad(to_hex(g), 12, '0'))::uuid,
		   '%s'::uuid, '%s'::uuid, '%s'::uuid, 'stc_' || g, 'thr_1', 1, 'bash', 'succeeded', now(),
		   CASE WHEN g <= 2000 THEN 'event-payload/live-' || (16000 + g) || '.json' ELSE NULL END,
		   CASE WHEN g > 2000 AND g <= 2085 THEN jsonb_build_object('object_key', 'event-payload/live-' || (16000 + g) || '.json') ELSE NULL END
		 FROM generate_series(1, %d) AS g`, orgUUID, wsUUID, csUUID, toolCallRows),
		`ANALYZE event_payload_blobs`,
		`ANALYZE session_events`,
		`ANALYZE code_session_internal_events`,
		`ANALYZE sandbox_tool_calls`,
		`ANALYZE code_sessions`,
		`ANALYZE sessions`,
	}
	for i, stmt := range seedStmts {
		if _, err := database.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}

	sampleIDs := make([]string, defaultEventPayloadCleanupScanLimit)
	for i := range sampleIDs {
		sampleIDs[i] = fmt.Sprintf("'52000000-0000-0000-0001-%012x'::uuid", 16000+i+1)
	}
	explainWindowSQL := `EXPLAIN (ANALYZE, BUFFERS)
		SELECT uuid, updated_at FROM event_payload_blobs
		WHERE state IN ('pending', 'attached')
		  AND updated_at < now() - interval '24 hours'
		ORDER BY updated_at, uuid
		LIMIT 256`
	explainClaimSQL := `EXPLAIN (ANALYZE, BUFFERS)
		WITH candidates AS (
		SELECT b.uuid FROM event_payload_blobs b
		WHERE b.uuid IN (` + strings.Join(sampleIDs, ",") + `)
		  AND b.state IN ('pending', 'attached')
		  AND b.updated_at < now() - interval '24 hours'
		  AND NOT EXISTS (SELECT 1 FROM session_events e WHERE e.workspace_uuid = b.workspace_uuid AND e.payload_blob_uuid = b.uuid AND e.deleted_at IS NULL)
		  AND NOT EXISTS (SELECT 1 FROM code_session_internal_events e WHERE e.workspace_uuid = b.workspace_uuid AND e.payload_blob_uuid = b.uuid AND e.deleted_at IS NULL)
		  AND NOT EXISTS (SELECT 1 FROM sandbox_tool_calls tc JOIN code_sessions cs ON cs.uuid=tc.code_session_uuid AND cs.workspace_uuid=tc.workspace_uuid AND cs.organization_uuid=tc.organization_uuid JOIN sessions s ON s.uuid=cs.session_uuid AND s.workspace_uuid=cs.workspace_uuid AND s.organization_uuid=cs.organization_uuid WHERE tc.workspace_uuid=b.workspace_uuid AND tc.organization_uuid=b.organization_uuid AND tc.result_object_key=b.object_key AND s.deleted_at IS NULL AND s.archived_at IS NULL)
		  AND NOT EXISTS (SELECT 1 FROM sandbox_tool_calls tc JOIN code_sessions cs ON cs.uuid=tc.code_session_uuid AND cs.workspace_uuid=tc.workspace_uuid AND cs.organization_uuid=tc.organization_uuid JOIN sessions s ON s.uuid=cs.session_uuid AND s.workspace_uuid=cs.workspace_uuid AND s.organization_uuid=cs.organization_uuid WHERE tc.workspace_uuid=b.workspace_uuid AND tc.organization_uuid=b.organization_uuid AND tc.late_result->>'object_key'=b.object_key AND s.deleted_at IS NULL AND s.archived_at IS NULL)
		ORDER BY b.updated_at, b.uuid LIMIT 10 FOR UPDATE OF b SKIP LOCKED
		)
		SELECT uuid FROM candidates`

	runExplain := func(label, query string) string {
		rows, err := database.QueryContext(ctx, query)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, line)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		text := strings.Join(lines, "\n")
		t.Logf("%s:\n%s", label, text)
		return text
	}
	windowPlan := runExplain("EXPLAIN ListCleanupWindow", explainWindowSQL)
	if !strings.Contains(windowPlan, "event_payload_blobs_active_cleanup_idx") {
		t.Fatalf("ListCleanupWindow did not use event_payload_blobs_active_cleanup_idx:\n%s", windowPlan)
	}
	claimPlan := runExplain("EXPLAIN ClaimCleanup (256-row window)", explainClaimSQL)
	for _, forbidden := range []string{"Seq Scan on session_events", "Seq Scan on sandbox_tool_calls", "Seq Scan on event_payload_blobs"} {
		if strings.Contains(claimPlan, forbidden) {
			t.Fatalf("ClaimCleanup plan contained %q:\n%s", forbidden, claimPlan)
		}
	}

	var batchDurations []time.Duration
	var cursor *EventPayloadCleanupCursor
	totalClaimed := 0
	totalScanned := 0
	for {
		batchStart := time.Now()
		res, err := store.ScheduleEventPayloadCleanupBatch(ctx, cursor, defaultEventPayloadCleanupScanLimit, 10)
		batchDurations = append(batchDurations, time.Since(batchStart))
		if err != nil {
			t.Fatal(err)
		}
		if !res.LockAcquired {
			t.Fatal("expected advisory lock acquisition")
		}
		totalScanned += res.Scanned
		totalClaimed += res.Claimed
		if res.Done {
			break
		}
		cursor = res.NextCursor
	}
	slices.Sort(batchDurations)
	p50 := batchDurations[len(batchDurations)/2]
	p95 := batchDurations[(len(batchDurations)*95)/100]
	maxDuration := batchDurations[len(batchDurations)-1]
	t.Logf("scale sweep (%d session_events, %d blobs): batches=%d scanned=%d claimed=%d p50=%v p95=%v max=%v",
		eventRows, blobRows, len(batchDurations), totalScanned, totalClaimed, p50, p95, maxDuration)
	if totalClaimed != 10 {
		t.Fatalf("claimed = %d, want exactly 10 orphans (zero live blobs deleted)", totalClaimed)
	}
	if p95 > 2*time.Second {
		t.Fatalf("batch p95 = %v exceeds 2s target", p95)
	}
}
