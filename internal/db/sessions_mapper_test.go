package db

import (
	"context"
	"database/sql/driver"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestSessionThreadMapperPrimaryExternalID(t *testing.T) {
	for _, found := range []bool{false, true} {
		response := mapperTestResponse{columns: []string{"external_id"}}
		if found {
			response.rows = [][]driver.Value{{"sthr_primary"}}
		}
		executor := newMapperTestExecutor(t, response)
		id, gotFound, err := NewSessionThreadMapper(executor).FindPrimaryExternalID(t.Context(), "workspace", "session")
		if err != nil || gotFound != found || (found && id != "sthr_primary") {
			t.Fatalf("primary identity = %q, %t, %v", id, gotFound, err)
		}
		assertMapperTestExecution(t, executor, "SessionThreadMapper.FindPrimaryExternalID", yourbatis.StatementSelect, []any{"workspace", "session"})
		want := "SELECT external_id FROM session_threads WHERE workspace_uuid = $1 AND session_external_id = $2 AND parent_thread_uuid IS NULL AND deleted_at IS NULL ORDER BY created_at ASC, uuid ASC LIMIT 1"
		if got := strings.Join(strings.Fields(executor.bound.SQL), " "); got != want {
			t.Fatalf("primary identity SQL = %s", got)
		}
	}
}

func TestSessionMapperFindByExternalIDNotFound(t *testing.T) {
	executor := newMapperTestExecutor(t, mapperTestResponse{columns: []string{"uuid"}})
	row, found, err := NewSessionMapper(executor).FindByExternalID(
		context.Background(),
		"workspace-uuid",
		"ses_missing",
	)
	if err != nil || found || row.UUID != "" {
		t.Fatalf("FindByExternalID() = (%+v, %t, %v), want zero, false, nil", row, found, err)
	}
	assertMapperTestExecution(
		t,
		executor,
		"SessionMapper.FindByExternalID",
		yourbatis.StatementSelect,
		[]any{"workspace-uuid", "ses_missing"},
	)
}

func TestSessionTableMapperWriteBuilderContracts(t *testing.T) {
	now := time.Date(2026, time.August, 5, 12, 0, 0, 0, time.UTC)
	githubURL := "https://github.com/example/repository"
	mountPath := "/workspace/repository"
	sessionParams := sessionWriteParams{
		UUID: "session-uuid", ExternalID: "ses_test", OrganizationUUID: "organization-uuid",
		WorkspaceUUID: "workspace-uuid", CreatedByAPIKeyUUID: nullableString("api-key-uuid"),
		EnvironmentUUID: "environment-uuid", EnvironmentExternalID: "env_test",
		AgentUUID: "agent-uuid", AgentExternalID: "agent_test", AgentVersion: 1,
		AgentSnapshot: []byte(`{}`), Metadata: []byte(`{}`), VaultIDs: sessionVaultIDs{},
		Status: "idle", Usage: []byte(`{}`), Stats: []byte(`{}`), OutcomeEvaluations: []byte(`[]`),
		CreatedAt: now,
	}
	threadParams := sessionThreadWriteParams{
		UUID: "thread-uuid", ExternalID: "thread_test", OrganizationUUID: "organization-uuid",
		WorkspaceUUID: "workspace-uuid", SessionUUID: "session-uuid", SessionExternalID: "ses_test",
		AgentSnapshot: []byte(`{}`), Status: "idle", Usage: []byte(`{}`), Stats: []byte(`{}`),
		CreatedAt: now,
	}
	resourceParams := sessionResourceWriteParams{
		UUID: "resource-uuid", ExternalID: "resource_test", OrganizationUUID: "organization-uuid",
		WorkspaceUUID: "workspace-uuid", SessionExternalID: "ses_test", ResourceType: "github_repository",
		GitHubURL: &githubURL, MountPath: &mountPath, SecretPayload: []byte(`{}`), CreatedAt: now,
	}
	eventParams := sessionEventWriteParams{
		UUID: "event-uuid", ExternalID: "event_test", OrganizationUUID: "organization-uuid",
		WorkspaceUUID: "workspace-uuid", SessionUUID: "session-uuid", SessionExternalID: "ses_test",
		EventType: "message", Payload: []byte(`{"type":"message"}`), ProcessedAt: &now, CreatedAt: now,
	}

	tests := []mapperBuilderContract{
		{
			statement: sessionMapperInsertStatement,
			bound:     buildSessionMapperInsert(yourbatis.DialectPostgres, sessionParams),
			wantID:    "SessionMapper.Insert", wantKind: yourbatis.StatementInsert,
			wantArgumentNames: []string{
				"params.UUID", "params.ExternalID", "params.OrganizationUUID", "params.WorkspaceUUID",
				"params.CreatedByAPIKeyUUID", "params.EnvironmentUUID", "params.EnvironmentExternalID",
				"params.AgentUUID", "params.AgentExternalID", "params.AgentVersion", "params.AgentSnapshot",
				"params.DeploymentUUID", "params.DeploymentID", "params.Title", "params.Metadata", "params.RuntimeUserUUID",
				"params.VaultIDs", "params.Status", "params.Budget", "params.Usage", "params.Stats",
				"params.OutcomeEvaluations", "params.CreatedAt", "params.CreatedAt",
			},
			wantSensitiveArgumentNames: []string{
				"params.AgentSnapshot", "params.Metadata", "params.VaultIDs", "params.Budget", "params.Usage",
				"params.Stats", "params.OutcomeEvaluations",
			},
			wantSQLFragments: []string{"INSERT INTO sessions", "CAST($11 AS jsonb)", "RETURNING", "uuid, external_id"},
		},
		{
			statement: sessionMapperFindByUUIDStatement,
			bound:     buildSessionMapperFindByUUID(yourbatis.DialectPostgres, "workspace-uuid", "session-uuid"),
			wantID:    "SessionMapper.FindByUUID", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "sessionUUID"},
			wantSQLFragments:  []string{"CAST(NULL AS jsonb) AS activity", "FROM sessions", "workspace_uuid = $1", "uuid = $2", "deleted_at IS NULL"},
		},
		{
			statement: sessionMapperFindByExternalIDWithoutActivityStatement,
			bound:     buildSessionMapperFindByExternalIDWithoutActivity(yourbatis.DialectPostgres, "workspace-uuid", "ses_test"),
			wantID:    "SessionMapper.FindByExternalIDWithoutActivity", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "sessionExternalID"},
			wantSQLFragments:  []string{"CAST(NULL AS jsonb) AS activity", "FROM sessions", "workspace_uuid = $1", "external_id = $2", "deleted_at IS NULL"},
		},
		{
			statement: sessionThreadMapperInsertIfAbsentStatement,
			bound:     buildSessionThreadMapperInsertIfAbsent(yourbatis.DialectPostgres, threadParams),
			wantID:    "SessionThreadMapper.InsertIfAbsent", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{
				"params.UUID", "params.ExternalID", "params.OrganizationUUID", "params.WorkspaceUUID",
				"params.SessionUUID", "params.SessionExternalID", "params.ParentThreadUUID",
				"params.ParentThreadExternalID", "params.AgentSnapshot", "params.Status",
				"params.Usage", "params.Stats", "params.StatsInitialized", "params.Status", "params.WorkspaceUUID", "params.SessionUUID", "params.ExternalID", "params.ParentThreadUUID", "params.UsageInitialized", "params.WorkspaceUUID", "params.SessionUUID", "params.ExternalID", "params.ParentThreadUUID", "params.CreatedAt", "params.CreatedAt",
			},
			wantSensitiveArgumentNames: []string{"params.AgentSnapshot", "params.Usage", "params.Stats"},
			wantSQLFragments:           []string{"WITH inserted AS", "ON CONFLICT", "FROM inserted"},
		},
		{
			statement: sessionResourceMapperInsertStatement,
			bound:     buildSessionResourceMapperInsert(yourbatis.DialectPostgres, resourceParams),
			wantID:    "SessionResourceMapper.Insert", wantKind: yourbatis.StatementInsert,
			wantArgumentNames: []string{
				"params.UUID", "params.ExternalID", "params.OrganizationUUID", "params.WorkspaceUUID",
				"params.SessionExternalID", "params.ResourceType", "params.SecretPayload",
				"params.GitHubURL", "params.GitHubCheckout", "params.MountPath",
				"params.MemoryAccess", "params.MemoryDescription", "params.MemoryInstructions", "params.MemoryName",
				"params.CreatedAt", "params.CreatedAt", "params.MemoryStoreID",
				"params.WorkspaceUUID", "params.SessionExternalID", "params.ResourceType",
			},
			wantSensitiveArgumentNames: []string{"params.SecretPayload"},
			wantSQLFragments:           []string{"INSERT INTO session_resources", "FROM sessions s", "RETURNING"},
		},
		{
			statement: sessionEventMapperInsertIfAbsentStatement,
			bound:     buildSessionEventMapperInsertIfAbsent(yourbatis.DialectPostgres, eventParams),
			wantID:    "SessionEventMapper.InsertIfAbsent", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{
				"params.UUID", "params.ExternalID", "params.OrganizationUUID", "params.WorkspaceUUID",
				"params.SessionUUID", "params.SessionExternalID", "params.ThreadUUID",
				"params.ThreadExternalID", "params.EventType", "params.Payload", "params.PayloadBlobUUID", "params.ToolUseID",
				"params.ProcessedAt", "params.CreatedAt",
			},
			wantSensitiveArgumentNames: []string{"params.Payload"},
			wantSQLFragments:           []string{"WITH inserted AS", "INSERT INTO session_events", "ON CONFLICT"},
		},
	}

	for _, test := range tests {
		t.Run(test.wantID, func(t *testing.T) { assertMapperBuilderContract(t, test) })
	}
}

func TestSessionVaultIDsJSONBoundary(t *testing.T) {
	t.Run("rejects invalid JSON", func(t *testing.T) {
		var ids sessionVaultIDs
		if err := ids.Scan([]byte(`{"not":"an array"}`)); err == nil {
			t.Fatal("Scan() error = nil")
		}
	})

	t.Run("rejects unsupported source", func(t *testing.T) {
		var ids sessionVaultIDs
		if err := ids.Scan(42); err == nil {
			t.Fatal("Scan() error = nil")
		}
	})

	t.Run("scans JSON array", func(t *testing.T) {
		var ids sessionVaultIDs
		if err := ids.Scan([]byte(`["vlt_one","vlt_two"]`)); err != nil {
			t.Fatalf("Scan(): %v", err)
		}
		if len(ids) != 2 || ids[0] != "vlt_one" || ids[1] != "vlt_two" {
			t.Fatalf("Scan() = %v", ids)
		}
	})

	t.Run("canonicalizes null", func(t *testing.T) {
		var ids sessionVaultIDs
		if err := ids.Scan(nil); err != nil {
			t.Fatalf("Scan(): %v", err)
		}
		if ids == nil || len(ids) != 0 {
			t.Fatalf("Scan() = %#v, want non-nil empty slice", ids)
		}
	})

	t.Run("writes JSON array", func(t *testing.T) {
		value, err := (sessionVaultIDs{"vlt_one", "vlt_two"}).Value()
		if err != nil {
			t.Fatalf("Value(): %v", err)
		}
		raw, ok := value.([]byte)
		if !ok || string(raw) != `["vlt_one","vlt_two"]` {
			t.Fatalf("Value() = %#v", value)
		}
	})
}

func TestSessionTableMappersBuildDynamicPages(t *testing.T) {
	now := time.Date(2026, time.August, 5, 12, 0, 0, 0, time.UTC)
	agentVersion := 2
	sessionBound := buildSessionMapperListPage(yourbatis.DialectPostgres, sessionPageMapperParams{
		WorkspaceUUID: "workspace-uuid", FetchLimit: 21,
		Cursor: &SessionPageCursor{CreatedAt: now, UUID: "session-uuid"}, Descending: true,
		AgentExternalID: "agent_test", AgentVersion: &agentVersion, DeploymentID: "deployment_test",
		MemoryStoreID: "memory_test", Statuses: []string{"idle", "running"}, CreatedAtGTE: &now,
	})
	assertMapperSQLContains(t, sessionBound, "s.status IN ( $7 , $8 )")
	assertMapperSQLContains(t, sessionBound, "(s.created_at, s.uuid) < ($10, $11)")
	assertMapperSQLContains(t, sessionBound, "ORDER BY s.created_at DESC, s.uuid DESC")

	updatedDescBound := buildSessionMapperListPage(yourbatis.DialectPostgres, sessionPageParameters(ListSessionsPageParams{
		WorkspaceUUID: "workspace-uuid",
		Limit:         20,
		Cursor:        &SessionPageCursor{UpdatedAt: now, UUID: "session-uuid"},
		Order:         "desc",
		SortBy:        SessionSortByUpdatedAt,
	}))
	assertMapperSQLContains(t, updatedDescBound, "(s.updated_at, s.uuid) < ($2, $3)")
	assertMapperSQLContains(t, updatedDescBound, "ORDER BY s.updated_at DESC, s.uuid DESC")

	updatedAscBound := buildSessionMapperListPage(yourbatis.DialectPostgres, sessionPageParameters(ListSessionsPageParams{
		WorkspaceUUID: "workspace-uuid",
		Limit:         20,
		Cursor:        &SessionPageCursor{UpdatedAt: now, UUID: "session-uuid"},
		Order:         "asc",
		SortBy:        SessionSortByUpdatedAt,
	}))
	assertMapperSQLContains(t, updatedAscBound, "(s.updated_at, s.uuid) > ($2, $3)")
	assertMapperSQLContains(t, updatedAscBound, "ORDER BY s.updated_at ASC, s.uuid ASC")

	createdAscBound := buildSessionMapperListPage(yourbatis.DialectPostgres, sessionPageParameters(ListSessionsPageParams{
		WorkspaceUUID: "workspace-uuid",
		Limit:         20,
		Cursor:        &SessionPageCursor{CreatedAt: now, UUID: "session-uuid"},
		Order:         "asc",
		SortBy:        SessionSortByCreatedAt,
	}))
	assertMapperSQLContains(t, createdAscBound, "(s.created_at, s.uuid) > ($2, $3)")
	assertMapperSQLContains(t, createdAscBound, "ORDER BY s.created_at ASC, s.uuid ASC")

	eventBound := buildSessionEventMapperListPage(yourbatis.DialectPostgres, sessionEventPageMapperParams{
		WorkspaceUUID: "workspace-uuid", SessionExternalID: "ses_test", PrimaryOnly: true,
		FetchLimit: 21, Cursor: &SessionEventPageCursor{ExternalID: "event-id"},
		Types: []string{"message", "result"},
	})
	assertMapperSQLContains(t, eventBound, "parent_thread_uuid IS NULL")
	assertMapperSQLContains(t, eventBound, "event_type IN ( $5 , $6 )")
	assertMapperSQLContains(t, eventBound, `ORDER BY COALESCE(session_events.processed_at, session_events.created_at) ASC, id ASC`)

	toolUseBound := buildSessionEventMapperChildSessionToolUseIDs(
		yourbatis.DialectPostgres,
		"workspace-uuid",
		"ses_test",
		[]string{"agent.tool_use", "agent.mcp_tool_use"},
		[]string{"tool-1", "tool-2"},
	)
	assertMapperSQLContains(t, toolUseBound, "e.event_type IN ( $3 , $4 )")
	assertMapperSQLContains(t, toolUseBound, ") IN ( $5 , $6 )")

}

func TestSessionEventMapperLatestStatus(t *testing.T) {
	for _, threadID := range []string{"sthr_primary", ""} {
		bound := buildSessionEventMapperFindLatestStatus(yourbatis.DialectPostgres, "workspace-uuid", "ses_test", threadID)
		names := []string{"workspaceUUID", "sessionExternalID"}
		fragments := []string{"workspace_uuid = $1", "session_external_id = $2", "deleted_at IS NULL", "ORDER BY id DESC LIMIT 1"}
		if threadID != "" {
			names = append(names, "threadID")
			fragments = append(fragments, "payload->>'session_thread_id' = $3", "'session.thread_status_idle'")
		} else {
			fragments = append(fragments, "'session.status_idle'")
		}
		assertMapperBuilderContract(t, mapperBuilderContract{
			statement: sessionEventMapperFindLatestStatusStatement, bound: bound,
			wantID: "SessionEventMapper.FindLatestStatus", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: names, wantSQLFragments: fragments,
		})
	}
}

func TestSessionEventMapperFindAssistantEchoKeys(t *testing.T) {
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionEventMapperFindAssistantEchoKeysStatement,
		bound:     buildSessionEventMapperFindAssistantEchoKeys(yourbatis.DialectPostgres, "workspace-uuid", "ses_test", "sevt_request", "worker"),
		wantID:    "SessionEventMapper.FindAssistantEchoKeys", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"workspaceUUID", "sessionExternalID", "requestID", "source"},
		wantSQLFragments:  []string{"FROM session_events", "payload->>'model_request_start_id' = $3", "payload->>'_echo_source' = $4", "payload->>'_echo_key' IS NOT NULL"},
	})
}

func TestSessionEventMapperCreatedAtParametersFilterProcessingTime(t *testing.T) {
	now := time.Now().UTC()
	bound := buildSessionEventMapperListPage(yourbatis.DialectPostgres, sessionEventPageMapperParams{
		WorkspaceUUID: "workspace", SessionExternalID: "session", FetchLimit: 20,
		CreatedAtGT: &now, CreatedAtGTE: &now, CreatedAtLT: &now, CreatedAtLTE: &now,
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionEventMapperListPageStatement, bound: bound,
		wantID: "SessionEventMapper.ListPage", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"params.WorkspaceUUID", "params.SessionExternalID", "params.CreatedAtGT", "params.CreatedAtGTE", "params.CreatedAtLT", "params.CreatedAtLTE", "params.FetchLimit"},
		wantSQLFragments:  []string{"processed_at > $3", "processed_at >= $4", "processed_at < $5", "processed_at <= $6"},
	})
}

func TestSessionRunningIntervalSQL(t *testing.T) {
	bound := buildSessionMapperAddActiveMilliseconds(yourbatis.DialectPostgres, "workspace-uuid", "ses_test", int64(1500))
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionMapperAddActiveMillisecondsStatement, bound: bound,
		wantID: "SessionMapper.AddActiveMilliseconds", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"durationMillis", "workspaceUUID", "sessionExternalID"},
		wantSQLFragments:  []string{"'{session_active_milliseconds}'", "status = 'running'"},
	})
	replaced := buildSessionMapperReplaceUsage(yourbatis.DialectPostgres, "workspace-uuid", "ses_test", []byte(`{"runtime_cost_usd":"1.00"}`))
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionMapperReplaceUsageStatement, bound: replaced,
		wantID: "SessionMapper.ReplaceUsage", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames:          []string{"usage", "workspaceUUID", "sessionExternalID"},
		wantSensitiveArgumentNames: []string{"usage"},
		wantSQLFragments:           []string{"RETURNING usage"},
	})
	setUsage := buildSessionMapperSetUsage(yourbatis.DialectPostgres, "workspace-uuid", "ses_test", []byte(`{"input_tokens":10}`))
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionMapperSetUsageStatement, bound: setUsage,
		wantID: "SessionMapper.SetUsage", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames:          []string{"usage", "workspaceUUID", "sessionExternalID"},
		wantSensitiveArgumentNames: []string{"usage"},
		wantSQLFragments:           []string{"FROM (SELECT CAST($1 AS jsonb) AS incoming) v", "session_active_milliseconds", "runtime_cost_usd", "sessions.usage IS DISTINCT FROM"},
	})
	found := buildSessionEventMapperFindLatestSessionRunning(yourbatis.DialectPostgres, "workspace-uuid", "ses_test")
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionEventMapperFindLatestSessionRunningStatement, bound: found,
		wantID: "SessionEventMapper.FindLatestSessionRunning", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"workspaceUUID", "sessionExternalID"},
		wantSQLFragments:  []string{"event_type = 'session.status_running'", "ORDER BY id DESC LIMIT 1"},
	})
	usage := buildSessionEventMapperListRuntimeUsagePoints(yourbatis.DialectPostgres, runtimeUsageQuery{OrganizationUUID: "org"})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionEventMapperListRuntimeUsagePointsStatement, bound: usage,
		wantID: "SessionEventMapper.ListRuntimeUsagePoints", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{
			"params.OrganizationUUID", "params.EndingBefore", "params.StartingAt", "params.OrganizationUUID", "params.StartingAt",
		},
		wantSQLFragments: []string{"event_type = 'session.usage'", "session_active_milliseconds", "DISTINCT ON (baseline.session_uuid)"},
	})
	adminUsage := buildSessionEventMapperListAdminUsagePoints(yourbatis.DialectPostgres, adminUsageQuery{OrganizationUUID: "org"})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionEventMapperListAdminUsagePointsStatement, bound: adminUsage,
		wantID: "SessionEventMapper.ListAdminUsagePoints", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{
			"params.OrganizationUUID", "params.EndingBefore", "params.StartingAt", "params.OrganizationUUID", "params.StartingAt",
		},
		wantSQLFragments: []string{"input_tokens", "runtime_cost_usd", "event_type = 'session.usage'"},
	})
}

func TestSessionTableMappersPropagateExecutionErrors(t *testing.T) {
	ctx := context.Background()
	tests := []mapperExecutionErrorContract{
		{statementID: "SessionMapper.Insert", kind: yourbatis.StatementInsert, query: true, call: func(executor yourbatis.Executor) error {
			mapper := NewSessionMapper(executor)
			_, err := mapper.Insert(ctx, sessionWriteParams{})
			return err
		}},
		{statementID: "SessionMapper.SetStatus", kind: yourbatis.StatementUpdate, call: func(executor yourbatis.Executor) error {
			mapper := NewSessionMapper(executor)
			_, err := mapper.SetStatus(ctx, "", "", "")
			return err
		}},
		{statementID: "SessionThreadMapper.InsertIfAbsent", kind: yourbatis.StatementSelect, query: true, call: func(executor yourbatis.Executor) error {
			mapper := NewSessionThreadMapper(executor)
			_, _, err := mapper.InsertIfAbsent(ctx, sessionThreadWriteParams{})
			return err
		}},
		{statementID: "SessionResourceMapper.Insert", kind: yourbatis.StatementInsert, query: true, call: func(executor yourbatis.Executor) error {
			mapper := NewSessionResourceMapper(executor)
			_, err := mapper.Insert(ctx, sessionResourceWriteParams{})
			return err
		}},
		{statementID: "SessionEventMapper.InsertIfAbsent", kind: yourbatis.StatementSelect, query: true, call: func(executor yourbatis.Executor) error {
			mapper := NewSessionEventMapper(executor)
			_, _, err := mapper.InsertIfAbsent(ctx, sessionEventWriteParams{})
			return err
		}},
	}
	for _, test := range tests {
		t.Run(test.statementID, func(t *testing.T) { assertMapperExecutionError(t, test) })
	}
}

func TestSessionEventCursorExistsMapper(t *testing.T) {
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionEventMapperCursorExistsStatement,
		bound:     buildSessionEventMapperCursorExists(yourbatis.DialectPostgres, "workspace", "session", "event"),
		wantID:    "SessionEventMapper.CursorExists", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"workspaceUUID", "sessionExternalID", "eventExternalID"},
		wantSQLFragments:  []string{"SELECT EXISTS", "workspace_uuid = $1", "session_external_id = $2", "external_id = $3"},
	})
}

func TestSessionEventMapperLatestTurnStart(t *testing.T) {
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionEventMapperFindLatestTurnStartStatement,
		bound:     buildSessionEventMapperFindLatestTurnStart(yourbatis.DialectPostgres, "workspace-uuid", "ses_test", "sthr_primary"),
		wantID:    "SessionEventMapper.FindLatestTurnStart", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"workspaceUUID", "sessionExternalID", "threadID"},
		wantSQLFragments:  []string{"workspace_uuid = $1", "session_external_id = $2", "payload->>'session_thread_id' = $3", "deleted_at IS NULL", "'session.thread_status_running'", "'session.thread_status_rescheduled'", "ORDER BY id DESC LIMIT 1"},
	})
}

func TestSessionEventQueueMapperContracts(t *testing.T) {
	now := time.Now().UTC()
	for _, contract := range []mapperBuilderContract{
		{
			statement: sessionEventMapperMarkClaimExhaustedInputsStatement,
			bound:     buildSessionEventMapperMarkClaimExhaustedInputs(yourbatis.DialectPostgres, "code-uuid"),
			wantID:    "SessionEventMapper.MarkClaimExhaustedInputs", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"codeSessionUUID"},
			wantSQLFragments:  []string{"SET claim_exhausted = TRUE", "cs.uuid = $1", "pending.workspace_uuid = cs.workspace_uuid", "pending.session_uuid = cs.session_uuid", "parent_thread_uuid IS NULL", "pending.event_type = 'user.message'", "pending.processed_at IS NULL", "NOT pending.claim_exhausted"},
		},
		{
			statement: sessionEventMapperHasInputAfterClaimExhaustionStatement,
			bound:     buildSessionEventMapperHasInputAfterClaimExhaustion(yourbatis.DialectPostgres, "workspace", "session", "thread", "code"),
			wantID:    "SessionEventMapper.HasInputAfterClaimExhaustion", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "sessionUUID", "threadUUID", "codeSessionID"},
			wantSQLFragments:  []string{"pending.workspace_uuid = $1", "pending.session_uuid = $2", "pending.thread_uuid = $3", "NOT pending.claim_exhausted", "cs.external_id = $4", "cs.worker_claimed_by IS NULL", "cs.worker_claim_expires_at IS NOT NULL", "cs.worker_claim_attempts > 0"},
		},
		{
			statement: sessionEventMapperHasInputBlockingIdleStatement,
			bound:     buildSessionEventMapperHasInputBlockingIdle(yourbatis.DialectPostgres, "workspace", "session", "thread", now),
			wantID:    "SessionEventMapper.HasInputBlockingIdle", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "sessionExternalID", "threadID", "workspaceUUID", "sessionExternalID", "threadID", "at", "workspaceUUID", "sessionExternalID", "threadID"},
			wantSQLFragments:  []string{"workspace_uuid = $1", "session_external_id = $2", "thread_external_id = $3", "processed_at IS NULL", "deleted_at IS NULL", "NOT pending.claim_exhausted", "failed.thread_uuid = pending.thread_uuid", "failed.payload->>'session_thread_id' = pending.thread_external_id", "failed.id > pending.id", "failed.payload->'stop_reason'->>'type' = 'retries_exhausted'", "interrupted.event_type = 'user.interrupt'", "interrupted.processed_at <= $7", "started.payload->>'session_thread_id' = $10", "ORDER BY started.id DESC LIMIT 1", "AS blocks_idle"},
		},
		{
			statement: sessionEventMapperMarkInputProcessedStatement,
			bound:     buildSessionEventMapperMarkInputProcessed(yourbatis.DialectPostgres, "workspace", "session", "event", now),
			wantID:    "SessionEventMapper.MarkInputProcessed", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"processedAt", "workspaceUUID", "sessionExternalID", "eventExternalID"},
			wantSQLFragments:  []string{"UPDATE session_events SET processed_at = $1", "workspace_uuid = $2", "session_external_id = $3", "external_id = $4", "event_type IN ('user.message', 'user.tool_confirmation')", "processed_at IS NULL", "RETURNING"},
		},
		{
			statement: sessionEventMapperFindByExternalIDsStatement,
			bound:     buildSessionEventMapperFindByExternalIDs(yourbatis.DialectPostgres, "workspace", "session", []string{"sevt_1", "sevt_2"}),
			wantID:    "SessionEventMapper.FindByExternalIDs", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "sessionExternalID", "externalID", "externalID"},
			wantSQLFragments:  []string{"workspace_uuid = $1", "session_external_id = $2", "external_id IN ( $3 , $4 )", "deleted_at IS NULL"},
		},
		{
			statement: sessionEventMapperFindPendingReplayEventsByExternalIDsStatement,
			bound:     buildSessionEventMapperFindPendingReplayEventsByExternalIDs(yourbatis.DialectPostgres, "workspace", "session", []string{"sevt_1"}),
			wantID:    "SessionEventMapper.FindPendingReplayEventsByExternalIDs", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "sessionExternalID", "externalID"},
			wantSQLFragments:  []string{"turn_canceled", "later_int.event_type = 'user.interrupt'", "retries_exhausted", "e.claim_exhausted", "e.external_id IN ( $3 )"},
		},
		{
			statement: sessionEventMapperCanSettleModelRequestEndStatement,
			bound:     buildSessionEventMapperCanSettleModelRequestEnd(yourbatis.DialectPostgres, "workspace", "session", "sevt_start"),
			wantID:    "SessionEventMapper.CanSettleModelRequestEnd", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "sessionUUID", "startID", "workspaceUUID", "sessionUUID", "startID"},
			wantSQLFragments:  []string{"event_type = 'span.model_request_start'", "external_id = $3", "AS has_start", "event_type = 'span.model_request_end'", "payload->>'model_request_start_id' = $6", "AS has_end"},
		},
		{
			statement: sessionMapperSetStatusStatement,
			bound:     buildSessionMapperSetStatus(yourbatis.DialectPostgres, "workspace", "session", "running"),
			wantID:    "SessionMapper.SetStatus", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"status", "workspaceUUID", "sessionExternalID"},
			wantSQLFragments:  []string{"SET status = $1", "workspace_uuid = $2", "external_id = $3", "status <> 'terminated'"},
		},
		{
			statement: sessionThreadMapperSetStatusStatement,
			bound:     buildSessionThreadMapperSetStatus(yourbatis.DialectPostgres, "workspace", "session", "thread", "running"),
			wantID:    "SessionThreadMapper.SetStatus", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"status", "status", "workspaceUUID", "sessionExternalID", "threadExternalID"},
			wantSQLFragments:  []string{"SET status = $1", "workspace_uuid = $3", "session_external_id = $4", "external_id = $5", "status <> 'terminated'"},
		},
	} {
		assertMapperBuilderContract(t, contract)
	}
}
