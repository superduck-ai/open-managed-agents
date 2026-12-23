//go:build integration

package db

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/yourbatis"
)

func TestHarnessThreadStateRollbackPostgres(t *testing.T) {
	ctx, database, store, claim := newHarnessControlTurn(t)
	ref := claim.Lease.Ref
	thread := harness.ThreadID(ref.SessionUUID)
	conversation := store.HarnessConversation(claim.Lease)
	execClaimTest(t, ctx, database, `ALTER TABLE harness_thread_context ADD CHECK (version = 0)`)
	if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	var pgError *pgconn.PgError
	completion := &HarnessModelCompletion{UserText: "write then fail", Message: historyAssistant("not committed")}
	if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelEnd, nil, completion); !errors.As(err, &pgError) || pgError.Code != "23514" {
		t.Fatalf("expected a state constraint failure after appending history: %v", err)
	}
	state, err := store.HarnessTurnState(ctx, ref)
	if err != nil || state != "running" {
		t.Fatalf("execution state after rollback = %q, %v", state, err)
	}
	history, err := conversation.LoadHistoryUpTo(ctx, thread, nil, nil)
	if err != nil || len(history) != 0 {
		t.Fatalf("history after rollback = %+v, %v", history, err)
	}
}

func TestHarnessModelEndPersistsTokenAnchorAtomicallyPostgres(t *testing.T) {
	ctx, _, store, claim := newHarnessControlTurn(t)
	thread := harness.ThreadID(claim.Lease.Ref.SessionUUID)
	now := time.Now().UTC()
	if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	wantAnchor := &HarnessTokenAnchor{
		EnvelopeDigest:      "commit-digest-1",
		HasUsage:            true,
		InputTokens:         4200,
		OutputTokens:        300,
		AnchorSurfaceTokens: 1500,
		AnchorToolsTokens:   400,
	}
	reply := SessionEvent{
		UUID: uuid.NewString(), ExternalID: "sevt_anchor_reply", EventType: "agent.message",
		Payload:   json.RawMessage(`{"type":"agent.message","content":[{"type":"text","text":"world"}]}`),
		CreatedAt: now, ProcessedAt: now,
	}
	completion := &HarnessModelCompletion{
		UserText:    "hello",
		Message:     historyAssistant("world"),
		TokenAnchor: wantAnchor,
	}
	if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelEnd, []SessionEvent{reply}, completion); err != nil {
		t.Fatal(err)
	}
	stepState, err := store.HarnessState(claim.Lease).GetStepState(ctx, thread)
	if err != nil || stepState.TokenAnchor == nil || *stepState.TokenAnchor != *wantAnchor {
		t.Fatalf("persisted step state token anchor = %+v, want %+v, err=%v", stepState.TokenAnchor, wantAnchor, err)
	}
}

func TestHarnessCompactionCommitClearsTokenAnchorAndPrunesOffloadsAtomicallyPostgres(t *testing.T) {
	ctx, _, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref
	thread := harness.ThreadID(ref.SessionUUID)
	now := time.Now().UTC()
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	conv := store.HarnessConversation(initial.Lease)
	if err := conv.AppendMessages(ctx, thread, []harness.MessageWithID{
		{ID: "pre_msg_1", Message: harness.UserMessage{
			Source: harness.HumanUserMessageSource(), Text: "img",
			Blocks: []harness.UserContentBlock{{Type: "image", FileID: "f1"}},
		}},
		{ID: "pre_tool_1", Message: harness.ToolResult{CallID: "call_1", Text: strings.Repeat("tool output", 900)}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := conv.RecordImageOffloads(ctx, thread, []harness.ImageOffloadTarget{
		{EntrySeq: 1, MessageID: "pre_msg_1", ImageIndexes: []int{0}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := conv.RecordToolPrunes(ctx, thread, []harness.ToolPruneTarget{
		{EntrySeq: 2, MessageID: "pre_tool_1", Marker: harness.DefaultToolPruneMarker, PrunerVersion: harness.CurrentToolPruneVersion, CallID: "call_1", HeadChars: 4096, TailChars: 1024},
	}); err != nil {
		t.Fatal(err)
	}
	reply := SessionEvent{
		UUID: uuid.NewString(), ExternalID: "sevt_cmp_anchor_reply", EventType: "agent.message",
		Payload:   json.RawMessage(`{"type":"agent.message","content":[{"type":"text","text":"Final reply"}]}`),
		CreatedAt: now, ProcessedAt: now,
	}
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelEnd, []SessionEvent{reply}, &HarnessModelCompletion{
		Message:             historyAssistant("Final reply"),
		UserText:            "Original question",
		Compact:             true,
		PreCompactionTokens: 165_000,
		TokenAnchor: &HarnessTokenAnchor{
			EnvelopeDigest:      "pre-compact-digest",
			HasUsage:            true,
			InputTokens:         160_000,
			OutputTokens:        5_000,
			AnchorSurfaceTokens: 40_000,
		},
	}); err != nil {
		t.Fatal(err)
	}
	beforeCompaction, err := store.HarnessState(initial.Lease).GetStepState(ctx, thread)
	if err != nil || beforeCompaction.TokenAnchor == nil {
		t.Fatalf("before compaction step state = (%+v, %v)", beforeCompaction, err)
	}

	compactionClaim := claimNextHarnessTask(t, store, ref, HarnessCompactionTask)
	if _, err := store.RecordHarnessModelEvents(ctx, compactionClaim.Lease, compactionClaim.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, compactionClaim.Lease, compactionClaim.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
		CompactedThroughSeq: compactionClaim.Watermark.TailSeq,
		CompactionSummary:   "Compacted checkpoint summary",
	}); err != nil {
		t.Fatal(err)
	}
	afterCompaction, err := store.HarnessState(HarnessTurnLease{Ref: ref}).GetStepState(ctx, thread)
	if err != nil || afterCompaction.TokenAnchor != nil {
		t.Fatalf("after compaction step state = (%+v, %v), want nil TokenAnchor", afterCompaction, err)
	}
	wm, err := store.HarnessConversation(HarnessTurnLease{Ref: ref}).LoadWatermark(ctx, thread)
	if err != nil || wm.CheckpointSeq == 0 || wm.CompactedThroughSeq == 0 {
		t.Fatalf("watermark after compaction = (%+v, %v)", wm, err)
	}
}

func TestHarnessThreadStateRoundTripPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	var legacyColumns int
	err := database.QueryRowContext(ctx, `SELECT count(*) FROM information_schema.columns
		WHERE table_schema = current_schema() AND (table_name, column_name) IN
			(('harness_thread_state', 'active_subscriptions'), ('harness_thread_state', 'organization_uuid'), ('harness_thread_state', 'workspace_uuid'), ('harness_thread_hierarchy', 'is_subscription_event'), ('harness_thread_hierarchy', 'organization_uuid'), ('harness_thread_hierarchy', 'workspace_uuid'))`).Scan(&legacyColumns)
	if err != nil || legacyColumns != 0 {
		t.Fatalf("legacy subscription columns = %d, %v", legacyColumns, err)
	}
	ref := HarnessTurnRef{OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SessionUUID: uuid.NewString()}
	lease := HarnessTurnLease{Ref: ref}
	thread := harness.ThreadID(ref.SessionUUID)
	stateStore := store.HarnessState(lease)
	metadata := json.RawMessage(`{"note":"escaped\u0000value"}`)
	choice := harness.UserChoice{ID: "choose", Prompt: "Pick", Choices: []string{"one", "two"}}
	if err := stateStore.SetMetadata(ctx, thread, metadata); err != nil {
		t.Fatal(err)
	}
	if err := stateStore.AddPendingUserChoice(ctx, thread, choice); err != nil {
		t.Fatal(err)
	}
	reader := store.HarnessState(lease)
	if got, err := reader.GetMetadata(ctx, thread); err != nil || string(got) != string(metadata) {
		t.Fatalf("metadata = %s, %v", got, err)
	}
	if got, err := reader.GetPendingUserChoices(ctx, thread); err != nil || len(got) != 1 || got[0].ID != choice.ID || !slices.Equal(got[0].Choices, choice.Choices) {
		t.Fatalf("pending choices = %v, %v", got, err)
	}
	wantAnchor := &HarnessTokenAnchor{
		EnvelopeDigest:      "digest-1",
		HasUsage:            true,
		InputTokens:         1200,
		CachedInputTokens:   8000,
		CacheCreationTokens: 500,
		OutputTokens:        300,
		AnchorSurfaceTokens: 4500,
		AnchorToolsTokens:   900,
	}
	if err := stateStore.SetTokenAnchor(ctx, thread, wantAnchor); err != nil {
		t.Fatal(err)
	}
	gotAnchor, err := reader.GetTokenAnchor(ctx, thread)
	if err != nil || gotAnchor == nil || *gotAnchor != *wantAnchor {
		t.Fatalf("token anchor = %+v, want %+v, err=%v", gotAnchor, wantAnchor, err)
	}
	stepState, err := reader.GetStepState(ctx, thread)
	if err != nil || stepState.TokenAnchor == nil || *stepState.TokenAnchor != *wantAnchor {
		t.Fatalf("step state = %+v, err=%v", stepState, err)
	}
	if err := stateStore.SetTokenAnchor(ctx, thread, nil); err != nil {
		t.Fatal(err)
	}
	clearedAnchor, err := reader.GetTokenAnchor(ctx, thread)
	if err != nil || clearedAnchor != nil {
		t.Fatalf("cleared token anchor = %+v, err=%v", clearedAnchor, err)
	}
	session := Session{UUID: ref.SessionUUID, OrganizationUUID: ref.OrganizationUUID, WorkspaceUUID: ref.WorkspaceUUID}
	if err := store.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		return deleteHarnessConversation(ctx, executor, session)
	}); err != nil {
		t.Fatal(err)
	}
	var stateRows, contextRows, leaseRows, wakeRows int
	err = database.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM harness_thread_state WHERE session_uuid = $1),
		(SELECT count(*) FROM harness_thread_context WHERE session_uuid = $1),
		(SELECT count(*) FROM harness_thread_leases WHERE session_uuid = $1),
		(SELECT count(*) FROM harness_thread_wakes WHERE session_uuid = $1)`, ref.SessionUUID).Scan(&stateRows, &contextRows, &leaseRows, &wakeRows)
	if err != nil || stateRows != 0 || contextRows != 0 || leaseRows != 0 || wakeRows != 0 {
		t.Fatalf("rows after session removal: state=%d context=%d lease=%d wake=%d err=%v", stateRows, contextRows, leaseRows, wakeRows, err)
	}
}

func TestHarnessThreadStateSplitMigrationPostgres(t *testing.T) {
	address := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if address == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, migrations := newIsolatedMigrationTestDatabase(t, address)
	if _, err := migrations.UpTo(ctx, 171); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `INSERT INTO harness_thread_hierarchy
		(thread_uuid, organization_uuid, workspace_uuid, session_uuid, root_thread_uuid, state_data)
		VALUES ($3, $1, $2, $3, $3, '{"version":17,"metadata":{"discard":true},"processed_ids":{"old":{}}}')`,
		claimTestOrganization, claimTestWorkspace, uuid.NewString())

	if _, err := migrations.UpTo(ctx, 172); err != nil {
		t.Fatal(err)
	}
	var legacyColumn bool
	var rows int
	err := database.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema = current_schema()
			AND table_name = 'harness_thread_hierarchy' AND column_name = 'state_data'),
		(SELECT count(*) FROM harness_thread_state)`).Scan(&legacyColumn, &rows)
	if err != nil || legacyColumn || rows != 0 {
		t.Fatalf("state split backfilled old state or kept the old column: %v, %d, %v", legacyColumn, rows, err)
	}

	session := uuid.NewString()
	execClaimTest(t, ctx, database, `INSERT INTO harness_thread_state
		(organization_uuid, workspace_uuid, session_uuid, thread_uuid, processed_message_ids, version, pending)
		VALUES ($1, $2, $3, $3, '{"old":{}}', 3, '{"kind":"model"}')`, claimTestOrganization, claimTestWorkspace, session)
	if _, err := migrations.UpTo(ctx, 177); err != nil {
		t.Fatal(err)
	}
	var oldIDs bool
	var version int
	err = database.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM information_schema.columns WHERE table_schema = current_schema()
			AND table_name = 'harness_thread_state' AND column_name IN ('processed_message_ids', 'pending')
	), version FROM harness_thread_state WHERE session_uuid = $1`, session).Scan(&oldIDs, &version)
	if err != nil || oldIDs || version != 3 {
		t.Fatalf("thread state migrations changed thread state: %t, %d, %v", oldIDs, version, err)
	}
}
