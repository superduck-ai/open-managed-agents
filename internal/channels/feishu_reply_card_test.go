package channels

import (
	"context"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessions"
)

func TestConversationCardDurationUnits(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		elapsed time.Duration
		want    string
	}{
		{999 * time.Millisecond, "0s"},
		{59*time.Second + 999*time.Millisecond, "59s"},
		{time.Minute, "1m"},
		{68 * time.Second, "1m 8s"},
		{time.Hour - time.Millisecond, "59m 59s"},
		{time.Hour, "1h"},
		{time.Hour + 5*time.Second, "1h 5s"},
		{time.Hour + time.Minute, "1h 1m"},
		{3665 * time.Second, "1h 1m 5s"},
	} {
		reply := channelReply{startedAt: start, endedAt: start.Add(tc.elapsed), status: "已完成", ended: true}
		if got := reply.view().Title; got != "已完成 · "+tc.want {
			t.Errorf("耗时 %s 的卡片标题为 %q，期望已完成 · %s", tc.elapsed, got, tc.want)
		}
	}
}

func TestConversationCardTerminalDuration(t *testing.T) {
	worker, _ := testWorker(t, &fakeRuntimeStore{}, "http://unused")
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	task := &channelReplyTask{inputEventID: "input", sessionID: "session"}
	runner := newReplyRunner(worker, task, &channelMessage{})
	updates := make(chan capturedTestUpdate, 1)
	runner.stream = capturedTestReply{updates}
	sub := &testEventSubscription{failure: context.Canceled, events: []sessions.StreamEvent{
		{ExternalID: "input", EventType: "user.message", Payload: []byte(`{}`), ProcessedAt: start},
		{ExternalID: "end", EventType: "session.status_idle", Payload: []byte(`{"stop_reason":{"type":"end_turn"}}`), ProcessedAt: start.Add(12900 * time.Millisecond)},
	}}
	done, _, _, err := runner.receiveSubscription(t.Context(), sub, "input", true)
	if err != nil || !done || runner.reply.status != "已完成" {
		t.Fatalf("订阅未正常结束: %v %v", done, err)
	}
	if len(updates) != 1 {
		t.Fatal("未收到终态卡片")
	}
	if got := (<-updates).card; !strings.Contains(got, "已完成 · 12s") {
		t.Fatalf("卡片未使用事件时间差: %s", got)
	}
}

func TestConversationCardHistoryDuration(t *testing.T) {
	worker, _ := testWorker(t, &fakeRuntimeStore{}, "http://unused")
	for _, tc := range []struct{ end, title string }{
		{`"2026-01-01T00:00:12Z"`, "已停止 · 12s"},
		{`"2026-01-01T00:01:08.205881Z"`, "已停止 · 1m 8s"},
		{`null`, ""},
		{`"2025-12-31T23:59:59Z"`, ""},
	} {
		runner := newReplyRunner(worker, &channelReplyTask{inputEventID: "input"}, &channelMessage{})
		runner.stream = capturedTestReply{make(chan capturedTestUpdate, 1)}
		done, err := runner.consumeHistory(t.Context(), []omaEvent{
			{ID: "input", Type: "user.message", ProcessedAt: []byte(`"2026-01-01T00:00:00Z"`)},
			{ID: "end", Type: "session.status_idle", StopReason: []byte(`{"type":"interrupted"}`), ProcessedAt: []byte(tc.end)},
		})
		if err != nil || !done || runner.reply.view().Title != tc.title || runner.reply.status != "已停止" {
			t.Fatalf("历史回放终态错误: %q %v", runner.reply.view().Title, err)
		}
	}
}

func TestConversationCardKeepsMigratedStructure(t *testing.T) {
	reply := channelReply{thinking: true}
	record := db.ChannelRecord{IncludeThinking: true, IncludeToolCalls: true}
	reply.consume(record, omaEvent{ID: "evt_tool", Type: "agent.tool_use", Name: "bash", Input: []byte(`{"command":"printf identity_after_restart_852"}`)})
	var running struct {
		Header struct {
			Title struct {
				Content string `json:"content"`
			} `json:"title"`
			Template string `json:"template"`
		} `json:"header"`
	}
	if err := json.Unmarshal([]byte(reply.render()), &running); err != nil {
		t.Fatal(err)
	}
	if running.Header.Template != "blue" || running.Header.Title.Content != "正在调用工具" {
		t.Fatalf("运行卡片缺少旧版状态标题: %s", reply.render())
	}
	reply.consume(record, omaEvent{Type: "agent.tool_result", ToolUseID: "evt_tool", Content: []byte(`[{"type":"text","text":"identity_after_restart_852"}]`)})
	reply.consume(record, omaEvent{Type: "agent.message", Content: []byte(`[{"type":"text","text":"工具已返回。"}]`)})
	reply.consume(record, omaEvent{Type: "session.status_idle", StopReason: []byte(`{"type":"end_turn"}`)})
	got := reply.render()
	if !strings.Contains(got, `"collapsible_panel"`) || !strings.Contains(got, "identity_after_restart_852") || !strings.Contains(got, "已完成") || strings.Contains(got, "正在思考") {
		t.Fatalf("完成卡片必须保留状态和可展开工具面板: %s", got)
	}
}

func TestOrdinaryConversationUsesCardWhenThinkingIsHidden(t *testing.T) {
	worker, fake := testWorker(t, &fakeRuntimeStore{}, "")
	worker.record.IncludeThinking = false
	stream, err := worker.adapter.OpenReply(t.Context(), &channelMessage{ChatID: "oc_1"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close(context.Background())
	if err := stream.Update(t.Context(), (&channelReply{}).view()); err != nil {
		t.Fatal(err)
	}
	if len(fake.inputs) != 1 || fake.inputs[0].Card == "" || fake.inputs[0].Markdown != "" {
		t.Fatalf("思考开关不能切换普通回复格式: %+v", fake.inputs)
	}
}

func TestRunningCardHasStopButtonAndFinalCardRemovesIt(t *testing.T) {
	reply := channelReply{stopValue: &channelActionValue{Kind: "stop", ChannelID: "chnl_1", ScopeKey: "chat:oc_1", SessionID: "sesn_1", ToolUseID: "evt_input", OpenID: "ou_1"}}
	if !strings.Contains(reply.render(), "停止对话") {
		t.Fatal("运行卡片缺少停止按钮")
	}
	reply.consume(db.ChannelRecord{}, omaEvent{Type: "session.status_idle", StopReason: []byte(`{"type":"end_turn"}`)})
	if strings.Contains(reply.render(), "停止对话") {
		t.Fatal("已结束卡片不能继续显示停止按钮")
	}
}

func TestUserInterruptOverridesUpstreamEndTurn(t *testing.T) {
	reply := channelReply{stopValue: &channelActionValue{Kind: "stop"}}
	reply.consume(db.ChannelRecord{}, omaEvent{Type: "user.interrupt"})
	if !strings.Contains(reply.render(), "正在停止") || strings.Contains(reply.render(), "停止对话") {
		t.Fatalf("中断请求发出后应等待确认并移除按钮: %s", reply.render())
	}
	reply.consume(db.ChannelRecord{}, omaEvent{Type: "session.status_idle", StopReason: []byte(`{"type":"end_turn"}`)})
	if !strings.Contains(reply.render(), "已停止") || strings.Contains(reply.render(), "已完成") {
		t.Fatalf("真实中断不能被上游 end_turn 覆盖: %s", reply.render())
	}
}
