//go:build integration

package db

import (
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/yourbatis"
)

func TestHarnessTurnQueueDispatchGateAndTerminalCleanupPostgres(t *testing.T) {
	ctx, database, store, first := newHarnessControlInput(t)
	otherSession := first
	otherSession.SessionUUID = uuid.NewString()
	otherSession.ThreadUUID = otherSession.SessionUUID
	if _, found, err := store.FindHarnessTurn(ctx, otherSession); err != nil || found {
		t.Fatalf("lookup crossed the session boundary: %t, %v", found, err)
	}
	if err := store.MarkHarnessTurnPublished(ctx, otherSession); err != nil {
		t.Fatal(err)
	}

	second := appendHarnessTestInput(t, store, first.SessionUUID, harnessControlSessionID, "sevt_harness_second")

	execClaimTest(t, ctx, database, `UPDATE code_sessions SET status = 'initializing' WHERE session_uuid = $1`, first.SessionUUID)
	if pending, err := store.ListDispatchableHarnessTurns(ctx, 64); err != nil || len(pending) != 0 {
		t.Fatalf("background publisher selected an initializing session: %d, %v", len(pending), err)
	}
	execClaimTest(t, ctx, database, `UPDATE code_sessions SET status = 'active' WHERE session_uuid = $1`, first.SessionUUID)

	pending, err := store.ListDispatchableHarnessTurns(ctx, 64)
	if err != nil || len(pending) != 1 || pending[0].Ref != first || pending[0].Message.Text != "read" || !pending[0].PendingPublication() {
		t.Fatalf("dispatch gate did not select only head turn: %+v, %v", pending, err)
	}
	if _, found, err := store.FindDispatchableHarnessTurn(ctx, second); err != nil || found {
		t.Fatalf("second queued turn bypassed head gate: %t, %v", found, err)
	}
	head, found, err := store.FindDispatchableHarnessTurn(ctx, first)
	if err != nil || !found || head.Ref != first {
		t.Fatalf("head turn not dispatchable: %+v, %t, %v", head, found, err)
	}
	if err := store.MarkHarnessTurnPublished(ctx, first); err != nil {
		t.Fatal(err)
	}
	turn, found, err := store.FindHarnessTurn(ctx, first)
	if err != nil || !found || turn.State != harnessTurnQueued || turn.PublishedAt == nil {
		t.Fatalf("publication changed queue membership: %+v, %t, %v", turn, found, err)
	}
	if pending, err := store.ListDispatchableHarnessTurns(ctx, 64); err != nil || len(pending) != 0 {
		t.Fatalf("second turn became dispatchable before head turn settled: %+v, %v", pending, err)
	}

	subThread := uuid.NewString()
	subRef := HarnessTurnRef{
		UUID:             uuid.NewString(),
		OrganizationUUID: first.OrganizationUUID,
		WorkspaceUUID:    first.WorkspaceUUID,
		SessionUUID:      first.SessionUUID,
		ThreadUUID:       subThread,
	}
	if err := NewHarnessTurnMapper(store.mapperDB).Insert(ctx, harnessTurnInsertParams{
		Ref:                subRef,
		ParentTurnUUID:     &first.UUID,
		DelegationToolUUID: &subRef.UUID,
		InputMessage:       `{"text":"subagent work"}`,
		CreatedAt:          time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if subPending, err := store.ListSessionDispatchableHarnessTurns(ctx, first, 64); err != nil || len(subPending) != 1 || subPending[0].Ref != subRef {
		t.Fatalf("child thread turn should be independently dispatchable: %+v, %v", subPending, err)
	}
	if err := NewHarnessTurnMapper(store.mapperDB).Delete(ctx, subRef); err != nil {
		t.Fatal(err)
	}

	claim, err := store.ClaimHarnessTurn(ctx, first, HarnessTurnDelivery{}, "claimed", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if claim.TurnNumber != 1 {
		t.Fatalf("first claim TurnNumber = %d, want 1", claim.TurnNumber)
	}
	turn, found, err = store.FindHarnessTurn(ctx, first)
	if err != nil || !found || turn.State != harnessTurnClaimed {
		t.Fatalf("claim did not advance queue state: %q, %t, %v", turn.State, found, err)
	}
	if pending, err := store.ListDispatchableHarnessTurns(ctx, 64); err != nil || len(pending) != 0 {
		t.Fatalf("second turn became dispatchable while first turn is running: %+v, %v", pending, err)
	}

	if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	reply := SessionEvent{
		UUID: uuid.NewString(), ExternalID: "sevt_harness_reply", EventType: "agent.message",
		CreatedAt: now, ProcessedAt: now, Payload: json.RawMessage(`{"content":[{"type":"text","text":"done"}]}`),
	}
	if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelEnd, []SessionEvent{reply}, &HarnessModelCompletion{
		UserText: "read", Message: harness.AssistantMessage{Text: "done"},
	}); err != nil {
		t.Fatal(err)
	}
	var revoked bool
	if err := database.QueryRowContext(ctx, `SELECT lease_token_hash IS NULL AND lease_expires_at IS NULL
 FROM harness_thread_state WHERE session_uuid=$1 AND thread_uuid=$2`, first.SessionUUID, first.ThreadUUID).Scan(&revoked); err != nil || !revoked {
		t.Fatalf("model lease revoked = %t, %v", revoked, err)
	}
	if _, found, err := store.FindHarnessTurn(ctx, first); err != nil || found {
		t.Fatalf("completed turn was not removed from harness_turns: %t, %v", found, err)
	}
	nextPending, err := store.ListSessionDispatchableHarnessTurns(ctx, first, 64)
	if err != nil || len(nextPending) != 1 || nextPending[0].Ref != second {
		t.Fatalf("second turn did not become dispatchable after first turn completed: %+v, %v", nextPending, err)
	}
	secondClaim, err := store.ClaimHarnessTurn(ctx, second, HarnessTurnDelivery{}, "claimed-second", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if secondClaim.TurnNumber != 2 {
		t.Fatalf("second claim TurnNumber = %d, want 2", secondClaim.TurnNumber)
	}
}

func TestHarnessArchiveChildThreadDoesNotRetireSessionOrClearRootTurnPostgres(t *testing.T) {
	ctx, database, store, rootTurn := newHarnessControlInput(t)
	if err := store.MarkHarnessTurnPublished(ctx, rootTurn); err != nil {
		t.Fatal(err)
	}
	var primaryUUID string
	if err := database.QueryRowContext(ctx, `SELECT uuid FROM session_threads WHERE external_id = 'sthr_harness'`).Scan(&primaryUUID); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `INSERT INTO session_threads (external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, parent_thread_uuid, agent_snapshot, status)
	    VALUES ('sthr_harness_child', $1, $2, $3, $4, $5, '{}', 'idle')`,
		rootTurn.OrganizationUUID, rootTurn.WorkspaceUUID, rootTurn.SessionUUID, harnessControlSessionID, primaryUUID)

	for attempt := range 2 {
		_, removal, _, err := store.ArchiveSessionThread(ctx, rootTurn.WorkspaceUUID, harnessControlSessionID, "sthr_harness_child")
		if err != nil {
			t.Fatalf("attempt %d archive child thread: %v", attempt, err)
		}
		if removal.SessionRetired {
			t.Fatalf("attempt %d archiving child thread unexpectedly retired whole session", attempt)
		}
	}
	turn, found, err := store.FindHarnessTurn(ctx, rootTurn)
	if err != nil || !found || turn.State != harnessTurnQueued || turn.PublishedAt == nil {
		t.Fatalf("root published turn lost after child thread archive: %+v, %t, %v", turn, found, err)
	}
	if _, err := store.ClaimHarnessTurn(ctx, rootTurn, HarnessTurnDelivery{}, "claim-after-child-archive", time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("root turn could not be claimed after child thread archive: %v", err)
	}
}

func TestHarnessDeleteRunningSessionRejectedPostgres(t *testing.T) {
	ctx, database, store, rootTurn := newHarnessControlInput(t)
	execClaimTest(t, ctx, database, `UPDATE sessions SET status = 'running' WHERE uuid = $1`, rootTurn.SessionUUID)
	if _, err := store.DeleteSession(ctx, rootTurn.WorkspaceUUID, harnessControlSessionID); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("DeleteSession(running) error = %v, want ErrInvalidState", err)
	}
	session, found, err := store.GetSession(ctx, rootTurn.WorkspaceUUID, harnessControlSessionID)
	if err != nil || !found || session.Status != "running" {
		t.Fatalf("running session was mutated after rejected delete: %+v, %t, %v", session, found, err)
	}
	execClaimTest(t, ctx, database, `UPDATE sessions SET status = 'idle' WHERE uuid = $1`, rootTurn.SessionUUID)
	if _, err := store.DeleteSession(ctx, rootTurn.WorkspaceUUID, harnessControlSessionID); err != nil {
		t.Fatalf("DeleteSession(idle) error = %v, want nil", err)
	}
}

func TestHarnessTurnQueueRollbackPostgres(t *testing.T) {
	ctx, _, store, baseline := newHarnessControlInput(t)
	ref := baseline
	ref.UUID = uuid.NewString()
	event := SessionEvent{
		UUID: ref.UUID, ExternalID: "sevt_rolled_back", EventType: "user.message", CreatedAt: time.Now().UTC(),
		Payload: json.RawMessage(`{"content":[{"type":"text","text":"rollback"}]}`),
	}
	if _, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{event, event}, nil, nil, nil); err == nil {
		t.Fatal("duplicate event did not fail its transaction")
	}
	if _, found, err := store.FindHarnessTurn(ctx, ref); err != nil || found {
		t.Fatalf("rolled-back event left an internal turn: %t, %v", found, err)
	}
	if _, err := store.GetSessionEvent(ctx, ref.WorkspaceUUID, harnessControlSessionID, event.ExternalID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rolled-back event appeared in history: %v", err)
	}
}

func TestHarnessTurnQueueMigrationPostgres(t *testing.T) {
	url := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, provider := newIsolatedMigrationTestDatabase(t, url)
	if _, err := provider.UpTo(ctx, 177); err != nil {
		t.Fatal(err)
	}
	seedClaimCodeSession(t, ctx, database, 1, sessioncontract.CloudHarnessRuntime, "running")
	sessionUUID := "53000000-0000-0000-0001-000000000001"
	execClaimTest(t, ctx, database, `UPDATE sessions SET execution_runtime = 'cloud_harness' WHERE uuid = $1`, sessionUUID)
	active := seedHarnessToolInput(t, database, sessionUUID, harnessControlSessionID, "sevt_old_active")
	active.ThreadUUID = sessionUUID
	queued := seedHarnessToolInput(t, database, sessionUUID, harnessControlSessionID, "sevt_old_queued")
	queued.ThreadUUID = sessionUUID
	execClaimTest(t, ctx, database, `UPDATE session_events SET processed_at = now() WHERE uuid = $1`, active.UUID)
	execClaimTest(t, ctx, database, `INSERT INTO harness_thread_state (organization_uuid, workspace_uuid, session_uuid, thread_uuid, execution_input_uuid, execution)
	    VALUES ($1, $2, $3, $3, $4, '{"state":"pending","worker_epoch":0,"attempts":0,"task_kind":""}')`,
		active.OrganizationUUID, active.WorkspaceUUID, sessionUUID, active.UUID)
	if _, err := provider.UpTo(ctx, 187); err != nil {
		t.Fatal(err)
	}
	store := &DB{mapperDB: yourbatis.NewDB(database, yourbatis.DialectPostgres)}
	for _, check := range []struct {
		ref   HarnessTurnRef
		state string
	}{{active, harnessTurnClaimed}, {queued, harnessTurnQueued}} {
		turn, found, err := store.FindHarnessTurn(ctx, check.ref)
		if err != nil || !found || turn.State != check.state || turn.Ref.ThreadUUID != sessionUUID {
			t.Fatalf("migration turn %s = %+v, %t, %v", check.ref.UUID, turn, found, err)
		}
		message, err := sessioncontract.ParseHarnessUserInput(turn.Message.LegacyEvent)
		if err != nil || message.Text != "read" {
			t.Fatalf("migration lost turn text: %v", err)
		}
	}
}

func TestAppendSessionUserEventsSingleTxHarnessDispatchAndHandoffPostgres(t *testing.T) {
	ctx, database, store, first := newHarnessControlInput(t)
	if err := NewHarnessTurnMapper(store.mapperDB).Delete(ctx, first); err != nil {
		t.Fatal(err)
	}
	session, found, err := store.GetSession(ctx, first.WorkspaceUUID, harnessControlSessionID)
	if err != nil || !found {
		t.Fatalf("load session: %t, %v", found, err)
	}

	turn1UUID := uuid.NewString()
	req1 := SessionInputRequest{Key: "idem-fast-1", Fingerprint: "fp-1"}
	event1 := SessionEvent{
		UUID:       turn1UUID,
		ExternalID: "sevt_fast_tx_1",
		EventType:  "user.message",
		CreatedAt:  time.Now().UTC(),
		Payload:    json.RawMessage(`{"id":"sevt_fast_tx_1","type":"user.message","content":[{"type":"text","text":"turn one"}]}`),
	}
	changes1, err := store.AppendSessionUserEvents(ctx, first.WorkspaceUUID, harnessControlSessionID, []SessionEvent{event1}, nil, &req1, nil)
	if err != nil {
		t.Fatalf("AppendSessionUserEvents turn1: %v", err)
	}
	if !changes1.HarnessEvaluated || !changes1.HarnessActive || !changes1.InputHandoffCompleted {
		t.Fatalf("unexpected changes1 flags: %+v", changes1)
	}
	if len(changes1.DispatchableHarnessTurns) != 1 || changes1.DispatchableHarnessTurns[0].Ref.UUID != turn1UUID {
		t.Fatalf("unexpected dispatchable turns for head turn1: %+v", changes1.DispatchableHarnessTurns)
	}

	replayed, found, err := store.FindSessionInputRequest(ctx, session, req1)
	if err != nil || !found || !replayed.InputHandoffCompleted {
		t.Fatalf("expected atomic handoff_completed=true in single TX, got found=%t changes=%+v err=%v", found, replayed, err)
	}

	if err := store.MarkHarnessTurnPublished(ctx, changes1.DispatchableHarnessTurns[0].Ref); err != nil {
		t.Fatal(err)
	}

	turn2UUID := uuid.NewString()
	event2 := SessionEvent{
		UUID:       turn2UUID,
		ExternalID: "sevt_fast_tx_2",
		EventType:  "user.message",
		CreatedAt:  time.Now().UTC(),
		Payload:    json.RawMessage(`{"id":"sevt_fast_tx_2","type":"user.message","content":[{"type":"text","text":"turn two queued"}]}`),
	}
	changes2, err := store.AppendSessionUserEvents(ctx, first.WorkspaceUUID, harnessControlSessionID, []SessionEvent{event2}, nil, nil, nil)
	if err != nil {
		t.Fatalf("AppendSessionUserEvents turn2: %v", err)
	}
	if !changes2.HarnessEvaluated || !changes2.HarnessActive || len(changes2.DispatchableHarnessTurns) != 0 {
		t.Fatalf("queued turn2 must not be immediately dispatchable while turn1 is queued: %+v", changes2)
	}

	execClaimTest(t, ctx, database, `UPDATE code_sessions SET status = 'initializing' WHERE session_uuid = $1`, first.SessionUUID)
	turn3UUID := uuid.NewString()
	event3 := SessionEvent{
		UUID:       turn3UUID,
		ExternalID: "sevt_fast_tx_3",
		EventType:  "user.message",
		CreatedAt:  time.Now().UTC(),
		Payload:    json.RawMessage(`{"id":"sevt_fast_tx_3","type":"user.message","content":[{"type":"text","text":"turn three inactive"}]}`),
	}
	changes3, err := store.AppendSessionUserEvents(ctx, first.WorkspaceUUID, harnessControlSessionID, []SessionEvent{event3}, nil, nil, nil)
	if err != nil {
		t.Fatalf("AppendSessionUserEvents turn3: %v", err)
	}
	if !changes3.HarnessEvaluated || changes3.HarnessActive || len(changes3.DispatchableHarnessTurns) != 0 {
		t.Fatalf("initializing code_session must report HarnessActive=false: %+v", changes3)
	}
}

func TestHarnessThreadChecksPostgres(t *testing.T) {
	ctx, database, store, ref := newHarnessControlInput(t)
	primary, found, err := store.GetPrimarySessionThread(ctx, ref.WorkspaceUUID, harnessControlSessionID)
	if err != nil || !found {
		t.Fatal("missing primary", err)
	}
	childID := "sthr_active_child"
	execClaimTest(t, ctx, database, `INSERT INTO session_threads(external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,parent_thread_uuid,agent_snapshot,status)
 VALUES ($1,$2,$3,$4,$5,$6,'{}','rescheduling')`, childID, ref.OrganizationUUID, ref.WorkspaceUUID, ref.SessionUUID, harnessControlSessionID, primary.UUID)
	tx, err := store.mapperDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	session, err := lockSessionForEvents(ctx, NewSessionMapper(tx), ref.WorkspaceUUID, harnessControlSessionID)
	if err != nil {
		t.Fatal(err)
	}
	session.Status = "running"
	checks := eventThreadChecks{primaryStatus: primary.Status}
	child := SessionEvent{EventType: "session.thread_status_running", StatusThreadID: childID, ThreadExternalID: &childID}
	got, write, err := checks.prepareSessionEventTx(ctx, tx, &session, primary, child, nil)
	if err != nil || !write || got.ThreadUUID == nil || *got.ThreadUUID == primary.UUID {
		t.Fatalf("wrong child identity or status: %+v %v", got, err)
	}
	setIdle := func(id string) {
		n, err := NewSessionThreadMapper(tx).SetStatus(ctx, session.WorkspaceUUID, session.ExternalID, id, "idle")
		if err != nil || n != 1 {
			t.Fatal(id, n, err)
		}
	}
	setIdle(primary.ExternalID)
	for _, want := range []bool{false, true} {
		if want {
			setIdle(childID)
		}
		for _, kind := range []string{"session.usage", "session.status_idle"} {
			write, err := checks.shouldWriteSessionStatus(ctx, tx, session, primary, SessionEvent{EventType: kind})
			if err != nil || write != want {
				t.Fatalf("%s with all idle=%t: write=%t err=%v", kind, want, write, err)
			}
		}
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	restored, err := store.GetSessionThread(ctx, session.WorkspaceUUID, session.ExternalID, childID)
	if err != nil || restored.Status != "rescheduling" {
		t.Fatal("rollback did not restore child", restored.Status, err)
	}
}

func TestHarnessTurnPerSessionQueueLimitPostgres(t *testing.T) {
	ctx, _, store, first := newHarnessControlInput(t)
	mapper := NewHarnessTurnMapper(store.mapperDB)
	insertTurn := func(ref HarnessTurnRef) error {
		params := harnessTurnInsertParams{
			Ref:          ref,
			InputMessage: `{"text":"queued"}`,
			CreatedAt:    time.Now().UTC(),
		}
		if ref.ThreadUUID != ref.SessionUUID {
			params.ParentTurnUUID = &first.UUID
			params.DelegationToolUUID = &ref.UUID
		}
		return insertHarnessTurnCheckedTx(ctx, mapper, params)
	}

	refs := make([]HarnessTurnRef, 0, sessioncontract.HarnessMaxQueuedTurnsPerSession)
	refs = append(refs, first)
	for i := 1; i < sessioncontract.HarnessMaxQueuedTurnsPerSession; i++ {
		ref := first
		ref.UUID = uuid.NewString()
		if i%2 == 1 {
			ref.ThreadUUID = uuid.NewString()
		}
		if err := insertTurn(ref); err != nil {
			t.Fatalf("insertTurn #%d across mixed threads failed: %v", i+1, err)
		}
		refs = append(refs, ref)
	}

	overflowRoot := first
	overflowRoot.UUID = uuid.NewString()
	if err := insertTurn(overflowRoot); !errors.Is(err, ErrHarnessTurnQueueFull) {
		t.Fatalf("%dth root turn = %v, want ErrHarnessTurnQueueFull", sessioncontract.HarnessMaxQueuedTurnsPerSession+1, err)
	}

	overflowChild := first
	overflowChild.UUID = uuid.NewString()
	overflowChild.ThreadUUID = uuid.NewString()
	if err := insertTurn(overflowChild); !errors.Is(err, ErrHarnessTurnQueueFull) {
		t.Fatalf("%dth child turn = %v, want ErrHarnessTurnQueueFull", sessioncontract.HarnessMaxQueuedTurnsPerSession+1, err)
	}

	otherSession := first
	otherSession.UUID = uuid.NewString()
	otherSession.SessionUUID = uuid.NewString()
	otherSession.ThreadUUID = otherSession.SessionUUID
	if err := insertTurn(otherSession); err != nil {
		t.Fatalf("unrelated session blocked by first session queue: %v", err)
	}

	if err := mapper.Delete(ctx, refs[1]); err != nil {
		t.Fatal(err)
	}
	if err := insertTurn(overflowChild); err != nil {
		t.Fatalf("insertTurn after freeing 1 slot failed: %v", err)
	}
}

func TestHarnessInStepCompactionConfirmsTurnInputBeforeSpanPostgres(t *testing.T) {
	ctx, _, store, claim := newHarnessControlTurn(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	makeSpanEvent := func(id, eventType, payload string, at time.Time) SessionEvent {
		return SessionEvent{
			UUID:              uuid.NewString(),
			ExternalID:        id,
			OrganizationUUID:  claim.Lease.Ref.OrganizationUUID,
			WorkspaceUUID:     claim.Lease.Ref.WorkspaceUUID,
			SessionUUID:       claim.Lease.Ref.SessionUUID,
			SessionExternalID: claim.CodeSession.SessionExternalID,
			EventType:         eventType,
			Payload:           json.RawMessage(payload),
			CreatedAt:         at,
			ProcessedAt:       at,
		}
	}

	compStart := makeSpanEvent("sevt_compact_start", "span.model_request_start", `{"id":"sevt_compact_start","type":"span.model_request_start","model":"priced"}`, now)
	firstStored, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelThinking, []SessionEvent{compStart}, nil)
	if err != nil {
		t.Fatalf("RecordHarnessModelEvents compaction start: %v", err)
	}
	if len(firstStored) != 2 || firstStored[0].EventType != "user.message" || firstStored[1].EventType != "span.model_request_start" {
		t.Fatalf("compaction start stored = %+v, want [user.message span.model_request_start]", firstStored)
	}

	compEnd := makeSpanEvent("sevt_compact_start_end", "span.model_request_end", `{"id":"sevt_compact_start_end","type":"span.model_request_end","model_request_start_id":"sevt_compact_start","model":"priced"}`, now.Add(time.Millisecond))
	compEvent := makeSpanEvent("sevt_compact_done", "agent.thread_context_compacted", `{"id":"sevt_compact_done","type":"agent.thread_context_compacted"}`, now.Add(2*time.Millisecond))
	if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelThinking, []SessionEvent{compEnd, compEvent}, nil); err != nil {
		t.Fatalf("RecordHarnessModelEvents compaction end: %v", err)
	}

	turnStart := makeSpanEvent("sevt_turn_start", "span.model_request_start", `{"id":"sevt_turn_start","type":"span.model_request_start","model":"priced"}`, now.Add(3*time.Millisecond))
	secondStored, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelStart, []SessionEvent{turnStart}, nil)
	if err != nil {
		t.Fatalf("RecordHarnessModelEvents turn start: %v", err)
	}
	if len(secondStored) != 1 || secondStored[0].EventType != "span.model_request_start" {
		t.Fatalf("turn start stored = %+v, want single [span.model_request_start]", secondStored)
	}

	page, more, err := store.ListSessionEventsPage(ctx, ListSessionEventsPageParams{
		WorkspaceUUID:     claim.Lease.Ref.WorkspaceUUID,
		SessionExternalID: claim.CodeSession.SessionExternalID,
		ExcludePending:    true,
		Limit:             50,
		Order:             "asc",
	})
	if err != nil || more {
		t.Fatalf("ListSessionEventsPage = (len=%d, more=%t, err=%v)", len(page), more, err)
	}
	types := make([]string, 0, len(page))
	for _, ev := range page {
		types = append(types, ev.EventType)
	}
	want := []string{"user.message", "span.model_request_start", "span.model_request_end", "agent.thread_context_compacted", "span.model_request_start"}
	if len(types) != len(want) {
		t.Fatalf("history types = %v, want %v", types, want)
	}
	for i := range want {
		if types[i] != want[i] {
			t.Fatalf("history types[%d] = %q, want %q (all=%v)", i, types[i], want[i], types)
		}
	}
}
