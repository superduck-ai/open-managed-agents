package db

import (
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestHarnessInputMapperBindings(t *testing.T) {
	ref := HarnessTurnRef{UUID: "input", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session"}
	dialect := yourbatis.DialectPostgres
	sessionOnly := []string{"ref.SessionUUID"}
	sessionInput := []string{"ref.SessionUUID", "ref.UUID"}
	for _, contract := range []mapperBuilderContract{
		{
			statement: harnessInputMapperInsertStatement, bound: buildHarnessInputMapperInsert(dialect, ref, `{"text":"test"}`, time.Time{}),
			wantID: "HarnessInputMapper.Insert", wantKind: yourbatis.StatementInsert,
			wantArgumentNames:          []string{"ref.UUID", "ref.SessionUUID", "inputMessage", "createdAt"},
			wantSensitiveArgumentNames: []string{"inputMessage"},
			wantSQLFragments:           []string{"INSERT INTO harness_inputs", "VALUES ($1, $2, $3, $4)"},
		},
		{
			statement: harnessInputMapperFindStatement, bound: buildHarnessInputMapperFind(dialect, ref),
			wantID: "HarnessInputMapper.Find", wantKind: yourbatis.StatementSelect, wantArgumentNames: sessionInput,
			wantSQLFragments: []string{"FROM harness_inputs", "session_uuid = $1", "input_uuid = $2", "input_message"},
		},
		{
			statement: harnessInputMapperFindFirstPendingInputStatement, bound: buildHarnessInputMapperFindFirstPendingInput(dialect, ref),
			wantID: "HarnessInputMapper.FindFirstPendingInput", wantKind: yourbatis.StatementSelect, wantArgumentNames: sessionOnly,
			wantSQLFragments: []string{"state = 'queued'", "ORDER BY id LIMIT 1"},
		},
		{
			statement: harnessInputMapperListUnpublishedStatement, bound: buildHarnessInputMapperListUnpublished(dialect, 64),
			wantID: "HarnessInputMapper.ListUnpublished", wantKind: yourbatis.StatementSelect, wantArgumentNames: []string{"limit"},
			wantSQLFragments: []string{"i.state = 'queued'", "i.published_at IS NULL", "c.workspace_uuid = s.workspace_uuid", "= 'active'"},
		},
		{
			statement: harnessInputMapperListUnpublishedForSessionStatement, bound: buildHarnessInputMapperListUnpublishedForSession(dialect, ref),
			wantID: "HarnessInputMapper.ListUnpublishedForSession", wantKind: yourbatis.StatementSelect, wantArgumentNames: sessionOnly,
			wantSQLFragments: []string{"state = 'queued'", "published_at IS NULL", "ORDER BY id"},
		},
		{
			statement: harnessInputMapperMarkPublishedStatement, bound: buildHarnessInputMapperMarkPublished(dialect, ref),
			wantID: "HarnessInputMapper.MarkPublished", wantKind: yourbatis.StatementUpdate, wantArgumentNames: sessionInput,
			wantSQLFragments: []string{"SET published_at = now()", "published_at IS NULL"},
		},
		{
			statement: harnessInputMapperSetQueuedStateStatement, bound: buildHarnessInputMapperSetQueuedState(dialect, ref, harnessInputClaimed),
			wantID: "HarnessInputMapper.SetQueuedState", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"state", "ref.SessionUUID", "ref.UUID"},
			wantSQLFragments:  []string{"SET state = $1", "state = 'queued'"},
		},
		{
			statement: harnessInputMapperDeleteBySessionStatement, bound: buildHarnessInputMapperDeleteBySession(dialect, ref),
			wantID: "HarnessInputMapper.DeleteBySession", wantKind: yourbatis.StatementDelete, wantArgumentNames: sessionOnly,
			wantSQLFragments: []string{"DELETE FROM harness_inputs WHERE session_uuid = $1"},
		},
	} {
		t.Run(contract.wantID, func(t *testing.T) { assertMapperBuilderContract(t, contract) })
	}
}
