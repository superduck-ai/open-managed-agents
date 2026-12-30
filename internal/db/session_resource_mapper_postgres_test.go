//go:build integration

package db

import (
	"os"
	"reflect"
	"testing"
	"time"
	"uuid"

	"github.com/superduck-ai/yourbatis"
)

func TestListSessionResourcesBySessionUUIDsEquivalencePostgres(t *testing.T) {
	databaseURL := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, provider := newIsolatedMigrationTestDatabase(t, databaseURL)
	if _, err := provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	mapperDB := yourbatis.NewDB(database, yourbatis.DialectPostgres)
	store := &DB{mapperDB: mapperDB}

	orgUUID := uuid.NewV4().String()
	wsUUID := uuid.NewV4().String()
	envUUID := uuid.NewV4().String()
	agentUUID := uuid.NewV4().String()
	keyUUID := uuid.NewV4().String()
	session1UUID := "a1000000-0000-4000-8000-000000000001"
	session2UUID := "a2000000-0000-4000-8000-000000000002"
	baseTime := time.Date(2026, time.August, 10, 12, 0, 0, 0, time.UTC)

	execMapperFixtureSQL(t, ctx, mapperDB, `
		INSERT INTO sessions (uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid, environment_uuid, environment_external_id, agent_uuid, agent_external_id, agent_version, agent_snapshot, created_at)
		VALUES
			($1, 'sesn_eq_1', $3, $4, $5, $6, 'env_eq', $7, 'agent_eq', 1, '{"name":"Eq Agent"}'::jsonb, $8),
			($2, 'sesn_eq_2', $3, $4, $5, $6, 'env_eq', $7, 'agent_eq', 1, '{"name":"Eq Agent"}'::jsonb, $8)`,
		session1UUID, session2UUID, orgUUID, wsUUID, keyUUID, envUUID, agentUUID, baseTime)

	insertFile := func(fileUUID, extID string) {
		execMapperFixtureSQL(t, ctx, mapperDB, `
			INSERT INTO files (uuid, external_id, workspace_uuid, filename, mime_type, size_bytes, sha256, s3_bucket, s3_key, created_by_api_key_uuid)
			VALUES ($1, $2, $3, 'f.txt', 'text/plain', 1, 'deadbeef', 'bucket', $2, $4)`,
			fileUUID, extID, wsUUID, keyUUID)
	}
	insertFileResource := func(resUUID, extID, sessionUUID, sessionExtID, fileUUID, ownership, path string, createdAt time.Time) {
		execMapperFixtureSQL(t, ctx, mapperDB, `
			INSERT INTO session_resources (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, resource_type, file_uuid, file_ownership, path, parent_path, mount_path, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'file', $7, $8, $9, '/', $9, $10, $10)`,
			resUUID, extID, orgUUID, wsUUID, sessionUUID, sessionExtID, fileUUID, ownership, path, createdAt)
	}
	insertGitHubResource := func(resUUID, extID, sessionUUID, sessionExtID, secret string, createdAt time.Time) {
		execMapperFixtureSQL(t, ctx, mapperDB, `
			INSERT INTO session_resources (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, resource_type, secret_payload, github_repository_url, mount_path, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'github_repository', CAST($7 AS jsonb), 'https://github.com/example/repo', '/workspace/repo', $8, $8)`,
			resUUID, extID, orgUUID, wsUUID, sessionUUID, sessionExtID, secret, createdAt)
	}

	type outputSpec struct {
		resUUID   string
		extID     string
		fileUUID  string
		fileExtID string
		createdAt time.Time
	}
	seedSession := func(sessionUUID, sessionExtID, tag string, tiedTime time.Time) {
		refFile := uuid.NewV4().String()
		insertFile(refFile, "file_ref_"+tag)
		insertFileResource(uuid.NewV4().String(), "sres_ref_"+tag, sessionUUID, sessionExtID, refFile, "referenced", "/uploads/input.txt", tiedTime.Add(-2*time.Minute))
		insertGitHubResource(uuid.NewV4().String(), "sres_gh_"+tag, sessionUUID, sessionExtID, `{"token":"secret-`+tag+`"}`, tiedTime.Add(-time.Minute))
		outputs := []outputSpec{
			{resUUID: "b1000000-0000-4000-8000-0000000000" + tag + "1", extID: "sres_out_old_" + tag, fileUUID: uuid.NewV4().String(), fileExtID: "file_out_old_" + tag, createdAt: tiedTime.Add(-10 * time.Second)},
			{resUUID: "b2000000-0000-4000-8000-0000000000" + tag + "2", extID: "sres_out_tie_lo_" + tag, fileUUID: uuid.NewV4().String(), fileExtID: "file_out_tie_lo_" + tag, createdAt: tiedTime},
			{resUUID: "b9000000-0000-4000-8000-0000000000" + tag + "3", extID: "sres_out_tie_hi_" + tag, fileUUID: uuid.NewV4().String(), fileExtID: "file_out_tie_hi_" + tag, createdAt: tiedTime},
			{resUUID: "b5000000-0000-4000-8000-0000000000" + tag + "4", extID: "sres_out_newest_" + tag, fileUUID: uuid.NewV4().String(), fileExtID: "file_out_newest_" + tag, createdAt: tiedTime.Add(10 * time.Second)},
		}
		for _, out := range outputs {
			insertFile(out.fileUUID, out.fileExtID)
			insertFileResource(out.resUUID, out.extID, sessionUUID, sessionExtID, out.fileUUID, "owned", "/outputs/"+out.extID+".txt", out.createdAt)
		}
	}
	seedSession(session1UUID, "sesn_eq_1", "1", baseTime)
	seedSession(session2UUID, "sesn_eq_2", "2", baseTime)

	mapper := NewSessionResourceMapper(mapperDB)
	const capOutputs = 2
	batchRows, err := mapper.ListBySessionUUIDs(ctx, wsUUID, []string{session1UUID, session2UUID}, capOutputs)
	if err != nil {
		t.Fatalf("ListBySessionUUIDs error = %v", err)
	}
	batchBySession := map[string][]string{}
	for _, row := range batchRows {
		if len(row.SecretPayload) != 0 {
			t.Fatalf("ListBySessionUUIDs unexpectedly returned secret_payload for %s", row.ExternalID)
		}
		batchBySession[row.SessionUUID] = append(batchBySession[row.SessionUUID], row.ExternalID)
	}

	for _, tc := range []struct {
		sessionUUID  string
		sessionExtID string
		tag          string
	}{
		{session1UUID, "sesn_eq_1", "1"},
		{session2UUID, "sesn_eq_2", "2"},
	} {
		singleRows, err := mapper.List(ctx, wsUUID, tc.sessionExtID, capOutputs)
		if err != nil {
			t.Fatalf("List(%s) error = %v", tc.sessionExtID, err)
		}
		wantIDs := make([]string, 0, len(singleRows))
		for _, row := range singleRows {
			wantIDs = append(wantIDs, row.ExternalID)
		}
		if !reflect.DeepEqual(batchBySession[tc.sessionUUID], wantIDs) {
			t.Fatalf("session %s batch order = %#v, want single-session order %#v", tc.sessionExtID, batchBySession[tc.sessionUUID], wantIDs)
		}
		expected := []string{
			"sres_out_newest_" + tc.tag,
			"sres_out_tie_hi_" + tc.tag,
			"sres_gh_" + tc.tag,
			"sres_ref_" + tc.tag,
		}
		if !reflect.DeepEqual(wantIDs, expected) {
			t.Fatalf("session %s capped+ordered IDs = %#v, want %#v", tc.sessionExtID, wantIDs, expected)
		}
	}

	singleResources, err := store.ListSessionResources(ctx, wsUUID, "sesn_eq_1")
	if err != nil {
		t.Fatalf("store.ListSessionResources error = %v", err)
	}
	batchResources, err := store.ListSessionResourcesBySessionUUIDs(ctx, wsUUID, []string{session1UUID, session2UUID})
	if err != nil {
		t.Fatalf("store.ListSessionResourcesBySessionUUIDs error = %v", err)
	}
	var foundSingleSecret, foundBatchGH bool
	for _, res := range singleResources {
		if res.ExternalID == "sres_gh_1" && len(res.SecretPayload) > 0 {
			foundSingleSecret = true
		}
	}
	for _, res := range batchResources[session1UUID] {
		if res.ExternalID == "sres_gh_1" {
			foundBatchGH = true
			if len(res.SecretPayload) != 0 {
				t.Fatalf("batch store.ListSessionResourcesBySessionUUIDs leaked SecretPayload: %s", string(res.SecretPayload))
			}
		}
	}
	if !foundSingleSecret || !foundBatchGH {
		t.Fatalf("secret_payload verification failed: single=%t batch=%t", foundSingleSecret, foundBatchGH)
	}
}
