//go:build integration

package db

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/yourbatis"
)

func TestHarnessTranscriptSegmentsLifecyclePostgres(t *testing.T) {
	ctx, pg, database := newCodeSessionClaimTestStore(t)
	sessionUUID := uuid.NewString()
	execClaimTest(t, ctx, pg, `
		INSERT INTO sessions (
			uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid,
			environment_uuid, environment_external_id, agent_uuid, agent_external_id,
			agent_version, agent_snapshot, status
		) VALUES ($1, $2, $3, $4, '53000000-0000-0000-0000-000000000004',
			'53000000-0000-0000-0000-000000000003', 'env_ht_seg', '53000000-0000-0000-0000-000000000005',
			'agent_ht_seg', 1, '{}', 'running')`,
		sessionUUID, "sesn_ht_seg", claimTestOrganization, claimTestWorkspace,
	)
	ref := HarnessTurnRef{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SessionUUID: sessionUUID}
	conv := database.HarnessConversation(HarnessTurnLease{Ref: ref})
	thread := harness.ThreadID(sessionUUID)
	var msgs []harness.MessageWithID
	for i := range 5 {
		msgs = append(msgs, harness.MessageWithID{ID: fmt.Sprintf("m%d", i+1), Message: harness.NewUserMessage(fmt.Sprintf("msg-%d", i+1), nil)})
	}
	if err := conv.AppendMessages(ctx, thread, msgs); err != nil {
		t.Fatal(err)
	}

	tok1 := uuid.NewString()
	seg1 := HarnessTranscriptSegment{
		UUID: uuid.NewString(), OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace,
		SessionUUID: sessionUUID, ThreadUUID: sessionUUID, FromSeq: 1, ToSeq: 3, EntryCount: 3,
		Codec: "jsonl+zstd.v1", Bucket: "b", ObjectKey: "k1", SizeBytes: 10, RawBytes: 20, SHA256: "s1",
		OwnerToken: &tok1,
	}
	if err := database.RegisterHarnessSegment(ctx, seg1, 10*time.Minute); err != nil {
		t.Fatalf("register seg1: %v", err)
	}

	tokDup := uuid.NewString()
	dup := seg1
	dup.UUID = uuid.NewString()
	dup.OwnerToken = &tokDup
	if err := database.RegisterHarnessSegment(ctx, dup, 10*time.Minute); !errors.Is(err, ErrHarnessSegmentConflict) {
		t.Fatalf("second pending error = %v, want ErrHarnessSegmentConflict", err)
	}

	if _, err := pg.ExecContext(ctx, `UPDATE harness_transcript_segments SET owner_expires_at = now() - interval '1 second' WHERE uuid = $1`, seg1.UUID); err != nil {
		t.Fatal(err)
	}
	expiredThreads, err := database.ListExpiredPendingHarnessThreads(ctx, 10)
	if err != nil || len(expiredThreads) != 1 || expiredThreads[0].ThreadUUID != sessionUUID {
		t.Fatalf("expired pending threads = (%+v, %v)", expiredThreads, err)
	}
	if err := database.AttachHarnessSegment(ctx, sessionUUID, sessionUUID, seg1.UUID, tok1); err != nil {
		t.Fatalf("expired but untaken token should still attach: %v", err)
	}
	th, found, err := database.FindHarnessTranscriptThread(ctx, sessionUUID, sessionUUID)
	if err != nil || !found || th.SealedThroughSeq != 3 || th.TailSeq != 5 {
		t.Fatalf("thread after attach = (%+v, %t, %v)", th, found, err)
	}

	tokBad := uuid.NewString()
	nonContig := seg1
	nonContig.UUID = uuid.NewString()
	nonContig.FromSeq = 5
	nonContig.ToSeq = 5
	nonContig.EntryCount = 1
	nonContig.OwnerToken = &tokBad
	if err := database.RegisterHarnessSegment(ctx, nonContig, 10*time.Minute); !errors.Is(err, ErrHarnessSegmentConflict) {
		t.Fatalf("non-contiguous register error = %v, want ErrHarnessSegmentConflict", err)
	}

	tok2 := uuid.NewString()
	seg2 := seg1
	seg2.UUID = uuid.NewString()
	seg2.FromSeq = 4
	seg2.ToSeq = 5
	seg2.EntryCount = 2
	seg2.ObjectKey = "k2"
	seg2.OwnerToken = &tok2
	if err := database.RegisterHarnessSegment(ctx, seg2, 10*time.Minute); err != nil {
		t.Fatalf("register seg2: %v", err)
	}
	if _, err := pg.ExecContext(ctx, `UPDATE harness_transcript_segments SET owner_expires_at = now() - interval '1 second' WHERE uuid = $1`, seg2.UUID); err != nil {
		t.Fatal(err)
	}
	tok3 := uuid.NewString()
	taken, ok, err := database.TakeOverHarnessSegment(ctx, seg2.UUID, tok3, 10*time.Minute)
	if err != nil || !ok || taken.OwnerToken == nil || *taken.OwnerToken != tok3 {
		t.Fatalf("take over = (%+v, %t, %v)", taken, ok, err)
	}
	if err := database.AttachHarnessSegment(ctx, sessionUUID, sessionUUID, seg2.UUID, tok2); !errors.Is(err, ErrHarnessSegmentOwnership) {
		t.Fatalf("stale token attach = %v, want ErrHarnessSegmentOwnership", err)
	}
	if err := database.AbandonHarnessSegment(ctx, seg2.UUID, tok3); err != nil {
		t.Fatalf("abandon seg2: %v", err)
	}
	var deleteAfterSet bool
	if err := pg.QueryRowContext(ctx, `SELECT state = 'deleting' AND delete_after IS NOT NULL FROM harness_transcript_segments WHERE uuid = $1`, seg2.UUID).Scan(&deleteAfterSet); err != nil || !deleteAfterSet {
		t.Fatalf("abandoned segment delete_after check = (%t, %v)", deleteAfterSet, err)
	}

	if _, err := pg.ExecContext(ctx, `UPDATE harness_thread_hierarchy SET sealed_through_seq = tail_seq + 1 WHERE session_uuid = $1 AND thread_uuid = $1`, sessionUUID); err == nil {
		t.Fatal("CHECK allowed sealed_through_seq > tail_seq")
	}

	var tailSeqs []int64
	snap, err := database.LoadHarnessTranscriptSnapshot(ctx, sessionUUID, sessionUUID, 1<<20, func(entry HarnessTranscriptEntry) error {
		tailSeqs = append(tailSeqs, entry.Seq)
		return nil
	})
	if err != nil || snap.SealedThroughSeq != 3 || snap.TailSeq != 5 || len(snap.Segments) != 1 || len(tailSeqs) != 2 || tailSeqs[0] != 4 || tailSeqs[1] != 5 {
		t.Fatalf("snapshot = (%+v, tail=%v, %v)", snap, tailSeqs, err)
	}
	var oneByteSeqs []int64
	if _, err := database.LoadHarnessTranscriptSnapshot(ctx, sessionUUID, sessionUUID, 1, func(entry HarnessTranscriptEntry) error {
		oneByteSeqs = append(oneByteSeqs, entry.Seq)
		return nil
	}); err != nil || len(oneByteSeqs) != 2 || oneByteSeqs[0] != 4 || oneByteSeqs[1] != 5 {
		t.Fatalf("tiny-batch snapshot = (tail=%v, %v)", oneByteSeqs, err)
	}

	requeued, err := database.ScheduleHarnessSegmentCleanup(ctx, 10)
	if err != nil || requeued != 0 {
		t.Fatalf("schedule unexpired cleanup = (%d, %v)", requeued, err)
	}
	jobs, err := database.LeaseObjectCleanupJobs(ctx, "worker", 10)
	if err != nil || len(jobs) != 0 {
		t.Fatalf("unexpired segment should not enqueue cleanup: (%+v, %v)", jobs, err)
	}

	if _, err := pg.ExecContext(ctx, `UPDATE harness_transcript_segments SET delete_after = now() - interval '1 second' WHERE uuid = $1`, seg2.UUID); err != nil {
		t.Fatal(err)
	}
	if requeued, err = database.ScheduleHarnessSegmentCleanup(ctx, 10); err != nil || requeued != 0 {
		t.Fatalf("schedule cleanup = (%d, %v)", requeued, err)
	}
	jobs, err = database.LeaseObjectCleanupJobs(ctx, "worker", 10)
	if err != nil || len(jobs) != 1 || jobs[0].ResourceType != "harness_transcript_segment" || jobs[0].Key != "k2" {
		t.Fatalf("cleanup jobs = (%+v, %v)", jobs, err)
	}
	if err := database.CompleteObjectCleanupJob(ctx, jobs[0].UUID, jobs[0].ResourceType); err != nil {
		t.Fatalf("complete cleanup job: %v", err)
	}
	var remaining int
	if err := pg.QueryRowContext(ctx, `SELECT count(*) FROM harness_transcript_segments WHERE uuid = $1`, seg2.UUID).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("manifest row after complete = (%d, %v)", remaining, err)
	}

	tok4 := uuid.NewString()
	seg4 := seg1
	seg4.UUID = uuid.NewString()
	seg4.FromSeq = 4
	seg4.ToSeq = 5
	seg4.EntryCount = 2
	seg4.ObjectKey = "k4"
	seg4.OwnerToken = &tok4
	if err := database.RegisterHarnessSegment(ctx, seg4, 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	session := Session{UUID: sessionUUID, OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace}
	if err := database.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		return deleteHarnessConversation(ctx, executor, session)
	}); err != nil {
		t.Fatalf("deleteHarnessConversation: %v", err)
	}
	var deletingCount int
	if err := pg.QueryRowContext(ctx, `SELECT count(*) FROM harness_transcript_segments WHERE session_uuid = $1 AND state = 'deleting' AND delete_after IS NOT NULL`, sessionUUID).Scan(&deletingCount); err != nil || deletingCount != 2 {
		t.Fatalf("deletingCount after session delete = (%d, %v), want 2", deletingCount, err)
	}
	if err := database.RegisterHarnessSegment(ctx, seg4, 10*time.Minute); !errors.Is(err, ErrNotFound) {
		t.Fatalf("register after session delete = %v, want ErrNotFound", err)
	}

	if _, err := pg.ExecContext(ctx, `UPDATE harness_transcript_segments SET delete_after = now() - interval '1 second', cleanup_enqueued_at = now() - interval '25 hours' WHERE uuid = $1`, seg4.UUID); err != nil {
		t.Fatal(err)
	}
	requeued, err = database.ScheduleHarnessSegmentCleanup(ctx, 10)
	if err != nil || requeued != 1 {
		t.Fatalf("requeued stale deleting segment = (%d, %v), want 1", requeued, err)
	}
	requeuedJobs, err := database.LeaseObjectCleanupJobs(ctx, "worker", 10)
	if err != nil || len(requeuedJobs) != 1 || requeuedJobs[0].Key != "k4" {
		t.Fatalf("requeued cleanup jobs = (%+v, %v)", requeuedJobs, err)
	}
}

func TestHarnessTranscriptDiscardedThreadIsCandidatePostgres(t *testing.T) {
	ctx, pg, database := newCodeSessionClaimTestStore(t)
	sessionA := uuid.NewString()
	sessionB := uuid.NewString()
	for _, s := range []struct{ uuid, ext string }{{sessionA, "sesn_ht_disc_a"}, {sessionB, "sesn_ht_disc_b"}} {
		execClaimTest(t, ctx, pg, `
			INSERT INTO sessions (
				uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid,
				environment_uuid, environment_external_id, agent_uuid, agent_external_id,
				agent_version, agent_snapshot, status
			) VALUES ($1, $2, $3, $4, '53000000-0000-0000-0000-000000000004',
				'53000000-0000-0000-0000-000000000003', 'env_ht_disc', '53000000-0000-0000-0000-000000000005',
				'agent_ht_disc', 1, '{}', 'running')`,
			s.uuid, s.ext, claimTestOrganization, claimTestWorkspace,
		)
	}
	keyA := harnessThreadKey{
		Scope: harnessConversationScope{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SessionUUID: sessionA},
		UUID:  sessionA,
	}
	turn := uuid.NewString()
	if err := database.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		if _, err := NewHarnessConversationMapper(executor).EnsureRoot(ctx, keyA); err != nil {
			return err
		}
		state, err := lockHarnessThreadState(ctx, executor, keyA)
		if err != nil {
			return err
		}
		return appendHarnessTransition(ctx, executor, keyA, &turn, state, []harness.MessageWithID{
			{ID: "u1", Message: harness.NewUserMessage("hi", nil)},
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		state, err := lockHarnessThreadState(ctx, executor, keyA)
		if err != nil {
			return err
		}
		if err := discardUnvalidatedHarnessHistory(ctx, NewHarnessConversationMapper(executor), keyA, turn, &state); err != nil {
			return err
		}
		state.Version++
		return saveHarnessTransition(ctx, executor, keyA, state)
	}); err != nil {
		t.Fatal(err)
	}
	var tailSeq int64
	var latest *time.Time
	if err := pg.QueryRowContext(ctx, `SELECT tail_seq, latest_message_at FROM harness_thread_hierarchy WHERE session_uuid = $1 AND thread_uuid = $1`, sessionA).Scan(&tailSeq, &latest); err != nil {
		t.Fatal(err)
	}
	if tailSeq != 2 || latest != nil {
		t.Fatalf("thread A after discard = (tail=%d, latest=%v), want (2, nil)", tailSeq, latest)
	}
	convB := database.HarnessConversation(HarnessTurnLease{Ref: HarnessTurnRef{
		OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SessionUUID: sessionB,
	}})
	if err := convB.AppendMessages(ctx, harness.ThreadID(sessionB), []harness.MessageWithID{
		{ID: "b1", Message: harness.NewUserMessage("control", nil)},
	}); err != nil {
		t.Fatal(err)
	}
	candidates, err := database.ListHarnessSealCandidates(ctx, nil, nil, 1000, time.Now().UTC().Add(time.Hour), 100)
	if err != nil {
		t.Fatal(err)
	}
	var foundA, foundB bool
	for _, c := range candidates {
		if c.ThreadUUID == sessionA {
			foundA = true
		}
		if c.ThreadUUID == sessionB {
			foundB = true
		}
	}
	if !foundA || !foundB {
		t.Fatalf("candidates missing expected threads: foundA=%t foundB=%t", foundA, foundB)
	}
	thA, found, err := database.FindHarnessTranscriptThread(ctx, sessionA, sessionA)
	if err != nil || !found || thA.IdleSince == nil {
		t.Fatalf("FindHarnessTranscriptThread(A) = (%+v, %t, %v), want non-nil IdleSince", thA, found, err)
	}
}

func TestHarnessTranscriptSweepUsesPartialIndexesPostgres(t *testing.T) {
	ctx, pg, _ := newCodeSessionClaimTestStore(t)
	now := time.Now().UTC()
	sealBound := buildHarnessTranscriptSegmentMapperListSealCandidates(yourbatis.DialectPostgres, nil, nil, 1000, now, 100)
	pruneBound := buildHarnessTranscriptSegmentMapperListPruneCandidates(yourbatis.DialectPostgres, nil, nil, now, 100)
	for _, tc := range []struct {
		name      string
		bound     yourbatis.BoundSQL
		wantIndex string
	}{
		{name: "seal", bound: sealBound, wantIndex: "harness_thread_hierarchy_unsealed_idx"},
		{name: "prune", bound: pruneBound, wantIndex: "harness_thread_hierarchy_unpruned_idx"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := pg.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.ExecContext(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
				t.Fatal(err)
			}
			var plan string
			if err := tx.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) "+tc.bound.SQL, tc.bound.Values()...).Scan(&plan); err != nil {
				t.Fatalf("explain %s: %v", tc.name, err)
			}
			if !strings.Contains(plan, tc.wantIndex) {
				t.Fatalf("%s plan missing %s:\n%s", tc.name, tc.wantIndex, plan)
			}
		})
	}
}
