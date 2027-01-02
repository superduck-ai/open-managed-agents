//go:build integration

package tests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessions"
	"github.com/superduck-ai/open-managed-agents/internal/workerevents"
)

func readSessionStreamUserPayloads(t *testing.T, f *sessionCleanupFixture, codeSessionID string) []workerevents.EnvelopeV1 {
	t.Helper()
	info, err := f.stream.Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if info.State.Msgs == 0 {
		return nil
	}
	var out []workerevents.EnvelopeV1
	for seq := info.State.FirstSeq; seq <= info.State.LastSeq; seq++ {
		raw, err := f.stream.GetMsg(t.Context(), seq)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		var env workerevents.EnvelopeV1
		if err := json.Unmarshal(raw.Data, &env); err != nil {
			t.Fatal(err)
		}
		if env.CodeSessionID == codeSessionID && env.EventType == "user" {
			out = append(out, env)
		}
	}
	return out
}

func postSessionEventWithKey(t *testing.T, app *testApp, sessionID, idempotencyKey, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, app.baseURL+"/v1/sessions/"+sessionID+"/events", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", defaultTestKey)
	req.Header.Set("anthropic-beta", "managed-agents-2026-04-01")
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}
	resp, err := app.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestActivationAndOutboxSweepDeduplicatesSingleBrokerMessage(t *testing.T) {
	f := newSessionCleanupFixture(t)
	agent := createAgent(t, f.app, `{"model":"claude-opus-4-6","name":"activation-dedup"}`)
	env := createEnvironment(t, f.app, `{"name":"activation-dedup"}`)
	session := createSession(t, f.app, `{"agent":`+quoteJSON(agent.ID)+`,"environment_id":`+quoteJSON(env.ID)+`}`)

	resp := postSessionEventWithKey(t, f.app, session.ID, "", `{"events":[{"type":"user.message","content":[{"type":"text","text":"initial prompt before activation"}]}]}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("post initial message status = %d, want 200", resp.StatusCode)
	}

	codeSessionID := launchLocalCodeSession(t, f.app, session.ID)

	if _, err := f.app.pool.Exec(t.Context(), `UPDATE session_input_requests SET handoff_completed = false, created_at = NOW() - INTERVAL '10 seconds', next_attempt_at = NOW() - INTERVAL '10 seconds'`); err != nil {
		t.Fatal(err)
	}

	worker := codesessions.NewWorkerInputOutboxWorker(f.service, nil)
	if err := worker.RunOnce(t.Context()); err != nil {
		t.Fatalf("outbox sweep after activation failed: %v", err)
	}

	envelopes := readSessionStreamUserPayloads(t, f, codeSessionID)
	if len(envelopes) != 1 {
		t.Fatalf("broker user message count after activation + sweep = %d, want 1", len(envelopes))
	}
}

func TestConfirmedLargeHandoffDoesNotReuploadOnOutboxTicks(t *testing.T) {
	f := newSessionCleanupFixture(t)
	codeSession, _ := newPayloadIntegrationSession(t, f.app)

	largeText := strings.Repeat("a", workerevents.LargePayloadThreshold+4096)
	body := `{"events":[{"type":"user.message","content":[{"type":"text","text":` + quoteJSON(largeText) + `}]}]}`
	resp := postSessionEventWithKey(t, f.app, codeSession.SessionExternalID, "large-confirmed-key", body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("large live post status = %d, want 200", resp.StatusCode)
	}

	store := f.app.store.(*fakeStore)
	uploadsAfterLive := len(store.objects)
	if uploadsAfterLive == 0 {
		t.Fatal("expected large payload to offload to object store on live publish")
	}

	if _, err := f.app.pool.Exec(t.Context(), `UPDATE session_input_requests SET created_at = NOW() - INTERVAL '10 seconds', next_attempt_at = NOW() - INTERVAL '10 seconds'`); err != nil {
		t.Fatal(err)
	}

	worker := codesessions.NewWorkerInputOutboxWorker(f.service, nil)
	for range 3 {
		if err := worker.RunOnce(t.Context()); err != nil {
			t.Fatalf("RunOnce on confirmed handoff failed: %v", err)
		}
	}

	if len(store.objects) != uploadsAfterLive {
		t.Fatalf("outbox re-uploaded confirmed large payload: objects=%d want %d", len(store.objects), uploadsAfterLive)
	}
	envelopes := readSessionStreamUserPayloads(t, f, codeSession.ExternalID)
	if len(envelopes) != 1 {
		t.Fatalf("broker message count = %d, want 1", len(envelopes))
	}
}

func TestOutboxPaginationAdvancesPastStalledFirstPageAndSettlesMissing(t *testing.T) {
	f := newSessionCleanupFixture(t)
	agent := createAgent(t, f.app, `{"model":"claude-opus-4-6","name":"outbox-page"}`)
	env := createEnvironment(t, f.app, `{"name":"outbox-page"}`)

	const totalSessions = 65
	codeIDs := make([]string, 0, totalSessions)
	stalledCodeIDs := make(map[string]bool, 64)

	f.broker.setPublishHook(func(ctx context.Context, messageID string, event workerevents.EnvelopeV1) error {
		if event.EventType == "user" {
			return errors.New("initial publish failure")
		}
		return f.broker.Broker.Publish(ctx, messageID, event)
	})

	for i := range totalSessions {
		sess := createSession(t, f.app, `{"agent":`+quoteJSON(agent.ID)+`,"environment_id":`+quoteJSON(env.ID)+`}`)
		codeID := launchLocalCodeSession(t, f.app, sess.ID)
		codeIDs = append(codeIDs, codeID)
		if i < 64 {
			stalledCodeIDs[codeID] = true
		}
		resp := postSessionEventWithKey(t, f.app, sess.ID, "", fmt.Sprintf(`{"events":[{"type":"user.message","content":[{"type":"text","text":"msg-%d"}]}]}`, i))
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Fatalf("session %d live handoff succeeded despite injected failure", i)
		}
	}

	if _, err := f.app.pool.Exec(t.Context(), `UPDATE session_events SET deleted_at = NOW() WHERE session_external_id = (SELECT session_external_id FROM code_sessions WHERE external_id = $1) AND event_type = 'user.message'`, codeIDs[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.pool.Exec(t.Context(), `UPDATE session_input_requests SET created_at = NOW() - INTERVAL '10 seconds', next_attempt_at = NOW() - INTERVAL '10 seconds'`); err != nil {
		t.Fatal(err)
	}

	f.broker.setPublishHook(func(ctx context.Context, messageID string, event workerevents.EnvelopeV1) error {
		if event.EventType == "user" && stalledCodeIDs[event.CodeSessionID] {
			return errors.New("persistent stalled first page")
		}
		return f.broker.Broker.Publish(ctx, messageID, event)
	})

	worker := codesessions.NewWorkerInputOutboxWorker(f.service, nil)
	_ = worker.RunOnce(t.Context())
	if got := len(readSessionStreamUserPayloads(t, f, codeIDs[64])); got != 0 {
		t.Fatalf("row 65 delivered on first page unexpectedly: %d", got)
	}

	var missingCompleted bool
	if err := f.app.pool.QueryRow(
		t.Context(),
		`SELECT r.handoff_completed
		 FROM session_input_requests r
		 JOIN code_sessions cs ON cs.session_uuid = r.session_uuid
		 WHERE cs.external_id = $1`,
		codeIDs[0],
	).Scan(&missingCompleted); err != nil || !missingCompleted {
		t.Fatalf("missing-reference handoff not settled: completed=%t err=%v", missingCompleted, err)
	}

	if err := worker.RunOnce(t.Context()); err != nil {
		t.Fatalf("second tick should advance past backed-off first page cleanly: %v", err)
	}
	if got := len(readSessionStreamUserPayloads(t, f, codeIDs[64])); got != 1 {
		t.Fatalf("row 65 user message count = %d, want 1", got)
	}
	for _, boundary := range []int{62, 63} {
		if got := len(readSessionStreamUserPayloads(t, f, codeIDs[boundary])); got != 0 {
			t.Fatalf("stalled row %d unexpectedly delivered: %d", boundary, got)
		}
	}
}

func TestOutboxPreservesStrictPerSessionOrderAndBlocksOvertaking(t *testing.T) {
	f := newSessionCleanupFixture(t)
	codeSession, _ := newPayloadIntegrationSession(t, f.app)

	f.broker.setPublishHook(func(ctx context.Context, messageID string, event workerevents.EnvelopeV1) error {
		if event.EventType == "user" {
			return errors.New("initial publish down")
		}
		return f.broker.Broker.Publish(ctx, messageID, event)
	})

	respA := postSessionEventWithKey(t, f.app, codeSession.SessionExternalID, "", `{"events":[{"type":"user.message","content":[{"type":"text","text":"batch-A-unkeyed"}]}]}`)
	respA.Body.Close()
	if respA.StatusCode == http.StatusOK {
		t.Fatal("batch A unexpectedly succeeded")
	}
	respB := postSessionEventWithKey(t, f.app, codeSession.SessionExternalID, "key-batch-B", `{"events":[{"type":"user.message","content":[{"type":"text","text":"batch-B-keyed"}]}]}`)
	respB.Body.Close()
	if respB.StatusCode == http.StatusOK {
		t.Fatal("batch B unexpectedly succeeded")
	}

	if _, err := f.app.pool.Exec(t.Context(), `UPDATE session_input_requests SET created_at = NOW() - INTERVAL '10 seconds', next_attempt_at = NOW() - INTERVAL '10 seconds'`); err != nil {
		t.Fatal(err)
	}

	f.broker.setPublishHook(func(ctx context.Context, messageID string, event workerevents.EnvelopeV1) error {
		if event.EventType == "user" && strings.Contains(string(event.Payload), "batch-A-unkeyed") {
			return errors.New("temporary failure on batch A")
		}
		return f.broker.Broker.Publish(ctx, messageID, event)
	})

	worker := codesessions.NewWorkerInputOutboxWorker(f.service, nil)
	if err := worker.RunOnce(t.Context()); err == nil {
		t.Fatal("expected tick 1 to report batch A failure")
	}
	if err := worker.RunOnce(t.Context()); err != nil {
		t.Fatalf("tick 2 while batch A is backed off errored: %v", err)
	}
	if got := readSessionStreamUserPayloads(t, f, codeSession.ExternalID); len(got) != 0 {
		t.Fatalf("batch B overtook failed batch A: %d messages delivered", len(got))
	}

	f.broker.setPublishHook(nil)
	if _, err := f.app.pool.Exec(t.Context(), `UPDATE session_input_requests SET next_attempt_at = NOW() - INTERVAL '1 second' WHERE NOT handoff_completed`); err != nil {
		t.Fatal(err)
	}
	if err := worker.RunOnce(t.Context()); err != nil {
		t.Fatalf("deliver batch A: %v", err)
	}
	if err := worker.RunOnce(t.Context()); err != nil {
		t.Fatalf("deliver batch B: %v", err)
	}

	envelopes := readSessionStreamUserPayloads(t, f, codeSession.ExternalID)
	if len(envelopes) != 2 {
		t.Fatalf("delivered messages = %d, want 2", len(envelopes))
	}
	if !strings.Contains(string(envelopes[0].Payload), "batch-A-unkeyed") || !strings.Contains(string(envelopes[1].Payload), "batch-B-keyed") {
		t.Fatalf("delivered order reversed: [0]=%s [1]=%s", string(envelopes[0].Payload), string(envelopes[1].Payload))
	}
}

func TestOutboxSettlesInterruptedAndExhaustedTurnsWhileDeliveringFreshInput(t *testing.T) {
	f := newSessionCleanupFixture(t)
	codeSession, _ := newPayloadIntegrationSession(t, f.app)

	f.broker.setPublishHook(func(ctx context.Context, messageID string, event workerevents.EnvelopeV1) error {
		if event.EventType == "user" {
			return errors.New("initial broker unavailable")
		}
		return f.broker.Broker.Publish(ctx, messageID, event)
	})

	resp1 := postSessionEventWithKey(t, f.app, codeSession.SessionExternalID, "old-msg", `{"events":[{"type":"user.message","content":[{"type":"text","text":"canceled-old-turn"}]}]}`)
	resp1.Body.Close()
	if resp1.StatusCode == http.StatusOK {
		t.Fatal("old turn publish unexpectedly succeeded")
	}

	f.broker.setPublishHook(nil)
	respInt := postSessionEventWithKey(t, f.app, codeSession.SessionExternalID, "intr-1", `{"events":[{"type":"user.interrupt"}]}`)
	respInt.Body.Close()
	if respInt.StatusCode != http.StatusOK {
		t.Fatalf("interrupt status = %d, want 200", respInt.StatusCode)
	}

	f.broker.setPublishHook(func(ctx context.Context, messageID string, event workerevents.EnvelopeV1) error {
		if event.EventType == "user" {
			return errors.New("fresh turn initial failure")
		}
		return f.broker.Broker.Publish(ctx, messageID, event)
	})
	resp2 := postSessionEventWithKey(t, f.app, codeSession.SessionExternalID, "fresh-msg", `{"events":[{"type":"user.message","content":[{"type":"text","text":"fresh-new-turn"}]}]}`)
	resp2.Body.Close()
	if resp2.StatusCode == http.StatusOK {
		t.Fatal("fresh turn publish unexpectedly succeeded")
	}

	resp3 := postSessionEventWithKey(t, f.app, codeSession.SessionExternalID, "exhausted-msg", `{"events":[{"type":"user.message","content":[{"type":"text","text":"exhausted-turn"}]}]}`)
	resp3.Body.Close()
	if _, err := f.app.pool.Exec(t.Context(), `UPDATE session_events SET claim_exhausted = true WHERE session_external_id = $1 AND payload::text LIKE '%exhausted-turn%'`, codeSession.SessionExternalID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.pool.Exec(t.Context(), `UPDATE session_input_requests SET created_at = NOW() - INTERVAL '10 seconds', next_attempt_at = NOW() - INTERVAL '10 seconds' WHERE NOT handoff_completed`); err != nil {
		t.Fatal(err)
	}

	f.broker.setPublishHook(nil)
	worker := codesessions.NewWorkerInputOutboxWorker(f.service, nil)
	for range 3 {
		if err := worker.RunOnce(t.Context()); err != nil {
			t.Fatalf("RunOnce: %v", err)
		}
	}

	envelopes := readSessionStreamUserPayloads(t, f, codeSession.ExternalID)
	if len(envelopes) != 1 || !strings.Contains(string(envelopes[0].Payload), "fresh-new-turn") {
		t.Fatalf("expected only fresh-new-turn delivered, got %d messages: %+v", len(envelopes), envelopes)
	}
	var remaining int
	if err := f.app.pool.QueryRow(t.Context(), `SELECT count(*) FROM session_input_requests WHERE session_uuid = $1 AND NOT handoff_completed`, codeSession.SessionUUID).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("unsettled pending handoffs remaining = %d err=%v", remaining, err)
	}
}

func TestOutboxRealFirstHandoffFailureRecoversWithinFiveSecondsToIdle(t *testing.T) {
	f := newSessionCleanupFixture(t)
	codeSession, _ := newPayloadIntegrationSession(t, f.app)

	var failedOnce atomic.Bool
	f.broker.setPublishHook(func(ctx context.Context, messageID string, event workerevents.EnvelopeV1) error {
		if event.EventType == "user" && failedOnce.CompareAndSwap(false, true) {
			return errors.New("injected pre-jetstream crash")
		}
		return f.broker.Broker.Publish(ctx, messageID, event)
	})

	start := time.Now()
	resp := postSessionEventWithKey(t, f.app, codeSession.SessionExternalID, "", `{"events":[{"type":"user.message","content":[{"type":"text","text":"recover-within-budget"}]}]}`)
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatal("initial handoff unexpectedly succeeded")
	}

	workerCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	worker := codesessions.NewWorkerInputOutboxWorker(f.service, nil)
	worker.Start(workerCtx)

	time.Sleep(400 * time.Millisecond)
	if got := len(readSessionStreamUserPayloads(t, f, codeSession.ExternalID)); got != 0 {
		t.Fatalf("outbox fired before grace elapsed: %d messages", got)
	}

	var delivered []workerevents.EnvelopeV1
	deadline := start.Add(5 * time.Second)
	for time.Now().Before(deadline) {
		delivered = readSessionStreamUserPayloads(t, f, codeSession.ExternalID)
		if len(delivered) == 1 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(delivered) != 1 || !strings.Contains(string(delivered[0].Payload), "recover-within-budget") {
		t.Fatalf("outbox did not recover within 5s (elapsed=%v): got %d messages", time.Since(start), len(delivered))
	}
	cancel()

	var eventID string
	if err := f.app.pool.QueryRow(t.Context(), `SELECT external_id FROM session_events WHERE session_external_id = $1 AND event_type = 'user.message' LIMIT 1`, codeSession.SessionExternalID).Scan(&eventID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.db.ProcessSessionInputsForWorker(t.Context(), codeSession, codeSession.CurrentWorkerEpoch, []string{eventID}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := f.app.db.AppendSessionEventsIfAbsentForEpoch(
		t.Context(),
		codeSession.WorkspaceUUID,
		codeSession.SessionExternalID,
		db.SessionWorkerEpochFence{CodeSessionExternalID: codeSession.ExternalID, WorkerEpoch: codeSession.CurrentWorkerEpoch},
		nil,
		[]db.SessionEvent{{
			UUID:        uuid.NewV4().String(),
			ExternalID:  "sevt_idle_" + uuid.NewV4().String(),
			EventType:   "session.status_idle",
			Payload:     json.RawMessage(`{"type":"session.status_idle","stop_reason":{"type":"end_turn"}}`),
			CreatedAt:   now,
			ProcessedAt: now,
		}},
	); err != nil {
		t.Fatal(err)
	}
	reloaded, found, err := f.app.db.GetSession(t.Context(), codeSession.WorkspaceUUID, codeSession.SessionExternalID)
	if err != nil || !found || reloaded.Status != "idle" {
		t.Fatalf("session status after recovery = %q (found=%t err=%v), want idle", reloaded.Status, found, err)
	}
}

func TestStaleWorkerEpochRotationCommitsZeroChildThreads(t *testing.T) {
	f := newSessionCleanupFixture(t)
	codeSession, epoch1 := newPayloadIntegrationSession(t, f.app)
	epoch2 := registerCodeSessionWorker(t, f.app, codeSession.ExternalID)
	if epoch1 == epoch2 {
		t.Fatalf("expected rotated epoch, got %s == %s", epoch1, epoch2)
	}

	body := internalPayloadRequest(
		epoch1,
		fmt.Sprintf(`{"type":"system","subtype":"task_started","task_type":"local_agent","uuid":"stale_task_start","task_id":"task_stale_1","tool_use_id":"tool_stale_1","description":"stale task"}`),
	)
	resp := doCodeSessionWorkerRequest(t, f.app, codeSession.ExternalID, "events", body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("stale worker epoch worker/events status = %d, want 409: %s", resp.StatusCode, readAll(t, resp.Body))
	}

	handler := sessions.NewHandler(f.app.cfg, f.app.db, f.service, nil, nil, f.app.vaultSecrets, nil)
	directOrphanThreadID := "sthr_stale_direct_" + uuid.NewV4().String()
	err := handler.PublishCodeSessionEventsForEpoch(t.Context(), codeSession, codeSession.CurrentWorkerEpoch, []json.RawMessage{
		json.RawMessage(fmt.Sprintf(`{"type":"session.thread_created","id":"sevt_direct_create","session_thread_id":%q,"agent_name":"stale-direct"}`, directOrphanThreadID)),
		json.RawMessage(fmt.Sprintf(`{"type":"session.thread_status_running","id":"sevt_direct_run","session_thread_id":%q}`, directOrphanThreadID)),
	})
	if !errors.Is(err, db.ErrWorkerEpochMismatch) {
		t.Fatalf("direct PublishCodeSessionEventsForEpoch error = %v, want ErrWorkerEpochMismatch", err)
	}

	threads, err := f.app.db.ListSessionThreads(t.Context(), codeSession.WorkspaceUUID, codeSession.SessionExternalID)
	if err != nil {
		t.Fatal(err)
	}
	if len(threads) != 1 {
		t.Fatalf("stale worker left orphan child threads: got %d threads (%+v), want 1 primary only", len(threads), threads)
	}

	freshBody := internalPayloadRequest(
		epoch2,
		`{"type":"system","subtype":"task_started","task_type":"local_agent","uuid":"fresh_task_start","task_id":"task_fresh_1","tool_use_id":"tool_fresh_1","description":"fresh task"}`,
	)
	postCodeSessionWorkerEvents(t, f.app, codeSession.ExternalID, freshBody)
	threads, err = f.app.db.ListSessionThreads(t.Context(), codeSession.WorkspaceUUID, codeSession.SessionExternalID)
	if err != nil {
		t.Fatal(err)
	}
	if len(threads) != 2 {
		t.Fatalf("fresh epoch task_started threads = %d, want 2", len(threads))
	}
}
