package db

import (
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestEventPayloadBlobMapperBindings(t *testing.T) {
	blob := EventPayloadBlob{UUID: "blob", WorkspaceUUID: "workspace", SHA256: "hash"}
	afterUpdatedAt := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	afterUUID := "52000000-0000-0000-0000-000000000001"
	for _, contract := range []mapperBuilderContract{
		{statement: eventPayloadBlobMapperInsertStatement, bound: buildEventPayloadBlobMapperInsert(yourbatis.DialectPostgres, blob), wantID: "EventPayloadBlobMapper.Insert", wantKind: yourbatis.StatementInsert, wantArgumentNames: []string{"blob.UUID", "blob.ExternalID", "blob.OrganizationUUID", "blob.WorkspaceUUID", "blob.Bucket", "blob.Key", "blob.Size", "blob.SHA256"}, wantSensitiveArgumentNames: []string{"blob.SHA256"}, wantSQLFragments: []string{"INSERT INTO event_payload_blobs"}},
		{statement: eventPayloadBlobMapperAttachStatement, bound: buildEventPayloadBlobMapperAttach(yourbatis.DialectPostgres, "workspace", "blob"), wantID: "EventPayloadBlobMapper.Attach", wantKind: yourbatis.StatementUpdate, wantArgumentNames: []string{"workspaceUUID", "blobUUID"}, wantSQLFragments: []string{"state = 'pending'", "workspace_uuid = $1", "uuid = $2"}},
		{statement: eventPayloadBlobMapperTryLockCleanupStatement, bound: buildEventPayloadBlobMapperTryLockCleanup(yourbatis.DialectPostgres), wantID: "EventPayloadBlobMapper.TryLockCleanup", wantKind: yourbatis.StatementSelect, wantArgumentNames: []string{}, wantSQLFragments: []string{"pg_try_advisory_xact_lock", "event_payload_blobs_cleanup"}},
		{statement: eventPayloadBlobMapperListCleanupWindowStatement, bound: buildEventPayloadBlobMapperListCleanupWindow(yourbatis.DialectPostgres, nil, nil, 256), wantID: "EventPayloadBlobMapper.ListCleanupWindow", wantKind: yourbatis.StatementSelect, wantArgumentNames: []string{"limit"}, wantSQLFragments: []string{"state IN ('pending', 'attached')", "ORDER BY updated_at, uuid", "LIMIT $1"}},
		{statement: eventPayloadBlobMapperListCleanupWindowStatement, bound: buildEventPayloadBlobMapperListCleanupWindow(yourbatis.DialectPostgres, &afterUpdatedAt, &afterUUID, 256), wantID: "EventPayloadBlobMapper.ListCleanupWindow", wantKind: yourbatis.StatementSelect, wantArgumentNames: []string{"afterUpdatedAt", "afterUUID", "limit"}, wantSQLFragments: []string{"(updated_at, uuid) > ($1, $2)", "ORDER BY updated_at, uuid", "LIMIT $3"}},
		{statement: eventPayloadBlobMapperClaimCleanupStatement, bound: buildEventPayloadBlobMapperClaimCleanup(yourbatis.DialectPostgres, []string{"blob-1", "blob-2"}, 10), wantID: "EventPayloadBlobMapper.ClaimCleanup", wantKind: yourbatis.StatementUpdate, wantArgumentNames: []string{"candidateUUID", "candidateUUID", "limit"}, wantSQLFragments: []string{"b.uuid IN", "$1", "$2", "FOR UPDATE OF b SKIP LOCKED", "b.state IN ('pending', 'attached')", "code_session_internal_events", "session_events", "tc.result_object_key=b.object_key", "tc.late_result->>'object_key'=b.object_key", "state = 'deleting'"}},
	} {
		t.Run(contract.wantID, func(t *testing.T) { assertMapperBuilderContract(t, contract) })
	}
}
