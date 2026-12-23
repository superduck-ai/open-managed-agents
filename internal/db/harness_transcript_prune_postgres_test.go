//go:build integration

package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/yourbatis"
)

func seedPruneTestSession(t *testing.T, ctx context.Context, pg *sql.DB, sessionUUID, externalID string) {
	t.Helper()
	execClaimTest(t, ctx, pg, `
		INSERT INTO sessions (
			uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid,
			environment_uuid, environment_external_id, agent_uuid, agent_external_id,
			agent_version, agent_snapshot, status
		) VALUES ($1, $2, $3, $4, '53000000-0000-0000-0000-000000000004',
			'53000000-0000-0000-0000-000000000003', 'env_ht_prune', '53000000-0000-0000-0000-000000000005',
			'agent_ht_prune', 1, '{}', 'running')`,
		sessionUUID, externalID, claimTestOrganization, claimTestWorkspace,
	)
}

func attachPruneTestSegment(t *testing.T, ctx context.Context, database *DB, sessionUUID, key string, fromSeq, toSeq int64) {
	t.Helper()
	tok := uuid.NewString()
	seg := HarnessTranscriptSegment{
		UUID: uuid.NewString(), OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace,
		SessionUUID: sessionUUID, ThreadUUID: sessionUUID, FromSeq: fromSeq, ToSeq: toSeq, EntryCount: int(toSeq - fromSeq + 1),
		Codec: "jsonl+zstd.v1", Bucket: "b", ObjectKey: key, SizeBytes: 10, RawBytes: 20, SHA256: "sha-" + key,
		OwnerToken: &tok,
	}
	if err := database.RegisterHarnessSegment(ctx, seg, 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := database.AttachHarnessSegment(ctx, sessionUUID, sessionUUID, seg.UUID, tok); err != nil {
		t.Fatal(err)
	}
}

func TestHarnessTranscriptPruneLifecyclePostgres(t *testing.T) {
	ctx, pg, database := newCodeSessionClaimTestStore(t)
	sessionUUID := uuid.NewString()
	seedPruneTestSession(t, ctx, pg, sessionUUID, "sesn_ht_prune")
	ref := HarnessTurnRef{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SessionUUID: sessionUUID}
	conv := database.HarnessConversation(HarnessTurnLease{Ref: ref})
	thread := harness.ThreadID(sessionUUID)

	msgs := make([]harness.MessageWithID, 6)
	for i := range 6 {
		msgs[i] = harness.MessageWithID{ID: fmt.Sprintf("p%d", i+1), Message: harness.NewUserMessage(fmt.Sprintf("prune-%d", i+1), nil)}
	}
	if err := conv.AppendMessages(ctx, thread, msgs); err != nil {
		t.Fatal(err)
	}
	attachPruneTestSegment(t, ctx, database, sessionUUID, "k-prune", 1, 6)
	if err := conv.SaveCompactionSummary(ctx, thread, "compacted summary", 4); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	freshCandidates, err := database.ListHarnessPruneCandidates(ctx, nil, nil, now.Add(-24*time.Hour), 100)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(freshCandidates, HarnessTranscriptThreadRef{SessionUUID: sessionUUID, ThreadUUID: sessionUUID}) {
		t.Fatalf("fresh thread must not appear in prune candidates: %+v", freshCandidates)
	}
	agedCandidates, err := database.ListHarnessPruneCandidates(ctx, nil, nil, now.Add(time.Hour), 100)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(agedCandidates, HarnessTranscriptThreadRef{SessionUUID: sessionUUID, ThreadUUID: sessionUUID}) {
		t.Fatalf("aged thread missing from prune candidates: %+v", agedCandidates)
	}

	if _, err := pg.ExecContext(ctx, `DELETE FROM harness_conversation_history WHERE session_uuid = $1 AND entry_seq = 1`, sessionUUID); err == nil {
		t.Fatal("trigger allowed delete without GUC")
	}
	if err := database.mapperDB.Transaction(ctx, func(tx yourbatis.Executor) error {
		mapper := NewHarnessTranscriptSegmentMapper(tx)
		if err := mapper.AllowHistoryPrune(ctx); err != nil {
			return err
		}
		_, err := mapper.DeletePrunableEntries(ctx, sessionUUID, sessionUUID, 5, 5)
		return err
	}); err == nil {
		t.Fatal("trigger allowed delete above compacted_through_seq")
	}

	var fourthCreatedAt time.Time
	if err := pg.QueryRowContext(ctx, `SELECT created_at FROM harness_conversation_history WHERE session_uuid = $1 AND entry_seq = 4`, sessionUUID).Scan(&fourthCreatedAt); err != nil {
		t.Fatal(err)
	}
	beforeMsgs, beforeCut, err := conv.LoadHistory(ctx, thread)
	if err != nil {
		t.Fatal(err)
	}

	if err := database.PruneHarnessEntries(ctx, sessionUUID, sessionUUID, 2, 2); !errors.Is(err, ErrHarnessPruneBlocked) {
		t.Fatalf("non-contiguous prune = %v, want ErrHarnessPruneBlocked", err)
	}
	if err := database.PruneHarnessEntries(ctx, sessionUUID, sessionUUID, 1, 4); err != nil {
		t.Fatalf("prune 1..4: %v", err)
	}
	var prunedThrough int64
	var prunedLatest time.Time
	if err := pg.QueryRowContext(ctx, `SELECT pruned_through_seq, pruned_latest_message_at FROM harness_thread_hierarchy WHERE session_uuid = $1 AND thread_uuid = $1`, sessionUUID).Scan(&prunedThrough, &prunedLatest); err != nil {
		t.Fatal(err)
	}
	if prunedThrough != 4 || !prunedLatest.Equal(fourthCreatedAt) {
		t.Fatalf("after prune: seq=%d latest=%v, want seq=4 latest=%v", prunedThrough, prunedLatest, fourthCreatedAt)
	}
	var leftover int
	if err := pg.QueryRowContext(ctx, `SELECT count(*) FROM harness_conversation_history WHERE session_uuid = $1 AND entry_seq <= 4`, sessionUUID).Scan(&leftover); err != nil || leftover != 0 {
		t.Fatalf("rows 1..4 left = (%d, %v), want 0", leftover, err)
	}
	afterMsgs, afterCut, err := conv.LoadHistory(ctx, thread)
	if err != nil || !reflect.DeepEqual(afterMsgs, beforeMsgs) || (beforeCut == nil) != (afterCut == nil) || (beforeCut != nil && *beforeCut != *afterCut) {
		t.Fatalf("LoadHistory changed after prune: before=(%#v,%v) after=(%#v,%v) err=%v", beforeMsgs, beforeCut, afterMsgs, afterCut, err)
	}

	four := int64(4)
	if _, err := conv.LoadHistoryUpTo(ctx, thread, nil, nil); !errors.Is(err, harness.ErrHistoryPruned) {
		t.Fatalf("LoadHistoryUpTo(nil, nil) = %v, want ErrHistoryPruned", err)
	}
	if _, err := conv.LoadHistoryUpTo(ctx, thread, nil, &four); !errors.Is(err, harness.ErrHistoryPruned) {
		t.Fatalf("LoadHistoryUpTo(nil, 4) = %v, want ErrHistoryPruned", err)
	}
	if _, err := conv.LoadLatestCompactionSummaryUpTo(ctx, thread, &four); !errors.Is(err, harness.ErrHistoryPruned) {
		t.Fatalf("LoadLatestCompactionSummaryUpTo(4) = %v, want ErrHistoryPruned", err)
	}
	latestSummary, err := conv.LoadLatestCompactionSummaryUpTo(ctx, thread, nil)
	if err != nil || latestSummary == nil || latestSummary.Summary != "compacted summary" {
		t.Fatalf("LoadLatestCompactionSummaryUpTo(nil) = (%+v, %v), want latest summary", latestSummary, err)
	}

	discardTurn := uuid.NewString()
	key := harnessThreadKey{Scope: ref.conversationScope(), UUID: sessionUUID}
	if err := database.mapperDB.Transaction(ctx, func(tx yourbatis.Executor) error {
		state, err := lockHarnessThreadState(ctx, tx, key)
		if err != nil {
			return err
		}
		mapper := NewHarnessConversationMapper(tx)
		nextSeq, err := appendHarnessMessages(ctx, mapper, key, &discardTurn, state.TailSeq, []harness.MessageWithID{{ID: "ephemeral-1", Message: harness.NewUserMessage("ephemeral", nil)}})
		if err != nil {
			return err
		}
		state.TailSeq = nextSeq
		if err := mapper.UpdateWatermarks(ctx, key, harnessWatermarkUpdateParams{
			TailSeq: state.TailSeq, CheckpointSeq: state.CheckpointSeq, CompactedThroughSeq: state.CompactedThroughSeq, SetLatestMessageNow: true,
		}); err != nil {
			return err
		}
		if err := discardUnvalidatedHarnessHistory(ctx, mapper, key, discardTurn, &state); err != nil {
			return err
		}
		if state.LatestMessageAt == nil || !state.LatestMessageAt.Equal(fourthCreatedAt) {
			return fmt.Errorf("LatestMessageAt = %v, want pruned_latest_message_at %v", state.LatestMessageAt, fourthCreatedAt)
		}
		return nil
	}); err != nil {
		t.Fatalf("discard fallback: %v", err)
	}

	for _, execState := range []string{"running", "waiting_tool", "waiting_budget", "waiting_subagent"} {
		t.Run("blocked_"+execState, func(t *testing.T) {
			activeSession := uuid.NewString()
			seedPruneTestSession(t, ctx, pg, activeSession, "sesn_ht_prune_"+execState)
			activeRef := HarnessTurnRef{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SessionUUID: activeSession}
			activeConv := database.HarnessConversation(HarnessTurnLease{Ref: activeRef})
			activeThread := harness.ThreadID(activeSession)
			if err := activeConv.AppendMessages(ctx, activeThread, msgs); err != nil {
				t.Fatal(err)
			}
			execClaimTest(t, ctx, pg, `
				INSERT INTO harness_thread_state (session_uuid, thread_uuid, execution_state, worker_epoch, attempts, task_kind, execution_input_uuid)
				VALUES ($1, $1, $2, 1, 1, '', $3)
				ON CONFLICT (session_uuid, thread_uuid)
				DO UPDATE SET execution_state = EXCLUDED.execution_state, worker_epoch = EXCLUDED.worker_epoch, attempts = EXCLUDED.attempts, task_kind = EXCLUDED.task_kind, execution_input_uuid = EXCLUDED.execution_input_uuid`,
				activeSession, execState, uuid.NewString(),
			)
			attachPruneTestSegment(t, ctx, database, activeSession, "k-prune-"+execState, 1, 6)
			if err := activeConv.SaveCompactionSummary(ctx, activeThread, "active summary", 4); err != nil {
				t.Fatal(err)
			}
			if err := database.PruneHarnessEntries(ctx, activeSession, activeSession, 1, 4); !errors.Is(err, ErrHarnessPruneBlocked) {
				t.Fatalf("%s execution prune = %v, want ErrHarnessPruneBlocked", execState, err)
			}
			var kept int
			if err := pg.QueryRowContext(ctx, `SELECT count(*) FROM harness_conversation_history WHERE session_uuid = $1 AND entry_seq <= 4`, activeSession).Scan(&kept); err != nil || kept != 4 {
				t.Fatalf("rolled back %s rows = (%d, %v), want 4", execState, kept, err)
			}
		})
	}
}

func TestHarnessTranscriptPruneMultiCompactionPostgres(t *testing.T) {
	ctx, pg, database := newCodeSessionClaimTestStore(t)
	sessionUUID := uuid.NewString()
	seedPruneTestSession(t, ctx, pg, sessionUUID, "sesn_ht_prune_multi")
	ref := HarnessTurnRef{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SessionUUID: sessionUUID}
	conv := database.HarnessConversation(HarnessTurnLease{Ref: ref})
	thread := harness.ThreadID(sessionUUID)

	appendRange := func(start, end int) {
		msgs := make([]harness.MessageWithID, 0, end-start+1)
		for i := start; i <= end; i++ {
			msgs = append(msgs, harness.MessageWithID{ID: fmt.Sprintf("m%d", i), Message: harness.NewUserMessage(fmt.Sprintf("msg-%d", i), nil)})
		}
		if err := conv.AppendMessages(ctx, thread, msgs); err != nil {
			t.Fatal(err)
		}
	}

	appendRange(1, 4)
	if err := conv.SaveCompactionSummary(ctx, thread, "summary-1", 3); err != nil {
		t.Fatal(err)
	}
	appendRange(5, 7)
	if err := conv.SaveCompactionSummary(ctx, thread, "split group", 6); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("cut inside summary group: %v", err)
	}
	if err := conv.SaveCompactionSummary(ctx, thread, "summary-2", 9); err != nil {
		t.Fatal(err)
	}
	appendRange(8, 9)

	var tailSeq int64
	if err := pg.QueryRowContext(ctx, `SELECT tail_seq FROM harness_thread_hierarchy WHERE session_uuid = $1 AND thread_uuid = $1`, sessionUUID).Scan(&tailSeq); err != nil {
		t.Fatal(err)
	}
	attachPruneTestSegment(t, ctx, database, sessionUUID, "k-prune-multi", 1, tailSeq)

	beforeMsgs, beforeCut, err := conv.LoadHistory(ctx, thread)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.PruneHarnessEntries(ctx, sessionUUID, sessionUUID, 1, 9); err != nil {
		t.Fatalf("prune 1..9: %v", err)
	}
	afterMsgs, afterCut, err := conv.LoadHistory(ctx, thread)
	if err != nil || !reflect.DeepEqual(afterMsgs, beforeMsgs) || (beforeCut == nil) != (afterCut == nil) || (beforeCut != nil && *beforeCut != *afterCut) {
		t.Fatalf("LoadHistory after multi-compaction prune mismatch: before=(%#v,%v) after=(%#v,%v) err=%v", beforeMsgs, beforeCut, afterMsgs, afterCut, err)
	}
}
