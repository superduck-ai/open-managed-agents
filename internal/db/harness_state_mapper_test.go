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
			wantSQLFragments:  []string{"LEFT JOIN harness_thread_state t", "t.session_uuid = h.session_uuid", "t.thread_uuid = h.thread_uuid", "h.thread_uuid = $2"},
		},
		{
			statement: harnessStateMapperSaveStateStatement, bound: buildHarnessStateMapperSaveState(dialect, key, state),
			wantID: "HarnessStateMapper.SaveState", wantKind: yourbatis.StatementInsert,
			wantArgumentNames:          slices.Concat(keyNames, []string{"state.Version"}, stateNames, []string{"state.ImageOffloads", "state.ToolPrunes", "state.TokenAnchor"}),
			wantSensitiveArgumentNames: stateNames,
			wantSQLFragments:           []string{"INSERT INTO harness_thread_state", "VALUES ($1, $2, $3, $4, $5, $6, $7, $8)", "metadata, pending_user_choices, image_offloads, tool_prunes, token_anchor", "ON CONFLICT (session_uuid, thread_uuid)"},
		},
		{
			statement: harnessStateMapperDeleteStatesStatement, bound: buildHarnessStateMapperDeleteStates(dialect, key.Scope),
			wantID: "HarnessStateMapper.DeleteStates", wantKind: yourbatis.StatementDelete,
			wantArgumentNames: []string{"scope.SessionUUID"},
			wantSQLFragments:  []string{"DELETE FROM harness_thread_state WHERE session_uuid = $1"},
		},
		{
			statement: harnessConversationMapperUpdateMessageCountStatement, bound: buildHarnessConversationMapperUpdateMessageCount(dialect, key, 7),
			wantID: "HarnessConversationMapper.UpdateMessageCount", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: slices.Concat([]string{"messageCount"}, keyNames),
			wantSQLFragments:  []string{"UPDATE harness_thread_hierarchy SET message_count = $1", "thread_uuid = $3"},
		},
	} {
		assertMapperBuilderContract(t, contract)
	}
}
