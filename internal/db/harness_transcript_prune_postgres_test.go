//go:build integration

package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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

func TestHarnessTranscriptPruneLifecyclePostgres(t *testing.T) {
	ctx, pg, database := newCodeSessionClaimTestStore(t)
	sessionUUID := uuid.NewString()
	seedPruneTestSession(t, ctx, pg, sessionUUID, "sesn_ht_prune")
	ref := HarnessTurnRef{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SessionUUID: sessionUUID}
	conv := database.HarnessConversation(HarnessTurnLease{Ref: ref})
	thread := harness.ThreadID(sessionUUID)

	msgs := make([]harness.MessageWithID, 6)
	for i := range 6 {
		msgs[i] = harness.MessageWithID{ID: fmt.Sprintf("p%d", i+1), Message: harness.UserMessage{Text: fmt.Sprintf("prune-%d", i+1)}}
	}
	if err := conv.AppendMessages(ctx, thread, msgs); err != nil {
		t.Fatal(err)
	}
	tok := uuid.NewString()
	seg := HarnessTranscriptSegment{
		UUID: uuid.NewString(), OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace,
		SessionUUID: sessionUUID, ThreadUUID: sessionUUID, FromSeq: 1, ToSeq: 6, EntryCount: 6,
		Codec: "jsonl+zstd.v1", Bucket: "b", ObjectKey: "k-prune", SizeBytes: 10, RawBytes: 20, SHA256: "s-prune",
		OwnerToken: &tok,
	}
	if err := database.RegisterHarnessSegment(ctx, seg, 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := database.AttachHarnessSegment(ctx, sessionUUID, sessionUUID, seg.UUID, tok); err != nil {
		t.Fatal(err)
	}
	if err := conv.SaveCompactionSummary(ctx, thread, "compacted summary", 4); err != nil {
		t.Fatal(err)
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
	if err != nil || len(afterMsgs) != len(beforeMsgs) || (beforeCut == nil) != (afterCut == nil) || (beforeCut != nil && *beforeCut != *afterCut) {
		t.Fatalf("LoadHistory changed after prune: before=(%d,%v) after=(%d,%v) err=%v", len(beforeMsgs), beforeCut, len(afterMsgs), afterCut, err)
	}

	discardTurn := uuid.NewString()
	key := harnessThreadKey{Scope: ref.conversationScope(), UUID: sessionUUID}
	if err := database.mapperDB.Transaction(ctx, func(tx yourbatis.Executor) error {
		state, err := lockHarnessThreadState(ctx, tx, key)
		if err != nil {
			return err
		}
		mapper := NewHarnessConversationMapper(tx)
		data, err := encodeHarnessMessage(harness.UserMessage{Text: "ephemeral"})
		if err != nil {
			return err
		}
		nextSeq, err := appendHarnessEntries(ctx, mapper, key, &discardTurn, state.TailSeq, []harnessAppendEntry{{
			ID: "ephemeral-1", Kind: harness.EntryKindMessage, Data: data,
		}})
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

	activeSession := uuid.NewString()
	seedPruneTestSession(t, ctx, pg, activeSession, "sesn_ht_prune_active")
	activeRef := HarnessTurnRef{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SessionUUID: activeSession}
	activeConv := database.HarnessConversation(HarnessTurnLease{Ref: activeRef})
	activeThread := harness.ThreadID(activeSession)
	if err := activeConv.AppendMessages(ctx, activeThread, msgs); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, pg, `
		INSERT INTO harness_thread_state (session_uuid, thread_uuid, execution, execution_input_uuid)
		VALUES ($1, $1, '{"state":"running","worker_epoch":1,"attempts":1,"task_kind":""}'::jsonb, $2)
		ON CONFLICT (session_uuid, thread_uuid)
		DO UPDATE SET execution = EXCLUDED.execution, execution_input_uuid = EXCLUDED.execution_input_uuid`,
		activeSession, uuid.NewString(),
	)
	tok2 := uuid.NewString()
	seg2 := HarnessTranscriptSegment{
		UUID: uuid.NewString(), OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace,
		SessionUUID: activeSession, ThreadUUID: activeSession, FromSeq: 1, ToSeq: 6, EntryCount: 6,
		Codec: "jsonl+zstd.v1", Bucket: "b", ObjectKey: "k-prune-active", SizeBytes: 10, RawBytes: 20, SHA256: "s-prune-active",
		OwnerToken: &tok2,
	}
	if err := database.RegisterHarnessSegment(ctx, seg2, 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := database.AttachHarnessSegment(ctx, activeSession, activeSession, seg2.UUID, tok2); err != nil {
		t.Fatal(err)
	}
	if err := activeConv.SaveCompactionSummary(ctx, activeThread, "active summary", 4); err != nil {
		t.Fatal(err)
	}
	if err := database.PruneHarnessEntries(ctx, activeSession, activeSession, 1, 4); !errors.Is(err, ErrHarnessPruneBlocked) {
		t.Fatalf("active execution prune = %v, want ErrHarnessPruneBlocked", err)
	}
	var kept int
	if err := pg.QueryRowContext(ctx, `SELECT count(*) FROM harness_conversation_history WHERE session_uuid = $1 AND entry_seq <= 4`, activeSession).Scan(&kept); err != nil || kept != 4 {
		t.Fatalf("rolled back active rows = (%d, %v), want 4", kept, err)
	}
}
