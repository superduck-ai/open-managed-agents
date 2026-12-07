package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessionfanout"
)

func subscriptionFixture(t *testing.T) (*Handler, *EventSubscription) {
	t.Helper()
	h := &Handler{streams: newStreamHub(), eventBus: sessionfanout.NewLocal()}
	sub, err := h.subscribeSession(t.Context(), db.Session{WorkspaceUUID: "workspace", ExternalID: "session"}, newStreamConnection("primary", true, map[string]struct{}{"agent.message": {}}), StreamOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sub.Close)
	return h, sub
}

func TestInternalSubscriptionRequiresPrincipal(t *testing.T) {
	if _, err := new(Handler).SubscribeEvents(t.Context(), "session", StreamOptions{}); err == nil {
		t.Fatal("内部订阅不能绕过运行身份")
	}
}

func TestInternalSubscriptionCloseStopsReplay(t *testing.T) {
	_, sub := subscriptionFixture(t)
	sub.replay = []sessionStreamEvent{{EventType: "agent.message", ExternalID: "queued", PrimaryThread: true}}
	sub.Close()
	if _, err := sub.Receive(t.Context()); !errors.Is(err, context.Canceled) {
		t.Fatalf("取消后不能继续交付历史: %v", err)
	}
}

func TestInternalSubscriptionPreservesTenantAndThreadFiltering(t *testing.T) {
	h, sub := subscriptionFixture(t)
	for _, event := range []sessionStreamEvent{
		{WorkspaceUUID: "other", SessionExternalID: "session", PrimaryThread: true, ExternalID: "wrong_workspace", EventType: "agent.message"},
		{WorkspaceUUID: "workspace", SessionExternalID: "other", PrimaryThread: true, ExternalID: "wrong_session", EventType: "agent.message"},
		{WorkspaceUUID: "workspace", SessionExternalID: "session", ThreadExternalID: new("child"), ExternalID: "wrong_thread", EventType: "agent.message"},
		{WorkspaceUUID: "workspace", SessionExternalID: "session", PrimaryThread: true, ExternalID: "correct", EventType: "agent.message"},
	} {
		h.streams.broadcastEvent(event)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	event, err := sub.Receive(ctx)
	if err != nil || event.ExternalID != "correct" {
		t.Fatalf("租户/会话/线程过滤失败: %+v %v", event, err)
	}
}

func TestInternalSubscriptionReplaySuppressesQueuedDuplicates(t *testing.T) {
	h, sub := subscriptionFixture(t)
	event := sessionStreamEvent{WorkspaceUUID: "workspace", SessionExternalID: "session", PrimaryThread: true, ExternalID: "history", EventType: "agent.message"}
	sub.cursorID = "cursor"
	sub.replay = []sessionStreamEvent{event}
	sub.replayHistory = sub.replay
	h.streams.broadcastEvent(event)
	live := event
	live.ExternalID = "live"
	h.streams.broadcastEvent(live)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for _, want := range []string{"history", "live"} {
		got, err := sub.Receive(ctx)
		if err != nil || got.ExternalID != want {
			t.Fatalf("补读与实时交界重复或遗漏: got=%+v want=%s err=%v", got, want, err)
		}
	}
}

func TestInternalSubscriptionSlowConsumerDoesNotBlockOthers(t *testing.T) {
	h, slow := subscriptionFixture(t)
	fast, err := h.subscribeSession(t.Context(), db.Session{WorkspaceUUID: "workspace", ExternalID: "session"}, newStreamConnection("primary", true, nil), StreamOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer fast.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	started := time.Now()
	total := subscriberQueueCap + 256
	for i := range total {
		h.streams.broadcastEvent(sessionStreamEvent{WorkspaceUUID: "workspace", SessionExternalID: "session", PrimaryThread: true, ExternalID: fmt.Sprintf("event_%d", i), EventType: "agent.message"})
		if _, err := fast.Receive(ctx); err != nil {
			t.Fatalf("慢订阅影响了正常订阅: %v", err)
		}
	}
	for {
		_, err := slow.Receive(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("慢订阅未按已有策略断开: %v", err)
		}
	}
	t.Logf("阻塞一个消费者时正常订阅交付%d条，耗时%s", total, time.Since(started))
}

func TestInternalSubscriptionSignalsGapAndReleasesOnCancel(t *testing.T) {
	h, sub := subscriptionFixture(t)
	h.streams.resetSession("session")
	if _, err := sub.Receive(t.Context()); !errors.Is(err, ErrStreamReset) {
		t.Fatalf("断线必须触发补读: %v", err)
	}
	sub.Close()
	sub.Close()
	ctx, cancel := context.WithCancel(t.Context())
	next, err := h.subscribeSession(ctx, db.Session{WorkspaceUUID: "workspace", ExternalID: "session"}, newStreamConnection("primary", true, nil), StreamOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case _, open := <-next.deliveries:
		if open {
			t.Fatal("取消后订阅未释放")
		}
	case <-time.After(time.Second):
		t.Fatal("取消后订阅仍然存活")
	}
}

func TestInternalSubscriptionPreservesChinesePreviewAndFinal(t *testing.T) {
	h, sub := subscriptionFixture(t)
	payloads := []string{
		`{"type":"event_start","event":{"id":"preview","type":"agent.message"}}`,
		`{"type":"event_delta","event_id":"preview","delta":{"type":"content_delta","index":0,"content":{"type":"text","text":"中文🧑‍💻"}}}`,
		`{"id":"preview","type":"agent.message","content":"中文🧑‍💻"}`,
	}
	for i, kind := range []string{"event_start", "event_delta", "agent.message"} {
		h.streams.broadcastEvent(sessionStreamEvent{WorkspaceUUID: "workspace", SessionExternalID: "session", PrimaryThread: true, ExternalID: "preview", EventType: kind, Payload: json.RawMessage(payloads[i])})
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for _, want := range payloads {
		event, err := sub.Receive(ctx)
		if err != nil || string(event.Payload) != want {
			t.Fatalf("中文增量顺序或正文改变: %+v %v", event, err)
		}
	}
}

func TestInternalSubscriptionReplayAllowsProcessedInputUpdate(t *testing.T) {
	for _, kind := range []string{"user.message", "user.tool_confirmation"} {
		t.Run(kind, func(t *testing.T) {
			h, sub := subscriptionFixture(t)
			pending := sessionStreamEvent{WorkspaceUUID: "workspace", SessionExternalID: "session", PrimaryThread: true, ExternalID: "input", EventType: kind}
			sub.cursorID = "input"
			sub.replay = []sessionStreamEvent{pending}
			sub.replayHistory = sub.replay
			h.streams.broadcastEvent(pending)
			processed := pending
			processed.ProcessedAt = time.Now()
			h.streams.broadcastEvent(processed)
			h.streams.broadcastEvent(processed)
			next := processed
			next.ExternalID = "next"
			next.EventType = "agent.message"
			h.streams.broadcastEvent(next)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			for index, want := range []sessionStreamEvent{pending, processed, next} {
				got, err := sub.Receive(ctx)
				if err != nil || got.ExternalID != want.ExternalID || !got.ProcessedAt.Equal(want.ProcessedAt) {
					t.Fatalf("第%d个事件丢失或重复: got=%+v want=%+v err=%v", index, got, want, err)
				}
			}
		})
	}
}

func TestInternalSubscriptionWaitsForInputBeforeOldRound(t *testing.T) {
	h, sub := subscriptionFixture(t)
	sub.cursorID = "pending_input"
	sub.waitingInput = true
	for _, event := range []sessionStreamEvent{
		{ExternalID: "previous_answer", EventType: "agent.message", ProcessedAt: time.Now()},
		{ExternalID: "previous_idle", EventType: "session.status_idle", ProcessedAt: time.Now()},
		{ExternalID: "pending_input", EventType: "user.message"},
	} {
		event.WorkspaceUUID, event.SessionExternalID, event.PrimaryThread = "workspace", "session", true
		h.streams.broadcastEvent(event)
	}
	h.streams.resetSession("session")
	if _, err := sub.Receive(t.Context()); !errors.Is(err, ErrStreamReset) {
		t.Fatalf("输入未处理时交付了上一轮或待处理消息: %v", err)
	}
}

func TestInternalSubscriptionDropsLiveEventsBeforeInputBoundary(t *testing.T) {
	h, sub := subscriptionFixture(t)
	sub.inputBoundary = time.Now()
	for index, kind := range []string{"agent.message", "session.status_idle", "agent.message"} {
		processed := sub.inputBoundary.Add(-time.Second)
		if index == 2 {
			processed = sub.inputBoundary.Add(time.Second)
		}
		h.streams.broadcastEvent(sessionStreamEvent{WorkspaceUUID: "workspace", SessionExternalID: "session", PrimaryThread: true, ExternalID: fmt.Sprintf("event_%d", index), EventType: kind, ProcessedAt: processed})
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	got, err := sub.Receive(ctx)
	if err != nil || got.ExternalID != "event_2" {
		t.Fatalf("实时队列中的旧轮次未过滤: %+v %v", got, err)
	}
}

func TestInternalSubscriptionServicesMaintenanceDuringReplay(t *testing.T) {
	_, sub := subscriptionFixture(t)
	sub.replay = []sessionStreamEvent{{ExternalID: "queued", EventType: "agent.message", PrimaryThread: true}}
	wake := make(chan time.Time, 1)
	wake <- time.Now()
	if _, err := sub.ReceiveUntil(t.Context(), wake); !errors.Is(err, ErrStreamHeartbeat) {
		t.Fatalf("历史补读不能饿死已到期的维护任务: %v", err)
	}
	event, err := sub.Receive(t.Context())
	if err != nil || event.ExternalID != "queued" {
		t.Fatalf("维护信号不能吞掉补读事件: %+v %v", event, err)
	}
}

func TestInternalSubscriptionDropsPreviewDeltasUnderBackpressure(t *testing.T) {
	h := &Handler{eventBus: sessionfanout.NewLocal(), streams: newStreamHub()}
	threadID := "sthr_child"
	sub, err := h.subscribeSession(t.Context(), db.Session{WorkspaceUUID: "workspace", ExternalID: "session"}, newStreamConnection(threadID, false, map[string]struct{}{"agent.message": {}}), StreamOptions{ThreadID: threadID})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	sub.replayed = true
	broadcast := func(event sessionStreamEvent) {
		event.WorkspaceUUID = "workspace"
		event.SessionExternalID = "session"
		event.ThreadExternalID = &threadID
		h.streams.broadcastEvent(event)
	}
	broadcast(sessionStreamEvent{ExternalID: "req_1", EventType: "span.model_request_start"})
	broadcast(sessionStreamEvent{
		ExternalID:      "msg_1",
		EventType:       "event_start",
		ModelRequestID:  "req_1",
		PreviewSequence: 1,
		Payload:         json.RawMessage(`{"type":"event_start","event":{"id":"msg_1","type":"agent.message"},"session_thread_id":"sthr_child"}`),
	})
	totalDeltas := subscriberQueueCap + 300
	for i := range totalDeltas {
		broadcast(sessionStreamEvent{
			ExternalID:      "msg_1",
			EventType:       "event_delta",
			ModelRequestID:  "req_1",
			PreviewSequence: uint64(i + 2),
			Payload:         json.RawMessage(`{"type":"event_delta","event_id":"msg_1","session_thread_id":"sthr_child","delta":{"type":"content_delta","index":0,"content":{"type":"text","text":"x"}}}`),
		})
	}
	broadcast(sessionStreamEvent{ExternalID: "msg_1", EventType: "agent.message", Payload: json.RawMessage(`{"id":"msg_1","type":"agent.message"}`)})
	broadcast(sessionStreamEvent{ExternalID: "req_1_end", EventType: "span.model_request_end", Payload: json.RawMessage(`{"id":"req_1_end","event_ids":["msg_1"]}`)})

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var deltas int
	var sawFinal, sawEnd bool
	for !sawEnd {
		got, err := sub.Receive(ctx)
		if err != nil {
			t.Fatalf("unexpected receive error under preview backpressure: %v", err)
		}
		switch got.EventType {
		case "event_delta":
			deltas++
		case "agent.message":
			if got.ExternalID == "msg_1" {
				sawFinal = true
			}
		case "span.model_request_end":
			if got.ExternalID == "req_1_end" {
				sawEnd = true
			}
		}
	}
	if !sawFinal || !sawEnd {
		t.Fatalf("missing authoritative events: sawFinal=%t sawEnd=%t", sawFinal, sawEnd)
	}
	if deltas == 0 || deltas >= totalDeltas {
		t.Fatalf("expected prefix deltas to arrive and excess deltas to drop: deltas=%d total=%d", deltas, totalDeltas)
	}

	broadcast(sessionStreamEvent{ExternalID: "req_2", EventType: "span.model_request_start"})
	broadcast(sessionStreamEvent{
		ExternalID:      "msg_2",
		EventType:       "event_start",
		ModelRequestID:  "req_2",
		PreviewSequence: 1,
		Payload:         json.RawMessage(`{"type":"event_start","event":{"id":"msg_2","type":"agent.message"},"session_thread_id":"sthr_child"}`),
	})
	broadcast(sessionStreamEvent{
		ExternalID:      "msg_2",
		EventType:       "event_delta",
		ModelRequestID:  "req_2",
		PreviewSequence: 2,
		Payload:         json.RawMessage(`{"type":"event_delta","event_id":"msg_2","session_thread_id":"sthr_child","delta":{"type":"content_delta","index":0,"content":{"type":"text","text":"ok"}}}`),
	})
	for _, wantType := range []string{"span.model_request_start", "event_start", "event_delta"} {
		got, err := sub.Receive(ctx)
		if err != nil || got.EventType != wantType {
			t.Fatalf("next request preview recovery failed: got=(%s, %v) want=%s", got.EventType, err, wantType)
		}
	}
}

func TestInternalSubscriptionPreFiltersThreadAndDeltaTypes(t *testing.T) {
	h := &Handler{eventBus: sessionfanout.NewLocal(), streams: newStreamHub()}
	childA := "sthr_a"
	childB := "sthr_b"
	sub, err := h.subscribeSession(t.Context(), db.Session{WorkspaceUUID: "workspace", ExternalID: "session"}, newStreamConnection(childA, false, nil), StreamOptions{ThreadID: childA})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	sub.replayed = true
	for i := range subscriberQueueCap + 200 {
		h.streams.broadcastEvent(sessionStreamEvent{
			WorkspaceUUID:     "workspace",
			SessionExternalID: "session",
			ThreadExternalID:  &childB,
			ExternalID:        fmt.Sprintf("other_%d", i),
			EventType:         "agent.message",
		})
		h.streams.broadcastEvent(sessionStreamEvent{
			WorkspaceUUID:     "workspace",
			SessionExternalID: "session",
			ThreadExternalID:  &childA,
			ExternalID:        "preview_a",
			EventType:         "event_delta",
			Payload:           json.RawMessage(`{"type":"event_delta","event_id":"preview_a"}`),
		})
	}
	h.streams.broadcastEvent(sessionStreamEvent{
		WorkspaceUUID:     "workspace",
		SessionExternalID: "session",
		ThreadExternalID:  &childA,
		ExternalID:        "msg_a",
		EventType:         "agent.message",
	})
	h.streams.broadcastEvent(sessionStreamEvent{
		WorkspaceUUID:     "workspace",
		SessionExternalID: "session",
		PrimaryThread:     true,
		ExternalID:        "deleted_1",
		EventType:         "session.deleted",
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	got, err := sub.Receive(ctx)
	if err != nil || got.ExternalID != "msg_a" {
		t.Fatalf("expected own thread authoritative event, got (%+v, %v)", got, err)
	}
	if _, err := sub.Receive(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF on session.deleted, got %v", err)
	}
}

func TestCloudHarnessSubscriptionOrdersOutOfOrderLiveFanoutAndPreservesLivePreviews(t *testing.T) {
	h := &Handler{streams: newStreamHub(), eventBus: sessionfanout.NewLocal()}
	sub, err := h.subscribeSession(
		t.Context(),
		db.Session{WorkspaceUUID: "workspace", ExternalID: "session", ExecutionRuntime: "cloud_harness"},
		newStreamConnection("primary", true, map[string]struct{}{"agent.message": {}}),
		StreamOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	now := time.Now().UTC()
	anchor := sessionStreamEvent{
		WorkspaceUUID: "workspace", SessionExternalID: "session", PrimaryThread: true,
		ExternalID: "sevt_model_end", EventType: "span.model_request_end", ThreadSeq: 1, ProcessedAt: now,
	}
	inOrder := sessionStreamEvent{
		WorkspaceUUID: "workspace", SessionExternalID: "session", PrimaryThread: true,
		ExternalID: "sevt_tool_0", EventType: "agent.tool_result", ThreadSeq: 2, ProcessedAt: now.Add(time.Millisecond),
	}
	tool1 := sessionStreamEvent{
		WorkspaceUUID: "workspace", SessionExternalID: "session", PrimaryThread: true,
		ExternalID: "sevt_tool_1", EventType: "agent.tool_result", ThreadSeq: 3, ProcessedAt: now.Add(2 * time.Millisecond),
	}
	tool2 := sessionStreamEvent{
		WorkspaceUUID: "workspace", SessionExternalID: "session", PrimaryThread: true,
		ExternalID: "sevt_tool_2", EventType: "agent.tool_result", ThreadSeq: 4, ProcessedAt: now.Add(3 * time.Millisecond),
	}
	modelStart := sessionStreamEvent{
		WorkspaceUUID: "workspace", SessionExternalID: "session", PrimaryThread: true,
		ExternalID: "sevt_req_2", EventType: "span.model_request_start", ThreadSeq: 5, ProcessedAt: now.Add(4 * time.Millisecond),
	}
	previewStart := sessionStreamEvent{
		WorkspaceUUID: "workspace", SessionExternalID: "session", PrimaryThread: true,
		ExternalID: "sevt_msg_2", EventType: "event_start", ModelRequestID: "sevt_req_2", PreviewSequence: 1,
		Payload: json.RawMessage(`{"type":"event_start","event":{"id":"sevt_msg_2","type":"agent.message"}}`),
	}

	dbOrder := []sessionStreamEvent{anchor, inOrder, tool1, tool2}
	catchUpCalls := 0
	sub.catchUp = func(_ context.Context, cursorID string, _ time.Time) ([]sessionStreamEvent, error) {
		catchUpCalls++
		for i, ev := range dbOrder {
			if ev.ExternalID == cursorID {
				return append([]sessionStreamEvent(nil), dbOrder[i+1:]...), nil
			}
		}
		return nil, nil
	}

	h.streams.broadcastEvent(anchor)
	h.streams.broadcastEvent(inOrder)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for _, want := range []string{"sevt_model_end", "sevt_tool_0"} {
		got, err := sub.Receive(ctx)
		if err != nil || got.ExternalID != want {
			t.Fatalf("in-order got = (%+v, %v), want %s", got, err, want)
		}
	}
	if catchUpCalls != 0 {
		t.Fatalf("catchUpCalls after in-order events = %d, want 0", catchUpCalls)
	}

	h.streams.broadcastEvent(tool2)
	h.streams.broadcastEvent(tool1)
	h.streams.broadcastEvent(modelStart)
	h.streams.broadcastEvent(previewStart)

	for _, want := range []string{"sevt_tool_1", "sevt_tool_2", "sevt_req_2", "sevt_msg_2"} {
		got, err := sub.Receive(ctx)
		if err != nil || got.ExternalID != want {
			t.Fatalf("got=(%s, %s, %v), want %s", got.ExternalID, got.EventType, err, want)
		}
	}
	if catchUpCalls != 1 {
		t.Fatalf("catchUpCalls = %d, want 1 (only gap triggers DB; in-order and late duplicates skip DB)", catchUpCalls)
	}
}
