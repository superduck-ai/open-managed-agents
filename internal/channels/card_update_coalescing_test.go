package channels

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/channels/contracts"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessions"
)

type countingReplyStream struct {
	mu       sync.Mutex
	receipt  string
	updates  []contracts.Reply
	failFunc func(call int, reply contracts.Reply) error
}

func (s *countingReplyStream) Receipt() string { return s.receipt }
func (s *countingReplyStream) Close(context.Context) error {
	return nil
}
func (s *countingReplyStream) Update(_ context.Context, reply contracts.Reply) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	call := len(s.updates) + 1
	s.updates = append(s.updates, reply)
	if s.failFunc != nil {
		return s.failFunc(call, reply)
	}
	return nil
}

type countingAdapter struct {
	channelAdapter
	mu      sync.Mutex
	stream  *countingReplyStream
	opens   int
	resumes int
}

func (a *countingAdapter) OpenReply(context.Context, *channelMessage, ...contracts.Reply) (channelReplyStream, error) {
	a.mu.Lock()
	a.opens++
	a.mu.Unlock()
	return a.stream, nil
}

func (a *countingAdapter) ResumeReply(string) channelReplyStream {
	a.mu.Lock()
	a.resumes++
	a.mu.Unlock()
	return a.stream
}

func replayingEventSubscriber(t *testing.T, events []omaEvent) SessionEventSubscriber {
	t.Helper()
	return func(_ context.Context, _, _ string, _ sessions.StreamOptions) (SessionEventSubscription, error) {
		sub := &testEventSubscription{}
		for index, event := range events {
			payload, err := json.Marshal(event)
			if err != nil {
				return nil, err
			}
			sub.events = append(sub.events, sessions.StreamEvent{
				ExternalID:  event.ID,
				EventType:   event.Type,
				Payload:     payload,
				ProcessedAt: time.Now(),
				Replaying:   index < len(events)-1,
			})
		}
		return sub, nil
	}
}

func TestReplayCoalescesHistoryIntoSingleCardPatch(t *testing.T) {
	store := &fakeRuntimeStore{bindings: map[string]string{"chat:oc_1": "sesn_1"}}
	worker, _ := testWorker(t, store, "http://unused")
	worker.record.IncludeToolCalls = true
	worker.record.IncludeThinking = true
	stream := &countingReplyStream{receipt: "card_resumed"}
	worker.adapter = &countingAdapter{channelAdapter: worker.adapter, stream: stream}
	store.deliveries = map[string]db.ChannelReplyDelivery{
		"chnl_1:input_replay": {
			ChannelExternalID: "chnl_1",
			ChannelType:       "feishu",
			AccountID:         "app_1",
			InputEventID:      "input_replay",
			SessionExternalID: "sesn_1",
			ScopeKey:          "chat:oc_1",
			MessageID:         "msg_1",
			ChatID:            "oc_1",
			ChatType:          "p2p",
			ActorID:           "actor",
			ReplyMessageID:    "card_resumed",
			IncludeThinking:   true,
			IncludeToolCalls:  true,
			State:             "sent",
			LeaseOwner:        "previous",
			LeaseUntil:        time.Now().Add(-time.Second),
		},
	}
	events := []omaEvent{{ID: "input_replay", Type: "user.message"}}
	for i := range 60 {
		toolID := fmt.Sprintf("tool_%d", i)
		events = append(events,
			omaEvent{ID: toolID, Type: "agent.tool_use", Name: "Bash", Input: []byte(`{"command":"echo step"}`)},
			omaEvent{ID: fmt.Sprintf("res_%d", i), Type: "agent.tool_result", ToolUseID: toolID, Content: []byte(`"ok"`)},
		)
	}
	events = append(events,
		omaEvent{ID: "final_msg", Type: "agent.message", Content: []byte(`"最终结论已完成"`)},
		omaEvent{ID: "done", Type: "session.status_idle", StopReason: []byte(`"end_turn"`)},
	)
	worker.supervisor.subscribeEvents = replayingEventSubscriber(t, events)
	task := &channelReplyTask{ctx: t.Context(), scopeKey: "chat:oc_1", sessionID: "sesn_1", inputEventID: "input_replay"}
	if err := worker.streamReply(t.Context(), task, &channelMessage{MessageID: "msg_1", ChatID: "oc_1", ChatType: "p2p", UserID: "actor"}, "key"); err != nil {
		t.Fatal(err)
	}
	stream.mu.Lock()
	defer stream.mu.Unlock()
	if len(stream.updates) != 1 {
		t.Fatalf("历史补读应合并为单次卡片更新，实际更新 %d 次", len(stream.updates))
	}
	final := stream.updates[0]
	if !final.Ended || !strings.Contains(final.Text, "最终结论已完成") {
		t.Fatalf("合并后的最终卡片状态不正确: ended=%v text=%q", final.Ended, final.Text)
	}
}

func TestIntermediateUpdateFailureBacksOffWithoutAbortingStream(t *testing.T) {
	store := &fakeRuntimeStore{bindings: map[string]string{"chat:oc_1": "sesn_1"}}
	worker, _ := testWorker(t, store, "http://unused")
	worker.record.IncludeToolCalls = true
	intermediateFailures := 0
	stream := &countingReplyStream{
		receipt: "card_live",
		failFunc: func(_ int, reply contracts.Reply) error {
			if !reply.Ended && len(reply.Blocks) > 0 {
				intermediateFailures++
				return errors.New("飞书更新卡片失败: 230020 rate limit")
			}
			return nil
		},
	}
	task := &channelReplyTask{ctx: t.Context(), scopeKey: "chat:oc_1", sessionID: "sesn_1", inputEventID: "input_live"}
	runner := newReplyRunner(worker, task, &channelMessage{MessageID: "msg_1", ChatID: "oc_1", ChatType: "p2p", UserID: "actor"})
	runner.stream = stream
	runner.lastUpdate = time.Now().Add(-time.Second)
	started := time.Now()
	if done, err := runner.consumeEvent(t.Context(), omaEvent{ID: "tool_1", Type: "agent.tool_use", Name: "Bash", Input: []byte(`{"command":"ls"}`)}); err != nil || done {
		t.Fatalf("中间态更新失败不应中止流式回复: done=%v err=%v", done, err)
	}
	if intermediateFailures != 1 || runner.updateFailures != 1 {
		t.Fatalf("应实际触发 1 次中间态更新失败: failures=%d runner=%d", intermediateFailures, runner.updateFailures)
	}
	if done, err := runner.consumeEvent(t.Context(), omaEvent{ID: "res_1", Type: "agent.tool_result", ToolUseID: "tool_1", Content: []byte(`"ok"`)}); err != nil || done {
		t.Fatalf("退避窗口内消费后续事件不应失败: done=%v err=%v", done, err)
	}
	if intermediateFailures != 1 {
		t.Fatalf("退避窗口内不得继续提交中间态更新: failures=%d", intermediateFailures)
	}
	if done, err := runner.consumeEvent(t.Context(), omaEvent{ID: "msg_1", Type: "agent.message", Content: []byte(`"中间限频后的最终结果"`)}); err != nil || done {
		t.Fatalf("消费正文不应失败: done=%v err=%v", done, err)
	}
	if done, err := runner.consumeEvent(t.Context(), omaEvent{ID: "done", Type: "session.status_idle", StopReason: []byte(`"end_turn"`)}); err != nil || !done {
		t.Fatalf("终态应强制刷新并收敛: done=%v err=%v", done, err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("中间态失败不应阻塞长退避重试: elapsed=%s", elapsed)
	}
	if !task.normalEnd {
		t.Fatal("应正常收敛至终态")
	}
	stream.mu.Lock()
	defer stream.mu.Unlock()
	last := stream.updates[len(stream.updates)-1]
	if !last.Ended || !strings.Contains(last.Text, "中间限频后的最终结果") {
		t.Fatalf("终态卡片未刷新最终结果: ended=%v text=%q", last.Ended, last.Text)
	}
}

func TestIntermediatePermanentErrorStopsRunner(t *testing.T) {
	store := &fakeRuntimeStore{bindings: map[string]string{"chat:oc_1": "sesn_1"}}
	worker, _ := testWorker(t, store, "http://unused")
	stream := &countingReplyStream{
		receipt: "card_deleted",
		failFunc: func(int, contracts.Reply) error {
			return fmt.Errorf("%w: 230011", contracts.ErrReplyUpdatePermanent)
		},
	}
	runner := newReplyRunner(worker, &channelReplyTask{ctx: t.Context(), scopeKey: "chat:oc_1", sessionID: "sesn_1"}, &channelMessage{})
	runner.stream = stream
	runner.lastUpdate = time.Now().Add(-time.Second)
	_, err := runner.consumeEvent(t.Context(), omaEvent{ID: "msg_1", Type: "agent.message", Content: []byte(`"中间更新"`)})
	if !errors.Is(err, contracts.ErrReplyUpdatePermanent) {
		t.Fatalf("中间态永久错误应立即传播，实际: %v", err)
	}
	if len(stream.updates) != 1 {
		t.Fatalf("中间态永久错误不得重试: attempts=%d", len(stream.updates))
	}
}

func TestFailedFinalCardUpdateDoesNotMarkCardCompleted(t *testing.T) {
	worker, store, _, _, task, _ := artifactDeliveryFixture(t)
	inner := &countingReplyStream{
		receipt: "card",
		failFunc: func(int, contracts.Reply) error {
			return errors.New("final update failed")
		},
	}
	durable := &durableReplyStream{worker: worker, task: task, stream: inner}
	if err := durable.Update(t.Context(), contracts.Reply{Ended: true, Status: "已完成"}); err == nil {
		t.Fatal("终态更新应失败")
	}
	if err := durable.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	state := decodeArtifactDelivery(t, store.deliveries["chnl_1:input"])
	if state.CardCompleted {
		t.Fatal("终态卡片更新失败时不得写入 CardCompleted")
	}
}

type finalNotifierAdapter struct {
	channelAdapter
	mu        sync.Mutex
	sent      []contracts.Reply
	stream    channelReplyStream
	messageID string
}

func (a *finalNotifierAdapter) OpenReply(context.Context, *channelMessage, ...contracts.Reply) (channelReplyStream, error) {
	return a.stream, nil
}

func (a *finalNotifierAdapter) ResumeReply(string) channelReplyStream { return a.stream }

func (a *finalNotifierAdapter) SendFinalReply(_ context.Context, _ *channelMessage, reply contracts.Reply) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sent = append(a.sent, reply)
	return a.messageID, nil
}

func TestFinalReplySendsNewMessageAndCollapsesProcessCard(t *testing.T) {
	store := &fakeRuntimeStore{bindings: map[string]string{"chat:oc_1": "sesn_1"}}
	worker, _ := testWorker(t, store, "http://unused")
	worker.record.IncludeToolCalls = true
	stream := &countingReplyStream{receipt: "om_process"}
	adapter := &finalNotifierAdapter{channelAdapter: worker.adapter, stream: stream, messageID: "om_final_1"}
	worker.adapter = adapter
	stateBytes, _ := json.Marshal(channelArtifactDelivery{Baseline: artifactBaseline{}})
	row := db.ChannelReplyDelivery{
		ChannelExternalID: "chnl_1", ChannelType: "feishu", AccountID: "app_1",
		InputEventID: "input_notify", SessionExternalID: "sesn_1", ScopeKey: "chat:oc_1",
		State: "sent", ReplyMessageID: "om_process", ArtifactDelivery: string(stateBytes),
		LeaseOwner: worker.deliveryOwner, LeaseUntil: time.Now().Add(time.Hour),
	}
	store.deliveries = map[string]db.ChannelReplyDelivery{"chnl_1:input_notify": row}
	task := &channelReplyTask{ctx: t.Context(), scopeKey: "chat:oc_1", sessionID: "sesn_1", inputEventID: "input_notify", delivery: &row}
	runner := newReplyRunner(worker, task, &channelMessage{ChatID: "oc_1", ChatType: "p2p", UserID: "actor"})
	runner.stream = stream
	for _, ev := range []omaEvent{
		{ID: "t1", Type: "agent.tool_use", Name: "Bash", Input: []byte(`{"command":"ls"}`)},
		{ID: "r1", Type: "agent.tool_result", ToolUseID: "t1", Content: []byte(`"ok"`)},
		{ID: "m1", Type: "agent.message", Content: []byte(`"最终完整回答内容"`)},
		{ID: "end", Type: "session.status_idle", StopReason: []byte(`"end_turn"`)},
	} {
		if _, err := runner.consumeEvent(t.Context(), ev); err != nil {
			t.Fatal(err)
		}
	}
	if len(adapter.sent) != 1 || adapter.sent[0].DeliveryKey == "" {
		t.Fatalf("应发送 1 条带幂等键的终态新消息: %+v", adapter.sent)
	}
	lastProcess := stream.updates[len(stream.updates)-1]
	for _, block := range lastProcess.Blocks {
		if block.Tool == nil && strings.Contains(block.Text, "最终完整回答内容") {
			t.Fatalf("过程卡收敛后不应重复包含最终正文: %+v", lastProcess.Blocks)
		}
	}
	saved := decodeArtifactDelivery(t, store.deliveries["chnl_1:input_notify"])
	if saved.FinalMessageID != "om_final_1" {
		t.Fatalf("未持久化 FinalMessageID: %+v", saved)
	}
	if err := runner.deliverFinalReply(t.Context(), adapter, adapter.sent[0]); err != nil {
		t.Fatal(err)
	}
	if len(adapter.sent) != 1 {
		t.Fatalf("已记录 FinalMessageID 时不得重复发送最终消息: count=%d", len(adapter.sent))
	}
}

func TestPermanentUpdateErrorDoesNotRetry(t *testing.T) {
	stream := &countingReplyStream{
		receipt: "card_perm",
		failFunc: func(int, contracts.Reply) error {
			return fmt.Errorf("%w: 230011", contracts.ErrReplyUpdatePermanent)
		},
	}
	started := time.Now()
	err := updateChannelReply(t.Context(), stream, contracts.Reply{Ended: true})
	if !errors.Is(err, contracts.ErrReplyUpdatePermanent) {
		t.Fatalf("应返回永久错误: %v", err)
	}
	if len(stream.updates) != 1 || time.Since(started) > time.Second {
		t.Fatalf("永久错误不得重试: attempts=%d elapsed=%s", len(stream.updates), time.Since(started))
	}
}

func TestArtifactRecoverySkipsCardReplayAfterCardCompleted(t *testing.T) {
	files := &filesServer{resources: []omaResource{{ID: "output", Type: "file", FileID: "file_output", Filename: "result.txt", MimeType: "text/plain", MountPath: "/mnt/user-data/outputs/result.txt"}}}
	server := httptest.NewServer(files.handler(t))
	defer server.Close()
	store := &fakeRuntimeStore{bindings: map[string]string{"chat:oc_1": "sesn_1"}}
	worker, _ := testWorker(t, store, server.URL)
	stream := &countingReplyStream{receipt: "card_done"}
	adapter := &artifactReceiptAdapter{channelAdapter: &countingAdapter{channelAdapter: worker.adapter, stream: stream}}
	worker.adapter = adapter
	worker.online.Store(true)
	subscribed := false
	worker.supervisor.subscribeEvents = func(context.Context, string, string, sessions.StreamOptions) (SessionEventSubscription, error) {
		subscribed = true
		return nil, errors.New("不应再次订阅事件流")
	}
	state, err := json.Marshal(channelArtifactDelivery{Baseline: artifactBaseline{}, CardCompleted: true})
	if err != nil {
		t.Fatal(err)
	}
	store.deliveries = map[string]db.ChannelReplyDelivery{
		"chnl_1:input_art": {
			ChannelExternalID: "chnl_1",
			ChannelType:       "feishu",
			AccountID:         "app_1",
			InputEventID:      "input_art",
			SessionExternalID: "sesn_1",
			ScopeKey:          "chat:oc_1",
			MessageID:         "msg_1",
			ChatID:            "oc_1",
			ChatType:          "p2p",
			ActorID:           "actor",
			ReplyMessageID:    "card_done",
			State:             "sent",
			ArtifactDelivery:  string(state),
			LeaseOwner:        "previous",
			LeaseUntil:        time.Now().Add(-time.Second),
		},
	}
	worker.restoreReplies(t.Context())
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		store.mu.Lock()
		done := store.deliveries["chnl_1:input_art"].State == "completed"
		store.mu.Unlock()
		if done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if subscribed {
		t.Fatal("卡片已完成时恢复产物不得重新订阅事件流")
	}
	stream.mu.Lock()
	updateCount := len(stream.updates)
	stream.mu.Unlock()
	if updateCount != 0 {
		t.Fatalf("卡片已完成时恢复产物不得再次更新卡片: updates=%d", updateCount)
	}
	store.mu.Lock()
	finalState := store.deliveries["chnl_1:input_art"].State
	store.mu.Unlock()
	if finalState != "completed" || adapter.attempts != 1 {
		t.Fatalf("产物恢复未完成: state=%s attempts=%d", finalState, adapter.attempts)
	}
}
