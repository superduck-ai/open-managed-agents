package db

import (
	"slices"
	"testing"

	"github.com/superduck-ai/yourbatis"
)

func TestHarnessStateMapperBindings(t *testing.T) {
	dialect := yourbatis.DialectPostgres
	key := harnessThreadKey{Scope: harnessConversationScope{OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session"}, UUID: "thread"}
	keyNames := []string{"key.Scope.SessionUUID", "key.UUID"}
	stateNames := []string{"state.Metadata", "state.PendingUserChoices"}
	state := harnessStateRow{Version: 4}
	for _, contract := range []mapperBuilderContract{
		{
			statement: harnessStateMapperFindStateStatement, bound: buildHarnessStateMapperFindState(dialect, key),
			wantID: "HarnessStateMapper.FindState", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: keyNames,
			wantSQLFragments:  []string{"SELECT h.tail_seq", "LEFT JOIN harness_thread_context t", "t.session_uuid = h.session_uuid", "t.thread_uuid = h.thread_uuid", "h.thread_uuid = $2"},
		},
		{
			statement: harnessStateMapperSaveStateStatement, bound: buildHarnessStateMapperSaveState(dialect, key, state),
			wantID: "HarnessStateMapper.SaveState", wantKind: yourbatis.StatementInsert,
			wantArgumentNames:          slices.Concat(keyNames, []string{"state.Version"}, stateNames, []string{"state.TokenAnchor"}),
			wantSensitiveArgumentNames: stateNames,
			wantSQLFragments:           []string{"INSERT INTO harness_thread_context", "VALUES ($1, $2, $3, CAST($4 AS jsonb), $5, $6)", "metadata, pending_user_choices, token_anchor", "ON CONFLICT (session_uuid, thread_uuid)"},
		},
		{
			statement: harnessStateMapperDeleteStatesStatement, bound: buildHarnessStateMapperDeleteStates(dialect, key.Scope),
			wantID: "HarnessStateMapper.DeleteStates", wantKind: yourbatis.StatementDelete,
			wantArgumentNames: []string{"scope.SessionUUID", "scope.SessionUUID", "scope.SessionUUID", "scope.SessionUUID"},
			wantSQLFragments:  []string{"DELETE FROM harness_thread_wakes WHERE session_uuid = $1", "DELETE FROM harness_thread_leases WHERE session_uuid = $2", "DELETE FROM harness_thread_context WHERE session_uuid = $3", "DELETE FROM harness_thread_state WHERE session_uuid = $4"},
		},
		{
			statement: harnessConversationMapperUpdateWatermarksStatement,
			bound: buildHarnessConversationMapperUpdateWatermarks(dialect, key, harnessWatermarkUpdateParams{
				TailSeq: 7, CheckpointSeq: 5, CompactedThroughSeq: 4, SetLatestMessageNow: true,
			}),
			wantID:            "HarnessConversationMapper.UpdateWatermarks",
			wantKind:          yourbatis.StatementUpdate,
			wantArgumentNames: slices.Concat([]string{"params.TailSeq", "params.CheckpointSeq", "params.CompactedThroughSeq", "params.SetLatestMessageNow", "params.LatestMessageAt"}, keyNames),
			wantSQLFragments:  []string{"UPDATE harness_thread_hierarchy", "SET tail_seq = $1", "checkpoint_seq = $2", "compacted_through_seq = $3", "WHEN $4 THEN NOW()", "ELSE $5"},
		},
	} {
		assertMapperBuilderContract(t, contract)
	}
}
