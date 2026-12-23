package db

import (
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestHarnessTurnMapperBindings(t *testing.T) {
	ref := HarnessTurnRef{UUID: "turn", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session", ThreadUUID: "thread"}
	dialect := yourbatis.DialectPostgres
	through := int64(128)
	sessionOnly := []string{"ref.SessionUUID"}
	sessionThread := []string{"ref.SessionUUID", "ref.ThreadUUID"}
	sessionThreadTurn := []string{"ref.SessionUUID", "ref.ThreadUUID", "ref.UUID"}
	insertParams := harnessTurnInsertParams{
		Ref:                ref,
		ParentTurnUUID:     new("parent-turn"),
		DelegationToolUUID: new("delegate-tool"),
		InputMessage:       `{"text":"test"}`,
		CreatedAt:          time.Time{},
	}
	for _, contract := range []mapperBuilderContract{
		{
			statement: harnessTurnMapperInsertStatement, bound: buildHarnessTurnMapperInsert(dialect, insertParams),
			wantID: "HarnessTurnMapper.Insert", wantKind: yourbatis.StatementInsert,
			wantArgumentNames:          []string{"params.Ref.UUID", "params.Ref.OrganizationUUID", "params.Ref.SessionUUID", "params.Ref.ThreadUUID", "params.ParentTurnUUID", "params.DelegationToolUUID", "params.InputMessage", "params.CreatedAt"},
			wantSensitiveArgumentNames: []string{"params.InputMessage"},
			wantSQLFragments:           []string{"INSERT INTO harness_turns", "turn_uuid, organization_uuid, session_uuid, thread_uuid, parent_turn_uuid, delegation_tool_uuid", "VALUES ($1, $2, $3, $4, $5, $6, $7, $8)"},
		},
		{
			statement: harnessTurnMapperCountQueuedForSessionStatement, bound: buildHarnessTurnMapperCountQueuedForSession(dialect, "session", 64),
			wantID: "HarnessTurnMapper.CountQueuedForSession", wantKind: yourbatis.StatementSelect, wantArgumentNames: []string{"sessionUUID", "limit"},
			wantSQLFragments: []string{"SELECT count(*)", "FROM harness_turns", "session_uuid = $1", "state = 'queued'", "LIMIT $2"},
		},
		{
			statement: harnessTurnMapperFindStatement, bound: buildHarnessTurnMapperFind(dialect, ref),
			wantID: "HarnessTurnMapper.Find", wantKind: yourbatis.StatementSelect, wantArgumentNames: sessionThreadTurn,
			wantSQLFragments: []string{"FROM harness_turns", "session_uuid = $1", "thread_uuid = $2", "turn_uuid = $3", "input_message"},
		},
		{
			statement: harnessTurnMapperFindFirstPendingStatement, bound: buildHarnessTurnMapperFindFirstPending(dialect, ref),
			wantID: "HarnessTurnMapper.FindFirstPending", wantKind: yourbatis.StatementSelect, wantArgumentNames: sessionThread,
			wantSQLFragments: []string{"FROM harness_turns", "session_uuid = $1", "thread_uuid = $2", "state = 'queued'", "ORDER BY id LIMIT 1"},
		},
		{
			statement: harnessTurnMapperFindDispatchableStatement, bound: buildHarnessTurnMapperFindDispatchable(dialect, ref),
			wantID: "HarnessTurnMapper.FindDispatchable", wantKind: yourbatis.StatementSelect, wantArgumentNames: sessionThreadTurn,
			wantSQLFragments: []string{"FROM harness_turns t", "t.thread_uuid = $2", "t.turn_uuid = $3", "t.state = 'queued'", "t.published_at IS NULL", "earlier.id < t.id", "harness_thread_state st", "'waiting_subagent'"},
		},
		{
			statement: harnessTurnMapperListDispatchableStatement, bound: buildHarnessTurnMapperListDispatchable(dialect, 0, nil, nil, nil, 64),
			wantID: "HarnessTurnMapper.ListDispatchable", wantKind: yourbatis.StatementSelect, wantArgumentNames: []string{"through", "after", "limit"},
			wantSQLAbsent:    []string{"t.created_at <="},
			wantSQLFragments: []string{"FROM harness_turns t JOIN sessions s", "t.state = 'queued'", "t.published_at IS NULL", "earlier.id < t.id", "harness_thread_state st", "c.workspace_uuid = s.workspace_uuid", "= 'active'"},
		},
		{
			statement: harnessTurnMapperListDispatchableStatement, bound: buildHarnessTurnMapperListDispatchable(dialect, 64, &through, &time.Time{}, nil, 64),
			wantID: "HarnessTurnMapper.ListDispatchable", wantKind: yourbatis.StatementSelect, wantArgumentNames: []string{"through", "after", "createdBefore", "limit"},
			wantSQLFragments: []string{"FROM harness_turns t JOIN sessions s", "COALESCE($1, (SELECT max(id) FROM harness_turns))", "t.id > $2 AND t.id <= scan.ceiling", "t.created_at <= $3", "ORDER BY t.id LIMIT $4"},
		},
		{
			statement: harnessTurnMapperListDispatchableStatement, bound: buildHarnessTurnMapperListDispatchable(dialect, 0, nil, nil, &ref, 64),
			wantID: "HarnessTurnMapper.ListDispatchable", wantKind: yourbatis.StatementSelect, wantArgumentNames: []string{"through", "after", "scope.SessionUUID", "scope.WorkspaceUUID", "scope.OrganizationUUID", "limit"},
			wantSQLAbsent:    []string{"t.created_at <="},
			wantSQLFragments: []string{"t.session_uuid = $3", "s.workspace_uuid = $4", "s.organization_uuid = $5", "ORDER BY t.id LIMIT $6", "c.workspace_uuid = s.workspace_uuid", "= 'active'"},
		}, {
			statement: harnessTurnMapperListDispatchableForSessionStatement, bound: buildHarnessTurnMapperListDispatchableForSession(dialect, ref),
			wantID: "HarnessTurnMapper.ListDispatchableForSession", wantKind: yourbatis.StatementSelect, wantArgumentNames: sessionOnly,
			wantSQLFragments: []string{"FROM harness_turns t", "t.session_uuid = $1", "t.state = 'queued'", "t.published_at IS NULL", "earlier.id < t.id", "harness_thread_state st", "ORDER BY t.id"},
		},
		{
			statement: harnessTurnMapperListQueuedChildrenStatement, bound: buildHarnessTurnMapperListQueuedChildren(dialect, "session"),
			wantID: "HarnessTurnMapper.ListQueuedChildren", wantKind: yourbatis.StatementSelect, wantArgumentNames: []string{"sessionUUID"},
			wantSQLFragments: []string{"FROM harness_turns", "thread_uuid <> session_uuid", "state = 'queued'", "FOR UPDATE"},
		},
		{
			statement: harnessTurnMapperMarkPublishedStatement, bound: buildHarnessTurnMapperMarkPublished(dialect, ref),
			wantID: "HarnessTurnMapper.MarkPublished", wantKind: yourbatis.StatementUpdate, wantArgumentNames: sessionThreadTurn,
			wantSQLFragments: []string{"UPDATE harness_turns SET published_at = now()", "thread_uuid = $2", "turn_uuid = $3", "published_at IS NULL"},
		},
		{
			statement: harnessTurnMapperUpdateInputMessageStatement, bound: buildHarnessTurnMapperUpdateInputMessage(dialect, ref, `{"text":"updated"}`, harnessTurnClaimed),
			wantID: "HarnessTurnMapper.UpdateInputMessage", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames:          []string{"inputMessage", "ref.SessionUUID", "ref.ThreadUUID", "ref.UUID", "ref.OrganizationUUID", "state"},
			wantSensitiveArgumentNames: []string{"inputMessage"},
			wantSQLFragments:           []string{"UPDATE harness_turns SET input_message = $1", "session_uuid = $2", "thread_uuid = $3", "turn_uuid = $4", "organization_uuid = $5", "state = $6"},
		},
		{
			statement: harnessTurnMapperSetQueuedStateStatement, bound: buildHarnessTurnMapperSetQueuedState(dialect, ref, harnessTurnClaimed),
			wantID: "HarnessTurnMapper.SetQueuedState", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"state", "ref.SessionUUID", "ref.ThreadUUID", "ref.UUID"},
			wantSQLFragments:  []string{"UPDATE harness_turns SET state = $1", "thread_uuid = $3", "turn_uuid = $4", "state = 'queued'"},
		},
		{
			statement: harnessTurnMapperDeleteStatement, bound: buildHarnessTurnMapperDelete(dialect, ref),
			wantID: "HarnessTurnMapper.Delete", wantKind: yourbatis.StatementDelete, wantArgumentNames: sessionThreadTurn,
			wantSQLFragments: []string{"DELETE FROM harness_turns", "session_uuid = $1", "thread_uuid = $2", "turn_uuid = $3"},
		},
		{
			statement: harnessTurnMapperDeleteQueuedStatement, bound: buildHarnessTurnMapperDeleteQueued(dialect, ref),
			wantID: "HarnessTurnMapper.DeleteQueued", wantKind: yourbatis.StatementDelete, wantArgumentNames: sessionThreadTurn,
			wantSQLFragments: []string{"DELETE FROM harness_turns", "thread_uuid = $2", "turn_uuid = $3", "state = 'queued'"},
		},
		{
			statement: harnessTurnMapperDeleteByThreadStatement, bound: buildHarnessTurnMapperDeleteByThread(dialect, "session", "thread"),
			wantID: "HarnessTurnMapper.DeleteByThread", wantKind: yourbatis.StatementDelete, wantArgumentNames: []string{"sessionUUID", "threadUUID"},
			wantSQLFragments: []string{"DELETE FROM harness_turns WHERE session_uuid = $1 AND thread_uuid = $2"},
		},
		{
			statement: harnessTurnMapperDeleteBySessionStatement, bound: buildHarnessTurnMapperDeleteBySession(dialect, ref),
			wantID: "HarnessTurnMapper.DeleteBySession", wantKind: yourbatis.StatementDelete, wantArgumentNames: sessionOnly,
			wantSQLFragments: []string{"DELETE FROM harness_turns WHERE session_uuid = $1"},
		},
	} {
		t.Run(contract.wantID, func(t *testing.T) { assertMapperBuilderContract(t, contract) })
	}
}

func TestHarnessTurnInputPrepared(t *testing.T) {
	blob := "blob"
	for _, m := range []HarnessTurnMessage{{}, {Text: "partial", PayloadBlobUUID: &blob}, {LegacyEvent: []byte("{}")}} {
		if m.prepared() {
			t.Fatal("unresolved turn accepted")
		}
	}
	if !(HarnessTurnMessage{Text: "restored"}).prepared() {
		t.Fatal("restored turn rejected")
	}
}
