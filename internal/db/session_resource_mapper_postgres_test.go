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

	orgUUID, wsUUID, envUUID, agentUUID, keyUUID := uuid.NewV4().String(), uuid.NewV4().String(), uuid.NewV4().String(), uuid.NewV4().String(), uuid.NewV4().String()
	sessions := []struct{ id, ext, tag string }{
		{"a1000000-0000-4000-8000-000000000001", "sesn_eq_1", "1"},
		{"a2000000-0000-4000-8000-000000000002", "sesn_eq_2", "2"},
	}
	baseTime := time.Date(2026, time.August, 10, 12, 0, 0, 0, time.UTC)

	insertFile := func(fileUUID, extID string) {
		execMapperFixtureSQL(t, ctx, mapperDB, `
			INSERT INTO files (uuid, external_id, workspace_uuid, filename, mime_type, size_bytes, sha256, s3_bucket, s3_key, created_by_api_key_uuid)
			VALUES ($1, $2, $3, 'f.txt', 'text/plain', 1, 'deadbeef', 'bucket', $2, $4)`, fileUUID, extID, wsUUID, keyUUID)
	}
	for _, s := range sessions {
		execMapperFixtureSQL(t, ctx, mapperDB, `
			INSERT INTO sessions (uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid, environment_uuid, environment_external_id, agent_uuid, agent_external_id, agent_version, agent_snapshot, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'env_eq', $7, 'agent_eq', 1, '{"name":"Eq Agent"}'::jsonb, $8)`,
			s.id, s.ext, orgUUID, wsUUID, keyUUID, envUUID, agentUUID, baseTime)
		refFile := uuid.NewV4().String()
		insertFile(refFile, "file_ref_"+s.tag)
		execMapperFixtureSQL(t, ctx, mapperDB, `
			INSERT INTO session_resources (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, resource_type, file_uuid, file_ownership, path, parent_path, mount_path, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'file', $7, 'referenced', '/uploads/input.txt', '/', '/uploads/input.txt', $8, $8)`,
			uuid.NewV4().String(), "sres_ref_"+s.tag, orgUUID, wsUUID, s.id, s.ext, refFile, baseTime.Add(-2*time.Minute))
		execMapperFixtureSQL(t, ctx, mapperDB, `
			INSERT INTO session_resources (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, resource_type, secret_payload, github_repository_url, mount_path, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'github_repository', CAST($7 AS jsonb), 'https://github.com/example/repo', '/workspace/repo', $8, $8)`,
			uuid.NewV4().String(), "sres_gh_"+s.tag, orgUUID, wsUUID, s.id, s.ext, `{"token":"secret-`+s.tag+`"}`, baseTime.Add(-time.Minute))
		for _, out := range []struct {
			resUUID, extID string
			at             time.Time
		}{
			{"b1000000-0000-4000-8000-0000000000" + s.tag + "1", "sres_out_old_" + s.tag, baseTime.Add(-10 * time.Second)},
			{"b2000000-0000-4000-8000-0000000000" + s.tag + "2", "sres_out_tie_lo_" + s.tag, baseTime},
			{"b9000000-0000-4000-8000-0000000000" + s.tag + "3", "sres_out_tie_hi_" + s.tag, baseTime},
			{"b5000000-0000-4000-8000-0000000000" + s.tag + "4", "sres_out_newest_" + s.tag, baseTime.Add(10 * time.Second)},
		} {
			fUUID := uuid.NewV4().String()
			insertFile(fUUID, "file_"+out.extID)
			execMapperFixtureSQL(t, ctx, mapperDB, `
				INSERT INTO session_resources (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, resource_type, file_uuid, file_ownership, path, parent_path, mount_path, created_at, updated_at)
				VALUES ($1, $2, $3, $4, $5, $6, 'file', $7, 'owned', $8, '/', $8, $9, $9)`,
				out.resUUID, out.extID, orgUUID, wsUUID, s.id, s.ext, fUUID, "/outputs/"+out.extID+".txt", out.at)
		}
	}

	mapper := NewSessionResourceMapper(mapperDB)
	batchRows, err := mapper.ListBySessionUUIDs(ctx, wsUUID, []string{sessions[0].id, sessions[1].id}, 2)
	if err != nil {
		t.Fatalf("ListBySessionUUIDs error = %v", err)
	}
	batchBySession := map[string][]string{}
	for _, row := range batchRows {
		if len(row.SecretPayload) != 0 {
			t.Fatalf("ListBySessionUUIDs leaked secret_payload for %s", row.ExternalID)
		}
		batchBySession[row.SessionUUID] = append(batchBySession[row.SessionUUID], row.ExternalID)
	}
	for _, s := range sessions {
		singleRows, err := mapper.List(ctx, wsUUID, s.ext, 2)
		if err != nil {
			t.Fatal(err)
		}
		wantIDs := make([]string, len(singleRows))
		for i, r := range singleRows {
			wantIDs[i] = r.ExternalID
		}
		expected := []string{"sres_out_newest_" + s.tag, "sres_out_tie_hi_" + s.tag, "sres_gh_" + s.tag, "sres_ref_" + s.tag}
		if !reflect.DeepEqual(batchBySession[s.id], wantIDs) || !reflect.DeepEqual(wantIDs, expected) {
			t.Fatalf("session %s batch=%#v single=%#v want=%#v", s.ext, batchBySession[s.id], wantIDs, expected)
		}
	}
	batchRes, err := store.ListSessionResourcesBySessionUUIDs(ctx, wsUUID, []string{sessions[0].id, sessions[1].id})
	if err != nil {
		t.Fatal(err)
	}
	for _, res := range batchRes[sessions[0].id] {
		if res.ExternalID == "sres_gh_1" && len(res.SecretPayload) != 0 {
			t.Fatalf("store batch leaked SecretPayload: %s", res.SecretPayload)
		}
	}
}
