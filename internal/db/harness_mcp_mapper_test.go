package db

import (
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestHarnessMCPCatalogMapperBindings(t *testing.T) {
	turnUUID := "turn-1"
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessMCPMapperListCatalogsStatement,
		bound:     buildHarnessMCPMapperListCatalogs(yourbatis.DialectPostgres, "session", "thread"),
		wantID:    "HarnessMCPMapper.ListCatalogs", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"sessionUUID", "threadUUID"},
		wantSQLFragments:  []string{"instructions", "FROM harness_mcp_catalogs", "session_uuid = $1", "thread_uuid = $2", "ORDER BY id"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessMCPMapperUpsertCatalogStatement,
		bound: buildHarnessMCPMapperUpsertCatalog(yourbatis.DialectPostgres, harnessMCPCatalogUpsertParams{
			SessionUUID: "session", ThreadUUID: "thread", ServerName: "github", ServerPrefix: "github",
			ServerURL: "https://mcp.example.com", ConfigSHA256: "sha", Status: HarnessMCPCatalogReady,
			ToolsJSON: "[]", Instructions: "Always list issues first.", LastAttemptTurnUUID: &turnUUID,
		}),
		wantID: "HarnessMCPMapper.UpsertCatalog", wantKind: yourbatis.StatementInsert,
		wantArgumentNames: []string{
			"params.SessionUUID", "params.ThreadUUID", "params.ServerName", "params.ServerPrefix",
			"params.ServerURL", "params.ConfigSHA256", "params.Status",
			"params.ToolsJSON", "params.Instructions", "params.LastAttemptTurnUUID", "params.ErrorCode",
		},
		wantSQLFragments: []string{"INSERT INTO harness_mcp_catalogs", "CAST($8 AS jsonb)", "instructions = EXCLUDED.instructions", "ON CONFLICT (session_uuid, thread_uuid, server_name)"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessMCPMapperMarkCatalogFailedStatement,
		bound:     buildHarnessMCPMapperMarkCatalogFailed(yourbatis.DialectPostgres, "session", "thread", "github", HarnessMCPCatalogAuthFailed, "turn-1", "mcp_authentication_failed_error"),
		wantID:    "HarnessMCPMapper.MarkCatalogFailed", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"status", "turnUUID", "errorCode", "sessionUUID", "threadUUID", "serverName"},
		wantSQLFragments:  []string{"UPDATE harness_mcp_catalogs", "SET status = $1", "last_attempt_turn_uuid = $2"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessMCPMapperDeleteSessionCatalogsStatement,
		bound:     buildHarnessMCPMapperDeleteSessionCatalogs(yourbatis.DialectPostgres, "session"),
		wantID:    "HarnessMCPMapper.DeleteSessionCatalogs", wantKind: yourbatis.StatementDelete,
		wantArgumentNames: []string{"sessionUUID"},
		wantSQLFragments:  []string{"DELETE FROM harness_mcp_catalogs WHERE session_uuid = $1"},
	})
}

func TestHarnessMCPToolCallMapperBindings(t *testing.T) {
	now := time.Date(2026, time.July, 28, 12, 0, 0, 0, time.UTC)
	ref := HarnessTurnRef{UUID: "turn-1", OrganizationUUID: "org", WorkspaceUUID: "ws", SessionUUID: "session", ThreadUUID: "thread"}

	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessMCPMapperStartToolCallStatement,
		bound: buildHarnessMCPMapperStartToolCall(yourbatis.DialectPostgres, harnessMCPStartParams{
			Ref: ref, ToolUUID: "tool-1", ServerName: "github", WorkerUUID: "worker-1", DeadlineAt: now, LeaseExpiresAt: now,
		}),
		wantID: "HarnessMCPMapper.StartToolCall", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.WorkerUUID", "params.ServerName", "params.DeadlineAt", "params.LeaseExpiresAt", "params.Ref.SessionUUID", "params.Ref.ThreadUUID", "params.Ref.UUID", "params.ToolUUID", "params.Ref.OrganizationUUID", "params.Ref.WorkspaceUUID"},
		wantSQLFragments:  []string{"UPDATE harness_tool_calls", "mcp_state = 'running'", "dispatch_state = 'queued'", "harness_thread_state"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessMCPMapperFailQueuedToolCallStatement,
		bound:     buildHarnessMCPMapperFailQueuedToolCall(yourbatis.DialectPostgres, harnessMCPFailQueuedParams{Ref: ref, ToolUUID: "tool-1", ResultText: "denied"}),
		wantID:    "HarnessMCPMapper.FailQueuedToolCall", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames:          []string{"params.ResultText", "params.Ref.SessionUUID", "params.Ref.ThreadUUID", "params.Ref.UUID", "params.ToolUUID", "params.Ref.OrganizationUUID", "params.Ref.WorkspaceUUID"},
		wantSensitiveArgumentNames: []string{"params.ResultText"},
		wantSQLFragments:           []string{"UPDATE harness_tool_calls", "mcp_state = 'failed'", "mcp_result_failed = true"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessMCPMapperRenewWorkerLeaseStatement,
		bound:     buildHarnessMCPMapperRenewWorkerLease(yourbatis.DialectPostgres, "worker-1", now),
		wantID:    "HarnessMCPMapper.RenewWorkerLease", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"leaseExpiresAt", "workerUUID"},
		wantSQLFragments:  []string{"UPDATE harness_tool_calls", "mcp_lease_expires_at = $1", "RETURNING uuid"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessMCPMapperCompleteToolCallStatement,
		bound:     buildHarnessMCPMapperCompleteToolCall(yourbatis.DialectPostgres, harnessMCPCompleteParams{ToolUUID: "tool-1", State: HarnessMCPCallStateSucceeded, ResultText: "ok"}),
		wantID:    "HarnessMCPMapper.CompleteToolCall", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames:          []string{"params.State", "params.ResultText", "params.ResultMedia", "params.ResultFailed", "params.ToolUUID"},
		wantSensitiveArgumentNames: []string{"params.ResultText", "params.ResultMedia"},
		wantSQLFragments:           []string{"UPDATE harness_tool_calls", "mcp_result_media = $3", "mcp_state = 'running'"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessMCPMapperFindToolCallByUUIDStatement,
		bound:     buildHarnessMCPMapperFindToolCallByUUID(yourbatis.DialectPostgres, "org", "ws", "tool-1"),
		wantID:    "HarnessMCPMapper.FindToolCallByUUID", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "toolUUID"},
		wantSQLFragments:  []string{"FROM harness_tool_calls tc", "s.organization_uuid = $1", "s.workspace_uuid = $2", "tc.uuid = $3"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessMCPMapperExpireToolCallsStatement,
		bound:     buildHarnessMCPMapperExpireToolCalls(yourbatis.DialectPostgres, "worker-1", 0),
		wantID:    "HarnessMCPMapper.ExpireToolCalls", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"workerUUID"},
		wantSQLFragments:  []string{"UPDATE harness_tool_calls tc", "mcp_worker_uuid = $1", "RETURNING"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessMCPMapperExpireToolCallsStatement,
		bound:     buildHarnessMCPMapperExpireToolCalls(yourbatis.DialectPostgres, "", 64),
		wantID:    "HarnessMCPMapper.ExpireToolCalls", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"limit"},
		wantSQLFragments:  []string{"FOR UPDATE SKIP LOCKED", "mcp_lease_expires_at <= NOW()", "RETURNING"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessMCPMapperListUnsettledToolEventsStatement,
		bound:     buildHarnessMCPMapperListUnsettledToolEvents(yourbatis.DialectPostgres, 64),
		wantID:    "HarnessMCPMapper.ListUnsettledToolEvents", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"limit"},
		wantSQLFragments:  []string{"FROM harness_tool_calls tc", "tc.pool = 'mcp'", "tc.result_text IS NULL", "LIMIT $1"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessMCPMapperFindProxyCredentialByToolUUIDStatement,
		bound:     buildHarnessMCPMapperFindProxyCredentialByToolUUID(yourbatis.DialectPostgres, "tool-1"),
		wantID:    "HarnessMCPMapper.FindProxyCredentialByToolUUID", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"toolUUID"},
		wantSQLFragments:  []string{"FROM harness_tool_calls tc", "tc.mcp_lease_expires_at > NOW()", "tc.mcp_state = 'running'"},
	})
}
