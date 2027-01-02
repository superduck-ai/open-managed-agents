package db

import (
	"io/fs"
	"strings"
	"testing"
)

func TestMigrationVersionsAreUnique(t *testing.T) {
	entries, err := fs.ReadDir(embeddedMigrations, "migrations")
	if err != nil {
		t.Fatalf("read migrations: %v", err)
	}

	filesByVersion := make(map[string]string, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		separator := strings.IndexByte(name, '_')
		if entry.IsDir() || separator < 1 || !strings.HasSuffix(name, ".sql") {
			continue
		}

		version := name[:separator]
		if existing, found := filesByVersion[version]; found {
			t.Fatalf("migration version %s is used by both %s and %s", version, existing, name)
		}
		filesByVersion[version] = name
	}
}

func TestRemoveMCPServerArchivingMigrationKeepsReversibleSchemaChange(t *testing.T) {
	migration, err := fs.ReadFile(embeddedMigrations, "migrations/00071_remove_mcp_server_archiving.sql")
	if err != nil {
		t.Fatalf("read MCP Server archiving removal migration: %v", err)
	}

	contents := strings.ToLower(string(migration))
	for _, fragment := range []string{
		"alter table mcp_servers",
		"drop column if exists archived_at",
		"add column if not exists archived_at timestamptz",
	} {
		if !strings.Contains(contents, fragment) {
			t.Fatalf("MCP Server archiving removal migration does not contain %q", fragment)
		}
	}
}

func TestSnapshotSessionSkillsMigrationSkipsExistingFiles(t *testing.T) {
	migration, err := fs.ReadFile(embeddedMigrations, "migrations/00048_snapshot_session_skills.sql")
	if err != nil {
		t.Fatalf("read Session Skill snapshot migration: %v", err)
	}

	guard := `and not exists (
		select 1
		from files existing
		where existing.uuid = resource.file_uuid
	)`
	if count := strings.Count(strings.ReplaceAll(string(migration), "\r\n", "\n"), guard); count != 2 {
		t.Fatalf("existing File guard count = %d, want one per Skill source", count)
	}
}

func TestSessionResourceMigrationsPreserveMainHistory(t *testing.T) {
	expected := []string{
		"00036_use_uuid_workspace_organization_reference.sql",
		"00037_drop_organization_external_id.sql",
		"00038_use_uuid_external_key_organization_reference.sql",
		"00039_use_uuid_admin_resource_references.sql",
		"00040_use_uuid_external_key_pagination.sql",
		"00041_use_uuid_resource_references.sql",
		"00042_use_uuid_orchestration_references.sql",
		"00043_use_uuid_runtime_references.sql",
		"00044_use_uuid_compatibility_references.sql",
		"00045_use_uuid_tunnel_references.sql",
		"00046_name_compatibility_workspace_display_ids.sql",
		"00047_unify_session_resources_and_files.sql",
		"00048_snapshot_session_skills.sql",
		"00049_add_vault_secret_envelope.sql",
		"00050_schedule_deployments_with_river.sql",
		"00051_remove_code_session_outbound_events.sql",
		"00052_use_session_uuid_for_environment_work.sql",
		"00053_add_workspace_llm_providers.sql",
		"00054_seal_mcp_oauth_flow_secrets.sql",
		"00055_allow_keyless_resource_creators.sql",
	}

	entries, err := fs.ReadDir(embeddedMigrations, "migrations")
	if err != nil {
		t.Fatalf("read migrations: %v", err)
	}
	actual := make([]string, 0, len(expected))
	for _, entry := range entries {
		name := entry.Name()
		if len(name) >= 5 && name[:5] >= "00036" && name[:5] <= "00055" {
			actual = append(actual, name)
		}
	}
	if strings.Join(actual, "\n") != strings.Join(expected, "\n") {
		t.Fatalf("migration history 00036-00055 = %v, want %v", actual, expected)
	}
}

func TestSplitPerfIndexMigrations00193To00196AreSingleIndexNoTx(t *testing.T) {
	cases := []struct {
		file  string
		index string
	}{
		{file: "migrations/00193_perf_overview_and_active_session_indexes.sql", index: "sessions_workspace_overview_v1_idx"},
		{file: "migrations/00194_perf_session_events_failures_window_index.sql", index: "session_events_workspace_failures_window_v1_idx"},
		{file: "migrations/00195_perf_sessions_active_updated_index.sql", index: "sessions_workspace_active_updated_v1_idx"},
		{file: "migrations/00196_perf_sessions_active_created_index.sql", index: "sessions_workspace_active_created_v1_idx"},
		{file: "migrations/00197_event_payload_blobs_active_cleanup_idx.sql", index: "event_payload_blobs_active_cleanup_idx"},
		{file: "migrations/00198_sandbox_tool_calls_result_object_key_idx.sql", index: "sandbox_tool_calls_result_object_key_idx"},
		{file: "migrations/00199_sandbox_tool_calls_late_result_object_key_idx.sql", index: "sandbox_tool_calls_late_result_object_key_idx"},
	}

	for _, tc := range cases {
		raw, err := fs.ReadFile(embeddedMigrations, tc.file)
		if err != nil {
			t.Fatalf("read %s: %v", tc.file, err)
		}
		text := strings.ReplaceAll(string(raw), "\r\n", "\n")
		if !strings.HasPrefix(text, "-- +goose NO TRANSACTION\n") {
			t.Fatalf("%s must start with -- +goose NO TRANSACTION", tc.file)
		}
		upAndDown := strings.Split(text, "-- +goose Down\n")
		if len(upAndDown) != 2 {
			t.Fatalf("%s must have exactly one -- +goose Down section", tc.file)
		}
		upSQL, downSQL := upAndDown[0], upAndDown[1]
		if got := strings.Count(upSQL, "DROP INDEX CONCURRENTLY IF EXISTS "); got != 1 {
			t.Fatalf("%s Up DROP INDEX CONCURRENTLY count = %d, want 1", tc.file, got)
		}
		if got := strings.Count(upSQL, "CREATE INDEX CONCURRENTLY IF NOT EXISTS "); got != 1 {
			t.Fatalf("%s Up CREATE INDEX CONCURRENTLY count = %d, want 1", tc.file, got)
		}
		if !strings.Contains(upSQL, "DROP INDEX CONCURRENTLY IF EXISTS "+tc.index+";") ||
			!strings.Contains(upSQL, "CREATE INDEX CONCURRENTLY IF NOT EXISTS "+tc.index+"\n") {
			t.Fatalf("%s Up does not manage expected index %s", tc.file, tc.index)
		}
		if got := strings.Count(downSQL, "DROP INDEX CONCURRENTLY IF EXISTS "); got != 1 {
			t.Fatalf("%s Down DROP INDEX CONCURRENTLY count = %d, want 1", tc.file, got)
		}
		if strings.TrimSuffix(downSQL, "\n") != "DROP INDEX CONCURRENTLY IF EXISTS "+tc.index+";" {
			t.Fatalf("%s Down = %q, want symmetric single-index drop for %s", tc.file, downSQL, tc.index)
		}
	}
}
