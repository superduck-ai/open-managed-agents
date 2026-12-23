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
			wantSQLFragments:  []string{"SELECT h.session_uuid, h.thread_uuid", "JOIN sessions s ON s.uuid = h.session_uuid", "(h.tail_seq > h.sealed_through_seq) IS TRUE", "s.deleted_at IS NULL", "COALESCE(h.latest_message_at", "last_entry.entry_seq = h.tail_seq", "h.thread_uuid >", "h.thread_uuid <=", "ORDER BY h.thread_uuid"},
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
		{
			statement: harnessTranscriptSegmentMapperListAttachedSegmentsOverlappingStatement,
			bound:     buildHarnessTranscriptSegmentMapperListAttachedSegmentsOverlapping(dialect, "sess", "thread", 1, 10),
			wantID:    "HarnessTranscriptSegmentMapper.ListAttachedSegmentsOverlapping", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"sessionUUID", "threadUUID", "toSeq", "fromSeq"},
			wantSQLFragments:  []string{"state = 'attached'", "from_seq <= $3", "to_seq >= $4", "ORDER BY from_seq"},
		},
		{
			statement: harnessTranscriptSegmentMapperListPruneCandidatesStatement,
			bound:     buildHarnessTranscriptSegmentMapperListPruneCandidates(dialect, nil, nil, now, 100),
			wantID:    "HarnessTranscriptSegmentMapper.ListPruneCandidates", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"olderBefore", "limit"},
			wantSQLFragments:  []string{"(h.pruned_through_seq < LEAST(h.sealed_through_seq, h.compacted_through_seq)) IS TRUE", "IN ('completed', 'failed', 'interrupted')", "e.entry_seq = h.pruned_through_seq + 1", "e.created_at <", "ORDER BY h.thread_uuid"},
		},
		{
			statement: harnessTranscriptSegmentMapperFindPruneStateStatement,
			bound:     buildHarnessTranscriptSegmentMapperFindPruneState(dialect, "sess", "thread"),
			wantID:    "HarnessTranscriptSegmentMapper.FindPruneState", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"sessionUUID", "threadUUID"},
			wantSQLFragments:  []string{"pruned_through_seq, h.sealed_through_seq, h.compacted_through_seq, h.tail_seq", "AS idle", "IN ('completed', 'failed', 'interrupted')"},
		},
		{
			statement: harnessTranscriptSegmentMapperListEntryTimesStatement,
			bound:     buildHarnessTranscriptSegmentMapperListEntryTimes(dialect, "sess", "thread", 0, 10, 100),
			wantID:    "HarnessTranscriptSegmentMapper.ListEntryTimes", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"sessionUUID", "threadUUID", "afterSeq", "upToSeq", "limit"},
			wantSQLFragments:  []string{"SELECT entry_seq, created_at", "ORDER BY entry_seq"},
		},
		{
			statement: harnessTranscriptSegmentMapperBeginPruneStatement,
			bound:     buildHarnessTranscriptSegmentMapperBeginPrune(dialect),
			wantID:    "HarnessTranscriptSegmentMapper.BeginPrune", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{},
			wantSQLFragments:  []string{"SET LOCAL lock_timeout = '200ms'"},
		},
		{
			statement: harnessTranscriptSegmentMapperAllowHistoryPruneStatement,
			bound:     buildHarnessTranscriptSegmentMapperAllowHistoryPrune(dialect),
			wantID:    "HarnessTranscriptSegmentMapper.AllowHistoryPrune", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{},
			wantSQLFragments:  []string{"SET LOCAL oma.allow_history_prune = 'on'"},
		},
		{
			statement: harnessTranscriptSegmentMapperFindLatestVisibleMessageInRangeStatement,
			bound:     buildHarnessTranscriptSegmentMapperFindLatestVisibleMessageInRange(dialect, "sess", "thread", 1, 10),
			wantID:    "HarnessTranscriptSegmentMapper.FindLatestVisibleMessageInRange", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"sessionUUID", "threadUUID", "fromSeq", "toSeq"},
			wantSQLFragments:  []string{"h.entry_kind IN ('assistant/message'", "turn_discarded", "ORDER BY h.entry_seq DESC", "LIMIT 1"},
		},
		{
			statement: harnessTranscriptSegmentMapperDeletePrunableEntriesStatement,
			bound:     buildHarnessTranscriptSegmentMapperDeletePrunableEntries(dialect, "sess", "thread", 1, 10),
			wantID:    "HarnessTranscriptSegmentMapper.DeletePrunableEntries", wantKind: yourbatis.StatementDelete,
			wantArgumentNames: []string{"sessionUUID", "threadUUID", "fromSeq", "toSeq"},
			wantSQLFragments:  []string{"DELETE FROM harness_conversation_history", "entry_seq >= $3", "entry_seq <= $4"},
		},
		{
			statement: harnessTranscriptSegmentMapperLockThreadExecutionIdleStatement,
			bound:     buildHarnessTranscriptSegmentMapperLockThreadExecutionIdle(dialect, "sess", "thread"),
			wantID:    "HarnessTranscriptSegmentMapper.LockThreadExecutionIdle", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"sessionUUID", "threadUUID"},
			wantSQLFragments:  []string{"IN ('completed', 'failed', 'interrupted')", "FOR UPDATE"},
		},
		{
			statement: harnessTranscriptSegmentMapperLockPruneWatermarksStatement,
			bound:     buildHarnessTranscriptSegmentMapperLockPruneWatermarks(dialect, "sess", "thread"),
			wantID:    "HarnessTranscriptSegmentMapper.LockPruneWatermarks", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"sessionUUID", "threadUUID"},
			wantSQLFragments:  []string{"pruned_through_seq, sealed_through_seq, compacted_through_seq, tail_seq", "FOR UPDATE"},
		},
		{
			statement: harnessTranscriptSegmentMapperCountAttachedCoverageStatement,
			bound:     buildHarnessTranscriptSegmentMapperCountAttachedCoverage(dialect, "sess", "thread", 1, 10),
			wantID:    "HarnessTranscriptSegmentMapper.CountAttachedCoverage", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"sessionUUID", "threadUUID", "toSeq", "fromSeq"},
			wantSQLFragments:  []string{"state = 'attached'", "ORDER BY from_seq", "FOR SHARE"},
		},
		{
			statement: harnessTranscriptSegmentMapperAdvancePrunedThroughSeqStatement,
			bound:     buildHarnessTranscriptSegmentMapperAdvancePrunedThroughSeq(dialect, "sess", "thread", 1, 10, &now),
			wantID:    "HarnessTranscriptSegmentMapper.AdvancePrunedThroughSeq", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"toSeq", "latest", "sessionUUID", "threadUUID", "fromSeq"},
			wantSQLFragments:  []string{"SET pruned_through_seq = $1", "COALESCE($2, pruned_latest_message_at)", "pruned_through_seq = $5 - 1"},
		},
	} {
		t.Run(contract.wantID, func(t *testing.T) { assertMapperBuilderContract(t, contract) })
	}
}
