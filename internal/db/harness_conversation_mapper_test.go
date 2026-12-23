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

	seqBound := buildHarnessConversationMapperLoadEntriesRange(yourbatis.DialectPostgres, key, &start, &end)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessConversationMapperLoadEntriesRangeStatement, bound: seqBound,
		wantID: "HarnessConversationMapper.LoadEntriesRange", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"key.Scope.SessionUUID", "key.UUID", "afterSeq", "upToSeq"},
		wantSQLFragments:  []string{"SELECT entry_seq, entry_id, entry_kind, turn_uuid, entry_data, created_at", "FROM harness_conversation_history", "thread_uuid = $2", "entry_seq > $3", "entry_seq <= $4", "ORDER BY entry_seq"},
	})
	if want := []any{"session", "thread", &start, &end}; !reflect.DeepEqual(seqBound.Values(), want) {
		t.Fatalf("entry bounds = %#v, want %#v", seqBound.Values(), want)
	}
	seqUnbounded := buildHarnessConversationMapperLoadEntriesRange(yourbatis.DialectPostgres, key, nil, nil)
	if len(seqUnbounded.Values()) != 2 {
		t.Fatalf("unexpected sequenced unbounded argument count: %d", len(seqUnbounded.Values()))
	}

	wmBound := buildHarnessConversationMapperFindWatermark(yourbatis.DialectPostgres, key)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessConversationMapperFindWatermarkStatement, bound: wmBound,
		wantID: "HarnessConversationMapper.FindWatermark", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"key.Scope.SessionUUID", "key.UUID"},
		wantSQLFragments: []string{
			"SELECT h.tail_seq, h.checkpoint_seq, h.compacted_through_seq, h.latest_message_at, NOW() AS server_now",
			"COALESCE(t.token_anchor, CAST('{}' AS jsonb)) AS token_anchor",
			"FROM harness_thread_hierarchy h",
			"LEFT JOIN harness_thread_context t",
			"h.thread_uuid = $2",
		},
	})
}

func TestHarnessConversationAppendBindings(t *testing.T) {
	key := harnessThreadKey{Scope: harnessConversationScope{OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session"}, UUID: "thread"}
	bound := buildHarnessConversationMapperAppendEntries(yourbatis.DialectPostgres, key, nil, []string{"entry1"}, []string{"user/message"}, []string{`{"role":"user"}`}, 2, false)
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessConversationMapperAppendEntriesStatement, bound: bound,
		wantID: "HarnessConversationMapper.AppendEntries", wantKind: yourbatis.StatementInsert,
		wantArgumentNames:          []string{"key.Scope.SessionUUID", "key.UUID", "turnUUID", "baseSeq", "controls", "entryIDs", "kinds", "data", "key.Scope.SessionUUID", "key.UUID"},
		wantSensitiveArgumentNames: []string{"data"},
		wantSQLFragments: []string{
			"INSERT INTO harness_conversation_history",
			"(session_uuid, thread_uuid, turn_uuid, entry_id, entry_kind, entry_data, entry_seq, is_replacement)",
			"$4 + row_number() OVER (ORDER BY incoming.ord)",
			"$5 AND incoming.entry_kind IN", "CAST($8 AS text[])",
			"CAST($6 AS text[])",
			"CAST($7 AS text[])",
			"WHERE NOT EXISTS",
			"prior.session_uuid = $9 AND prior.thread_uuid = $10",
			"prior.entry_id = incoming.entry_id",
		},
	})
}

func TestHarnessConversationThreadBindings(t *testing.T) {
	key := harnessThreadKey{Scope: harnessConversationScope{OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session"}, UUID: "thread"}
	dialect := yourbatis.DialectPostgres
	spawnSeq := int64(3)
	thread := harnessConversationThread{RootThreadUUID: "root", ParentThreadUUID: new("parent"), SpawnEntrySeq: &spawnSeq}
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
			wantArgumentNames: append(slices.Clone(keyArguments), "thread.RootThreadUUID", "thread.ParentThreadUUID", "thread.SpawnEntrySeq", "thread.SpawnToolCallID"),
			wantSQLFragments:  []string{"(session_uuid, thread_uuid, root_thread_uuid, parent_thread_uuid", "spawn_entry_seq, spawn_tool_call_id", "VALUES ($1, $2"},
		},
		{
			statement: harnessConversationMapperLockThreadStatement, bound: buildHarnessConversationMapperLockThread(dialect, key),
			wantID: "HarnessConversationMapper.LockThread", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: keyArguments,
			wantSQLFragments:  []string{"SELECT thread_uuid, root_thread_uuid, parent_thread_uuid, spawn_entry_seq", "thread_uuid = $2 FOR UPDATE"},
		},
	} {
		assertMapperBuilderContract(t, contract)
	}
}

func TestHarnessRecordedMessageBindings(t *testing.T) {
	key := harnessThreadKey{Scope: harnessConversationScope{OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session"}, UUID: "thread"}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessConversationMapperHasVisibleMessageIDStatement,
		bound:     buildHarnessConversationMapperHasVisibleMessageID(yourbatis.DialectPostgres, key, "message"),
		wantID:    "HarnessConversationMapper.HasVisibleMessageID", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"key.Scope.SessionUUID", "key.UUID", "entryID"},
		wantSQLFragments:  []string{"FROM harness_conversation_history h", "h.thread_uuid = $2", "h.entry_id = $3", "h.entry_kind IN ('assistant/message'", "d.entry_kind = 'turn_discarded'"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessConversationMapperFindVisibleMessageByIDStatement,
		bound:     buildHarnessConversationMapperFindVisibleMessageByID(yourbatis.DialectPostgres, key, "message"),
		wantID:    "HarnessConversationMapper.FindVisibleMessageByID", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"key.Scope.SessionUUID", "key.UUID", "entryID"},
		wantSQLFragments:  []string{"FROM harness_conversation_history h", "h.thread_uuid = $2", "h.entry_id = $3", "h.entry_kind IN ('assistant/message'", "d.entry_kind = 'turn_discarded'"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessConversationMapperFindEntryByIDStatement,
		bound:     buildHarnessConversationMapperFindEntryByID(yourbatis.DialectPostgres, key, "entry"),
		wantID:    "HarnessConversationMapper.FindEntryByID", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"key.Scope.SessionUUID", "key.UUID", "entryID"},
		wantSQLFragments:  []string{"FROM harness_conversation_history", "thread_uuid = $2", "entry_id = $3", "LIMIT 1"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessConversationMapperHasEntryIDStatement,
		bound:     buildHarnessConversationMapperHasEntryID(yourbatis.DialectPostgres, key, "entry"),
		wantID:    "HarnessConversationMapper.HasEntryID", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"key.Scope.SessionUUID", "key.UUID", "entryID"},
		wantSQLFragments:  []string{"FROM harness_conversation_history", "thread_uuid = $2", "entry_id = $3"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessConversationMapperHasInvalidMessageIDStatement,
		bound:     buildHarnessConversationMapperHasInvalidMessageID(yourbatis.DialectPostgres, key, []string{"m1", "m2"}),
		wantID:    "HarnessConversationMapper.HasInvalidMessageID", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"entryIDs", "key.Scope.SessionUUID", "key.UUID"},
		wantSQLFragments:  []string{"unnest(CAST($1 AS text[]))", "h.thread_uuid = $3", "NOT (h.entry_kind IN", "d.entry_kind = 'turn_discarded'"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessConversationMapperFindRequestHeaderStatement,
		bound:     buildHarnessConversationMapperFindRequestHeader(yourbatis.DialectPostgres, key),
		wantID:    "HarnessConversationMapper.FindRequestHeader", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"key.Scope.SessionUUID", "key.UUID"},
		wantSQLFragments:  []string{"h.entry_kind = 'request/header'", "turn_discarded", "ORDER BY h.entry_seq DESC LIMIT 1"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessConversationMapperFindLatestCheckpointStatement,
		bound:     buildHarnessConversationMapperFindLatestCheckpoint(yourbatis.DialectPostgres, key),
		wantID:    "HarnessConversationMapper.FindLatestCheckpoint", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"key.Scope.SessionUUID", "key.UUID"},
		wantSQLFragments:  []string{"entry_kind = 'user/message' AND is_replacement", "ORDER BY entry_seq DESC", "LIMIT 1"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessConversationMapperListCheckpointsDescStatement,
		bound:     buildHarnessConversationMapperListCheckpointsDesc(yourbatis.DialectPostgres, key),
		wantID:    "HarnessConversationMapper.ListCheckpointsDesc", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"key.Scope.SessionUUID", "key.UUID"},
		wantSQLFragments:  []string{"entry_kind = 'user/message' AND is_replacement", "ORDER BY entry_seq DESC"},
	})
}

func TestHarnessTransitionBindings(t *testing.T) {
	key := harnessThreadKey{Scope: harnessConversationScope{SessionUUID: "session"}, UUID: "thread"}
	state := harnessStateRow{Version: 2}
	contextArgs := []string{"key.Scope.SessionUUID", "key.UUID", "state.Version", "state.Metadata", "state.PendingUserChoices", "state.TokenAnchor"}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessConversationMapperSaveTransitionStatement, bound: buildHarnessConversationMapperSaveTransition(yourbatis.DialectPostgres, key, harnessWatermarkUpdateParams{}, state),
		wantID: "HarnessConversationMapper.SaveTransition", wantKind: yourbatis.StatementInsert,
		wantArgumentNames:          slices.Concat([]string{"watermark.TailSeq", "watermark.CheckpointSeq", "watermark.CompactedThroughSeq", "watermark.SetLatestMessageNow", "watermark.LatestMessageAt", "key.Scope.SessionUUID", "key.UUID"}, contextArgs),
		wantSensitiveArgumentNames: []string{"state.Metadata", "state.PendingUserChoices"},
		wantSQLFragments:           []string{"UPDATE harness_thread_hierarchy", "INSERT INTO harness_thread_context", "ON CONFLICT (session_uuid, thread_uuid)"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: harnessConversationMapperAppendInterruptedTransitionStatement, bound: buildHarnessConversationMapperAppendInterruptedTransition(yourbatis.DialectPostgres, key, new("turn"), []string{"id"}, []string{"user/message"}, []string{"payload"}, 1, false, nil, state),
		wantID: "HarnessConversationMapper.AppendInterruptedTransition", wantKind: yourbatis.StatementSelect,
		wantArgumentNames:          slices.Concat([]string{"key.Scope.SessionUUID", "key.UUID", "turnUUID", "baseSeq", "controls", "entryIDs", "kinds", "data", "key.Scope.SessionUUID", "key.UUID", "baseSeq", "latestMessageAt", "key.Scope.SessionUUID", "key.UUID"}, contextArgs),
		wantSensitiveArgumentNames: []string{"data", "state.Metadata", "state.PendingUserChoices"},
		wantSQLFragments:           []string{"INSERT INTO harness_conversation_history", "WHERE NOT EXISTS", "UPDATE harness_thread_hierarchy", "tail_seq = $11 + (SELECT COUNT(*) FROM appended)", "INSERT INTO harness_thread_context", "SELECT COUNT(*) AS written FROM appended"},
	})
}
