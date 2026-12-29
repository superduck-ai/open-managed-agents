package db

import (
	"testing"

	"github.com/superduck-ai/yourbatis"
)

func TestSessionEventMapperQuestionResultContracts(t *testing.T) {
	tests := []struct {
		name     string
		contract mapperBuilderContract
	}{
		{
			name: "find primary event by external id",
			contract: mapperBuilderContract{
				statement:         sessionEventMapperFindPrimaryEventByExternalIDStatement,
				bound:             buildSessionEventMapperFindPrimaryEventByExternalID(yourbatis.DialectPostgres, "ws-uuid", "sess-uuid", "thread-uuid", "sevt_anchor"),
				wantID:            "SessionEventMapper.FindPrimaryEventByExternalID",
				wantKind:          yourbatis.StatementSelect,
				wantArgumentNames: []string{"workspaceUUID", "sessionUUID", "threadUUID", "externalID"},
				wantSQLFragments:  []string{"workspace_uuid = $1", "session_uuid = $2", "thread_uuid = $3", "external_id = $4", "deleted_at IS NULL", "LIMIT 1"},
			},
		},
		{
			name: "find question answer",
			contract: mapperBuilderContract{
				statement:         sessionEventMapperFindQuestionAnswerStatement,
				bound:             buildSessionEventMapperFindQuestionAnswer(yourbatis.DialectPostgres, "ws-uuid", "sess-uuid", "thread-uuid", "sevt_anchor"),
				wantID:            "SessionEventMapper.FindQuestionAnswer",
				wantKind:          yourbatis.StatementSelect,
				wantArgumentNames: []string{"workspaceUUID", "sessionUUID", "threadUUID", "anchorExternalID", "workspaceUUID", "sessionUUID", "threadUUID", "anchorExternalID"},
				wantSQLFragments:  []string{"event_type = 'user.custom_tool_result'", "tool_use_id = $4", "id > (", "ORDER BY id ASC", "LIMIT 1"},
			},
		},
		{
			name: "has question window interrupt",
			contract: mapperBuilderContract{
				statement:         sessionEventMapperHasQuestionWindowInterruptStatement,
				bound:             buildSessionEventMapperHasQuestionWindowInterrupt(yourbatis.DialectPostgres, "ws-uuid", "sess-uuid", "thread-uuid", "sevt_anchor"),
				wantID:            "SessionEventMapper.HasQuestionWindowInterrupt",
				wantKind:          yourbatis.StatementSelect,
				wantArgumentNames: []string{"workspaceUUID", "sessionUUID", "threadUUID", "anchorExternalID", "workspaceUUID", "sessionUUID", "threadUUID", "workspaceUUID", "sessionUUID", "threadUUID"},
				wantSQLFragments:  []string{"WITH anchor AS", "next_message AS", "event_type = 'user.message'", "event_type = 'user.interrupt'", "e.id > anchor.id", "next_message.id IS NULL OR e.id < next_message.id"},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertMapperBuilderContract(t, tc.contract)
		})
	}
}
