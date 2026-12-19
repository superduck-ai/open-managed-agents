package db

import (
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestHarnessTranscriptSegmentMapperBindings(t *testing.T) {
	dialect := yourbatis.DialectPostgres
	now := time.Now().UTC()
	seg := HarnessTranscriptSegment{
		UUID: "seg", OrganizationUUID: "org", WorkspaceUUID: "ws", SessionUUID: "sess", ThreadUUID: "thread",
		FromSeq: 1, ToSeq: 10, EntryCount: 10, Codec: "jsonl+zstd.v1", Bucket: "b", ObjectKey: "k",
		SizeBytes: 100, RawBytes: 200, SHA256: "digest",
	}
	afterUUID := "00000000-0000-0000-0000-000000000001"
	throughUUID := "00000000-0000-0000-0000-000000000009"
	for _, contract := range []mapperBuilderContract{
		{
			statement: harnessTranscriptSegmentMapperBeginRepeatableReadOnlyStatement,
			bound:     buildHarnessTranscriptSegmentMapperBeginRepeatableReadOnly(dialect),
			wantID:    "HarnessTranscriptSegmentMapper.BeginRepeatableReadOnly", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{},
			wantSQLFragments:  []string{"SET TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY"},
		},
		{
			statement: harnessTranscriptSegmentMapperListSealCandidatesStatement,
			bound:     buildHarnessTranscriptSegmentMapperListSealCandidates(dialect, &afterUUID, &throughUUID, 1000, now, 100),
			wantID:    "HarnessTranscriptSegmentMapper.ListSealCandidates", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"minEntries", "idleBefore", "afterThreadUUID", "throughThreadUUID", "limit"},
			wantSQLFragments:  []string{"JOIN sessions s ON s.uuid = h.session_uuid", "h.tail_seq > h.sealed_through_seq", "s.deleted_at IS NULL", "COALESCE(h.latest_message_at", "last_entry.entry_seq = h.tail_seq", "h.thread_uuid >", "h.thread_uuid <=", "ORDER BY h.thread_uuid"},
		},
		{
			statement: harnessTranscriptSegmentMapperListEntrySizesStatement,
			bound:     buildHarnessTranscriptSegmentMapperListEntrySizes(dialect, "sess", "thread", 0, 100, 1000),
			wantID:    "HarnessTranscriptSegmentMapper.ListEntrySizes", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"sessionUUID", "threadUUID", "afterSeq", "upToSeq", "limit"},
			wantSQLFragments:  []string{"octet_length(entry_data) AS data_bytes", "ORDER BY entry_seq"},
		},
		{
			statement: harnessTranscriptSegmentMapperListExpiredPendingSegmentsStatement,
			bound:     buildHarnessTranscriptSegmentMapperListExpiredPendingSegments(dialect, 500),
			wantID:    "HarnessTranscriptSegmentMapper.ListExpiredPendingSegments", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"limit"},
			wantSQLFragments:  []string{"state = 'pending'", "owner_expires_at <= now()", "ORDER BY owner_expires_at, uuid"},
		},
		{
			statement: harnessTranscriptSegmentMapperLockThreadWatermarksStatement,
			bound:     buildHarnessTranscriptSegmentMapperLockThreadWatermarks(dialect, "sess", "thread"),
			wantID:    "HarnessTranscriptSegmentMapper.LockThreadWatermarks", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"sessionUUID", "threadUUID"},
			wantSQLFragments:  []string{"SELECT tail_seq, sealed_through_seq", "FOR UPDATE"},
		},
		{
			statement: harnessTranscriptSegmentMapperInsertPendingSegmentStatement,
			bound:     buildHarnessTranscriptSegmentMapperInsertPendingSegment(dialect, seg, "tok", 600),
			wantID:    "HarnessTranscriptSegmentMapper.InsertPendingSegment", wantKind: yourbatis.StatementInsert,
			wantArgumentNames: []string{
				"seg.UUID", "seg.OrganizationUUID", "seg.WorkspaceUUID", "seg.SessionUUID", "seg.ThreadUUID",
				"seg.FromSeq", "seg.ToSeq", "seg.EntryCount", "seg.Codec", "seg.Bucket", "seg.ObjectKey",
				"seg.SizeBytes", "seg.RawBytes", "seg.SHA256", "ownerToken", "ttlSeconds",
			},
			wantSensitiveArgumentNames: []string{"seg.SHA256", "ownerToken"},
			wantSQLFragments:           []string{"INSERT INTO harness_transcript_segments", "make_interval(secs =>"},
		},
		{
			statement: harnessTranscriptSegmentMapperAttachPendingSegmentStatement,
			bound:     buildHarnessTranscriptSegmentMapperAttachPendingSegment(dialect, "sess", "thread", "seg", "tok", 1),
			wantID:    "HarnessTranscriptSegmentMapper.AttachPendingSegment", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames:          []string{"sessionUUID", "threadUUID", "segmentUUID", "ownerToken", "expectedFromSeq"},
			wantSensitiveArgumentNames: []string{"ownerToken"},
			wantSQLFragments:           []string{"state = 'attached'", "state = 'pending'", "RETURNING from_seq, to_seq"},
		},
		{
			statement: harnessTranscriptSegmentMapperAdvanceSealedThroughSeqStatement,
			bound:     buildHarnessTranscriptSegmentMapperAdvanceSealedThroughSeq(dialect, "sess", "thread", 1, 10),
			wantID:    "HarnessTranscriptSegmentMapper.AdvanceSealedThroughSeq", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"toSeq", "sessionUUID", "threadUUID", "fromSeq"},
			wantSQLFragments:  []string{"SET sealed_through_seq = $1", "sealed_through_seq = $4 - 1"},
		},
		{
			statement: harnessTranscriptSegmentMapperTakeOverPendingSegmentStatement,
			bound:     buildHarnessTranscriptSegmentMapperTakeOverPendingSegment(dialect, "seg", "tok2", 600),
			wantID:    "HarnessTranscriptSegmentMapper.TakeOverPendingSegment", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames:          []string{"newToken", "ownerTTLSeconds", "segmentUUID"},
			wantSensitiveArgumentNames: []string{"newToken"},
			wantSQLFragments:           []string{"owner_expires_at <= now()", "RETURNING"},
		},
		{
			statement: harnessTranscriptSegmentMapperAbandonPendingSegmentStatement,
			bound:     buildHarnessTranscriptSegmentMapperAbandonPendingSegment(dialect, "seg", "tok", 3600),
			wantID:    "HarnessTranscriptSegmentMapper.AbandonPendingSegment", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames:          []string{"graceSeconds", "segmentUUID", "ownerToken"},
			wantSensitiveArgumentNames: []string{"ownerToken"},
			wantSQLFragments:           []string{"state = 'deleting'", "delete_after = now() + make_interval"},
		},
		{
			statement: harnessTranscriptSegmentMapperMarkSessionSegmentsDeletingStatement,
			bound:     buildHarnessTranscriptSegmentMapperMarkSessionSegmentsDeleting(dialect, "sess", 3600),
			wantID:    "HarnessTranscriptSegmentMapper.MarkSessionSegmentsDeleting", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"graceSeconds", "sessionUUID"},
			wantSQLFragments:  []string{"state IN ('pending', 'attached')"},
		},
		{
			statement: harnessTranscriptSegmentMapperClaimCleanupSegmentsStatement,
			bound:     buildHarnessTranscriptSegmentMapperClaimCleanupSegments(dialect, 10),
			wantID:    "HarnessTranscriptSegmentMapper.ClaimCleanupSegments", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"limit"},
			wantSQLFragments:  []string{"interval '24 hours'", "ORDER BY delete_after, uuid", "FOR UPDATE SKIP LOCKED", "WHERE seg.uuid = candidates.uuid", "AS requeued"},
		},
		{
			statement: harnessTranscriptSegmentMapperDeleteCompletedSegmentStatement,
			bound:     buildHarnessTranscriptSegmentMapperDeleteCompletedSegment(dialect, "job"),
			wantID:    "HarnessTranscriptSegmentMapper.DeleteCompletedSegment", wantKind: yourbatis.StatementDelete,
			wantArgumentNames: []string{"jobUUID"},
			wantSQLFragments: []string{
				"DELETE FROM harness_transcript_segments", "job.payload->>'resource_type' = 'harness_transcript_segment'",
				"seg.uuid = CAST(job.payload->>'resource_id' AS uuid)", "seg.state = 'deleting'",
			},
		},
	} {
		t.Run(contract.wantID, func(t *testing.T) { assertMapperBuilderContract(t, contract) })
	}
}
