package db

import (
	"testing"

	"github.com/superduck-ai/yourbatis"
)

func TestHarnessLLMMapper(t *testing.T) {
	a := HarnessLLMAttempt{}
	e := tokenSettlement{}
	assertMapperExecutionError(t, mapperExecutionErrorContract{statementID: "HarnessLLMMapper.ReplayBusy", kind: yourbatis.StatementSelect, query: true, call: func(ex yourbatis.Executor) error {
		_, err := NewHarnessLLMMapper(ex).ReplayBusy(t.Context(), a)
		return err
	}})
	assertMapperExecutionError(t, mapperExecutionErrorContract{statementID: "HarnessLLMMapper.Arm", kind: yourbatis.StatementInsert, call: func(ex yourbatis.Executor) error {
		_, err := NewHarnessLLMMapper(ex).Arm(t.Context(), a, nil)
		return err
	}})
	assertMapperExecutionError(t, mapperExecutionErrorContract{statementID: "HarnessLLMMapper.Observe", kind: yourbatis.StatementUpdate, call: func(ex yourbatis.Executor) error {
		_, err := NewHarnessLLMMapper(ex).Observe(t.Context(), a, e)
		return err
	}})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessLLMMapperArmStatement, bound: buildHarnessLLMMapperArm(yourbatis.DialectPostgres, a, nil),
		wantID: "HarnessLLMMapper.Arm", wantKind: yourbatis.StatementInsert,
		wantArgumentNames: []string{"a.UUID", "a.OperationUUID", "a.Ref.OrganizationUUID", "a.Ref.WorkspaceUUID", "a.Ref.SessionUUID", "a.Ref.ThreadUUID", "a.Ref.UUID", "a.Epoch", "a.StartID", "a.Model", "price", "a.Recoverable"},
		wantSQLFragments:  []string{"ON CONFLICT (uuid) DO NOTHING", "pending = t.pending + 1"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessLLMMapperObserveStatement, bound: buildHarnessLLMMapperObserve(yourbatis.DialectPostgres, a, e),
		wantID: "HarnessLLMMapper.Observe", wantKind: yourbatis.StatementUpdate,
		wantArgumentNames: []string{"a.UUID", "a.OperationUUID", "a.Ref.OrganizationUUID", "a.Ref.WorkspaceUUID", "a.Ref.SessionUUID", "e.Outcome", "e.Pricing", "e.Cost", "e.State", "e.Usage", "e.Input", "e.Output", "e.State"},
		wantSQLFragments:  []string{"FOR UPDATE", "cost_usd=$8", "token_state IN", "t.cost_usd + c.delta"},
	})
	d := yourbatis.DialectPostgres
	e.FirstPrice = []byte("null")
	for _, c := range []mapperBuilderContract{
		{statement: harnessLLMMapperBeginRecoveryStatement, bound: buildHarnessLLMMapperBeginRecovery(d), wantID: "HarnessLLMMapper.BeginRecovery", wantKind: yourbatis.StatementUpdate, wantArgumentNames: []string{}, wantSQLFragments: []string{"SAVEPOINT token_recovery"}},
		{statement: harnessLLMMapperUndoRecoveryStatement, bound: buildHarnessLLMMapperUndoRecovery(d), wantID: "HarnessLLMMapper.UndoRecovery", wantKind: yourbatis.StatementUpdate, wantArgumentNames: []string{}, wantSQLFragments: []string{"ROLLBACK TO SAVEPOINT token_recovery"}},
		{statement: harnessLLMMapperReleaseRecoveryStatement, bound: buildHarnessLLMMapperReleaseRecovery(d), wantID: "HarnessLLMMapper.ReleaseRecovery", wantKind: yourbatis.StatementUpdate, wantArgumentNames: []string{}, wantSQLFragments: []string{"RELEASE SAVEPOINT token_recovery"}},
		{statement: harnessLLMMapperRotateRecoveryStatement, bound: buildHarnessLLMMapperRotateRecovery(d, "w", "s", "a"), wantID: "HarnessLLMMapper.RotateRecovery", wantKind: yourbatis.StatementUpdate, wantArgumentNames: []string{"workspaceUUID", "sessionUUID", "attemptUUID"}, wantSQLFragments: []string{"settlement_due=clock_timestamp()", "workspace_uuid=$1 AND session_uuid=$2", "uuid=$3 AND settlement_due IS NOT NULL"}},
		{statement: harnessLLMMapperWriteRecoveryStatement, bound: buildHarnessLLMMapperWriteRecovery(d, recoveryWrite{}), wantID: "HarnessLLMMapper.WriteRecovery", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames:          []string{"batch.Entries", "batch.OrganizationUUID", "batch.WorkspaceUUID", "batch.SessionUUID", "batch.ThreadUUID"},
			wantSensitiveArgumentNames: []string{"batch.Entries"}, wantSQLFragments: []string{"jsonb_to_recordset(CAST($1 AS jsonb))", "s.organization_uuid=$2 AND s.workspace_uuid=$3", "s.uuid=$4", "t.uuid=$5", "ORDER BY x.position", "INSERT INTO usage_records", "a.uuid=x.attempt", "e.payload->'model_usage' @> a.token_usage"}},
		{statement: harnessLLMMapperListRecoveryStatement, bound: buildHarnessLLMMapperListRecovery(d, nil, 1, false), wantID: "HarnessLLMMapper.ListRecovery", wantKind: yourbatis.StatementSelect, wantArgumentNames: []string{"probe", "limit"}, wantSQLFragments: []string{"settlement_due IS NOT NULL", "WITH RECURSIVE", "CROSS JOIN LATERAL ( SELECT owner_session.external_id", "owner_session.uuid=a.session_uuid", "owner_session.workspace_uuid=a.workspace_uuid", "owner_session.organization_uuid=a.organization_uuid", "owner_session.deleted_at IS NULL", "LIMIT $2", "CASE WHEN $1 AND"}, wantSQLAbsent: []string{"($1,$2)"}},
		{statement: harnessLLMMapperListRecoveryStatement, bound: buildHarnessLLMMapperListRecovery(d, &tokenCandidate{WorkspaceUUID: "w", SessionUUID: "s"}, 8, true), wantID: "HarnessLLMMapper.ListRecovery", wantKind: yourbatis.StatementSelect, wantArgumentNames: []string{"after.WorkspaceUUID", "after.SessionUUID", "probe", "limit"}, wantSQLFragments: []string{"(a.workspace_uuid,a.session_uuid) > ($1,$2)", "LIMIT $4", "target.workspace_uuid=page.workspace_uuid", "FOR UPDATE OF target SKIP LOCKED"}},
		{statement: harnessLLMMapperTryLockTokenSessionStatement, bound: buildHarnessLLMMapperTryLockTokenSession(d, "w", "s"), wantID: "HarnessLLMMapper.TryLockTokenSession", wantKind: yourbatis.StatementSelect, wantArgumentNames: []string{"workspaceUUID", "sessionID"}, wantSQLFragments: []string{"workspace_uuid=$1", "external_id=$2", "FOR UPDATE SKIP LOCKED"}},
		{statement: harnessLLMMapperObserveStatement, bound: buildHarnessLLMMapperObserve(d, a, e), wantID: "HarnessLLMMapper.Observe", wantKind: yourbatis.StatementUpdate, wantArgumentNames: []string{"a.UUID", "a.OperationUUID", "a.Ref.OrganizationUUID", "a.Ref.WorkspaceUUID", "a.Ref.SessionUUID", "e.FirstPrice", "e.Outcome", "e.Pricing", "e.Cost", "e.State", "e.Usage", "e.Input", "e.Output", "e.State"}, wantSQLFragments: []string{"token_usage IS NULL", "price_snapshot=$6", "token_state='started'", "EXISTS"}},
		{statement: harnessLLMMapperLockRecoveryStatement, bound: buildHarnessLLMMapperLockRecovery(d, "w", "s", 4, false), wantID: "HarnessLLMMapper.LockRecovery", wantKind: yourbatis.StatementSelect, wantArgumentNames: []string{"workspaceUUID", "sessionUUID", "limit"}, wantSQLAbsent: []string{"SKIP LOCKED"}, wantSQLFragments: []string{"LIMIT $3", "FOR UPDATE OF a", "FOR UPDATE OF h", "clock_timestamp()"}},
		{statement: harnessLLMMapperLockRecoveryStatement, bound: buildHarnessLLMMapperLockRecovery(d, "w", "s", 4, true), wantID: "HarnessLLMMapper.LockRecovery", wantKind: yourbatis.StatementSelect, wantArgumentNames: []string{"workspaceUUID", "sessionUUID", "limit"}, wantSQLAbsent: []string{"FOR UPDATE OF h SKIP LOCKED"}, wantSQLFragments: []string{"LIMIT $3", "FOR UPDATE OF a SKIP LOCKED", "FOR UPDATE OF h", "clock_timestamp()"}},
		{statement: usageRecordMapperBindEventStatement, bound: buildUsageRecordMapperBindEvent(d, "w", "s", "a", "e", nil), wantID: "UsageRecordMapper.BindEvent", wantKind: yourbatis.StatementUpdate, wantArgumentNames: []string{"workspaceUUID", "sessionUUID", "attemptUUID", "eventID"}, wantSQLFragments: []string{"settlement_due=CASE", "a.token_usage"}},
		{statement: harnessLLMMapperCorrectEventStatement, bound: buildHarnessLLMMapperCorrectEvent(d, SessionEvent{}), wantID: "HarnessLLMMapper.CorrectEvent", wantKind: yourbatis.StatementUpdate, wantArgumentNames: []string{"event.Payload", "event.WorkspaceUUID", "event.SessionUUID", "event.UUID"}, wantSQLFragments: []string{"deleted_at IS NULL"}},
		{statement: harnessLLMMapperCorrectRecordStatement, bound: buildHarnessLLMMapperCorrectRecord(d, UsageRecord{}), wantID: "HarnessLLMMapper.CorrectRecord", wantKind: yourbatis.StatementUpdate, wantArgumentNames: []string{"record.PriceSnapshot", "record.Model", "record.InputTokens", "record.OutputTokens", "record.CacheReadTokens", "record.CacheWriteTokens", "record.CacheWrite5mTokens", "record.CacheWrite1hTokens", "record.ModelCents", "record.ModelCostUSD", "record.Complete", "record.WorkspaceUUID", "record.SessionUUID", "record.AttemptID"}, wantSQLFragments: []string{"source='managed_agents'"}},
		{statement: harnessLLMMapperReplayBusyStatement, bound: buildHarnessLLMMapperReplayBusy(d, a), wantID: "HarnessLLMMapper.ReplayBusy", wantKind: yourbatis.StatementSelect, wantArgumentNames: []string{"a.UUID", "a.OperationUUID", "a.Ref.OrganizationUUID", "a.Ref.WorkspaceUUID", "a.Ref.SessionUUID"}, wantSQLFragments: []string{"a.token_state <> 'settled'", "NOT EXISTS", "FOR UPDATE OF b SKIP LOCKED", "b.session_uuid=a.session_uuid"}},
		{statement: harnessLLMMapperLockAttemptStatement, bound: buildHarnessLLMMapperLockAttempt(d, a), wantID: "HarnessLLMMapper.LockAttempt", wantKind: yourbatis.StatementSelect, wantArgumentNames: []string{"a.UUID", "a.OperationUUID", "a.Ref.OrganizationUUID", "a.Ref.WorkspaceUUID", "a.Ref.SessionUUID"}, wantSQLFragments: []string{"FOR UPDATE", "token_state IS NOT NULL"}},
		{statement: harnessLLMMapperLockCostsStatement, bound: buildHarnessLLMMapperLockCosts(d, "w", "s"), wantID: "HarnessLLMMapper.LockCosts", wantKind: yourbatis.StatementSelect, wantArgumentNames: []string{"workspaceUUID", "sessionUUID", "workspaceUUID", "sessionUUID"}, wantSQLFragments: []string{"FOR UPDATE", "session_cost_rollups", "harness_pending_costs", "p.unpriced"}},
		{statement: harnessLLMMapperSaveCostsStatement, bound: buildHarnessLLMMapperSaveCosts(d, "w", "s", "0", "0", 0), wantID: "HarnessLLMMapper.SaveCosts", wantKind: yourbatis.StatementInsert, wantArgumentNames: []string{"workspaceUUID", "sessionUUID", "model", "tool", "searches"}, wantSQLFragments: []string{"ON CONFLICT", "model_delta=0"}},
	} {
		assertMapperBuilderContract(t, c)
	}
}

func TestUsageRecordAndBinding(t *testing.T) {
	args := []string{"record.ProviderCost", "record.PriceSnapshot", "record.Finalized", "record.OrganizationUUID", "record.WorkspaceUUID", "record.AttemptID", "record.Source", "record.SessionUUID", "record.SessionExternalID", "record.APIKeyUUID", "record.OrganizationUUID", "record.WorkspaceUUID", "record.SessionUUID", "record.UserUUID", "record.Model", "record.StartedAt", "record.EndedAt", "record.InputTokens", "record.OutputTokens", "record.CacheReadTokens", "record.CacheWriteTokens", "record.CacheWrite5mTokens", "record.CacheWrite1hTokens", "record.SearchRequests", "record.ModelCents", "record.ModelCostUSD", "record.SearchCents", "record.Complete", "record.Version"}
	d := yourbatis.DialectPostgres
	assertMapperBuilderContract(t, mapperBuilderContract{statement: usageRecordMapperInsertStatement, bound: buildUsageRecordMapperInsert(d, UsageRecord{}), wantID: "UsageRecordMapper.Insert", wantKind: yourbatis.StatementInsert, wantArgumentNames: args, wantSQLFragments: []string{"INSERT INTO usage_records", "WHERE NOT usage_records.finalized"}, wantSQLAbsent: []string{"harness_llm_attempts"}})
	assertMapperBuilderContract(t, mapperBuilderContract{statement: usageRecordMapperBindEventStatement, bound: buildUsageRecordMapperBindEvent(d, "w", "s", "a", "e", &UsageRecord{}), wantID: "UsageRecordMapper.BindEvent", wantKind: yourbatis.StatementUpdate, wantArgumentNames: append(args, "workspaceUUID", "sessionUUID", "attemptUUID", "eventID"), wantSQLFragments: []string{"WITH written AS", "INSERT INTO usage_records", "UPDATE harness_llm_attempts", "e.external_id=$33"}})
}

func TestTokenEvidenceValidation(t *testing.T) {
	for _, usage := range []string{`null`, `{}`, `{"output_tokens":-2}`, `{"input_tokens":1,"server_tool_use":{"web_search_requests":-1}}`, `{"input_tokens":1,"cache_creation":null}`, `{"input_tokens":1,"unknown_tokens":2}`} {
		row := tokenRecoveryRow{State: "partial", Price: []byte("null"), Usage: []byte(usage)}
		if _, err := row.payload(); err != errTokenEvidence {
			t.Fatalf("invalid usage accepted: %s error=%v", usage, err)
		}
	}
	row := tokenRecoveryRow{State: "partial", Price: []byte("null"), Usage: []byte(`{"input_tokens":0}`)}
	if p, err := row.payload(); err != nil || !p.IsError {
		t.Fatalf("valid partial usage: %+v %v", p, err)
	}
}
