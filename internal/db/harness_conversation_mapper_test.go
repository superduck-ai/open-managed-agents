package db

import (
	"reflect"
	"slices"
	"testing"

	"github.com/superduck-ai/yourbatis"
)

func TestHarnessConversationHistoryBindings(t *testing.T) {
	key := harnessThreadKey{Scope: harnessConversationScope{OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session"}, UUID: "thread"}
	start, end := int64(2), int64(5)
	bound := buildHarnessConversationMapperLoadMessages(yourbatis.DialectPostgres, key, &start, &end)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessConversationMapperLoadMessagesStatement, bound: bound,
		wantID: "HarnessConversationMapper.LoadMessages", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"key.Scope.SessionUUID", "key.UUID", "startFrom", "upTo"},
		wantSQLFragments:  []string{"SELECT message_data FROM harness_conversation_history", "thread_uuid = $2", "message_seq > $3", "message_seq <= $4", "ORDER BY message_seq"},
	})
	if want := []any{"session", "thread", &start, &end}; !reflect.DeepEqual(bound.Values(), want) {
		t.Fatalf("message bounds = %#v, want %#v", bound.Values(), want)
	}
	unbounded := buildHarnessConversationMapperLoadMessages(yourbatis.DialectPostgres, key, nil, nil)
	if len(unbounded.Values()) != 2 {
		t.Fatalf("unexpected unbounded argument count: %d", len(unbounded.Values()))
	}

	seqBound := buildHarnessConversationMapperLoadSequencedMessages(yourbatis.DialectPostgres, key, &start, &end)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessConversationMapperLoadSequencedMessagesStatement, bound: seqBound,
		wantID: "HarnessConversationMapper.LoadSequencedMessages", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"key.Scope.SessionUUID", "key.UUID", "startFrom", "upTo"},
		wantSQLFragments:  []string{"SELECT message_seq, message_id, message_data, created_at FROM harness_conversation_history", "thread_uuid = $2", "message_seq > $3", "message_seq <= $4", "ORDER BY message_seq"},
	})
	seqUnbounded := buildHarnessConversationMapperLoadSequencedMessages(yourbatis.DialectPostgres, key, nil, nil)
	if len(seqUnbounded.Values()) != 2 {
		t.Fatalf("unexpected sequenced unbounded argument count: %d", len(seqUnbounded.Values()))
	}

	wmBound := buildHarnessConversationMapperFindWatermark(yourbatis.DialectPostgres, key)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessConversationMapperFindWatermarkStatement, bound: wmBound,
		wantID: "HarnessConversationMapper.FindWatermark", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"key.Scope.SessionUUID", "key.UUID"},
		wantSQLFragments:  []string{"SELECT h.message_count, h.history_epoch", "COALESCE(t.version, 0) AS state_version", "latest_summary_digest", "m.created_at AS latest_message_at", "NOW() AS server_now", "FROM harness_compaction_summaries s", "FROM harness_conversation_history m", "FROM harness_thread_hierarchy h"},
	})
}

func TestHarnessConversationAppendBindings(t *testing.T) {
	key := harnessThreadKey{Scope: harnessConversationScope{OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session"}, UUID: "thread"}
	bound := buildHarnessConversationMapperAppendMessages(yourbatis.DialectPostgres, key, nil, []string{"message"}, []string{`{"kind":"user","text":"example"}`}, 2)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessConversationMapperAppendMessagesStatement, bound: bound,
		wantID: "HarnessConversationMapper.AppendMessages", wantKind: yourbatis.StatementInsert,
		wantArgumentNames:          []string{"key.Scope.SessionUUID", "key.UUID", "turnUUID", "baseSeq", "messageIDs", "data", "key.Scope.SessionUUID", "key.UUID"},
		wantSensitiveArgumentNames: []string{"data"},
		wantSQLFragments: []string{
			"INSERT INTO harness_conversation_history",
			"(session_uuid, thread_uuid, turn_uuid, message_id, message_data, message_seq)",
			"$4 + row_number() OVER (ORDER BY incoming.ord)",
			"unnest(CAST($5 AS text[]), CAST($6 AS text[]))",
			"WHERE NOT EXISTS", "prior.session_uuid = $7 AND prior.thread_uuid = $8", "prior.message_id = incoming.message_id",
		},
	})
}

func TestHarnessConversationThreadAndSummaryBindings(t *testing.T) {
	key := harnessThreadKey{Scope: harnessConversationScope{OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session"}, UUID: "thread"}
	dialect := yourbatis.DialectPostgres
	spawnSeq := int64(3)
	thread := harnessConversationThread{RootThreadUUID: "root", ParentThreadUUID: new("parent"), SpawnMessageSeq: &spawnSeq}
	keyArguments := []string{"key.Scope.SessionUUID", "key.UUID"}
	for _, contract := range []mapperBuilderContract{
		{
			statement: harnessConversationMapperEnsureRootStatement, bound: buildHarnessConversationMapperEnsureRoot(dialect, key),
			wantID: "HarnessConversationMapper.EnsureRoot", wantKind: yourbatis.StatementInsert,
			wantArgumentNames: append(slices.Clone(keyArguments), "key.UUID"),
			wantSQLFragments:  []string{"(session_uuid, thread_uuid, root_thread_uuid)", "VALUES ($1, $2, $3)", "ON CONFLICT (thread_uuid) DO NOTHING"},
		},
		{
			statement: harnessConversationMapperInsertThreadStatement, bound: buildHarnessConversationMapperInsertThread(dialect, key, thread),
			wantID: "HarnessConversationMapper.InsertThread", wantKind: yourbatis.StatementInsert,
			wantArgumentNames: append(slices.Clone(keyArguments), "thread.RootThreadUUID", "thread.ParentThreadUUID", "thread.SpawnMessageSeq", "thread.SpawnToolCallID"),
			wantSQLFragments:  []string{"(session_uuid, thread_uuid, root_thread_uuid, parent_thread_uuid", "spawn_message_seq, spawn_tool_call_id", "VALUES ($1, $2"},
		},
		{
			statement: harnessConversationMapperLockThreadStatement, bound: buildHarnessConversationMapperLockThread(dialect, key),
			wantID: "HarnessConversationMapper.LockThread", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: keyArguments,
			wantSQLFragments:  []string{"SELECT thread_uuid, root_thread_uuid, parent_thread_uuid, spawn_message_seq", "thread_uuid = $2 FOR UPDATE"},
		},
		{
			statement: harnessConversationMapperSaveSummaryStatement, bound: buildHarnessConversationMapperSaveSummary(dialect, key, "summary", 3),
			wantID: "HarnessConversationMapper.SaveSummary", wantKind: yourbatis.StatementInsert,
			wantArgumentNames:          append(slices.Clone(keyArguments), "upToSeq", "summary"),
			wantSensitiveArgumentNames: []string{"summary"},
			wantSQLFragments:           []string{"(session_uuid, thread_uuid, up_to_seq, summary)", "VALUES ($1, $2, $3, $4)", "ON CONFLICT (session_uuid, thread_uuid, up_to_seq)"},
		},
		{
			statement: harnessConversationMapperFindSummaryStatement, bound: buildHarnessConversationMapperFindSummary(dialect, key, &spawnSeq),
			wantID: "HarnessConversationMapper.FindSummary", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: append(slices.Clone(keyArguments), "upToSeq"),
			wantSQLFragments:  []string{"SELECT summary, up_to_seq FROM harness_compaction_summaries", "thread_uuid = $2", "up_to_seq <= $3", "ORDER BY up_to_seq DESC LIMIT 1"},
		},
		{
			statement: harnessConversationMapperFindSummaryStatement, bound: buildHarnessConversationMapperFindSummary(dialect, key, nil),
			wantID: "HarnessConversationMapper.FindSummary", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: keyArguments,
			wantSQLFragments:  []string{"thread_uuid = $2 ORDER BY up_to_seq DESC LIMIT 1"},
		},
	} {
		assertMapperBuilderContract(t, contract)
	}
}

func TestHarnessRecordedMessageBindings(t *testing.T) {
	key := harnessThreadKey{Scope: harnessConversationScope{OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session"}, UUID: "thread"}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessConversationMapperHasMessageIDStatement,
		bound:     buildHarnessConversationMapperHasMessageID(yourbatis.DialectPostgres, key, "message"),
		wantID:    "HarnessConversationMapper.HasMessageID", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"key.Scope.SessionUUID", "key.UUID", "messageID"},
		wantSQLFragments:  []string{"FROM harness_conversation_history", "thread_uuid = $2", "message_id = $3"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessConversationMapperFindMessageByIDStatement,
		bound:     buildHarnessConversationMapperFindMessageByID(yourbatis.DialectPostgres, key, "message"),
		wantID:    "HarnessConversationMapper.FindMessageByID", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"key.Scope.SessionUUID", "key.UUID", "messageID"},
		wantSQLFragments:  []string{"SELECT message_data FROM harness_conversation_history", "thread_uuid = $2", "message_id = $3"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessConversationMapperListTurnMessagesStatement,
		bound:     buildHarnessConversationMapperListTurnMessages(yourbatis.DialectPostgres, key, "turn"),
		wantID:    "HarnessConversationMapper.ListTurnMessages", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"key.Scope.SessionUUID", "key.UUID", "turnUUID"},
		wantSQLFragments:  []string{"SELECT message_data FROM harness_conversation_history", "thread_uuid = $2", "turn_uuid = $3", "ORDER BY message_seq"},
	})
}
