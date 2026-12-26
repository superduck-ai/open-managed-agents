package db

import (
	"context"
	"database/sql/driver"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestSessionThreadMapperPrimaryIdentity(t *testing.T) {
	for _, found := range []bool{false, true} {
		response := mapperTestResponse{columns: []string{"uuid", "external_id"}}
		if found {
			response.rows = [][]driver.Value{{"thread", "sthr_primary"}}
		}
		executor := newMapperTestExecutor(t, response)
		id, gotFound, err := NewSessionThreadMapper(executor).FindPrimaryIdentity(t.Context(), "workspace", "session")
		if err != nil || gotFound != found || (found && (id.UUID != "thread" || id.ExternalID != "sthr_primary")) {
			t.Fatalf("primary identity = %q, %t, %v", id, gotFound, err)
		}
		assertMapperTestExecution(t, executor, "SessionThreadMapper.FindPrimaryIdentity", yourbatis.StatementSelect, []any{"workspace", "session"})
		want := "SELECT uuid, external_id FROM session_threads WHERE workspace_uuid = $1 AND session_external_id = $2 AND parent_thread_uuid IS NULL AND deleted_at IS NULL ORDER BY created_at ASC, uuid ASC LIMIT 1"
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
				"params.OutcomeEvaluations", "params.CreatedAt", "params.CreatedAt", "params.ExecutionRuntime",
			},
			wantSensitiveArgumentNames: []string{
				"params.AgentSnapshot", "params.Metadata", "params.VaultIDs", "params.Budget", "params.Usage",
				"params.Stats", "params.OutcomeEvaluations",
			},
			wantSQLFragments: []string{"INSERT INTO sessions", "CAST($11 AS jsonb)", "RETURNING", "uuid, external_id", "execution_runtime"},
		},
		{
			statement: sessionMapperFindByUUIDStatement,
			bound:     buildSessionMapperFindByUUID(yourbatis.DialectPostgres, "workspace-uuid", "session-uuid"),
			wantID:    "SessionMapper.FindByUUID", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "sessionUUID"},
			wantSQLFragments:  []string{"FROM sessions", "workspace_uuid = $1", "uuid = $2", "deleted_at IS NULL"},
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
			statement: sessionEventMapperInsertStatement,
			bound:     buildSessionEventMapperInsert(yourbatis.DialectPostgres, eventParams),
			wantID:    "SessionEventMapper.Insert", wantKind: yourbatis.StatementInsert,
			wantArgumentNames: []string{
				"params.WorkspaceUUID", "params.SessionExternalID", "params.ThreadExternalID", "params.AssignThreadSeq",
				"params.UUID", "params.ExternalID", "params.OrganizationUUID", "params.WorkspaceUUID",
				"params.SessionUUID", "params.SessionExternalID", "params.ThreadUUID",
				"params.ThreadExternalID", "params.EventType", "params.Payload", "params.PayloadBlobUUID", "params.ToolUseID",
				"params.ProcessedAt", "params.CreatedAt",
			},
			wantSensitiveArgumentNames: []string{"params.Payload"},
			wantSQLFragments:           []string{"WITH bumped AS", "UPDATE session_threads", "SET public_event_seq = public_event_seq + 1", "INSERT INTO session_events", "thread_seq", "COALESCE((SELECT public_event_seq FROM bumped), 0)"},
		},
		{
			statement: sessionEventMapperInsertIfAbsentStatement,
			bound:     buildSessionEventMapperInsertIfAbsent(yourbatis.DialectPostgres, eventParams),
			wantID:    "SessionEventMapper.InsertIfAbsent", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{
				"params.WorkspaceUUID", "params.SessionExternalID", "params.ThreadExternalID", "params.AssignThreadSeq",
				"params.WorkspaceUUID", "params.ExternalID",
				"params.UUID", "params.ExternalID", "params.OrganizationUUID", "params.WorkspaceUUID",
				"params.SessionUUID", "params.SessionExternalID", "params.ThreadUUID",
				"params.ThreadExternalID", "params.EventType", "params.Payload", "params.PayloadBlobUUID", "params.ToolUseID",
				"params.ProcessedAt", "params.CreatedAt",
			},
			wantSensitiveArgumentNames: []string{"params.Payload"},
			wantSQLFragments:           []string{"WITH bumped AS", "NOT EXISTS", "inserted AS", "INSERT INTO session_events", "ON CONFLICT", "COALESCE((SELECT public_event_seq FROM bumped), 0)"},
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

	eventBound := buildSessionEventMapperListPage(yourbatis.DialectPostgres, sessionEventPageMapperParams{
		WorkspaceUUID: "workspace-uuid", SessionExternalID: "ses_test", PrimaryOnly: true,
		FetchLimit: 21, ProcessedOnly: true, CursorID: 10, CursorProcessedAt: &now,
		Types: []string{"message", "result"},
	})
	assertMapperSQLContains(t, eventBound, "parent_thread_uuid IS NULL")
	assertMapperSQLContains(t, eventBound, "event_type IN ( $5 , $6 )")
	assertMapperSQLContains(t, eventBound, "AND processed_at IS NOT NULL")
	assertMapperSQLContains(t, eventBound, "AND (session_events.processed_at, id) > ($7, $8)")
	assertMapperSQLContains(t, eventBound, "ORDER BY session_events.processed_at ASC NULLS LAST, id ASC")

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

func TestProcessedSessionEventPage(t *testing.T) {
	now := time.Now().UTC()
	for _, descending := range []bool{false, true} {
		order, comparison := "ASC NULLS LAST, id ASC", ">"
		if descending {
			order, comparison = "DESC NULLS FIRST, id DESC", "<"
		}
		assertMapperBuilderContract(t, mapperBuilderContract{
			statement: sessionEventMapperListPageStatement,
			bound: buildSessionEventMapperListPage(yourbatis.DialectPostgres, sessionEventPageMapperParams{
				WorkspaceUUID: "workspace", SessionExternalID: "session", FetchLimit: 2, Descending: descending,
			}),
			wantID: "SessionEventMapper.ListPage", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"params.WorkspaceUUID", "params.SessionExternalID", "params.FetchLimit"},
			wantSQLFragments:  []string{"ORDER BY session_events.processed_at " + order},
			wantSQLAbsent:     []string{"processed_at IS NOT NULL", "processed_at IS NULL"},
		})
		assertMapperBuilderContract(t, mapperBuilderContract{
			statement: sessionEventMapperListPageStatement,
			bound: buildSessionEventMapperListPage(yourbatis.DialectPostgres, sessionEventPageMapperParams{
				WorkspaceUUID: "workspace", SessionExternalID: "session", FetchLimit: 2, Descending: descending,
				ProcessedOnly: true, CursorID: 10, CursorProcessedAt: &now,
			}),
			wantID: "SessionEventMapper.ListPage", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"params.WorkspaceUUID", "params.SessionExternalID", "params.CursorProcessedAt", "params.CursorID", "params.FetchLimit"},
			wantSQLFragments:  []string{"AND processed_at IS NOT NULL", "AND (session_events.processed_at, id) " + comparison + " ($3, $4)", "ORDER BY session_events.processed_at " + order},
		})
		assertMapperBuilderContract(t, mapperBuilderContract{
			statement: sessionEventMapperListPageStatement,
			bound: buildSessionEventMapperListPage(yourbatis.DialectPostgres, sessionEventPageMapperParams{
				WorkspaceUUID: "workspace", SessionExternalID: "session", FetchLimit: 2, Descending: descending,
				PendingOnly: true, CursorID: 10,
			}),
			wantID: "SessionEventMapper.ListPage", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"params.WorkspaceUUID", "params.SessionExternalID", "params.CursorID", "params.FetchLimit"},
			wantSQLFragments:  []string{"AND processed_at IS NULL", "AND id " + comparison + " $3", "ORDER BY session_events.processed_at " + order},
		})
	}
}

func TestSessionEventMapperCreatedAtParametersFilterProcessingTime(t *testing.T) {
	now := time.Now().UTC()
	bound := buildSessionEventMapperListPage(yourbatis.DialectPostgres, sessionEventPageMapperParams{
		WorkspaceUUID: "workspace", SessionExternalID: "session", FetchLimit: 20, ProcessedOnly: true,
		CreatedAtGT: &now, CreatedAtGTE: &now, CreatedAtLT: &now, CreatedAtLTE: &now,
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionEventMapperListPageStatement, bound: bound,
		wantID: "SessionEventMapper.ListPage", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"params.WorkspaceUUID", "params.SessionExternalID", "params.CreatedAtGT", "params.CreatedAtGTE", "params.CreatedAtLT", "params.CreatedAtLTE", "params.FetchLimit"},
		wantSQLFragments:  []string{"AND processed_at IS NOT NULL", "processed_at > $3", "processed_at >= $4", "processed_at < $5", "processed_at <= $6"},
	})
}

func TestSessionRunningIntervalSQL(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	bound := buildSessionMapperSetStatusAndActivity(yourbatis.DialectPostgres, sessionStatusActivityParams{
		WorkspaceUUID:       "workspace-uuid",
		SessionExternalID:   "ses_test",
		Status:              "running",
		Activity:            SessionActivityState{ActiveThreads: 1, UnionMicros: 1500, SumMicros: 1500, LastAt: &now},
		RuntimeRunningSince: &now,
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionMapperSetStatusAndActivityStatement, bound: bound,
		wantID: "SessionMapper.SetStatusAndActivity", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.Status", "params.Activity.ActiveThreads", "params.Activity.UnionMicros", "params.Activity.SumMicros", "params.Activity.LastAt", "params.RuntimeRunningSince", "params.WorkspaceUUID", "params.SessionExternalID"},
		wantSQLFragments:  []string{"activity_active_threads", "activity_union_micros", "activity_sum_micros", "activity_last_at", "runtime_running_since"},
	})
	replaced := buildSessionMapperReplaceUsageAndRuntime(yourbatis.DialectPostgres, "workspace-uuid", "ses_test", []byte(`{"runtime_cost_usd":"1.00"}`), nil)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionMapperReplaceUsageAndRuntimeStatement, bound: replaced,
		wantID: "SessionMapper.ReplaceUsageAndRuntime", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames:          []string{"usage", "runtimeRunningSince", "workspaceUUID", "sessionExternalID"},
		wantSensitiveArgumentNames: []string{"usage"},
		wantSQLFragments:           []string{"runtime_running_since", "RETURNING usage"},
	})
	closed := buildSessionThreadMapperCloseRunningBySession(yourbatis.DialectPostgres, "workspace-uuid", "ses-uuid", now)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionThreadMapperCloseRunningBySessionStatement, bound: closed,
		wantID: "SessionThreadMapper.CloseRunningBySession", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"closedAt", "closedAt", "workspaceUUID", "sessionUUID"},
		wantSQLFragments:  []string{"activity_closed_micros", "activity_running_since = NULL"},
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

func TestSessionEventFindCursorMapper(t *testing.T) {
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionEventMapperFindCursorStatement,
		bound:     buildSessionEventMapperFindCursor(yourbatis.DialectPostgres, "workspace", "session", "event"),
		wantID:    "SessionEventMapper.FindCursor", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"workspaceUUID", "sessionExternalID", "eventExternalID"},
		wantSQLFragments:  []string{"SELECT id, processed_at, created_at", "workspace_uuid = $1", "session_external_id = $2", "external_id = $3"},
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
			statement: sessionEventMapperHasInputBlockingIdleStatement,
			bound:     buildSessionEventMapperHasInputBlockingIdle(yourbatis.DialectPostgres, "workspace", "session", "thread", now),
			wantID:    "SessionEventMapper.HasInputBlockingIdle", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "sessionExternalID", "threadID", "workspaceUUID", "sessionExternalID", "threadID", "at", "workspaceUUID", "sessionExternalID", "threadID"},
			wantSQLFragments:  []string{"workspace_uuid = $1", "session_external_id = $2", "thread_external_id = $3", "processed_at IS NULL", "deleted_at IS NULL", "interrupted.event_type = 'user.interrupt'", "interrupted.processed_at <= $7", "started.payload->>'session_thread_id' = $10", "ORDER BY started.id DESC LIMIT 1", "AS blocks_idle"},
		},
		{
			statement: sessionEventMapperMarkInputProcessedStatement,
			bound:     buildSessionEventMapperMarkInputProcessed(yourbatis.DialectPostgres, "workspace", "session", "event", now),
			wantID:    "SessionEventMapper.MarkInputProcessed", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "sessionExternalID", "eventExternalID", "workspaceUUID", "sessionExternalID", "processedAt"},
			wantSQLFragments:  []string{"WITH target AS", "workspace_uuid = $1", "session_external_id = $2", "external_id = $3", "event_type IN ('user.message', 'user.tool_confirmation')", "processed_at IS NULL", "UPDATE session_threads", "SET public_event_seq = public_event_seq + 1", "UPDATE session_events", "SET processed_at = $6", "thread_seq = COALESCE((SELECT public_event_seq FROM bumped), thread_seq)", "RETURNING"},
		},
	} {
		assertMapperBuilderContract(t, contract)
	}
}

func TestHarnessEventPageUsesInsertionOrderForCursorAndOrdering(t *testing.T) {
	params := sessionEventPageMapperParams{
		WorkspaceUUID: "workspace", SessionExternalID: "session", FetchLimit: 2, CursorID: 10,
	}
	bound := buildSessionEventMapperListPageByWriteOrder(yourbatis.DialectPostgres, params)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionEventMapperListPageByWriteOrderStatement, bound: bound,
		wantID: "SessionEventMapper.ListPageByWriteOrder", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"params.WorkspaceUUID", "params.SessionExternalID", "params.CursorID", "params.FetchLimit"},
		wantSQLFragments:  []string{"AND processed_at IS NOT NULL", "AND id > $3", "ORDER BY id ASC LIMIT $4"},
		wantSQLAbsent:     []string{"COALESCE("},
	})
	params.Descending = true
	bound = buildSessionEventMapperListPageByWriteOrder(yourbatis.DialectPostgres, params)
	assertMapperSQLContains(t, bound, "AND id < $3")
	assertMapperSQLContains(t, bound, "ORDER BY id DESC LIMIT $4")
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionEventMapperFindLatestProcessedAtStatement,
		bound:     buildSessionEventMapperFindLatestProcessedAt(yourbatis.DialectPostgres, "workspace", "session"),
		wantID:    "SessionEventMapper.FindLatestProcessedAt", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"workspaceUUID", "sessionExternalID"},
		wantSQLFragments:  []string{"SELECT processed_at", "workspace_uuid = $1", "session_external_id = $2", "ORDER BY processed_at DESC, id DESC", "LIMIT 1"},
	})
}

func TestTokenSessionStatements(t *testing.T) {
	d := yourbatis.DialectPostgres
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessLLMMapperLockTokenSessionStatement, bound: buildHarnessLLMMapperLockTokenSession(d, "w", "s"),
		wantID: "HarnessLLMMapper.LockTokenSession", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"workspaceUUID", "sessionID"},
		wantSQLFragments:  []string{"workspace_uuid=$1", "external_id=$2", "deleted_at IS NULL", "FOR UPDATE", "budget_reached_at", "'active_seconds'"},
		wantSQLAbsent:     []string{"oma_session_activity_projection", "agent_snapshot"},
	})
	for _, cache := range []bool{false, true} {
		usage := SessionUsageIncrement{}
		args := []string{"usage.InputTokens", "usage.OutputTokens", "usage.CacheReadInputTokens"}
		if cache {
			usage.CacheCreation5mInputTokens = new(int64(1))
			args = append(args, "usage.CacheCreation5mInputTokens", "usage.CacheCreation1hInputTokens")
		}
		names := append([]string{}, args...)
		names = append(names, "workspaceUUID", "threadUUID", "sessionUUID")
		names = append(names, args...)
		names = append(names, "workspaceUUID", "sessionUUID")
		assertMapperBuilderContract(t, mapperBuilderContract{statement: sessionMapperAddUsageStatement, bound: buildSessionMapperAddUsage(d, "w", "s", "t", usage),
			wantID: "SessionMapper.AddUsage", wantKind: yourbatis.StatementUpdate, wantArgumentNames: names,
			wantSQLFragments: []string{"UPDATE session_threads", "UPDATE sessions", "RETURNING COALESCE(usage", "AS usage"}, wantSQLAbsent: []string{"oma_session_activity_projection", "agent_snapshot", "'active_seconds'"}})
	}
}

func TestSessionMapperLockByUUID(t *testing.T) {
	executor := newMapperTestExecutor(t, mapperTestResponse{columns: []string{"uuid"}})
	_, found, err := NewSessionMapper(executor).LockByUUID(t.Context(), "workspace", "session")
	if err != nil || found {
		t.Fatalf("missing session: found=%t err=%v", found, err)
	}
	assertMapperTestExecution(t, executor, "SessionMapper.LockByUUID", yourbatis.StatementSelect, []any{"workspace", "session"})
	want := "FROM sessions WHERE workspace_uuid = $1 AND uuid = $2 AND deleted_at IS NULL FOR UPDATE"
	if got := strings.Join(strings.Fields(executor.bound.SQL), " "); !strings.HasSuffix(got, want) {
		t.Fatalf("lock SQL = %s", got)
	}
}

func TestSessionMapperLockForRecovery(t *testing.T) {
	executor := newMapperTestExecutor(t, mapperTestResponse{columns: []string{"uuid"}})
	_, found, err := NewSessionMapper(executor).LockForRecovery(t.Context(), "workspace", "session")
	if err != nil || found {
		t.Fatalf("missing session: found=%t err=%v", found, err)
	}
	assertMapperTestExecution(t, executor, "SessionMapper.LockForRecovery", yourbatis.StatementSelect, []any{"workspace", "session"})
	want := "FROM sessions WHERE workspace_uuid = $1 AND uuid = $2 AND deleted_at IS NULL AND archived_at IS NULL AND status <> 'terminated' FOR UPDATE SKIP LOCKED"
	if got := strings.Join(strings.Fields(executor.bound.SQL), " "); !strings.HasSuffix(got, want) {
		t.Fatalf("recovery lock SQL = %s", got)
	}
}

func TestSessionMapperLockAndListQueriesAvoidActivityScans(t *testing.T) {
	d := yourbatis.DialectPostgres
	locks := []struct {
		name string
		sql  string
	}{
		{"LockByUUID", buildSessionMapperLockByUUID(d, "w", "s").SQL},
		{"LockForRecovery", buildSessionMapperLockForRecovery(d, "w", "s").SQL},
		{"LockSessionForEvents", buildSessionMapperLockSessionForEvents(d, "w", "ses").SQL},
		{"LockForResourceMutation", buildSessionMapperLockForResourceMutation(d, "w", "ses").SQL},
	}
	for _, lock := range locks {
		if !strings.Contains(lock.sql, "CAST(NULL AS timestamptz) AS activity_as_of") {
			t.Fatalf("%s missing null activity_as_of: %s", lock.name, lock.sql)
		}
		for _, forbidden := range []string{"oma_session_activity_projection", "oma_session_activity_metrics"} {
			if strings.Contains(lock.sql, forbidden) {
				t.Fatalf("%s unexpectedly contains %s: %s", lock.name, forbidden, lock.sql)
			}
		}
	}
	listSQL := buildSessionMapperListPage(d, sessionPageMapperParams{WorkspaceUUID: "w", FetchLimit: 20}).SQL
	for _, forbidden := range []string{"range_agg", "session_events", "lead("} {
		if strings.Contains(listSQL, forbidden) {
			t.Fatalf("ListPage unexpectedly contains %s: %s", forbidden, listSQL)
		}
	}
	for _, required := range []string{"s.activity_active_threads", "s.activity_union_micros", "s.activity_sum_micros", "s.activity_last_at"} {
		if !strings.Contains(listSQL, required) {
			t.Fatalf("ListPage missing %s: %s", required, listSQL)
		}
	}
}

func TestSessionEventBatchAndIdleSettlementMapperBindings(t *testing.T) {
	now := time.Date(2026, time.August, 5, 12, 0, 0, 0, time.UTC)
	batchBound := buildSessionEventMapperInsertBatchIfAbsent(yourbatis.DialectPostgres, sessionEventBatchWriteParams{
		OrganizationUUID:  "org-uuid",
		WorkspaceUUID:     "ws-uuid",
		SessionUUID:       "ses-uuid",
		SessionExternalID: "ses_1",
		ThreadUUID:        "thr-uuid",
		ThreadExternalID:  "sthr_1",
		UUIDs:             []string{"ev-1", "ev-2"},
		ExternalIDs:       []string{"sevt_1", "sevt_2"},
		EventTypes:        []string{"agent.message", "span.model_request_end"},
		Payloads:          []string{`{"type":"agent.message"}`, `{"type":"span.model_request_end"}`},
		ToolUseIDs:        []*string{nil, nil},
		ProcessedAts:      []*time.Time{&now, nil},
		CreatedAts:        []time.Time{now, now},
		AssignThreadSeqs:  []bool{true, false},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: sessionEventMapperInsertBatchIfAbsentStatement,
		bound:     batchBound,
		wantID:    "SessionEventMapper.InsertBatchIfAbsent",
		wantKind:  yourbatis.StatementSelect,
		wantArgumentNames: []string{
			"params.UUIDs", "params.ExternalIDs", "params.EventTypes", "params.Payloads", "params.ToolUseIDs",
			"params.ProcessedAts", "params.CreatedAts", "params.AssignThreadSeqs",
			"params.WorkspaceUUID", "params.WorkspaceUUID", "params.SessionExternalID", "params.ThreadExternalID",
			"params.OrganizationUUID", "params.WorkspaceUUID", "params.SessionUUID",
			"params.SessionExternalID", "params.ThreadUUID", "params.ThreadExternalID",
		},
		wantSensitiveArgumentNames: []string{"params.Payloads"},
		wantSQLFragments:           []string{"FROM unnest(", "ON CONFLICT (workspace_uuid, external_id) DO NOTHING"},
	})

	otherActiveBound := buildSessionThreadMapperHasOtherActiveThread(yourbatis.DialectPostgres, "ws-uuid", "ses-uuid", "thr-uuid")
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         sessionThreadMapperHasOtherActiveThreadStatement,
		bound:             otherActiveBound,
		wantID:            "SessionThreadMapper.HasOtherActiveThread",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"workspaceUUID", "sessionUUID", "excludeThreadUUID"},
		wantSQLFragments:  []string{"uuid <> $3", "status IN ('running', 'rescheduling')"},
	})

	settleBound := buildSessionThreadMapperSettleIdleState(yourbatis.DialectPostgres, sessionIdleSettleParams{
		WorkspaceUUID:     "ws-uuid",
		SessionExternalID: "ses_1",
		ThreadExternalID:  "sthr_1",
		Usage:             []byte(`{"input_tokens":1}`),
		SessionActivity:   SessionActivityState{ActiveThreads: 0, UnionMicros: 500, SumMicros: 500, LastAt: &now},
		ThreadActivity:    ThreadActivityState{ClosedMicros: 500},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:                  sessionThreadMapperSettleIdleStateStatement,
		bound:                      settleBound,
		wantID:                     "SessionThreadMapper.SettleIdleState",
		wantKind:                   yourbatis.StatementUpdate,
		wantArgumentNames:          []string{"params.ThreadActivity.RunningSince", "params.ThreadActivity.ClosedMicros", "params.WorkspaceUUID", "params.SessionExternalID", "params.ThreadExternalID", "params.Usage", "params.SessionActivity.ActiveThreads", "params.SessionActivity.UnionMicros", "params.SessionActivity.SumMicros", "params.SessionActivity.LastAt", "params.RuntimeRunningSince", "params.WorkspaceUUID", "params.SessionExternalID"},
		wantSensitiveArgumentNames: []string{"params.Usage"},
		wantSQLFragments:           []string{"UPDATE session_threads", "UPDATE sessions", "activity_union_micros", "activity_sum_micros", "runtime_running_since"},
	})
}
