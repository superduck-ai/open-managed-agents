package db

import (
	"context"
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestCodeSessionMapperFindByExternalIDNotFound(t *testing.T) {
	executor := newMapperTestExecutor(t, mapperTestResponse{columns: []string{"uuid"}})
	row, found, err := NewCodeSessionMapper(executor).FindByExternalID(context.Background(), "codeses_missing")
	if err != nil || found || row.UUID != "" {
		t.Fatalf("FindByExternalID() = (%+v, %t, %v), want zero, false, nil", row, found, err)
	}
	assertMapperTestExecution(
		t,
		executor,
		"CodeSessionMapper.FindByExternalID",
		yourbatis.StatementSelect,
		[]any{"codeses_missing"},
	)
}

func TestCodeSessionMapperFindVaultIDsNotFound(t *testing.T) {
	executor := newMapperTestExecutor(t, mapperTestResponse{columns: []string{"vault_ids"}})
	row, found, err := NewCodeSessionMapper(executor).FindVaultIDs(
		context.Background(),
		"org-uuid",
		"workspace-uuid",
		"codeses_missing",
	)
	if err != nil || found || len(row.VaultIDs) != 0 {
		t.Fatalf("FindVaultIDs() = (%+v, %t, %v), want zero, false, nil", row, found, err)
	}
	assertMapperTestExecution(
		t,
		executor,
		"CodeSessionMapper.FindVaultIDs",
		yourbatis.StatementSelect,
		[]any{"codeses_missing", "org-uuid", "workspace-uuid"},
	)
}

func TestCodeSessionMapperBuilderContracts(t *testing.T) {
	now := time.Date(2026, time.August, 5, 12, 0, 0, 0, time.UTC)
	expiresAt := now.Add(time.Minute)
	tokenHash := "token-hash"
	tokenSessionID := "token-session"
	epoch := int64(3)
	createParams := createCodeSessionParams{
		ExternalID: "codeses_test", OrganizationUUID: "org-uuid", WorkspaceUUID: "workspace-uuid",
		SessionUUID: "session-uuid", SessionExternalID: "session_test", EnvironmentUUID: "environment-uuid",
		EnvironmentExternalID: "env_test", WorkDir: "/workspace", PermissionMode: "default",
		Model: "model", Status: "active", Metadata: []byte(`{"source":"test"}`),
		OAuthAccessTokenHash: &tokenHash, InitialWorkerEpoch: 1, CreatedAt: now,
	}
	tests := []struct {
		name     string
		contract mapperBuilderContract
	}{
		{"lock latest input state", mapperBuilderContract{
			statement: codeSessionMapperLockLatestInputStateStatement,
			bound:     buildCodeSessionMapperLockLatestInputState(yourbatis.DialectPostgres, "workspace-uuid", "session-uuid"),
			wantID:    "CodeSessionMapper.LockLatestInputState", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "sessionUUID"},
			wantSQLFragments:  []string{"worker_external_metadata", "workspace_uuid = $1", "session_uuid = $2", "ORDER BY created_at DESC, uuid DESC", "LIMIT 1 FOR UPDATE"},
		}},
		{"insert", mapperBuilderContract{
			statement: codeSessionMapperInsertStatement,
			bound:     buildCodeSessionMapperInsert(yourbatis.DialectPostgres, createParams),
			wantID:    "CodeSessionMapper.Insert", wantKind: yourbatis.StatementInsert,
			wantArgumentNames: []string{
				"params.ExternalID", "params.OrganizationUUID", "params.WorkspaceUUID", "params.SessionUUID",
				"params.SessionExternalID", "params.EnvironmentUUID", "params.EnvironmentExternalID", "params.WorkDir",
				"params.PermissionMode", "params.Model", "params.Status", "params.Metadata",
				"params.OAuthAccessTokenHash", "params.InitialWorkerEpoch",
				"params.CreatedAt", "params.CreatedAt",
			},
			wantSensitiveArgumentNames: []string{"params.Metadata", "params.OAuthAccessTokenHash"},
			wantSQLFragments:           []string{"INSERT INTO code_sessions", "CAST($12 AS jsonb)", "RETURNING uuid"},
		}},
		{"credential lookup", mapperBuilderContract{
			statement: codeSessionMapperFindCredentialByOAuthAccessTokenHashStatement,
			bound: buildCodeSessionMapperFindCredentialByOAuthAccessTokenHash(
				yourbatis.DialectPostgres, tokenHash,
			),
			wantID: "CodeSessionMapper.FindCredentialByOAuthAccessTokenHash", wantKind: yourbatis.StatementSelect,
			wantArgumentNames:          []string{"tokenHash"},
			wantSensitiveArgumentNames: []string{"tokenHash"},
			wantSQLFragments:           []string{"JOIN sessions", "oauth_access_token_hash = $1", "worker_lease_expires_at > NOW()"},
		}},
		{"find active for environment work", mapperBuilderContract{
			statement: codeSessionMapperFindActiveForEnvironmentWorkStatement,
			bound: buildCodeSessionMapperFindActiveForEnvironmentWork(
				yourbatis.DialectPostgres, "org-uuid", "workspace-uuid", "environment-uuid", "session-uuid",
			),
			wantID: "CodeSessionMapper.FindActiveForEnvironmentWork", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "environmentUUID", "sessionUUID"},
			wantSQLFragments:  []string{"FROM code_sessions", "environment_uuid = $3", "session_uuid = $4", "LIMIT 2"},
		}},
		{"active ingress worker epoch", mapperBuilderContract{
			statement: codeSessionMapperCountActiveIngressWorkerEpochStatement,
			bound: buildCodeSessionMapperCountActiveIngressWorkerEpoch(
				yourbatis.DialectPostgres, "org-uuid", "workspace-uuid", "codeses_test", 1,
			),
			wantID: "CodeSessionMapper.CountActiveIngressWorkerEpoch", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{
				"organizationUUID", "workspaceUUID", "codeSessionExternalID", "workerEpoch",
			},
			wantSQLFragments: []string{
				"SELECT COUNT(*)", "current_worker_epoch = $4", "status = 'active'",
			},
		}},
		{"sandbox issue credential", mapperBuilderContract{
			statement: codeSessionMapperFindCredentialForSandboxIssueStatement,
			bound:     buildCodeSessionMapperFindCredentialForSandboxIssue(yourbatis.DialectPostgres, "org-uuid", "workspace-uuid", "codeses_test", "sandbox-uuid"),
			wantID:    "CodeSessionMapper.FindCredentialForSandboxIssue", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"codeSessionExternalID", "organizationUUID", "workspaceUUID", "sandboxUUID"},
			wantSQLFragments:  []string{"JOIN environment_sandboxes sandbox", "sandbox.state IN ('creating', 'running')", "sandbox.uuid = $4", "work.state = 'active'", "'{config,worker_transport}' = 'claim'"},
		}},
		{"active sandbox credential", mapperBuilderContract{
			statement: codeSessionMapperCountActiveSandboxStatement,
			bound:     buildCodeSessionMapperCountActiveSandbox(yourbatis.DialectPostgres, "org-uuid", "workspace-uuid", "codeses_test", "sandbox-uuid"),
			wantID:    "CodeSessionMapper.CountActiveSandbox", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "codeSessionExternalID", "sandboxUUID"},
			wantSQLFragments:  []string{"SELECT COUNT(*)", "sandbox.uuid = $4", "sandbox.provider_sandbox_id IS NOT NULL", "sandbox.state IN ('creating', 'running', 'paused')", "work.state = 'active'", "'{config,worker_transport}' = 'claim'"},
		}},
		{"network policy context", mapperBuilderContract{
			statement: codeSessionMapperFindNetworkPolicyContextStatement,
			bound: buildCodeSessionMapperFindNetworkPolicyContext(
				yourbatis.DialectPostgres, "org-uuid", "workspace-uuid", "codeses_test",
			),
			wantID: "CodeSessionMapper.FindNetworkPolicyContext", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"codeSessionExternalID", "organizationUUID", "workspaceUUID"},
			wantSQLFragments:  []string{"JOIN environments", "cs.external_id = $1", "cs.organization_uuid = $2"},
		}},
		{"register worker", mapperBuilderContract{
			statement: codeSessionMapperRegisterWorkerStatement,
			bound: buildCodeSessionMapperRegisterWorker(yourbatis.DialectPostgres, registerCodeSessionWorkerParams{
				UUID: "code-session-uuid", Epoch: epoch, ExpiresAt: expiresAt, Now: now,
				WorkerTokenSessionID: &tokenSessionID, WorkerBinding: []byte(`{"worker":"test"}`),
			}),
			wantID: "CodeSessionMapper.RegisterWorker", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{
				"params.Epoch", "params.ExpiresAt", "params.Now", "params.WorkerTokenSessionID",
				"params.WorkerBinding", "params.Now", "params.Now", "params.Now", "params.UUID",
			},
			wantSensitiveArgumentNames: []string{"params.WorkerTokenSessionID", "params.WorkerBinding"},
			wantSQLFragments:           []string{"UPDATE code_sessions", "worker_turn_started = false", "CAST($5 AS jsonb)", "RETURNING current_worker_epoch"},
		}},
		{"resume worker lease for sandbox", mapperBuilderContract{
			statement: codeSessionMapperResumeWorkerLeaseForSandboxStatement,
			bound: buildCodeSessionMapperResumeWorkerLeaseForSandbox(yourbatis.DialectPostgres, resumeCodeSessionWorkerLeaseParams{
				OrganizationUUID: "org-uuid", WorkspaceUUID: "workspace-uuid", CodeSessionExternalID: "codeses_test",
				ProviderSandboxID: "sandbox_test", ExpiresAt: expiresAt, Now: now,
			}),
			wantID: "CodeSessionMapper.ResumeWorkerLeaseForSandbox", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{
				"params.ExpiresAt", "params.Now", "params.OrganizationUUID", "params.WorkspaceUUID",
				"params.CodeSessionExternalID", "params.ProviderSandboxID",
			},
			wantSQLFragments: []string{
				"UPDATE code_sessions", "current_worker_epoch > 0", "worker_lease_expires_at IS NOT NULL",
				"work.session_uuid = code_session.session_uuid", "JOIN environment_sandboxes",
				"provider_sandbox_id = $6", "work.state = 'active'",
			},
		}},
		{"clear worker tool metadata", mapperBuilderContract{
			statement: codeSessionMapperUpdateWorkerToolMetadataStatement,
			bound:     buildCodeSessionMapperUpdateWorkerToolMetadata(yourbatis.DialectPostgres, "workspace-uuid", "codeses_test", []byte(`{"task_summary":"keep"}`), true),
			wantID:    "CodeSessionMapper.UpdateWorkerToolMetadata", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames:          []string{"metadata", "clearDetails", "workspaceUUID", "externalID"},
			wantSensitiveArgumentNames: []string{"metadata"},
			wantSQLFragments:           []string{"UPDATE code_sessions", "CAST($1 AS jsonb)", "CASE WHEN $2 THEN NULL", "workspace_uuid = $3", "external_id = $4", "deleted_at IS NULL"},
		}},
		{"reset stopped worker tool metadata", mapperBuilderContract{
			statement: codeSessionMapperResetStoppedWorkerToolMetadataStatement,
			bound:     buildCodeSessionMapperResetStoppedWorkerToolMetadata(yourbatis.DialectPostgres, "workspace-uuid", "codeses_test", []byte(`{"task_summary":"keep"}`)),
			wantID:    "CodeSessionMapper.ResetStoppedWorkerToolMetadata", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames:          []string{"metadata", "workspaceUUID", "externalID"},
			wantSensitiveArgumentNames: []string{"metadata"},
			wantSQLFragments:           []string{"UPDATE code_sessions", "CAST($1 AS jsonb)", "worker_requires_action_details = NULL", "CASE WHEN worker_status = 'requires_action' THEN 'idle' ELSE worker_status END", "workspace_uuid = $2", "external_id = $3", "deleted_at IS NULL"},
		}},
		{"update worker state", mapperBuilderContract{
			statement: codeSessionMapperUpdateWorkerStateStatement,
			bound: buildCodeSessionMapperUpdateWorkerState(yourbatis.DialectPostgres, updateCodeSessionWorkerStateParams{
				UUID: "code-session-uuid", WorkerStatus: "running", TurnStarted: true, RequiresActionDetails: []byte("null"),
				ExternalMetadata: []byte(`{"worker":"test"}`), Now: now,
			}),
			wantID: "CodeSessionMapper.UpdateWorkerState", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{
				"params.WorkerStatus", "params.Now", "params.WorkerStatus", "params.TurnStarted", "params.RequiresActionDetails", "params.ExternalMetadata",
				"params.Now", "params.Now", "params.TurnStarted", "params.RequiresAction", "params.TurnStarted", "params.RequiresAction", "params.Now", "params.UUID",
			},
			wantSensitiveArgumentNames: []string{"params.RequiresActionDetails", "params.ExternalMetadata"},
			wantSQLFragments: []string{
				"worker_turn_started = worker_turn_started OR $4", "worker_requires_action_details = CAST($5 AS jsonb)",
				"WHEN worker_turn_started OR $9 OR $10 THEN 0 ELSE worker_claim_attempts END",
				"WHEN $11 OR $12 THEN NULL ELSE worker_claim_requested_at END", "RETURNING uuid",
			},
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) { assertMapperBuilderContract(t, test.contract) })
	}

	t.Run("optional epoch predicates", func(t *testing.T) {
		withoutEpoch := buildCodeSessionMapperTouchWorkerActivity(
			yourbatis.DialectPostgres, "codeses_test", nil, now,
		)
		if containsMapperSQL(withoutEpoch.SQL, "current_worker_epoch") {
			t.Fatalf("touch SQL unexpectedly filters epoch: %q", withoutEpoch.SQL)
		}
		withEpoch := buildCodeSessionMapperTouchWorkerActivity(
			yourbatis.DialectPostgres, "codeses_test", &epoch, now,
		)
		assertMapperSQLContains(t, withEpoch, "current_worker_epoch = $4")

		connected := buildCodeSessionMapperUpdateConnection(yourbatis.DialectPostgres, updateCodeSessionConnectionParams{
			ExternalID: "codeses_test", Status: "connected", Connected: true, RequiredEpoch: &epoch, Now: now,
		})
		assertMapperSQLContains(t, connected, "last_worker_connected_at = $2")
		assertMapperSQLContains(t, connected, "current_worker_epoch = $6")

		disconnected := buildCodeSessionMapperUpdateConnection(yourbatis.DialectPostgres, updateCodeSessionConnectionParams{
			ExternalID: "codeses_test", Status: "disconnected", Now: now,
		})
		if containsMapperSQL(disconnected.SQL, "last_worker_connected_at") || containsMapperSQL(disconnected.SQL, "current_worker_epoch") {
			t.Fatalf("disconnect SQL contains optional fields: %q", disconnected.SQL)
		}
	})
}

func TestCodeSessionEventMapperBuilderContracts(t *testing.T) {
	now := time.Date(2026, time.August, 5, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		contract mapperBuilderContract
	}{
		{"internal insert", mapperBuilderContract{
			statement: codeSessionInternalEventMapperInsertStatement,
			bound: buildCodeSessionInternalEventMapperInsert(yourbatis.DialectPostgres, codeSessionInternalEventInsertParams{
				ExternalID: "event_test", OrganizationUUID: "org-uuid", WorkspaceUUID: "workspace-uuid",
				CodeSessionUUID: "code-session-uuid", CodeSessionExternalID: "codeses_test", SequenceNum: 1,
				EventType: "assistant", PayloadUUID: "payload-uuid", Payload: []byte(`{"type":"assistant"}`),
				PayloadHash: "payload-hash", IdempotencyKey: "idem", EventMetadata: []byte(`{}`), CreatedAt: now,
			}),
			wantID: "CodeSessionInternalEventMapper.Insert", wantKind: yourbatis.StatementInsert,
			wantArgumentNames: []string{
				"params.ExternalID", "params.OrganizationUUID", "params.WorkspaceUUID", "params.CodeSessionUUID",
				"params.CodeSessionExternalID", "params.SequenceNum", "params.EventType", "params.PayloadUUID",
				"params.AgentID", "params.IsCompaction", "params.Payload", "params.PayloadBlobUUID", "params.PayloadHash",
				"params.IdempotencyKey", "params.EventMetadata", "params.CreatedAt", "params.CreatedAt",
			},
			wantSensitiveArgumentNames: []string{"params.Payload", "params.PayloadHash", "params.EventMetadata"},
			wantSQLFragments:           []string{"INSERT INTO code_session_internal_events", "ON CONFLICT (workspace_uuid, idempotency_key)", "RETURNING uuid"},
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) { assertMapperBuilderContract(t, test.contract) })
	}
}

func TestCodeSessionInternalEventMapperBuildsScopePages(t *testing.T) {
	for _, tc := range []struct {
		name            string
		codeSessionUUID string
		subagents       bool
		wantIDArg       string
		wantIDSQL       string
		wantAgentSQL    string
	}{
		{"external_root", "", false, "params.CodeSessionExternalID", "e.code_session_external_id = $4", "e.agent_id IS NULL"},
		{"external_subagents", "", true, "params.CodeSessionExternalID", "e.code_session_external_id = $4", "e.agent_id IS NOT NULL"},
		{"uuid_root", "cs-uuid", false, "params.CodeSessionUUID", "e.code_session_uuid = $4", "e.agent_id IS NULL"},
		{"uuid_subagents", "cs-uuid", true, "params.CodeSessionUUID", "e.code_session_uuid = $4", "e.agent_id IS NOT NULL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bound := buildCodeSessionInternalEventMapperListPage(yourbatis.DialectPostgres, listCodeSessionInternalEventsParams{
				WorkspaceUUID: "workspace-uuid", CodeSessionUUID: tc.codeSessionUUID, CodeSessionExternalID: "codeses_test",
				Subagents: tc.subagents, AfterSequence: 10, Limit: 501,
			})
			assertMapperArgumentNames(t, bound, []string{
				"params.WorkspaceUUID", tc.wantIDArg, "params.WorkspaceUUID", tc.wantIDArg, "params.AfterSequence", "params.Limit",
			})
			assertMapperSQLContains(t, bound, tc.wantIDSQL)
			assertMapperSQLContains(t, bound, tc.wantAgentSQL)
			assertMapperSQLContains(t, bound, "b.agent_id IS NOT DISTINCT FROM e.agent_id")
			assertMapperSQLContains(t, bound, "GREATEST( CAST($5 AS bigint), COALESCE(b.sequence_num - 1, 0) )")
		})
	}
}

func TestInternalEventIdempotencyLookupBindings(t *testing.T) {
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: codeSessionInternalEventMapperExistsByIdempotencyKeyStatement,
		bound:     buildCodeSessionInternalEventMapperExistsByIdempotencyKey(yourbatis.DialectPostgres, "workspace", "key"),
		wantID:    "CodeSessionInternalEventMapper.ExistsByIdempotencyKey", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"workspaceUUID", "idempotencyKey"},
		wantSQLFragments:  []string{"workspace_uuid = $1", "idempotency_key = $2", "idempotency_key <> ''", "deleted_at IS NULL"},
	})
}

func TestClearToolPermissionRequestMapper(t *testing.T) {
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: codeSessionMapperClearToolPermissionRequestStatement,
		bound:     buildCodeSessionMapperClearToolPermissionRequest(yourbatis.DialectPostgres, "workspace", "worker", "tool"),
		wantID:    "CodeSessionMapper.ClearToolPermissionRequest", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"publicEventID", "publicEventID", "workspaceUUID", "codeSessionExternalID"},
		wantSQLFragments:  []string{"- ('managed_agent_tool_permission_request:' || $2)", "->>'public_event_id' = $1", "workspace_uuid = $3", "external_id = $4"},
	})
}

func TestCodeSessionRuntimeAccountEmailScope(t *testing.T) {
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: codeSessionMapperFindCredentialForIssueStatement,
		bound:     buildCodeSessionMapperFindCredentialForIssue(yourbatis.DialectPostgres, "org", "workspace", "code"),
		wantID:    "CodeSessionMapper.FindCredentialForIssue", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"codeSessionExternalID", "organizationUUID", "workspaceUUID"},
		wantSQLFragments:  []string{"s.metadata->>'_oma_runtime_user_uuid' IS NOT NULL OR ak.runtime_user_uuid IS NOT NULL OR u.organization_uuid = cs.organization_uuid", "u.deleted_at IS NULL", "cs.organization_uuid = $2", "cs.workspace_uuid = $3", "CASE WHEN s.metadata->>'_oma_runtime_user_uuid' IS NULL THEN COALESCE(ak.runtime_user_uuid, ak.created_by_user_uuid) ELSE CASE WHEN s.metadata->>'_oma_runtime_user_uuid' ~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$' THEN CAST(s.metadata->>'_oma_runtime_user_uuid' AS uuid) END END"},
	})
}
