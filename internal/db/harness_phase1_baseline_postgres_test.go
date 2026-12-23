//go:build integration

package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/yourbatis"
)

func percentileDuration(samples []time.Duration, pct int) time.Duration {
	if len(samples) == 0 {
		return 0
	}
	sorted := slices.Clone(samples)
	slices.Sort(sorted)
	idx := (len(sorted)*pct - 1) / 100
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func holdSessionRowLock(t *testing.T, ctx context.Context, database *sql.DB, workspaceUUID, sessionUUID string, hold time.Duration) (ready <-chan struct{}, done <-chan error) {
	t.Helper()
	readyCh := make(chan struct{})
	doneCh := make(chan error, 1)
	go func() {
		tx, err := database.BeginTx(ctx, nil)
		if err != nil {
			close(readyCh)
			doneCh <- err
			return
		}
		var locked string
		err = tx.QueryRowContext(ctx, `SELECT uuid FROM sessions WHERE workspace_uuid = $1 AND uuid = $2 FOR UPDATE`, workspaceUUID, sessionUUID).Scan(&locked)
		close(readyCh)
		if err != nil {
			_ = tx.Rollback()
			doneCh <- err
			return
		}
		time.Sleep(hold)
		doneCh <- tx.Rollback()
	}()
	return readyCh, doneCh
}

func spawnPhase1Subagents(t *testing.T, ctx context.Context, store *DB, parent HarnessTurnClaim, count int) []HarnessTurnRef {
	t.Helper()
	calls := make([]harness.ToolCall, count)
	for i := range count {
		calls[i] = harness.ToolCall{
			ID:        harness.ToolCallID(fmt.Sprintf("toolu_sub_%02d", i)),
			Name:      "subagent",
			Arguments: fmt.Sprintf(`{"description":"Worker %d","prompt":"Task %d"}`, i, i),
		}
	}
	if _, err := store.RecordHarnessModelEvents(ctx, parent.Lease, parent.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, parent.Lease, parent.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
		UserText: "Spawn subagents",
		Message:  toolCallAssistantMessage(calls...),
		Pending:  harness.ToolWork{Calls: calls},
	}); err != nil {
		t.Fatal(err)
	}
	ref := parent.Lease.Ref
	childRefs := make([]HarnessTurnRef, 0, count)
	for i := range count {
		toolClaim := claimHarnessSubagentTask(t, store, ref, HarnessToolTask)
		tool, err := store.ActiveHarnessTool(ctx, ref, toolClaim.Task.UUID, toolClaim.Lease.Epoch)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.StartHarnessSubagent(ctx, toolClaim.Lease, toolClaim.CodeSession, tool, HarnessDelegation{
			AgentSnapshot: json.RawMessage(fmt.Sprintf(`{"type":"inline","name":"Worker %d"}`, i)),
			Prompt:        fmt.Sprintf("Task %d", i),
		}); err != nil {
			t.Fatal(err)
		}
		turns, err := store.ListDispatchableHarnessTurns(ctx, 64)
		if err != nil {
			t.Fatal(err)
		}
		var matched *HarnessTurn
		for idx := range turns {
			if turns[idx].Ref.UUID == tool.UUID {
				matched = &turns[idx]
				break
			}
		}
		if matched == nil {
			t.Fatalf("missing child turn for tool %s", tool.UUID)
		}
		if err := store.MarkHarnessTurnPublished(ctx, matched.Ref); err != nil {
			t.Fatal(err)
		}
		childRefs = append(childRefs, matched.Ref)
	}
	return childRefs
}

func TestPhase1BaselineSubagentSessionLockContentionPostgres(t *testing.T) {
	ctx, database, store, parent := newHarnessControlTurn(t)
	database.SetMaxOpenConns(32)
	database.SetMaxIdleConns(32)

	const subagentCount = 12
	childRefs := spawnPhase1Subagents(t, ctx, store, parent, subagentCount)

	const lockHold = 120 * time.Millisecond
	ready, done := holdSessionRowLock(t, ctx, database, parent.Lease.Ref.WorkspaceUUID, parent.Lease.Ref.SessionUUID, lockHold)
	<-ready
	claimStart := time.Now()
	probeClaim, err := store.ClaimHarnessTurn(ctx, childRefs[0], HarnessTurnDelivery{FromTurnsQueue: true, InputUUID: childRefs[0].UUID}, "probe-claim-hash", time.Now().Add(time.Minute))
	claimWait := time.Since(claimStart)
	if holdErr := <-done; holdErr != nil {
		t.Fatal(holdErr)
	}
	if err != nil {
		t.Fatal(err)
	}

	ready, done = holdSessionRowLock(t, ctx, database, parent.Lease.Ref.WorkspaceUUID, parent.Lease.Ref.SessionUUID, lockHold)
	<-ready
	startModelBegin := time.Now()
	_, err = store.RecordHarnessModelEvents(ctx, probeClaim.Lease, probeClaim.CodeSession, HarnessModelStart, nil, nil)
	startModelWait := time.Since(startModelBegin)
	if holdErr := <-done; holdErr != nil {
		t.Fatal(holdErr)
	}
	if err != nil {
		t.Fatal(err)
	}

	t.Logf("[BASELINE][SubagentSessionLock] hold=%v claim_wait=%v model_start_wait=%v (blocked_on_sessions_for_update=%t)",
		lockHold, claimWait.Round(time.Millisecond), startModelWait.Round(time.Millisecond),
		claimWait >= lockHold/2 || startModelWait >= lockHold/2)

	remaining := childRefs[1:]
	latencies := make([]time.Duration, len(remaining))
	errs := make([]error, len(remaining))
	startBarrier := make(chan struct{})
	var wg sync.WaitGroup
	for i, childRef := range remaining {
		wg.Add(1)
		go func(idx int, ref HarnessTurnRef) {
			defer wg.Done()
			<-startBarrier
			t0 := time.Now()
			claim, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{FromTurnsQueue: true, InputUUID: ref.UUID}, fmt.Sprintf("sub-hash-%d", idx), time.Now().Add(time.Minute))
			if err != nil {
				errs[idx] = fmt.Errorf("claim: %w", err)
				return
			}
			if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelStart, nil, nil); err != nil {
				errs[idx] = fmt.Errorf("model_start: %w", err)
				return
			}
			toolCall := harness.ToolCall{ID: harness.ToolCallID(fmt.Sprintf("toolu_sub_read_%02d", idx)), Name: "Read", Arguments: `{"file_path":"/tmp/a"}`}
			toolUseEvent := SessionEvent{
				UUID:             uuid.NewString(),
				ExternalID:       fmt.Sprintf("sevt_sub_tool_use_%02d", idx),
				EventType:        "agent.tool_use",
				ThreadExternalID: &claim.Subagent.ExternalID,
				Payload:          json.RawMessage(fmt.Sprintf(`{"id":"sevt_sub_tool_use_%02d","type":"agent.tool_use","name":"Read","input":{"file_path":"/tmp/a"}}`, idx)),
				CreatedAt:        time.Now().UTC(),
				ProcessedAt:      time.Now().UTC(),
			}
			if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelEnd, []SessionEvent{toolUseEvent}, &HarnessModelCompletion{
				Message: harness.NewAssistantMessage([]harness.
					AssistantBlock{harness.
					ToolCallAssistantBlock(toolCall)}),

				Pending: harness.ToolWork{Calls: []harness.ToolCall{toolCall}},
			}); err != nil {
				errs[idx] = fmt.Errorf("model_end: %w", err)
				return
			}
			tools, err := store.ListHarnessTools(ctx, ref)
			if err != nil || len(tools) != 1 {
				errs[idx] = fmt.Errorf("list_tools: len=%d err=%v", len(tools), err)
				return
			}
			if _, err := store.SettleWaitingHarnessTool(ctx, harnessControlSessionID, ref, tools[0].UUID, sessioncontract.HarnessToolResult{Text: "ok"}, nil); err != nil {
				errs[idx] = fmt.Errorf("settle_tool: %w", err)
				return
			}
			latencies[idx] = time.Since(t0)
		}(i, childRef)
	}
	wallStart := time.Now()
	close(startBarrier)
	wg.Wait()
	wallElapsed := time.Since(wallStart)
	for i, err := range errs {
		if err != nil {
			t.Fatalf("subagent %d failed: %v", i, err)
		}
	}
	opsPerSec := float64(len(remaining)) / wallElapsed.Seconds()
	t.Logf("[BASELINE][ParallelSubagents] threads=%d wall=%v throughput=%.1f_subagents/s p50=%v p95=%v max=%v",
		len(remaining), wallElapsed.Round(time.Millisecond), opsPerSec,
		percentileDuration(latencies, 50).Round(time.Millisecond),
		percentileDuration(latencies, 95).Round(time.Millisecond),
		percentileDuration(latencies, 100).Round(time.Millisecond))
}

func TestPhase1BaselineActivityTriggerContentionPostgres(t *testing.T) {
	ctx, database, _, parent := newHarnessControlTurn(t)
	database.SetMaxOpenConns(32)
	database.SetMaxIdleConns(32)

	const threadCount = 12
	const pairsPerThread = 20
	sessionUUID := parent.Lease.Ref.SessionUUID
	wsUUID := parent.Lease.Ref.WorkspaceUUID
	orgUUID := parent.Lease.Ref.OrganizationUUID

	threadUUIDs := make([]string, threadCount)
	threadExts := make([]string, threadCount)
	for i := range threadCount {
		threadUUIDs[i] = uuid.NewString()
		threadExts[i] = fmt.Sprintf("sthr_act_%02d", i)
		execClaimTest(t, ctx, database, `
			INSERT INTO session_threads (
				uuid, external_id, organization_uuid, workspace_uuid, session_uuid,
				session_external_id, agent_snapshot, status
			) VALUES ($1, $2, $3, $4, $5, $6, '{}', 'running')`,
			threadUUIDs[i], threadExts[i], orgUUID, wsUUID, sessionUUID, harnessControlSessionID)
	}

	const lockHold = 120 * time.Millisecond
	ready, done := holdSessionRowLock(t, ctx, database, wsUUID, sessionUUID, lockHold)
	<-ready
	probeStart := time.Now()
	insertActivityTestEvent(t, ctx, database, wsUUID, sessionUUID, harnessControlSessionID, threadUUIDs[0], threadExts[0], threadExts[0], "sevt_act_probe", "session.thread_status_running", 1, time.Now().UTC())
	triggerWait := time.Since(probeStart)
	if holdErr := <-done; holdErr != nil {
		t.Fatal(holdErr)
	}
	t.Logf("[BASELINE][ActivityTriggerLock] hold=%v insert_wait=%v (blocked_on_sessions_for_update=%t)",
		lockHold, triggerWait.Round(time.Millisecond), triggerWait >= lockHold/2)

	latencies := make([]time.Duration, threadCount*pairsPerThread*2)
	errs := make([]error, threadCount)
	baseTime := time.Now().UTC().Add(time.Second)
	startBarrier := make(chan struct{})
	var wg sync.WaitGroup
	for i := range threadCount {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startBarrier
			seq := 10
			for p := range pairsPerThread {
				for step, evType := range []string{"session.thread_status_running", "session.thread_status_idle"} {
					seq++
					at := baseTime.Add(time.Duration(p*2+step) * 10 * time.Millisecond)
					evID := fmt.Sprintf("sevt_act_%02d_%03d_%d", idx, p, step)
					t0 := time.Now()
					_, err := database.ExecContext(ctx, `
						INSERT INTO session_events (
							uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
							thread_uuid, thread_external_id, event_type, payload, thread_seq, created_at, processed_at
						) VALUES (
							gen_random_uuid(), $1, $2::uuid, $3::uuid, $4::uuid, $5, $6::uuid, $7, $8,
							jsonb_build_object('session_thread_id', $7::text),
							$9, $10::timestamptz, $10::timestamptz
						)`,
						evID, orgUUID, wsUUID, sessionUUID, harnessControlSessionID, threadUUIDs[idx], threadExts[idx], evType, seq, at)
					if err != nil {
						errs[idx] = err
						return
					}
					latencies[idx*pairsPerThread*2+p*2+step] = time.Since(t0)
				}
			}
		}(i)
	}
	wallStart := time.Now()
	close(startBarrier)
	wg.Wait()
	wallElapsed := time.Since(wallStart)
	for i, err := range errs {
		if err != nil {
			t.Fatalf("thread %d insert failed: %v", i, err)
		}
	}
	totalEvents := threadCount * pairsPerThread * 2
	t.Logf("[BASELINE][ActivityTriggerThroughput] threads=%d events=%d wall=%v throughput=%.1f_events/s p50=%v p95=%v max=%v",
		threadCount, totalEvents, wallElapsed.Round(time.Millisecond), float64(totalEvents)/wallElapsed.Seconds(),
		percentileDuration(latencies, 50).Round(time.Microsecond),
		percentileDuration(latencies, 95).Round(time.Microsecond),
		percentileDuration(latencies, 100).Round(time.Microsecond))
}

func TestPhase1BaselineSubagentThreadInsertPlanPostgres(t *testing.T) {
	ctx, database, _, parent := newHarnessControlTurn(t)
	wsUUID := parent.Lease.Ref.WorkspaceUUID
	orgUUID := parent.Lease.Ref.OrganizationUUID
	sessionUUID := parent.Lease.Ref.SessionUUID

	execClaimTest(t, ctx, database, `
		INSERT INTO session_events (
			uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
			thread_uuid, thread_external_id, event_type, payload, thread_seq, created_at, processed_at
		)
		SELECT
			gen_random_uuid(),
			'sevt_hist_' || g::text,
			$1::uuid,
			$2::uuid,
			$3::uuid,
			$4,
			$3::uuid,
			'sthr_harness',
			'agent.message',
			'{}'::jsonb,
			100 + g,
			NOW(),
			NOW()
		FROM generate_series(1, 2000) AS g`,
		orgUUID, wsUUID, sessionUUID, harnessControlSessionID)
	execClaimTest(t, ctx, database, `ANALYZE session_events`)

	now := time.Now().UTC()
	parentThreadUUID := sessionUUID
	parentThreadExt := "sthr_harness"
	bound := buildSessionThreadMapperInsert(yourbatis.DialectPostgres, sessionThreadWriteParams{
		UUID:                   uuid.NewString(),
		ExternalID:             "sthr_plan_probe",
		OrganizationUUID:       orgUUID,
		WorkspaceUUID:          wsUUID,
		SessionUUID:            sessionUUID,
		SessionExternalID:      harnessControlSessionID,
		ParentThreadUUID:       &parentThreadUUID,
		ParentThreadExternalID: &parentThreadExt,
		AgentSnapshot:          []byte(`{}`),
		Status:                 "running",
		Usage:                  []byte(`{}`),
		Stats:                  []byte(`{}`),
		StatsInitialized:       false,
		UsageInitialized:       false,
		CreatedAt:              now,
	})
	plan := explainAnalyzeJSONPlan(t, bound.SQL, bound.Values(), func(q string, args ...any) ([]byte, error) {
		var raw []byte
		err := database.QueryRowContext(ctx, q, args...).Scan(&raw)
		return raw, err
	})
	seqScans, indexes, _, _ := collectQueryPlanSummary(plan)
	scannedSessionEvents := containsString(seqScans, "session_events")
	for _, idx := range indexes {
		if strings.Contains(idx, "session_event") {
			scannedSessionEvents = true
		}
	}
	t.Logf("[BASELINE][SubagentThreadInsertPlan] scanned_session_events=%t seq_scans=%v indexes=%v",
		scannedSessionEvents, seqScans, indexes)
}

func TestPhase1BaselineDispatchVsRecordDeadlockPostgres(t *testing.T) {
	ctx, database, store, parent := newHarnessControlTurn(t)
	database.SetMaxOpenConns(32)
	database.SetMaxIdleConns(32)

	const toolCount = 8
	calls := make([]harness.ToolCall, toolCount)
	for i := range toolCount {
		calls[i] = harness.ToolCall{
			ID:        harness.ToolCallID(fmt.Sprintf("toolu_dl_%02d", i)),
			Name:      "Read",
			Arguments: fmt.Sprintf(`{"file_path":"/tmp/f_%d"}`, i),
		}
	}
	if _, err := store.RecordHarnessModelEvents(ctx, parent.Lease, parent.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, parent.Lease, parent.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
		UserText: "Run parallel tools",
		Message:  toolCallAssistantMessage(calls...),
		Pending:  harness.ToolWork{Calls: calls},
	}); err != nil {
		t.Fatal(err)
	}
	items, err := store.ListDispatchableHarnessToolExecutions(ctx, 16)
	if err != nil || len(items) != toolCount {
		t.Fatalf("dispatchable = (%d, %v), want %d", len(items), err, toolCount)
	}

	var deadlocks atomic.Int64
	var otherErrs atomic.Int64
	var wg sync.WaitGroup
	startBarrier := make(chan struct{})
	for i, item := range items {
		wg.Add(1)
		go func(idx int, execItem HarnessToolExecution) {
			defer wg.Done()
			<-startBarrier
			scope := SandboxToolCallScope{
				OrganizationUUID: execItem.Turn.OrganizationUUID,
				WorkspaceUUID:    execItem.Turn.WorkspaceUUID,
				CodeSessionID:    parent.CodeSession.ExternalID,
				ThreadID:         "root",
				CallID:           execItem.ToolUUID,
			}
			_, err := store.DispatchHarnessSandboxToolCall(ctx, execItem.Turn, execItem.ToolUUID, execItem.DispatchAttempt, SandboxToolCallSubmission{
				Scope:        scope,
				Tool:         "read",
				Input:        execItem.Arguments,
				QueueTimeout: time.Minute,
				Timeout:      time.Minute,
			})
			if err != nil {
				var pgErr *pgconn.PgError
				if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
					deadlocks.Add(1)
				} else {
					otherErrs.Add(1)
				}
			}
		}(i, item)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		<-startBarrier
		task, _, err := store.HarnessTurnTask(ctx, parent.Lease.Ref)
		if err != nil {
			return
		}
		claim, err := store.ClaimHarnessTurn(ctx, parent.Lease.Ref, HarnessTurnDelivery{
			InputUUID: task.InputUUID, TaskUUID: task.UUID, ToolUUID: task.ToolUUID, Kind: task.Kind,
		}, "dl-claim-hash", time.Now().Add(time.Minute))
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
				deadlocks.Add(1)
			}
			return
		}
		_ = store.ParkHarnessTool(ctx, claim.Lease, claim.Task.ToolUUID)
	}()

	wallStart := time.Now()
	close(startBarrier)
	wg.Wait()
	t.Logf("[BASELINE][DispatchVsClaim] tools=%d wall=%v deadlocks_40P01=%d other_errs=%d",
		toolCount, time.Since(wallStart).Round(time.Millisecond), deadlocks.Load(), otherErrs.Load())
}

func TestPhase1BaselineOutboxRoundTripsPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	database.SetMaxOpenConns(16)
	database.SetMaxIdleConns(16)

	const batchSize = 64
	for i := 1; i <= batchSize; i++ {
		codeID := seedClaimCodeSession(t, ctx, database, i, sessioncontract.CloudHarnessRuntime, "running")
		sessionUUID := fmt.Sprintf("53000000-0000-0000-0001-%012d", i)
		execClaimTest(t, ctx, database, `UPDATE sessions SET execution_runtime = $1 WHERE uuid = $2`, sessioncontract.CloudHarnessRuntime, sessionUUID)
		execClaimTest(t, ctx, database, `UPDATE code_sessions SET status = 'active' WHERE external_id = $1`, codeID)
		turnUUID := uuid.NewString()
		wakeInputUUID := uuid.NewString()
		toolUUID := uuid.NewString()
		execClaimTest(t, ctx, database, `
			INSERT INTO harness_thread_state (
				session_uuid, thread_uuid, execution_input_uuid, execution_state, worker_epoch, attempts, turn_number, step_number, task_kind, resume_input_uuid, resume_input_kind
			) VALUES ($1, $1, $2, 'pending', 1, 0, 1, 1, '', $3, 'tool_result')`,
			sessionUUID, turnUUID, wakeInputUUID)
		execClaimTest(t, ctx, database, `
			INSERT INTO harness_thread_wakes (session_uuid, thread_uuid, turn_uuid, input_uuid, input_kind)
			VALUES ($1, $1, $2, $3, 'tool_result')`,
			sessionUUID, turnUUID, wakeInputUUID)
		execClaimTest(t, ctx, database, `
			INSERT INTO harness_tool_calls (
				uuid, session_uuid, thread_uuid, execution_turn_uuid, turn_uuid, message_id, call_index,
				call_id, tool_name, arguments, approval_required, pool, concurrency_safe, dispatch_state, dispatch_attempt
			) VALUES ($1, $2, $2, $3, $3, 'msg_1', 0, 'toolu_1', 'Read', '{}'::jsonb, false, 'sandbox', true, 'queued', 1)`,
			toolUUID, sessionUUID, turnUUID)
		childThreadUUID := uuid.NewString()
		childTurnUUID := uuid.NewString()
		execClaimTest(t, ctx, database, `
			INSERT INTO harness_turns (turn_uuid, organization_uuid, session_uuid, thread_uuid, parent_turn_uuid, delegation_tool_uuid, state, input_message)
			VALUES ($1, $2, $3, $4, $5, $6, 'queued', '{}'::jsonb)`,
			childTurnUUID, claimTestOrganization, sessionUUID, childThreadUUID, turnUUID, toolUUID)
	}

	wakeStart := time.Now()
	wakes, err := store.ListReadyHarnessInputs(ctx, batchSize)
	if err != nil || len(wakes) != batchSize {
		t.Fatalf("wakes = (%d, %v), want %d", len(wakes), err, batchSize)
	}
	if err := store.MarkHarnessInputsPublishedBatch(ctx, wakes); err != nil {
		t.Fatal(err)
	}
	wakeElapsed := time.Since(wakeStart)
	if remaining, err := store.ListReadyHarnessInputs(ctx, batchSize); err != nil || len(remaining) != 0 {
		t.Fatalf("remaining wakes = (%d, %v), want 0", len(remaining), err)
	}

	execStart := time.Now()
	execs, err := store.ListDispatchableHarnessToolExecutions(ctx, batchSize)
	if err != nil || len(execs) != batchSize {
		t.Fatalf("tool_execs = (%d, %v), want %d", len(execs), err, batchSize)
	}
	if err := store.MarkHarnessToolExecutionsPublishedBatch(ctx, execs); err != nil {
		t.Fatal(err)
	}
	execElapsed := time.Since(execStart)
	if remaining, err := store.ListDispatchableHarnessToolExecutions(ctx, batchSize); err != nil || len(remaining) != 0 {
		t.Fatalf("remaining tool_execs = (%d, %v), want 0", len(remaining), err)
	}

	turnStart := time.Now()
	turns, err := store.ListDispatchableHarnessTurns(ctx, batchSize)
	if err != nil || len(turns) != batchSize {
		t.Fatalf("turns = (%d, %v), want %d", len(turns), err, batchSize)
	}
	turnRefs := make([]HarnessTurnRef, len(turns))
	for i, tr := range turns {
		turnRefs[i] = tr.Ref
	}
	if err := store.MarkHarnessTurnsPublishedBatch(ctx, turnRefs); err != nil {
		t.Fatal(err)
	}
	turnElapsed := time.Since(turnStart)
	if remaining, err := store.ListDispatchableHarnessTurns(ctx, batchSize); err != nil || len(remaining) != 0 {
		t.Fatalf("remaining turns = (%d, %v), want 0", len(remaining), err)
	}

	t.Logf("[BASELINE][Outbox64] wakes=%v (%.0f/s, 2_calls) tool_execs=%v (%.0f/s, 2_calls) turns=%v (%.0f/s, 2_calls)",
		wakeElapsed.Round(time.Microsecond), float64(batchSize)/wakeElapsed.Seconds(),
		execElapsed.Round(time.Microsecond), float64(batchSize)/execElapsed.Seconds(),
		turnElapsed.Round(time.Microsecond), float64(batchSize)/turnElapsed.Seconds())
}
