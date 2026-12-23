//go:build integration

package db

import (
	"errors"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/yourbatis"
)

func TestHarnessConversationBatchPostgres(t *testing.T) {
	ctx, _, database := newCodeSessionClaimTestStore(t)
	ref := HarnessTurnRef{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SessionUUID: uuid.NewString()}
	store := database.HarnessConversation(HarnessTurnLease{Ref: ref})
	root := harness.ThreadID(ref.SessionUUID)
	var batch []harness.MessageWithID
	var want []harness.Message
	for range 67 {
		id := uuid.NewString()
		msg := harness.UserMessage{Text: id + "\x00\"\\,"}
		batch = append(batch, harness.MessageWithID{ID: id, Message: msg})
		want = append(want, msg)
	}
	invalid := append(slices.Clone(batch), harness.MessageWithID{Message: want[0]})
	if err := store.AppendMessages(ctx, root, invalid); err == nil {
		t.Fatal("accepted empty ID in last batch")
	}
	if found, err := store.HasMessageID(ctx, root, batch[0].ID); err != nil || found {
		t.Fatalf("rolled back first batch = %t, %v", found, err)
	}
	if err := store.AppendMessages(ctx, root, batch[:1]); err != nil {
		t.Fatal(err)
	}
	duplicate := harness.MessageWithID{ID: batch[1].ID, Message: want[2]}
	batch = slices.Insert(batch, 2, duplicate)
	batch = slices.Insert(batch, 65, duplicate)
	if err := store.AppendMessages(ctx, root, batch); err != nil {
		t.Fatal(err)
	}
	history, err := store.LoadHistoryUpTo(ctx, root, nil, new(int64(len(want))))
	if err != nil || !reflect.DeepEqual(history, want) {
		t.Fatalf("ordered history with duplicates has %d of %d messages, %v", len(history), len(want), err)
	}
}

func TestHarnessConversationStorePostgres(t *testing.T) {
	ctx, sqlDB, database := newCodeSessionClaimTestStore(t)
	var legacyTenantColumns int
	if err := sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name IN ('harness_conversation_history', 'harness_compaction_summaries', 'harness_thread_hierarchy')
		AND column_name IN ('organization_uuid', 'workspace_uuid')`).Scan(&legacyTenantColumns); err != nil || legacyTenantColumns != 0 {
		t.Fatalf("legacy tenant columns on harness conversation tables = %d, %v", legacyTenantColumns, err)
	}
	ref := HarnessTurnRef{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SessionUUID: uuid.NewString()}
	lease := HarnessTurnLease{Ref: ref}
	store := database.HarnessConversation(lease)
	root := harness.ThreadID(ref.SessionUUID)
	first := harness.UserMessage{Text: "first\x00message"}
	second := harness.TextAssistantMessage("second")
	messages := []harness.MessageWithID{{ID: "first", Message: first}, {ID: "second", Message: second}}
	if err := store.AppendMessages(ctx, root, messages); err != nil {
		t.Fatal(err)
	}
	foreign := lease
	foreign.Ref.SessionUUID = uuid.NewString()
	other := database.HarnessConversation(foreign)
	if found, err := other.ThreadExists(ctx, root); err != nil || found {
		t.Fatalf("tenant scope leaked thread: %v, %v", found, err)
	}
	if rows, err := other.LoadHistoryUpTo(ctx, root, nil, nil); err != nil || len(rows) != 0 {
		t.Fatalf("tenant scope leaked messages: %v, %v", rows, err)
	}
	if err := store.AppendMessages(ctx, root, messages); err != nil {
		t.Fatal(err)
	}
	store = database.HarnessConversation(lease)
	history, err := store.LoadHistoryUpTo(ctx, root, nil, new(int64(2)))
	if err != nil || !reflect.DeepEqual(history, []harness.Message{first, second}) {
		t.Fatalf("saved history = %+v, %v", history, err)
	}
	if found, err := store.HasMessageID(ctx, root, "first"); err != nil || !found {
		t.Fatalf("recorded input recovery = %t, %v", found, err)
	}
	if found, err := other.HasMessageID(ctx, root, "first"); err != nil || found {
		t.Fatalf("tenant scope leaked recorded input: %t, %v", found, err)
	}
	if err := store.SaveCompactionSummary(ctx, root, "prefix", 1); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCompactionSummary(ctx, root, "later summary", 2); err != nil {
		t.Fatal(err)
	}
	if summary, err := other.LoadLatestCompactionSummaryUpTo(ctx, root, nil); err != nil || summary != nil {
		t.Fatalf("tenant scope leaked compaction summary: %+v, %v", summary, err)
	}
	child, err := store.SpawnThread(ctx, root, "spawn")
	if err != nil {
		t.Fatal(err)
	}
	leaf := harness.UserMessage{Text: "child"}
	if err := store.AppendMessages(ctx, child, []harness.MessageWithID{{ID: "child", Message: leaf}}); err != nil {
		t.Fatal(err)
	}
	history, cutoff, err := store.LoadHistory(ctx, child)
	if err != nil || cutoff != nil || !reflect.DeepEqual(history, []harness.Message{leaf}) {
		t.Fatalf("child isolated history = %+v, %v, %v", history, cutoff, err)
	}
	info, err := store.GetThreadParentInfo(ctx, child)
	if err != nil || info == nil || info.ThreadID != root || info.ToolCallID != "spawn" {
		t.Fatalf("parent identity = %+v, %v", info, err)
	}
	nested, err := store.SpawnThread(ctx, child, "nested")
	if err != nil {
		t.Fatal(err)
	}
	if got, _, err := store.LoadHistory(ctx, nested); err != nil || len(got) != 0 {
		t.Fatalf("spawned thread inherited messages: %v, %v", got, err)
	}
}

func TestHarnessWatermarkIncrementalRangeAndClaimMetadataPostgres(t *testing.T) {
	ctx, _, store, first := newHarnessControlInput(t)
	root := harness.ThreadID(first.SessionUUID)
	conv := store.HarnessConversation(HarnessTurnLease{Ref: first})

	wmBefore, err := conv.LoadWatermark(ctx, root)
	if err != nil || wmBefore.Exists {
		t.Fatalf("unexpected initial watermark before thread history: %+v, %v", wmBefore, err)
	}

	claim, err := store.ClaimHarnessTurn(ctx, first, HarnessTurnDelivery{}, "claimed", time.Now().Add(150*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if claim.Session.UUID != first.SessionUUID || claim.TurnNumber != 1 || !claim.Watermark.Exists || claim.Watermark.TailSeq != 0 || claim.Watermark.CheckpointSeq != 0 || claim.Watermark.CompactedThroughSeq != 0 || claim.Watermark.LatestMessageAt != nil {
		t.Fatalf("initial claim session/watermark mismatch: session=%q turn=%d wm=%+v", claim.Session.UUID, claim.TurnNumber, claim.Watermark)
	}

	conv = store.HarnessConversation(claim.Lease)
	if err := conv.AppendMessages(ctx, root, []harness.MessageWithID{
		{ID: "u1", Message: harness.UserMessage{Text: "turn 1"}},
		{ID: "a1", Message: harness.TextAssistantMessage("reply 1")},
		{ID: "u2", Message: harness.UserMessage{Text: "turn 2"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := conv.SaveCompactionSummary(ctx, root, "compacted u1..a1", 2); err != nil {
		t.Fatal(err)
	}

	wmAfter, err := conv.LoadWatermark(ctx, root)
	if err != nil || !wmAfter.Exists || wmAfter.TailSeq != 4 || wmAfter.CheckpointSeq != 4 || wmAfter.CompactedThroughSeq != 2 || wmAfter.LatestMessageAt == nil {
		t.Fatalf("watermark after append+compact = %+v, %v", wmAfter, err)
	}

	if err := conv.SaveCompactionSummary(ctx, root, "compacted u1..a1 revised", 2); err != nil {
		t.Fatal(err)
	}
	wmRevised, err := conv.LoadWatermark(ctx, root)
	if err != nil || wmRevised.CheckpointSeq != 5 || wmRevised.CompactedThroughSeq != 2 || wmRevised.TailSeq != 5 {
		t.Fatalf("watermark checkpoint did not advance on same-cut summary revision: %+v, %v", wmRevised, err)
	}
	if err := conv.SaveCompactionSummary(ctx, root, "compacted u1..a1", 2); err != nil {
		t.Fatal(err)
	}

	startFrom := int64(2)
	upTo := int64(3)
	delta, err := conv.LoadSequencedEntriesRange(ctx, root, &startFrom, &upTo)
	if err != nil || len(delta) != 1 || delta[0].Seq != 3 || delta[0].ID != "u2" || !reflect.DeepEqual(delta[0].Entry.Message, harness.UserMessage{Text: "turn 2"}) {
		t.Fatalf("sequenced range delta = %+v, %v", delta, err)
	}

	child, err := conv.SpawnThread(ctx, root, "delegation-1")
	if err != nil {
		t.Fatal(err)
	}
	childHistory, _, err := conv.LoadHistory(ctx, child)
	if err != nil || len(childHistory) != 0 {
		t.Fatalf("spawned child history = %+v, want empty, err=%v", childHistory, err)
	}

	time.Sleep(180 * time.Millisecond)
	reclaim, err := store.ClaimHarnessTurn(ctx, first, HarnessTurnDelivery{TaskUUID: claim.Task.UUID, Kind: claim.Task.Kind}, "reclaimed", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if reclaim.Session.UUID != first.SessionUUID || reclaim.TurnNumber != 1 || !reclaim.Watermark.Exists || reclaim.Watermark.TailSeq != 6 || reclaim.Watermark.CheckpointSeq != 6 || reclaim.Watermark.CompactedThroughSeq != 2 || reclaim.Watermark.LatestMessageAt == nil || !reclaim.Watermark.LatestMessageAt.Equal(*wmAfter.LatestMessageAt) {
		t.Fatalf("reclaim did not carry populated session + watermark: session=%q turn=%d wm=%+v", reclaim.Session.UUID, reclaim.TurnNumber, reclaim.Watermark)
	}

	batch, count, err := store.LoadHarnessToolContinuation(ctx, reclaim.Lease.Ref, uuid.NewString())
	if err != nil || len(batch) != 0 || count != 0 {
		t.Fatalf("LoadHarnessToolContinuation = (%d, %d, %v)", len(batch), count, err)
	}
}

func TestHarnessExecutionStorageMigrationPostgres(t *testing.T) {
	address := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if address == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, migrations := newIsolatedMigrationTestDatabase(t, address)
	if _, err := migrations.UpTo(ctx, 173); err != nil {
		t.Fatal(err)
	}
	sessionUUID := uuid.NewString()
	ref := seedHarnessToolInput(t, database, sessionUUID, "sesn_harness_migration", "sevt_harness_migration")
	execClaimTest(t, ctx, database, `INSERT INTO cloud_harness_turns (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, input_event_uuid)
  VALUES ($1, 'hturn_old', $2, $3, $4, $1)`, ref.UUID, ref.OrganizationUUID, ref.WorkspaceUUID, ref.SessionUUID)
	execClaimTest(t, ctx, database, `INSERT INTO cloud_harness_tools (external_id, organization_uuid, workspace_uuid, session_uuid, turn_uuid, call_id, tool_name, arguments, assistant_text)
  VALUES ('old_tool', $1, $2, $3, $4, 'old_call', 'Read', '{}', 'reading')`, ref.OrganizationUUID, ref.WorkspaceUUID, ref.SessionUUID, ref.UUID)
	store := &DB{mapperDB: yourbatis.NewDB(database, yourbatis.DialectPostgres)}
	existing := harness.MessageWithID{ID: "already_saved", Message: harness.UserMessage{Text: "existing history"}}
	execClaimTest(t, ctx, database, `INSERT INTO harness_thread_hierarchy
		(organization_uuid, workspace_uuid, session_uuid, thread_uuid, root_thread_uuid, message_count)
		VALUES ($1, $2, $3, $3, $3, 1)`, ref.OrganizationUUID, ref.WorkspaceUUID, ref.SessionUUID)
	execClaimTest(t, ctx, database, `INSERT INTO harness_conversation_history
		(organization_uuid, workspace_uuid, session_uuid, thread_uuid, message_seq, message_id, message_data)
		VALUES ($1, $2, $3, $3, 1, $4, '{"kind":"user","text":"existing history"}')`,
		ref.OrganizationUUID, ref.WorkspaceUUID, ref.SessionUUID, existing.ID)
	if _, err := migrations.UpTo(ctx, 174); err != nil {
		t.Fatal(err)
	}
	var oldTables int
	if err := database.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = current_schema()
  AND table_name IN ('cloud_harness_turns', 'cloud_harness_tools')`).Scan(&oldTables); err != nil || oldTables != 0 {
		t.Fatalf("obsolete harness tables = %d, %v", oldTables, err)
	}
	execClaimTest(t, ctx, database, `UPDATE session_events SET harness_execution =
		'{"state":"pending","worker_epoch":0,"attempts":0,"task_kind":""}' WHERE uuid = $1`, ref.UUID)
	if _, err := migrations.UpTo(ctx, 175); err != nil {
		t.Fatal(err)
	}
	var oldColumn bool
	if err := database.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'session_events' AND column_name = 'harness_execution')`).Scan(&oldColumn); err != nil || oldColumn {
		t.Fatalf("temporary execution column still exists: %t, %v", oldColumn, err)
	}
	if _, err := NewSessionEventMapper(store.mapperDB).FindByUUID(ctx, ref.WorkspaceUUID, ref.SessionUUID, ref.UUID); err != nil {
		t.Fatalf("migration removed a public session event: %v", err)
	}
	if _, _, err := store.HarnessTurnTask(ctx, ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old execution checkpoint was carried forward: %v", err)
	}
	var seededData string
	if err := database.QueryRowContext(ctx, `SELECT message_data FROM harness_conversation_history WHERE session_uuid = $1 AND message_id = $2`,
		ref.SessionUUID, existing.ID).Scan(&seededData); err != nil || seededData != `{"kind":"user","text":"existing history"}` {
		t.Fatalf("seeded history = %q, %v", seededData, err)
	}
}

func TestHarnessConversationHistoryColumnsMigrationPostgres(t *testing.T) {
	address := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if address == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, migrations := newIsolatedMigrationTestDatabase(t, address)
	if _, err := migrations.UpTo(ctx, 169); err != nil {
		t.Fatal(err)
	}
	scope := harnessConversationScope{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SessionUUID: uuid.NewString()}
	execClaimTest(t, ctx, database, `INSERT INTO harness_conversation_history (
		external_id, organization_uuid, workspace_uuid, session_uuid, thread_uuid, message_order, message_id, message_data
	) VALUES ('old_second', $1, $2, $3, $3, 2, 'second', '{"kind":"assistant","text":"second"}'),
	         ('old_first', $1, $2, $3, $3, 1, 'first', '{"kind":"user","text":"first"}')`,
		scope.OrganizationUUID, scope.WorkspaceUUID, scope.SessionUUID)
	if _, err := migrations.UpTo(ctx, 170); err != nil {
		t.Fatal(err)
	}

	var oldColumns int
	err := database.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'harness_conversation_history'
		AND column_name IN ('uuid', 'external_id', 'message_order')`).Scan(&oldColumns)
	if err != nil || oldColumns != 0 {
		t.Fatalf("legacy history columns = %d, %v", oldColumns, err)
	}
	rows, err := database.QueryContext(ctx, `SELECT message_data FROM harness_conversation_history
		WHERE organization_uuid = $1 AND workspace_uuid = $2 AND session_uuid = $3 AND thread_uuid = $3
		ORDER BY message_seq ASC`,
		scope.OrganizationUUID, scope.WorkspaceUUID, scope.SessionUUID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var history []harness.Message
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		message, err := decodeHarnessMessage(raw)
		if err != nil {
			t.Fatal(err)
		}
		history = append(history, message)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	expected := []harness.Message{harness.UserMessage{Text: "first"}, harness.TextAssistantMessage("second")}
	if !reflect.DeepEqual(history, expected) {
		t.Fatalf("history after migration = %+v, want %+v", history, expected)
	}

	if _, err := migrations.DownTo(ctx, 169); err != nil {
		t.Fatal(err)
	}
	var restored int
	err = database.QueryRowContext(ctx, `SELECT COUNT(*) FROM harness_conversation_history
		WHERE uuid IS NOT NULL AND external_id LIKE 'hmsg_%' AND message_order IN (1, 2)`).Scan(&restored)
	if err != nil || restored != 2 {
		t.Fatalf("history after rollback = %d, %v", restored, err)
	}
}

func TestHarnessConversationThreadAndSummaryMigrationPostgres(t *testing.T) {
	address := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if address == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, migrations := newIsolatedMigrationTestDatabase(t, address)
	if _, err := migrations.UpTo(ctx, 170); err != nil {
		t.Fatal(err)
	}
	ref := HarnessTurnRef{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SessionUUID: uuid.NewString()}
	root, child := harness.ThreadID(ref.SessionUUID), harness.ThreadID(uuid.NewString())
	execClaimTest(t, ctx, database, `INSERT INTO harness_thread_hierarchy (
		uuid, external_id, organization_uuid, workspace_uuid, session_uuid, root_thread_uuid, parent_thread_uuid, spawn_message_order, spawn_tool_call_id
	) VALUES ($3, 'old_root', $1, $2, $3, $3, NULL, NULL, NULL),
	         ($4, 'old_child', $1, $2, $3, $3, $3, 2, 'spawn')`, ref.OrganizationUUID, ref.WorkspaceUUID, ref.SessionUUID, string(child))
	execClaimTest(t, ctx, database, `INSERT INTO harness_compaction_summaries (
		external_id, organization_uuid, workspace_uuid, session_uuid, thread_uuid, up_to_order, summary
	) VALUES ('old_summary', $1, $2, $3, $3, 2, 'prefix')`, ref.OrganizationUUID, ref.WorkspaceUUID, ref.SessionUUID)
	execClaimTest(t, ctx, database, `INSERT INTO harness_conversation_history (
		organization_uuid, workspace_uuid, session_uuid, thread_uuid, message_seq, message_id, message_data
	) VALUES ($1, $2, $3, $4, 1, 'leaf', '{"kind":"user","text":"leaf"}')`, ref.OrganizationUUID, ref.WorkspaceUUID, ref.SessionUUID, string(child))
	if _, err := migrations.UpTo(ctx, 171); err != nil {
		t.Fatal(err)
	}

	var oldColumns int
	err := database.QueryRowContext(ctx, `SELECT count(*) FROM information_schema.columns
		WHERE table_schema = current_schema() AND (
			(table_name = 'harness_thread_hierarchy' AND column_name IN ('uuid', 'external_id', 'spawn_message_order')) OR
			(table_name = 'harness_compaction_summaries' AND column_name IN ('uuid', 'external_id', 'up_to_order'))
		)`).Scan(&oldColumns)
	if err != nil || oldColumns != 0 {
		t.Fatalf("legacy thread and summary columns = %d, %v", oldColumns, err)
	}
	store := (&DB{mapperDB: yourbatis.NewDB(database, yourbatis.DialectPostgres)}).HarnessConversation(HarnessTurnLease{Ref: ref})
	info, err := store.GetThreadParentInfo(ctx, child)
	if err != nil || info == nil || info.ThreadID != root || info.ToolCallID != "spawn" {
		t.Fatalf("parent after migration = %+v, %v", info, err)
	}
	history, _, err := store.LoadHistory(ctx, child)
	want := []harness.Message{harness.UserMessage{Text: "leaf"}}
	if err != nil || !reflect.DeepEqual(history, want) {
		t.Fatalf("child history after migration = %+v, %v", history, err)
	}

	if _, err := migrations.DownTo(ctx, 170); err != nil {
		t.Fatal(err)
	}
	var threadRestored, summaryRestored bool
	err = database.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM harness_thread_hierarchy WHERE uuid = $1 AND root_thread_uuid = $2 AND parent_thread_uuid = $2
			AND external_id = 'hthr_' || uuid AND spawn_message_order = 2),
		EXISTS (SELECT 1 FROM harness_compaction_summaries WHERE uuid IS NOT NULL AND external_id LIKE 'hsum_%'
			AND thread_uuid = $2 AND up_to_order = 2 AND summary = 'prefix')`, string(child), string(root)).Scan(&threadRestored, &summaryRestored)
	if err != nil || !threadRestored || !summaryRestored {
		t.Fatalf("thread and summary after rollback = %v, %v, %v", threadRestored, summaryRestored, err)
	}
}

func TestHarnessHistoryImmutableGuardPostgres(t *testing.T) {
	ctx, pg, database := newCodeSessionClaimTestStore(t)
	ref := HarnessTurnRef{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SessionUUID: uuid.NewString()}
	store := database.HarnessConversation(HarnessTurnLease{Ref: ref})
	thread := harness.ThreadID(ref.SessionUUID)
	appendText := func(text string) {
		t.Helper()
		if err := store.AppendMessages(ctx, thread, []harness.MessageWithID{{ID: text, Message: harness.UserMessage{Text: text}}}); err != nil {
			t.Fatal(err)
		}
	}
	appendText("old")
	appendText("tail")
	wm, err := store.LoadWatermark(ctx, thread)
	if err != nil || wm.TailSeq != 2 || wm.CheckpointSeq != 0 || wm.CompactedThroughSeq != 0 {
		t.Fatalf("watermark %+v, %v", wm, err)
	}
	data, err := EncodeHarnessConversationMessage(harness.UserMessage{Text: "replacement"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.ExecContext(ctx, `UPDATE harness_conversation_history SET entry_data=$2 WHERE session_uuid=$1 AND entry_seq=1`, ref.SessionUUID, data); err == nil {
		t.Fatal("expected BEFORE UPDATE trigger to reject mutation")
	}
	if _, err := pg.ExecContext(ctx, `DELETE FROM harness_conversation_history WHERE session_uuid=$1 AND entry_seq=1`, ref.SessionUUID); err == nil {
		t.Fatal("expected BEFORE DELETE trigger to reject individual deletion")
	}
	session := Session{UUID: ref.SessionUUID, OrganizationUUID: ref.OrganizationUUID, WorkspaceUUID: ref.WorkspaceUUID}
	if err := database.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		return deleteHarnessConversation(ctx, executor, session)
	}); err != nil {
		t.Fatalf("session-level deleteHarnessConversation failed: %v", err)
	}
}

func TestDiscardedMessageIDReusePostgres(t *testing.T) {
	ctx, pg, database := newCodeSessionClaimTestStore(t)
	first := seedHarnessToolInput(t, pg, uuid.NewString(), "sesn_discard_reuse", "sevt_discard_reuse")
	claim, err := database.ClaimHarnessTurn(ctx, first, HarnessTurnDelivery{}, "w1", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	thread := harness.ThreadID(first.SessionUUID)
	conv := database.HarnessConversation(claim.Lease)
	msg := harness.MessageWithID{ID: "reused-id", Message: harness.UserMessage{Text: "discarded input"}}
	if err := conv.AppendMessages(ctx, thread, []harness.MessageWithID{msg}); err != nil {
		t.Fatal(err)
	}
	if err := conv.AppendMessages(ctx, thread, []harness.MessageWithID{msg}); err != nil {
		t.Fatalf("idempotent active retry failed: %v", err)
	}
	if err := database.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		key := harnessThreadKey{Scope: harnessConversationScope{OrganizationUUID: first.OrganizationUUID, WorkspaceUUID: first.WorkspaceUUID, SessionUUID: first.SessionUUID}, UUID: first.SessionUUID}
		state, err := lockHarnessThreadState(ctx, executor, key)
		if err != nil {
			return err
		}
		if err := discardUnvalidatedHarnessHistory(ctx, NewHarnessConversationMapper(executor), key, first.UUID, &state); err != nil {
			return err
		}
		return saveHarnessTransition(ctx, executor, key, state)
	}); err != nil {
		t.Fatal(err)
	}
	if visible, err := conv.HasMessageID(ctx, thread, "reused-id"); err != nil || visible {
		t.Fatalf("HasMessageID(discarded) = (%t, %v), want false", visible, err)
	}
	if present, err := conv.HasEntryID(ctx, thread, "reused-id"); err != nil || !present {
		t.Fatalf("HasEntryID(discarded) = (%t, %v), want true", present, err)
	}
	if err := conv.AppendMessages(ctx, thread, []harness.MessageWithID{{ID: "reused-id", Message: harness.UserMessage{Text: "reused input"}}}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("AppendMessages(reused discarded id) = %v, want ErrInvalidState", err)
	}
}

func TestCompactionPartialReplayCannotCorruptWatermarkPostgres(t *testing.T) {
	ctx, _, database := newCodeSessionClaimTestStore(t)
	ref := HarnessTurnRef{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SessionUUID: uuid.NewString()}
	conv := database.HarnessConversation(HarnessTurnLease{Ref: ref})
	thread := harness.ThreadID(ref.SessionUUID)
	if err := conv.AppendMessages(ctx, thread, []harness.MessageWithID{
		{ID: "m1", Message: harness.UserMessage{Text: "u1"}},
		{ID: "m2", Message: harness.TextAssistantMessage("a1")},
		{ID: "m3", Message: harness.UserMessage{Text: "u2"}},
	}); err != nil {
		t.Fatal(err)
	}
	key := harnessThreadKey{Scope: harnessConversationScope{OrganizationUUID: ref.OrganizationUUID, WorkspaceUUID: ref.WorkspaceUUID, SessionUUID: ref.SessionUUID}, UUID: ref.SessionUUID}
	prunes := []harness.ToolPruneTarget{{EntrySeq: 3, CallID: "call-1", HeadChars: 10, TailChars: 10}}
	runCommitWithPrunes := func(summary string, targetPrunes []harness.ToolPruneTarget) (int64, error) {
		var cpSeq int64
		err := database.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
			state, err := lockHarnessThreadState(ctx, executor, key)
			if err != nil {
				return err
			}
			seq, err := appendCompactionCheckpointTx(ctx, executor, key, nil, &state, "cmp-1", summary, 2, targetPrunes, false)
			if err != nil {
				return err
			}
			cpSeq = seq
			return nil
		})
		return cpSeq, err
	}
	seq1, err := runCommitWithPrunes("summary v1", prunes)
	if err != nil || seq1 != 4 {
		t.Fatalf("first checkpoint seq = (%d, %v), want (4, nil)", seq1, err)
	}
	seq2, err := runCommitWithPrunes("summary v1", prunes)
	if err != nil || seq2 != 4 {
		t.Fatalf("idempotent replay checkpoint seq = (%d, %v), want (4, nil)", seq2, err)
	}
	if _, err := runCommitWithPrunes("summary mutated", prunes); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("conflicting compaction replay = %v, want ErrInvalidState", err)
	}
	if _, err := runCommitWithPrunes("summary v1", []harness.ToolPruneTarget{{EntrySeq: 3, CallID: "call-1", HeadChars: 5, TailChars: 5}}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("conflicting tool_prune replay = %v, want ErrInvalidState", err)
	}
	if _, err := runCommitWithPrunes("summary v1", nil); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("missing tool_prune replay = %v, want ErrInvalidState", err)
	}
	wm, err := conv.LoadWatermark(ctx, thread)
	if err != nil || wm.CheckpointSeq != 4 || wm.CompactedThroughSeq != 2 || wm.TailSeq != 5 {
		t.Fatalf("watermark = %+v, %v", wm, err)
	}
}

func TestLatestMessageAtMatchesPersistedTimestampPostgres(t *testing.T) {
	ctx, pg, database := newCodeSessionClaimTestStore(t)
	ref := HarnessTurnRef{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SessionUUID: uuid.NewString()}
	conv := database.HarnessConversation(HarnessTurnLease{Ref: ref})
	thread := harness.ThreadID(ref.SessionUUID)
	if err := conv.AppendMessages(ctx, thread, []harness.MessageWithID{{ID: "m1", Message: harness.UserMessage{Text: "hello"}}}); err != nil {
		t.Fatal(err)
	}
	wm, err := conv.LoadWatermark(ctx, thread)
	if err != nil || wm.LatestMessageAt == nil {
		t.Fatalf("watermark = %+v, %v", wm, err)
	}
	var createdAt time.Time
	if err := pg.QueryRowContext(ctx, `SELECT created_at FROM harness_conversation_history WHERE session_uuid = $1 AND entry_seq = 1`, ref.SessionUUID).Scan(&createdAt); err != nil {
		t.Fatal(err)
	}
	if !wm.LatestMessageAt.Equal(createdAt) {
		t.Fatalf("watermark LatestMessageAt = %v, want row created_at = %v", wm.LatestMessageAt, createdAt)
	}
	if err := conv.RecordToolPrunes(ctx, thread, []harness.ToolPruneTarget{{EntrySeq: 1, CallID: "c1", HeadChars: 4, TailChars: 4}}); err != nil {
		t.Fatal(err)
	}
	wmAfterPrune, err := conv.LoadWatermark(ctx, thread)
	if err != nil || wmAfterPrune.LatestMessageAt == nil || !wmAfterPrune.LatestMessageAt.Equal(createdAt) {
		t.Fatalf("watermark after prune = %+v, want LatestMessageAt=%v, err=%v", wmAfterPrune, createdAt, err)
	}
}

func TestHarnessHistoryUpToBeforeCheckpointPostgres(t *testing.T) {
	ctx, _, database := newCodeSessionClaimTestStore(t)
	ref := HarnessTurnRef{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SessionUUID: uuid.NewString()}
	conv := database.HarnessConversation(HarnessTurnLease{Ref: ref})
	thread := harness.ThreadID(ref.SessionUUID)
	m1 := harness.UserMessage{Text: "one"}
	m2 := harness.TextAssistantMessage("two")
	m3 := harness.UserMessage{Text: "three"}
	if err := conv.AppendMessages(ctx, thread, []harness.MessageWithID{
		{ID: "m1", Message: m1},
		{ID: "m2", Message: m2},
		{ID: "m3", Message: m3},
	}); err != nil {
		t.Fatal(err)
	}
	if err := conv.SaveCompactionSummary(ctx, thread, "sum-1-2", 2); err != nil {
		t.Fatal(err)
	}
	one := int64(1)
	two := int64(2)
	before, err := conv.LoadHistoryUpTo(ctx, thread, nil, &two)
	if err != nil || !reflect.DeepEqual(before, []harness.Message{m1, m2}) {
		t.Fatalf("LoadHistoryUpTo(&2) = %+v, %v", before, err)
	}
	current, _, err := conv.LoadHistory(ctx, thread)
	if err != nil || len(current) != 2 || !reflect.DeepEqual(current[1], m3) {
		t.Fatalf("LoadHistory = %+v, %v", current, err)
	}
	if gotOne, err := conv.LoadLatestCompactionSummaryUpTo(ctx, thread, &one); err != nil || gotOne != nil {
		t.Fatalf("LoadLatestCompactionSummaryUpTo(&1) = %+v, %v", gotOne, err)
	}
	gotTwo, err := conv.LoadLatestCompactionSummaryUpTo(ctx, thread, &two)
	if err != nil || gotTwo == nil || gotTwo.Summary != "sum-1-2" || gotTwo.UpToOrder != 2 {
		t.Fatalf("LoadLatestCompactionSummaryUpTo(&2) = %+v, %v", gotTwo, err)
	}
}

func TestHarnessInterruptedTransitionReplayPostgres(t *testing.T) {
	ctx, _, database := newCodeSessionClaimTestStore(t)
	ref := HarnessTurnRef{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SessionUUID: uuid.NewString(), UUID: uuid.NewString()}
	store := database.HarnessConversation(HarnessTurnLease{Ref: ref})
	root := harness.ThreadID(ref.SessionUUID)
	key := store.key(root)
	first := harness.MessageWithID{ID: "first", Message: harness.UserMessage{Text: "first"}}
	second := harness.MessageWithID{ID: "second", Message: harness.UserMessage{Text: "second"}}
	if err := store.AppendMessages(ctx, root, []harness.MessageWithID{first}); err != nil {
		t.Fatal(err)
	}
	save := func(rollback bool) error {
		return database.mapperDB.Transaction(ctx, func(tx yourbatis.Executor) error {
			state, err := lockHarnessThreadState(ctx, tx, key)
			if err != nil {
				return err
			}
			state.Version++
			if err := saveInterruptedMessages(ctx, tx, key, ref.UUID, state, []harness.MessageWithID{first, second, second}); err != nil {
				return err
			}
			if rollback {
				return ErrInvalidState
			}
			return nil
		})
	}
	if err := save(true); !errors.Is(err, ErrInvalidState) {
		t.Fatal(err)
	}
	if found, err := store.HasMessageID(ctx, root, second.ID); err != nil || found {
		t.Fatalf("rollback found=%v err=%v", found, err)
	}
	var last time.Time
	for i := 0; i < 2; i++ {
		if err := save(false); err != nil {
			t.Fatal(err)
		}
		state, err := lockHarnessThreadState(ctx, database.mapperDB, key)
		if err != nil || state.TailSeq != 2 || state.Version != uint64(i+2) || state.LatestMessageAt == nil {
			t.Fatalf("tail=%d version=%d err=%v", state.TailSeq, state.Version, err)
		}
		if i > 0 && !last.Equal(*state.LatestMessageAt) {
			t.Fatal("replay advanced latest message time")
		}
		last = *state.LatestMessageAt
	}
}
