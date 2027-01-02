package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestEnvironmentMapperBuilderContracts(t *testing.T) {
	now := time.Date(2026, time.August, 5, 1, 2, 3, 0, time.UTC)
	params := environmentMapperTestWriteParams(now)
	page := environmentPageMapperParams{
		WorkspaceUUID: params.WorkspaceUUID, FetchLimit: 21,
		Cursor: &EnvironmentPageCursor{CreatedAt: now, UUID: "00000000-0000-4000-8000-000000000009"},
	}
	tests := []struct {
		name     string
		contract mapperBuilderContract
	}{
		{"insert", mapperBuilderContract{
			statement: environmentMapperInsertStatement, bound: buildEnvironmentMapperInsert(yourbatis.DialectPostgres, params),
			wantID: "EnvironmentMapper.Insert", wantKind: yourbatis.StatementInsert,
			wantArgumentNames: []string{
				"params.UUID", "params.ExternalID", "params.OrganizationUUID", "params.WorkspaceUUID",
				"params.CreatedByAPIKeyUUID", "params.Name", "params.Description", "params.Config", "params.Metadata",
				"params.Scope", "params.Provider", "params.ResolvedTemplate", "params.ResolvedBuildJobID", "params.ResolvedPackages", "params.BuildJobID", "params.CreatedAt", "params.CreatedAt",
			},
			wantSensitiveArgumentNames: []string{"params.Config", "params.Metadata"},
			wantSQLFragments:           []string{"INSERT INTO environments", "CAST($8 AS jsonb)", "RETURNING"},
		}},
		{"find", mapperBuilderContract{
			statement: environmentMapperFindByExternalIDStatement,
			bound:     buildEnvironmentMapperFindByExternalID(yourbatis.DialectPostgres, params.WorkspaceUUID, params.ExternalID),
			wantID:    "EnvironmentMapper.FindByExternalID", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "externalID"}, wantSQLFragments: []string{"FROM environments", "external_id = $2"},
		}},
		{"find by UUID", mapperBuilderContract{
			statement: environmentMapperFindByUUIDStatement,
			bound:     buildEnvironmentMapperFindByUUID(yourbatis.DialectPostgres, params.WorkspaceUUID, params.UUID),
			wantID:    "EnvironmentMapper.FindByUUID", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "environmentUUID"}, wantSQLFragments: []string{"uuid = $2"},
		}},
		{"update", mapperBuilderContract{
			statement: environmentMapperUpdateByExternalIDStatement,
			bound:     buildEnvironmentMapperUpdateByExternalID(yourbatis.DialectPostgres, params),
			wantID:    "EnvironmentMapper.UpdateByExternalID", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{
				"params.Name", "params.Description", "params.Config", "params.Metadata", "params.Scope",
				"params.ResolvedTemplate", "params.ResolvedBuildJobID", "params.ResolvedPackages", "params.BuildJobID", "params.UpdatedAt", "params.WorkspaceUUID", "params.ExternalID",
				"params.Name", "params.Description", "params.Config", "params.Metadata", "params.Scope", "params.ResolvedTemplate", "params.ResolvedBuildJobID", "params.ResolvedPackages", "params.BuildJobID",
			},
			wantSensitiveArgumentNames: []string{"params.Config", "params.Metadata", "params.Config", "params.Metadata"},
			wantSQLFragments: []string{"UPDATE environments", "resolved_build_job_id = $7", "resolved_packages = CAST($8 AS jsonb)", "workspace_uuid = $11", "RETURNING",
				"name IS DISTINCT FROM $13", "description IS DISTINCT FROM $14", "config IS DISTINCT FROM CAST($15 AS jsonb)",
				"metadata IS DISTINCT FROM CAST($16 AS jsonb)", "scope IS DISTINCT FROM $17", "resolved_template IS DISTINCT FROM $18",
				"resolved_build_job_id IS DISTINCT FROM $19", "resolved_packages IS DISTINCT FROM CAST($20 AS jsonb)", "build_job_id IS DISTINCT FROM $21"},
		}},
		{"archive", mapperBuilderContract{
			statement: environmentMapperArchiveByExternalIDStatement,
			bound:     buildEnvironmentMapperArchiveByExternalID(yourbatis.DialectPostgres, params.WorkspaceUUID, params.ExternalID),
			wantID:    "EnvironmentMapper.ArchiveByExternalID", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"workspaceUUID", "externalID"}, wantSQLFragments: []string{"archived_at = COALESCE", "archived_at IS NULL", "RETURNING"},
		}},
		{"lock UUID", mapperBuilderContract{
			statement: environmentMapperLockUUIDByExternalIDStatement,
			bound:     buildEnvironmentMapperLockUUIDByExternalID(yourbatis.DialectPostgres, params.WorkspaceUUID, params.ExternalID),
			wantID:    "EnvironmentMapper.LockUUIDByExternalID", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "externalID"}, wantSQLFragments: []string{"SELECT uuid", "FOR UPDATE"},
		}},
		{"soft delete", mapperBuilderContract{
			statement: environmentMapperSoftDeleteByUUIDStatement,
			bound:     buildEnvironmentMapperSoftDeleteByUUID(yourbatis.DialectPostgres, params.WorkspaceUUID, params.UUID),
			wantID:    "EnvironmentMapper.SoftDeleteByUUID", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"workspaceUUID", "environmentUUID"}, wantSQLFragments: []string{"deleted_at = COALESCE", "uuid = $2"},
		}},
		{"list page", mapperBuilderContract{
			statement: environmentMapperListPageStatement, bound: buildEnvironmentMapperListPage(yourbatis.DialectPostgres, page),
			wantID: "EnvironmentMapper.ListPage", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"params.WorkspaceUUID", "params.Cursor.CreatedAt", "params.Cursor.UUID", "params.FetchLimit"},
			wantSQLFragments:  []string{"archived_at IS NULL", "(created_at, uuid) < ($2, $3)", "LIMIT $4"},
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) { assertMapperBuilderContract(t, test.contract) })
	}
}

func TestEnvironmentListFilterBindings(t *testing.T) {
	for _, tc := range []struct {
		name            string
		includeArchived bool
		archivedOnly    bool
		search          string
		fragments       []string
		names           []string
	}{
		{name: "active", fragments: []string{"archived_at IS NULL"}, names: []string{"params.WorkspaceUUID", "params.FetchLimit"}},
		{name: "all", includeArchived: true, fragments: []string{"deleted_at IS NULL"}, names: []string{"params.WorkspaceUUID", "params.FetchLimit"}},
		{name: "archived search", includeArchived: true, archivedOnly: true, search: "literal_%", fragments: []string{"archived_at IS NOT NULL", "external_id = $2", "strpos(lower(name), lower($3)) > 0", "LIMIT $4"}, names: []string{"params.WorkspaceUUID", "params.Search", "params.Search", "params.FetchLimit"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bound := buildEnvironmentMapperListPage(yourbatis.DialectPostgres, environmentPageMapperParams{WorkspaceUUID: "workspace", FetchLimit: 51, IncludeArchived: tc.includeArchived, ArchivedOnly: tc.archivedOnly, Search: tc.search})
			assertMapperBuilderContract(t, mapperBuilderContract{statement: environmentMapperListPageStatement, bound: bound, wantID: "EnvironmentMapper.ListPage", wantKind: yourbatis.StatementSelect, wantArgumentNames: tc.names, wantSQLFragments: tc.fragments})
			if tc.includeArchived && !tc.archivedOnly && strings.Contains(bound.SQL, "archived_at IS NULL") {
				t.Fatal("all excludes archived rows")
			}
			if tc.search != "" {
				if bound.Args[1].Value != tc.search || bound.Args[2].Value != tc.search {
					t.Fatalf("search values = %+v", bound.Args)
				}
			}
		})
	}
}

func TestEnvironmentKeyAndWorkerPollMapperBuilderContracts(t *testing.T) {
	params := environmentKeyUpsertParams{
		ExternalID: "envkey_test", OrganizationUUID: "00000000-0000-4000-8000-000000000001",
		WorkspaceUUID:         "00000000-0000-4000-8000-000000000002",
		EnvironmentUUID:       "00000000-0000-4000-8000-000000000003",
		EnvironmentExternalID: "env_test", KeyHash: "hash",
	}
	tests := []struct {
		name     string
		contract mapperBuilderContract
	}{
		{"upsert key", mapperBuilderContract{
			statement: environmentKeyMapperUpsertStatement, bound: buildEnvironmentKeyMapperUpsert(yourbatis.DialectPostgres, params),
			wantID: "EnvironmentKeyMapper.Upsert", wantKind: yourbatis.StatementInsert,
			wantArgumentNames: []string{
				"params.ExternalID", "params.OrganizationUUID", "params.WorkspaceUUID",
				"params.EnvironmentUUID", "params.EnvironmentExternalID", "params.KeyHash",
			},
			wantSensitiveArgumentNames: []string{"params.KeyHash"},
			wantSQLFragments:           []string{"INSERT INTO environment_keys", "ON CONFLICT", "key_hash = EXCLUDED.key_hash"},
		}},
		{"find key", mapperBuilderContract{
			statement: environmentKeyMapperFindAndTouchByHashStatement,
			bound:     buildEnvironmentKeyMapperFindAndTouchByHash(yourbatis.DialectPostgres, params.KeyHash),
			wantID:    "EnvironmentKeyMapper.FindAndTouchByHash", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"keyHash"}, wantSensitiveArgumentNames: []string{"keyHash"},
			wantSQLFragments: []string{"UPDATE environment_keys", "JOIN workspaces", "workspace_external_id", "AND (last_used_at IS NULL OR last_used_at < NOW() - INTERVAL '60 seconds')"},
		}},
		{"record poll", mapperBuilderContract{
			statement: environmentWorkerPollMapperUpsertStatement,
			bound:     buildEnvironmentWorkerPollMapperUpsert(yourbatis.DialectPostgres, params.WorkspaceUUID, params.EnvironmentExternalID, "worker"),
			wantID:    "EnvironmentWorkerPollMapper.Upsert", wantKind: yourbatis.StatementInsert,
			wantArgumentNames: []string{"workerID", "workspaceUUID", "environmentExternalID"},
			wantSQLFragments:  []string{"INSERT INTO environment_worker_polls", "FROM environments", "ON CONFLICT"},
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) { assertMapperBuilderContract(t, test.contract) })
	}
}

func TestEnvironmentWorkMapperBuilderContracts(t *testing.T) {
	now := time.Date(2026, time.August, 5, 1, 2, 3, 0, time.UTC)
	params := environmentWorkMapperTestWriteParams(now)
	workerID := "worker"
	metadataParams := environmentWorkMetadataParams{
		WorkspaceUUID: params.WorkspaceUUID, EnvironmentExternalID: params.EnvironmentExternalID,
		WorkExternalID: params.ExternalID, Metadata: []byte(`{}`),
	}
	heartbeatParams := environmentWorkHeartbeatParams{
		WorkspaceUUID: params.WorkspaceUUID, EnvironmentExternalID: params.EnvironmentExternalID,
		WorkUUID: params.UUID, State: "active", TTLSeconds: 60,
	}
	recoveryParams := environmentWorkRecoveryRetryParams{
		OrganizationUUID: params.OrganizationUUID, WorkspaceUUID: params.WorkspaceUUID,
		EnvironmentUUID: params.EnvironmentUUID, WorkUUID: params.UUID, RetryAt: now,
	}
	stopParams := environmentWorkStopParams{
		WorkspaceUUID: params.WorkspaceUUID, EnvironmentExternalID: params.EnvironmentExternalID,
		WorkExternalID: params.ExternalID, State: "stopped",
	}
	page := environmentWorkPageMapperParams{
		WorkspaceUUID: params.WorkspaceUUID, EnvironmentExternalID: params.EnvironmentExternalID, FetchLimit: 21,
		Cursor: &EnvironmentWorkPageCursor{CreatedAt: now, UUID: "00000000-0000-4000-8000-000000000009"},
	}
	tests := []struct {
		name     string
		contract mapperBuilderContract
	}{
		{"insert", mapperBuilderContract{
			statement: environmentWorkMapperInsertStatement, bound: buildEnvironmentWorkMapperInsert(yourbatis.DialectPostgres, params),
			wantID: "EnvironmentWorkMapper.Insert", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{
				"params.UUID", "params.ExternalID", "params.OrganizationUUID", "params.WorkspaceUUID",
				"params.EnvironmentUUID", "params.EnvironmentExternalID", "params.SessionUUID", "params.Metadata",
				"params.Secret", "params.State", "params.CreatedAt", "params.CreatedAt", "params.CreatedAt", "params.TraceParent",
				"params.OrganizationUUID", "params.WorkspaceUUID", "params.EnvironmentUUID", "params.SessionUUID",
			},
			wantSensitiveArgumentNames: []string{"params.Metadata", "params.Secret"},
			wantSQLFragments: []string{
				"WITH changed AS", "INSERT INTO environment_work", "session_uuid", "CAST($8 AS jsonb)",
				"FROM sessions source_session", "source_session.uuid = $18", "RETURNING", "JOIN sessions session",
			},
		}},
		{"count active", mapperBuilderContract{
			statement: environmentWorkMapperCountActiveStatement,
			bound:     buildEnvironmentWorkMapperCountActive(yourbatis.DialectPostgres, params.WorkspaceUUID, params.EnvironmentUUID),
			wantID:    "EnvironmentWorkMapper.CountActive", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "environmentUUID"}, wantSQLFragments: []string{"SELECT COUNT(*)", "state <> 'stopped'"},
		}},
		{"find", mapperBuilderContract{
			statement: environmentWorkMapperFindByExternalIDStatement,
			bound:     buildEnvironmentWorkMapperFindByExternalID(yourbatis.DialectPostgres, params.WorkspaceUUID, params.EnvironmentExternalID, params.ExternalID),
			wantID:    "EnvironmentWorkMapper.FindByExternalID", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "environmentExternalID", "workExternalID"}, wantSQLFragments: []string{"FROM environment_work", "JOIN sessions session", "session.external_id AS session_external_id", "external_id = $3"},
		}},
		{"find latest", mapperBuilderContract{
			statement: environmentWorkMapperFindLatestBySessionStatement,
			bound:     buildEnvironmentWorkMapperFindLatestBySession(yourbatis.DialectPostgres, params.WorkspaceUUID, params.EnvironmentExternalID, params.SessionUUID),
			wantID:    "EnvironmentWorkMapper.FindLatestBySession", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "environmentExternalID", "sessionUUID"},
			wantSQLFragments:  []string{"work.session_uuid = $3", "ORDER BY work.created_at DESC", "JOIN sessions session"},
		}},
		{"list page", mapperBuilderContract{
			statement: environmentWorkMapperListPageStatement, bound: buildEnvironmentWorkMapperListPage(yourbatis.DialectPostgres, page),
			wantID: "EnvironmentWorkMapper.ListPage", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{
				"params.WorkspaceUUID", "params.EnvironmentExternalID", "params.Cursor.CreatedAt",
				"params.Cursor.UUID", "params.FetchLimit",
			},
			wantSQLFragments: []string{"(work.created_at, work.uuid) < ($3, $4)", "LIMIT $5"},
		}},
		{"claim for environment", mapperBuilderContract{
			statement: environmentWorkMapperClaimForEnvironmentStatement,
			bound:     buildEnvironmentWorkMapperClaimForEnvironment(yourbatis.DialectPostgres, params.WorkspaceUUID, params.EnvironmentExternalID, &workerID, now),
			wantID:    "EnvironmentWorkMapper.ClaimForEnvironment", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workerID", "claimExpiresAt", "workspaceUUID", "environmentExternalID"},
			wantSQLFragments:  []string{"WITH changed AS", "FOR UPDATE SKIP LOCKED", "RETURNING", "JOIN sessions session"},
		}},
		{"claim next", mapperBuilderContract{
			statement: environmentWorkMapperClaimNextStatement,
			bound:     buildEnvironmentWorkMapperClaimNext(yourbatis.DialectPostgres, &workerID, now),
			wantID:    "EnvironmentWorkMapper.ClaimNext", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workerID", "claimExpiresAt"},
			wantSQLFragments:  []string{"WITH changed AS", "FOR UPDATE SKIP LOCKED", "RETURNING", "JOIN sessions session", "AND (state = 'queued' OR (", "environment.config ->> 'type' = 'self_hosted'", "environment_work.acknowledged_at IS NOT NULL", "AND NOT EXISTS ("},
		}},
		{"lock", mapperBuilderContract{
			statement: environmentWorkMapperLockByExternalIDStatement,
			bound:     buildEnvironmentWorkMapperLockByExternalID(yourbatis.DialectPostgres, params.WorkspaceUUID, params.EnvironmentExternalID, params.ExternalID),
			wantID:    "EnvironmentWorkMapper.LockByExternalID", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "environmentExternalID", "workExternalID"}, wantSQLFragments: []string{"FOR UPDATE"},
		}},
		{"ack", mapperBuilderContract{
			statement: environmentWorkMapperAckByExternalIDStatement,
			bound:     buildEnvironmentWorkMapperAckByExternalID(yourbatis.DialectPostgres, params.WorkspaceUUID, params.EnvironmentExternalID, params.ExternalID),
			wantID:    "EnvironmentWorkMapper.AckByExternalID", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "environmentExternalID", "workExternalID"}, wantSQLFragments: []string{"WITH changed AS", "acknowledged_at = COALESCE", "RETURNING", "JOIN sessions session"},
		}},
		{"metadata", mapperBuilderContract{
			statement: environmentWorkMapperUpdateMetadataStatement,
			bound:     buildEnvironmentWorkMapperUpdateMetadata(yourbatis.DialectPostgres, metadataParams),
			wantID:    "EnvironmentWorkMapper.UpdateMetadata", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{
				"params.Metadata", "params.WorkspaceUUID", "params.EnvironmentExternalID", "params.WorkExternalID",
			},
			wantSensitiveArgumentNames: []string{"params.Metadata"}, wantSQLFragments: []string{"WITH changed AS", "CAST($1 AS jsonb)", "RETURNING", "JOIN sessions session"},
		}},
		{"requeue recoverable work", mapperBuilderContract{
			statement: environmentWorkMapperRequeueIfRecoverableStatement,
			bound:     buildEnvironmentWorkMapperRequeueIfRecoverable(yourbatis.DialectPostgres, recoveryParams),
			wantID:    "EnvironmentWorkMapper.RequeueIfRecoverable", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{
				"params.RetryAt", "params.RetryAt", "params.OrganizationUUID", "params.WorkspaceUUID",
				"params.EnvironmentUUID", "params.WorkUUID", "params.AllowInitial",
			},
			wantSQLFragments: []string{
				"state = 'queued'", "queued_at = $1", "claim_expires_at = $2", "state IN ('starting', 'active')",
				"EXISTS", "code_session.session_uuid = environment_work.session_uuid",
				"session.status != 'terminated'", "session.archived_at IS NULL", "session.deleted_at IS NULL",
			},
		}},
		{"heartbeat", mapperBuilderContract{
			statement: environmentWorkMapperHeartbeatStatement,
			bound:     buildEnvironmentWorkMapperHeartbeat(yourbatis.DialectPostgres, heartbeatParams),
			wantID:    "EnvironmentWorkMapper.Heartbeat", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{
				"params.State", "params.TTLSeconds", "params.WorkUUID", "params.WorkspaceUUID", "params.EnvironmentExternalID",
			},
			wantSQLFragments: []string{"WITH changed AS", "latest_heartbeat_at = NOW()", "uuid = $3", "RETURNING", "JOIN sessions session"},
		}},
		{"stop", mapperBuilderContract{
			statement: environmentWorkMapperStopStatement, bound: buildEnvironmentWorkMapperStop(yourbatis.DialectPostgres, stopParams),
			wantID: "EnvironmentWorkMapper.Stop", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{
				"params.State", "params.State", "params.WorkspaceUUID", "params.EnvironmentExternalID", "params.WorkExternalID",
			},
			wantSQLFragments: []string{"WITH changed AS", "WHEN $2 = 'stopped'", "RETURNING", "JOIN sessions session"},
		}},
		{"stats", mapperBuilderContract{
			statement: environmentWorkMapperStatsStatement,
			bound:     buildEnvironmentWorkMapperStats(yourbatis.DialectPostgres, params.WorkspaceUUID, params.EnvironmentExternalID),
			wantID:    "EnvironmentWorkMapper.Stats", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "environmentExternalID", "workspaceUUID", "environmentExternalID"},
			wantSQLFragments:  []string{"COUNT(DISTINCT worker_id)", "INTERVAL '30 seconds'"},
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assertMapperBuilderContract(t, test.contract)
			if strings.Contains(test.contract.bound.SQL, "data->>") ||
				strings.Contains(test.contract.bound.SQL, "work.data") {
				t.Fatalf("Environment Work SQL still reads JSON data: %q", test.contract.bound.SQL)
			}
		})
	}
}

func TestEnvironmentSandboxMapperBuilderContracts(t *testing.T) {
	now := time.Date(2026, time.August, 5, 1, 2, 3, 0, time.UTC)
	params := environmentSandboxMapperTestWriteParams(now)
	stateParams := environmentSandboxStateParams{
		WorkspaceUUID: params.WorkspaceUUID, ExternalID: params.ExternalID, State: "running",
		ProviderSandboxID: params.ProviderSandboxID, LastError: params.LastError, StoppedAt: &now,
	}
	markRunningParams := environmentSandboxMarkRunningParams{
		WorkspaceUUID: params.WorkspaceUUID, SandboxUUID: params.UUID, ExternalID: params.ExternalID,
		ProviderSandboxID: "sandbox_test", InitialPhase: SandboxPhaseIdleRunning, ToolCallReadyAt: now, LeaseExpiresAt: &now,
	}
	retireParams := environmentSandboxRetireCreatingParams{
		WorkspaceUUID: params.WorkspaceUUID, SandboxUUID: params.UUID, ExternalID: params.ExternalID,
		ProviderSandboxID: "sandbox_test", LastError: "force stopped",
	}
	recoveryParams := environmentSandboxRecoveryParams{
		CodeSessionExternalID: "codesession_test",
		ProviderSandboxID:     "sandbox_test",
		LastError:             "sandbox not found",
	}
	tests := []struct {
		name     string
		contract mapperBuilderContract
	}{
		{"insert", mapperBuilderContract{
			statement: environmentSandboxMapperInsertStatement, bound: buildEnvironmentSandboxMapperInsert(yourbatis.DialectPostgres, params),
			wantID: "EnvironmentSandboxMapper.Insert", wantKind: yourbatis.StatementInsert,
			wantArgumentNames: []string{
				"params.UUID", "params.ExternalID", "params.OrganizationUUID", "params.WorkspaceUUID",
				"params.EnvironmentUUID", "params.EnvironmentExternalID", "params.WorkUUID", "params.WorkExternalID",
				"params.Provider", "params.Template", "params.ProviderSandboxID", "params.State", "params.Metadata",
				"params.LastError", "params.CreatedAt", "params.CreatedAt", "params.CreatedAt",
			},
			wantSensitiveArgumentNames: []string{"params.Metadata", "params.LastError"},
			wantSQLFragments:           []string{"INSERT INTO environment_sandboxes", "CAST($13 AS jsonb)", "RETURNING"},
		}},
		{"update", mapperBuilderContract{
			statement: environmentSandboxMapperUpdateStateStatement,
			bound:     buildEnvironmentSandboxMapperUpdateState(yourbatis.DialectPostgres, stateParams),
			wantID:    "EnvironmentSandboxMapper.UpdateState", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{
				"params.State", "params.WorkspaceUUID", "params.ExternalID", "params.StoppedAt", "params.StopReason", "params.ProviderSandboxID", "params.LastError",
			},
			wantSensitiveArgumentNames: []string{"params.LastError"}, wantSQLFragments: []string{"UPDATE environment_sandboxes", "workspace_uuid = $2", "resolved.removal_reason", "session_archived", "session_deleted"},
		}},
		{"defer failed kill to stopping", mapperBuilderContract{
			statement: environmentSandboxMapperDeferFailedKillToStoppingStatement,
			bound:     buildEnvironmentSandboxMapperDeferFailedKillToStopping(yourbatis.DialectPostgres, retireParams),
			wantID:    "EnvironmentSandboxMapper.DeferFailedKillToStopping", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames:          []string{"params.WorkspaceUUID", "params.SandboxUUID", "params.ExternalID", "params.ProviderSandboxID", "params.LastError"},
			wantSensitiveArgumentNames: []string{"params.LastError"},
			wantSQLFragments:           []string{"sandbox.state = 'failed'", "SET state = 'stopping'", "phase_state = 'stopping'", "COALESCE(sandbox.stop_reason, 'creation_failed')", "FOR UPDATE OF sandbox"},
		}},
		{"mark brain running", mapperBuilderContract{
			statement: environmentSandboxMapperMarkBrainRunningStatement,
			bound:     buildEnvironmentSandboxMapperMarkBrainRunning(yourbatis.DialectPostgres, markRunningParams),
			wantID:    "EnvironmentSandboxMapper.MarkBrainRunning", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{
				"params.WorkspaceUUID", "params.SandboxUUID", "params.ExternalID", "params.ProviderSandboxID",
				"params.ProviderSandboxID", "params.ProviderSandboxID",
				"params.InitialPhase", "params.ToolCallReadyAt", "params.LeaseExpiresAt",
			},
			wantSQLFragments: []string{
				"WITH target AS MATERIALIZED", "work.state = 'active'", "sandbox.state = 'creating'", "FOR UPDATE OF work, sandbox",
				"SET state = 'running'", "tool_call_ready_at = COALESCE(sandbox.tool_call_ready_at, $8)", "RETURNING sandbox.state AS state",
			},
		}},
		{"retire creating", mapperBuilderContract{
			statement: environmentSandboxMapperRetireCreatingStatement,
			bound:     buildEnvironmentSandboxMapperRetireCreating(yourbatis.DialectPostgres, retireParams),
			wantID:    "EnvironmentSandboxMapper.RetireCreating", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{
				"params.LastError", "params.WorkspaceUUID", "params.SandboxUUID", "params.ExternalID", "params.ProviderSandboxID",
			},
			wantSensitiveArgumentNames: []string{"params.LastError"},
			wantSQLFragments: []string{
				"UPDATE environment_sandboxes", "SET state = 'failed'", "uuid = $3", "provider_sandbox_id = $5", "state = 'creating'",
			},
		}},
		{"fail owned with provider", mapperBuilderContract{
			statement: environmentSandboxMapperFailOwnedStatement,
			bound: buildEnvironmentSandboxMapperFailOwned(yourbatis.DialectPostgres, environmentSandboxFailParams{
				WorkspaceUUID: params.WorkspaceUUID, SandboxUUID: params.UUID, ExternalID: params.ExternalID,
				ProviderSandboxID: params.ProviderSandboxID, LastError: "mount failed", StoppedAt: now,
			}),
			wantID: "EnvironmentSandboxMapper.FailOwned", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{
				"params.StoppedAt", "params.ProviderSandboxID", "params.LastError", "params.StoppedAt",
				"params.WorkspaceUUID", "params.SandboxUUID", "params.ExternalID", "params.ProviderSandboxID",
			},
			wantSensitiveArgumentNames: []string{"params.LastError"},
			wantSQLFragments: []string{
				"UPDATE environment_sandboxes", "SET state = 'failed'", "state IN ('creating', 'running')",
				"provider_sandbox_id IS NULL OR provider_sandbox_id = $8",
			},
		}},
		{"fail owned unbound", mapperBuilderContract{
			statement: environmentSandboxMapperFailOwnedStatement,
			bound: buildEnvironmentSandboxMapperFailOwned(yourbatis.DialectPostgres, environmentSandboxFailParams{
				WorkspaceUUID: params.WorkspaceUUID, SandboxUUID: params.UUID, ExternalID: params.ExternalID,
				LastError: "create failed", StoppedAt: now,
			}),
			wantID: "EnvironmentSandboxMapper.FailOwned", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{
				"params.StoppedAt", "params.ProviderSandboxID", "params.LastError", "params.StoppedAt",
				"params.WorkspaceUUID", "params.SandboxUUID", "params.ExternalID",
			},
			wantSensitiveArgumentNames: []string{"params.LastError"},
			wantSQLFragments: []string{
				"UPDATE environment_sandboxes", "SET state = 'failed'", "state IN ('creating', 'running')",
				"provider_sandbox_id IS NULL",
			},
		}},
		{"claim stopping", mapperBuilderContract{
			statement: environmentSandboxMapperClaimStoppingStatement,
			bound: buildEnvironmentSandboxMapperClaimStopping(yourbatis.DialectPostgres, environmentSandboxForceStopParams{
				WorkspaceUUID: params.WorkspaceUUID, ExternalID: params.ExternalID, ProviderSandboxID: "sandbox_test",
			}),
			wantID:            "EnvironmentSandboxMapper.ClaimStopping",
			wantKind:          yourbatis.StatementUpdate,
			wantArgumentNames: []string{"params.WorkspaceUUID", "params.ExternalID", "params.ProviderSandboxID"},
			wantSQLFragments:  []string{"UPDATE environment_sandboxes", "SET state = 'stopping'", "provider_sandbox_id = $3", "state IN ('creating', 'running', 'paused', 'stopping', 'failed')"},
		}},
		{"find stop status", mapperBuilderContract{
			statement:         environmentSandboxMapperFindStopStatusStatement,
			bound:             buildEnvironmentSandboxMapperFindStopStatus(yourbatis.DialectPostgres, params.WorkspaceUUID, params.ExternalID),
			wantID:            "EnvironmentSandboxMapper.FindStopStatus",
			wantKind:          yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "externalID"},
			wantSQLFragments:  []string{"SELECT state, provider_sandbox_id", "FROM environment_sandboxes", "workspace_uuid = $1", "external_id = $2"},
		}},
		{"record stopping error", mapperBuilderContract{
			statement: environmentSandboxMapperRecordStoppingErrorStatement,
			bound: buildEnvironmentSandboxMapperRecordStoppingError(yourbatis.DialectPostgres, environmentSandboxForceStopParams{
				WorkspaceUUID: params.WorkspaceUUID, ExternalID: params.ExternalID, ProviderSandboxID: "sandbox_test", LastError: params.LastError,
			}),
			wantID:                     "EnvironmentSandboxMapper.RecordStoppingError",
			wantKind:                   yourbatis.StatementUpdate,
			wantArgumentNames:          []string{"params.LastError", "params.WorkspaceUUID", "params.ExternalID", "params.ProviderSandboxID"},
			wantSensitiveArgumentNames: []string{"params.LastError"},
			wantSQLFragments:           []string{"UPDATE environment_sandboxes", "SET last_error = $1", "provider_sandbox_id = $4", "state = 'stopping'"},
		}},
		{"find active", mapperBuilderContract{
			statement: environmentSandboxMapperFindActiveForWorkStatement,
			bound:     buildEnvironmentSandboxMapperFindActiveForWork(yourbatis.DialectPostgres, params.WorkspaceUUID, params.EnvironmentExternalID, "work_test"),
			wantID:    "EnvironmentSandboxMapper.FindActiveForWork", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "environmentExternalID", "workExternalID"},
			wantSQLFragments:  []string{"FROM environment_sandboxes", "provider_sandbox_id IS NOT NULL", "LIMIT 1"},
		}},
		{"list for force stop", mapperBuilderContract{
			statement: environmentSandboxMapperListForForceStopStatement,
			bound:     buildEnvironmentSandboxMapperListForForceStop(yourbatis.DialectPostgres, params.WorkspaceUUID, *params.WorkUUID),
			wantID:    "EnvironmentSandboxMapper.ListForForceStop", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "workUUID"},
			wantSQLFragments: []string{
				"FROM environment_sandboxes",
				"workspace_uuid = $1",
				"work_uuid = $2",
				"provider_sandbox_id IS NOT NULL",
				"btrim(provider_sandbox_id) <> ''",
				"state IN ('creating', 'running', 'paused', 'stopping', 'failed')",
				"ORDER BY CASE WHEN state IN ('creating', 'running', 'paused', 'stopping') THEN 0 ELSE 1 END",
			},
		}},
		{"find by code session states", mapperBuilderContract{
			statement: environmentSandboxMapperFindByCodeSessionExternalIDAndStatesStatement,
			bound: buildEnvironmentSandboxMapperFindByCodeSessionExternalIDAndStates(
				yourbatis.DialectPostgres,
				"codesession_test",
				[]string{"running"},
				[]string{"idle", "running", "requires_action"},
			),
			wantID: "EnvironmentSandboxMapper.FindByCodeSessionExternalIDAndStates", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"sandboxState", "codeSessionExternalID", "workerStatus", "workerStatus", "workerStatus"},
			wantSQLFragments: []string{
				"JOIN environment_work", "work.session_uuid = code_session.session_uuid",
				"JOIN environment_sandboxes", "sandbox.state IN ( $1 )", "worker_status IN ( $3 , $4 , $5 )",
			},
		}},
		{"schedule recovery for code session", mapperBuilderContract{
			statement: environmentSandboxMapperScheduleRecoveryForCodeSessionStatement,
			bound: buildEnvironmentSandboxMapperScheduleRecoveryForCodeSession(
				yourbatis.DialectPostgres,
				recoveryParams,
			),
			wantID:   "EnvironmentSandboxMapper.ScheduleRecoveryForCodeSession",
			wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{
				"params.ProviderSandboxID", "params.CodeSessionExternalID", "params.LastError", "params.TraceParent",
			},
			wantSensitiveArgumentNames: []string{"params.LastError"},
			wantSQLFragments: []string{
				"WITH recovery_target AS", "FOR UPDATE OF code_session, work, sandbox",
				"work.session_uuid = code_session.session_uuid", "state = 'failed'", "state = 'queued'",
			},
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) { assertMapperBuilderContract(t, test.contract) })
	}
}

func TestEnvironmentMapperResultSemantics(t *testing.T) {
	ctx := context.Background()
	t.Run("environment scans string UUIDs", func(t *testing.T) {
		executor := newMapperTestExecutor(t, mapperTestResponse{
			columns: environmentMapperTestColumns(), rows: [][]driver.Value{environmentMapperTestRow()},
		})
		row, err := NewEnvironmentMapper(executor).FindByExternalID(ctx, "workspace", "environment")
		if err != nil || row.environment().UUID != "00000000-0000-4000-8000-000000000001" {
			t.Fatalf("FindByExternalID() = (%+v, %v)", row, err)
		}
	})

	t.Run("environment work scans string UUIDs", func(t *testing.T) {
		executor := newMapperTestExecutor(t, mapperTestResponse{
			columns: environmentWorkMapperTestColumns(), rows: [][]driver.Value{environmentWorkMapperTestRow()},
		})
		row, err := NewEnvironmentWorkMapper(executor).FindByExternalID(ctx, "workspace", "environment", "work")
		if err != nil || row.work().EnvironmentUUID != "00000000-0000-4000-8000-000000000003" {
			t.Fatalf("FindByExternalID() = (%+v, %v)", row, err)
		}
	})

	t.Run("zero rows preserves sql ErrNoRows", func(t *testing.T) {
		executor := newMapperTestExecutor(t, mapperTestResponse{columns: environmentMapperTestColumns()})
		_, err := NewEnvironmentMapper(executor).FindByExternalID(ctx, "workspace", "missing")
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("FindByExternalID() error = %v, want sql.ErrNoRows", err)
		}
	})

	t.Run("scalar and rows affected", func(t *testing.T) {
		scalarExecutor := newMapperTestExecutor(t, mapperTestResponse{
			columns: []string{"uuid"}, rows: [][]driver.Value{{"00000000-0000-4000-8000-000000000001"}},
		})
		uuid, err := NewEnvironmentMapper(scalarExecutor).LockUUIDByExternalID(ctx, "workspace", "environment")
		if err != nil || uuid == "" {
			t.Fatalf("LockUUIDByExternalID() = (%q, %v)", uuid, err)
		}
		rowsExecutor := newMapperTestExecutor(t, mapperTestResponse{rowsAffected: 1})
		rows, err := NewEnvironmentMapper(rowsExecutor).SoftDeleteByUUID(ctx, "workspace", uuid)
		if err != nil || rows != 1 {
			t.Fatalf("SoftDeleteByUUID() = (%d, %v)", rows, err)
		}
	})

	t.Run("scan error", func(t *testing.T) {
		row := environmentMapperTestRow()
		row[slices.Index(environmentMapperTestColumns(), "created_at")] = "not-a-time"
		executor := newMapperTestExecutor(t, mapperTestResponse{
			columns: environmentMapperTestColumns(), rows: [][]driver.Value{row},
		})
		if _, err := NewEnvironmentMapper(executor).FindByExternalID(ctx, "workspace", "environment"); err == nil {
			t.Fatal("FindByExternalID() scan error = nil")
		}
	})
}

func TestDeploymentAndEnvironmentMapperParamsPreserveJSONBoundaries(t *testing.T) {
	deployment := deploymentWriteParamsFrom(Deployment{
		AgentSnapshot: json.RawMessage(`null`),
		Metadata:      json.RawMessage(`{"key":"value"}`),
	})
	if deployment.AgentSnapshot != nil || string(deployment.Metadata) != `{"key":"value"}` {
		t.Fatalf("deployment JSON params = (%q, %q)", deployment.AgentSnapshot, deployment.Metadata)
	}

	environment := environmentWriteParamsFrom(Environment{
		Config:   json.RawMessage(`null`),
		Metadata: json.RawMessage(`{"key":"value"}`),
	})
	if environment.Config != nil || string(environment.Metadata) != `{"key":"value"}` {
		t.Fatalf("environment JSON params = (%q, %q)", environment.Config, environment.Metadata)
	}
}

func TestEnvironmentMapperPropagatesExecutionErrors(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name     string
		contract mapperExecutionErrorContract
	}{
		{"select", mapperExecutionErrorContract{
			statementID: "EnvironmentWorkMapper.FindByExternalID", kind: yourbatis.StatementSelect, query: true,
			call: func(executor yourbatis.Executor) error {
				_, err := NewEnvironmentWorkMapper(executor).FindByExternalID(ctx, "workspace", "environment", "work")
				return err
			},
		}},
		{"returning", mapperExecutionErrorContract{
			statementID: "EnvironmentMapper.Insert", kind: yourbatis.StatementInsert, query: true,
			call: func(executor yourbatis.Executor) error {
				_, err := NewEnvironmentMapper(executor).Insert(ctx, environmentWriteParams{})
				return err
			},
		}},
		{"exec", mapperExecutionErrorContract{
			statementID: "EnvironmentKeyMapper.Upsert", kind: yourbatis.StatementInsert,
			call: func(executor yourbatis.Executor) error {
				return NewEnvironmentKeyMapper(executor).Upsert(ctx, environmentKeyUpsertParams{})
			},
		}},
		{"rows", mapperExecutionErrorContract{
			statementID: "EnvironmentMapper.SoftDeleteByUUID", kind: yourbatis.StatementUpdate,
			call: func(executor yourbatis.Executor) error {
				_, err := NewEnvironmentMapper(executor).SoftDeleteByUUID(ctx, "workspace", "environment")
				return err
			},
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) { assertMapperExecutionError(t, test.contract) })
	}
}

func environmentMapperTestWriteParams(now time.Time) environmentWriteParams {
	return environmentWriteParams{
		UUID: "00000000-0000-4000-8000-000000000001", ExternalID: "env_test",
		OrganizationUUID:    "00000000-0000-4000-8000-000000000002",
		WorkspaceUUID:       "00000000-0000-4000-8000-000000000003",
		CreatedByAPIKeyUUID: nullableString("00000000-0000-4000-8000-000000000004"),
		Name:                "test", Description: "description", Config: []byte(`{}`), Metadata: []byte(`{}`),
		Provider: "local", ResolvedTemplate: "default", CreatedAt: now, UpdatedAt: now,
	}
}

func environmentWorkMapperTestWriteParams(now time.Time) environmentWorkWriteParams {
	secret := "secret"
	return environmentWorkWriteParams{
		UUID: "00000000-0000-4000-8000-000000000004", ExternalID: "work_test",
		OrganizationUUID: "00000000-0000-4000-8000-000000000001",
		WorkspaceUUID:    "00000000-0000-4000-8000-000000000002",
		EnvironmentUUID:  "00000000-0000-4000-8000-000000000003", EnvironmentExternalID: "env_test",
		SessionUUID: "00000000-0000-4000-8000-000000000006",
		Metadata:    []byte(`{}`), Secret: &secret, State: "queued", CreatedAt: now,
	}
}

func environmentSandboxMapperTestWriteParams(now time.Time) environmentSandboxWriteParams {
	workUUID := "00000000-0000-4000-8000-000000000004"
	workExternalID := "work_test"
	providerSandboxID := "sandbox_test"
	lastError := "test"
	return environmentSandboxWriteParams{
		UUID: "00000000-0000-4000-8000-000000000005", ExternalID: "envsandbox_test",
		OrganizationUUID: "00000000-0000-4000-8000-000000000001",
		WorkspaceUUID:    "00000000-0000-4000-8000-000000000002",
		EnvironmentUUID:  "00000000-0000-4000-8000-000000000003", EnvironmentExternalID: "env_test",
		WorkUUID: &workUUID, WorkExternalID: &workExternalID, Provider: "local", Template: "default",
		ProviderSandboxID: &providerSandboxID, State: "running", Metadata: []byte(`{}`), LastError: &lastError, CreatedAt: now,
	}
}

func environmentMapperTestColumns() []string {
	return []string{
		"uuid", "external_id", "organization_uuid", "workspace_uuid", "created_by_api_key_uuid",
		"name", "description", "config", "metadata", "scope", "provider", "resolved_template", "resolved_build_job_id", "resolved_packages", "build_job_id",
		"created_at", "updated_at", "archived_at", "deleted_at",
	}
}

func environmentMapperTestRow() []driver.Value {
	now := time.Date(2026, time.August, 5, 1, 2, 3, 0, time.UTC)
	return []driver.Value{
		"00000000-0000-4000-8000-000000000001", "env_test", "00000000-0000-4000-8000-000000000002",
		"00000000-0000-4000-8000-000000000003", "00000000-0000-4000-8000-000000000004",
		"test", "description", []byte(`{}`), []byte(`{}`), nil, "local", "default", nil, nil, nil, now, now, nil, nil,
	}
}

func environmentWorkMapperTestColumns() []string {
	return []string{
		"uuid", "external_id", "organization_uuid", "workspace_uuid", "environment_uuid",
		"environment_external_id", "session_uuid", "session_external_id", "metadata", "secret", "state", "claimed_by_worker_id",
		"claim_expires_at", "acknowledged_at", "started_at", "latest_heartbeat_at", "heartbeat_ttl_seconds",
		"stop_requested_at", "stopped_at", "created_at", "updated_at", "deleted_at", "queued_at", "trace_parent",
	}
}

func environmentWorkMapperTestRow() []driver.Value {
	now := time.Date(2026, time.August, 5, 1, 2, 3, 0, time.UTC)
	return []driver.Value{
		"00000000-0000-4000-8000-000000000004", "work_test", "00000000-0000-4000-8000-000000000001",
		"00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000003", "env_test",
		"00000000-0000-4000-8000-000000000006", "ses_test", []byte(`{}`), "secret", "queued", nil, nil, nil, nil, nil, nil, nil, nil, now, now, nil, nil, nil,
	}
}

func TestEnvironmentPrebuildMapperContracts(t *testing.T) {
	for _, contract := range []mapperBuilderContract{
		{statement: environmentMapperLockByUUIDStatement, bound: buildEnvironmentMapperLockByUUID(yourbatis.DialectPostgres, "workspace", "environment"), wantID: "EnvironmentMapper.LockByUUID", wantKind: yourbatis.StatementSelect, wantArgumentNames: []string{"workspaceUUID", "environmentUUID"}, wantSQLFragments: []string{"workspace_uuid = $1", "uuid = $2", "deleted_at IS NULL", "FOR UPDATE"}},
		{statement: environmentMapperResolvePrebuildStatement, bound: buildEnvironmentMapperResolvePrebuild(yourbatis.DialectPostgres, "workspace", "environment", 42, "template", []byte(`{"type":"packages"}`)), wantID: "EnvironmentMapper.ResolvePrebuild", wantKind: yourbatis.StatementUpdate, wantArgumentNames: []string{"template", "jobID", "packages", "workspaceUUID", "environmentUUID", "jobID"}, wantSQLFragments: []string{"resolved_template = $1", "resolved_build_job_id = $2", "resolved_packages = CAST($3 AS jsonb)", "workspace_uuid = $4", "uuid = $5", "build_job_id = $6", "deleted_at IS NULL"}},
	} {
		t.Run(contract.wantID, func(t *testing.T) { assertMapperBuilderContract(t, contract) })
	}
}

func TestEnvironmentPrebuildLockOptionalResult(t *testing.T) {
	ctx := context.Background()
	t.Run("missing environment", func(t *testing.T) {
		executor := newMapperTestExecutor(t, mapperTestResponse{columns: environmentMapperTestColumns()})
		_, found, err := NewEnvironmentMapper(executor).LockByUUID(ctx, "workspace", "missing")
		if err != nil || found {
			t.Fatalf("LockByUUID() = (found=%t, err=%v), want (false, nil)", found, err)
		}
	})
	t.Run("query error", func(t *testing.T) {
		queryErr := errors.New("query failed")
		executor := newMapperTestExecutor(t, mapperTestResponse{queryErr: queryErr})
		_, found, err := NewEnvironmentMapper(executor).LockByUUID(ctx, "workspace", "environment")
		if found || !errors.Is(err, queryErr) {
			t.Fatalf("LockByUUID() = (found=%t, err=%v), want query error", found, err)
		}
	})
	t.Run("existing environment", func(t *testing.T) {
		executor := newMapperTestExecutor(t, mapperTestResponse{
			columns: environmentMapperTestColumns(), rows: [][]driver.Value{environmentMapperTestRow()},
		})
		row, found, err := NewEnvironmentMapper(executor).LockByUUID(ctx, "workspace", "environment")
		if err != nil || !found || row.UUID != "00000000-0000-4000-8000-000000000001" {
			t.Fatalf("LockByUUID() = (%+v, %t, %v), want environment row", row, found, err)
		}
	})
}
