package feishu

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/superduck-ai/open-managed-agents/internal/channels/contracts"
)

type recordedCardKitCall struct {
	method string
	path   string
	body   map[string]any
}

func TestCardKitStreamingFlowAndFinalClose(t *testing.T) {
	var mu sync.Mutex
	var calls []recordedCardKitCall
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/tenant_access_token/internal") {
			_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"token","expire":7200}`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		calls = append(calls, recordedCardKitCall{method: r.Method, path: r.URL.Path, body: body})
		mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/open-apis/cardkit/v1/cards":
			_, _ = w.Write([]byte(`{"code":0,"data":{"card_id":"card_123"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/open-apis/im/v1/messages":
			_, _ = w.Write([]byte(`{"code":0,"data":{"message_id":"om_card_1"}}`))
		default:
			_, _ = w.Write([]byte(`{"code":0}`))
		}
	}))
	defer server.Close()
	adapter := &Adapter{Client: lark.NewClient("cli_test", "secret", lark.WithOpenBaseUrl(server.URL))}
	stream, err := adapter.OpenReply(t.Context(), &contracts.Message{ChatType: "p2p", ChatID: "oc_1"})
	if err != nil {
		t.Fatal(err)
	}
	if stream.Receipt() != "om_card_1" {
		t.Fatalf("message_id = %q", stream.Receipt())
	}
	stateful := stream.(contracts.StatefulReplyStream)
	if state := stateful.StreamState(); state.CardID != "card_123" || state.Sequence != 0 {
		t.Fatalf("初始 CardState 异常: %+v", state)
	}
	stop := contracts.ActionValue{Kind: "stop"}
	if err := stream.Update(t.Context(), contracts.Reply{Status: "正在输出", StopValue: &stop, Blocks: []contracts.ReplyBlock{{Text: "你好"}}}); err != nil {
		t.Fatal(err)
	}
	if err := stream.Update(t.Context(), contracts.Reply{Status: "正在输出", StopValue: &stop, Blocks: []contracts.ReplyBlock{{Text: "你好，世界"}}}); err != nil {
		t.Fatal(err)
	}
	if err := stream.Update(t.Context(), contracts.Reply{Status: "正在输出", StopValue: &stop, Blocks: []contracts.ReplyBlock{{Text: "你好，世界"}}}); err != nil {
		t.Fatal(err)
	}
	if err := stream.Update(t.Context(), contracts.Reply{Status: "正在调用工具", StopValue: &stop, Blocks: []contracts.ReplyBlock{{Text: "你好，世界"}, {Tool: &contracts.ReplyTool{ID: "t1", Name: "Bash", Status: "running"}}}}); err != nil {
		t.Fatal(err)
	}
	if err := stream.Update(t.Context(), contracts.Reply{Ended: true, Status: "已完成", Blocks: []contracts.ReplyBlock{{Text: "最终答案"}}}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 6 {
		t.Fatalf("应有 6 次 API 调用（建卡+发卡+全卡+流式文本+工具结构+终态全卡），实际 %d 次: %+v", len(calls), calls)
	}
	if calls[1].path != "/open-apis/im/v1/messages" || !strings.Contains(calls[1].body["content"].(string), `"card_id":"card_123"`) {
		t.Fatalf("发消息未引用 card_id: %+v", calls[1])
	}
	if calls[2].path != "/open-apis/cardkit/v1/cards/card_123" || calls[2].body["sequence"].(float64) != 1 {
		t.Fatalf("首次结构变更应走 Card.Update seq=1: %+v", calls[2])
	}
	if calls[3].path != "/open-apis/cardkit/v1/cards/card_123/elements/md_0/content" || calls[3].body["sequence"].(float64) != 2 || calls[3].body["content"] != "你好，世界" {
		t.Fatalf("纯文本增量应走 CardElement.Content 快路径 seq=2: %+v", calls[3])
	}
	if calls[4].path != "/open-apis/cardkit/v1/cards/card_123" || calls[4].body["sequence"].(float64) != 3 {
		t.Fatalf("工具面板变化应切回 Card.Update seq=3: %+v", calls[4])
	}
	finalCard := calls[5].body["card"].(map[string]any)["data"].(string)
	if calls[5].path != "/open-apis/cardkit/v1/cards/card_123" || calls[5].body["sequence"].(float64) != 4 || strings.Contains(finalCard, `"streaming_mode":true`) {
		t.Fatalf("终态必须关闭 streaming_mode seq=4: %+v", calls[5])
	}
}

func TestCardKitStreamingClosed300309FallsBackToCardUpdate(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/tenant_access_token/internal") {
			_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"token","expire":7200}`))
			return
		}
		paths = append(paths, r.URL.Path)
		switch {
		case r.URL.Path == "/open-apis/cardkit/v1/cards":
			_, _ = w.Write([]byte(`{"code":0,"data":{"card_id":"card_closed"}}`))
		case r.URL.Path == "/open-apis/im/v1/messages":
			_, _ = w.Write([]byte(`{"code":0,"data":{"message_id":"om_closed"}}`))
		case strings.HasSuffix(r.URL.Path, "/content"):
			_, _ = w.Write([]byte(`{"code":300309,"msg":"streaming closed"}`))
		default:
			_, _ = w.Write([]byte(`{"code":0}`))
		}
	}))
	defer server.Close()
	adapter := &Adapter{Client: lark.NewClient("cli_test", "secret", lark.WithOpenBaseUrl(server.URL))}
	stream, err := adapter.OpenReply(t.Context(), &contracts.Message{ChatType: "p2p", ChatID: "oc_1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Update(t.Context(), contracts.Reply{Status: "正在输出", Blocks: []contracts.ReplyBlock{{Text: "第一段"}}}); err != nil {
		t.Fatal(err)
	}
	if err := stream.Update(t.Context(), contracts.Reply{Status: "正在输出", Blocks: []contracts.ReplyBlock{{Text: "第一段追加"}}}); err != nil {
		t.Fatalf("300309 流式关闭后应自动降级全卡更新，不应报错: %v", err)
	}
	if len(paths) < 5 || paths[len(paths)-2] != "/open-apis/cardkit/v1/cards/card_closed/elements/md_0/content" || paths[len(paths)-1] != "/open-apis/cardkit/v1/cards/card_closed" {
		t.Fatalf("300309 后未降级为 Card.Update: %v", paths)
	}
}

func TestCardKitSequenceConflict300317JumpsAndRetries(t *testing.T) {
	var sequences []int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/tenant_access_token/internal") {
			_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"token","expire":7200}`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Sequence int `json:"sequence"`
		}
		_ = json.Unmarshal(raw, &body)
		sequences = append(sequences, body.Sequence)
		if len(sequences) == 1 {
			_, _ = w.Write([]byte(`{"code":300317,"msg":"sequence conflict"}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":0}`))
	}))
	defer server.Close()
	adapter := &Adapter{Client: lark.NewClient("cli_test", "secret", lark.WithOpenBaseUrl(server.URL))}
	stream := adapter.ResumeReplyWithState("om_1", contracts.ReplyStreamState{CardID: "card_seq", Sequence: 5})
	if err := stream.Update(t.Context(), contracts.Reply{Ended: true, Status: "已完成", Blocks: []contracts.ReplyBlock{{Text: "恢复成功"}}}); err != nil {
		t.Fatalf("300317 序号冲突应跳跃重试成功: %v", err)
	}
	if len(sequences) != 2 || sequences[0] != 106 || sequences[1] != 207 {
		t.Fatalf("序号恢复与跳跃不符合预期: %v", sequences)
	}
}

func TestCardKitPermissionDeniedFallsBackToLegacyPatch(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/tenant_access_token/internal") {
			_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"token","expire":7200}`))
			return
		}
		paths = append(paths, r.Method+" "+r.URL.Path)
		switch {
		case r.URL.Path == "/open-apis/cardkit/v1/cards":
			_, _ = w.Write([]byte(`{"code":99991672,"msg":"no cardkit permission"}`))
		case r.URL.Path == "/open-apis/im/v1/messages/om_parent/reply":
			_, _ = w.Write([]byte(`{"code":0,"data":{"message_id":"om_legacy"}}`))
		case r.URL.Path == "/open-apis/im/v1/messages/om_legacy":
			_, _ = w.Write([]byte(`{"code":0}`))
		default:
			_, _ = w.Write([]byte(`{"code":0}`))
		}
	}))
	defer server.Close()
	adapter := &Adapter{Client: lark.NewClient("cli_test", "secret", lark.WithOpenBaseUrl(server.URL)), Config: Config{ReplyInThread: true}}
	stream, err := adapter.OpenReply(t.Context(), &contracts.Message{ChatType: "group", ChatID: "oc_1", MessageID: "om_parent"})
	if err != nil {
		t.Fatalf("无 cardkit 权限时应平滑降级为旧卡片发送: %v", err)
	}
	if err := stream.Update(t.Context(), contracts.Reply{Ended: true, Status: "已完成", Blocks: []contracts.ReplyBlock{{Text: "降级更新"}}}); err != nil {
		t.Fatal(err)
	}
	if len(paths) != 3 || paths[2] != "PATCH /open-apis/im/v1/messages/om_legacy" {
		t.Fatalf("降级后应继续走 im.v1.message.patch: %v", paths)
	}
}

func TestPatch230099IsPermanentError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/tenant_access_token/internal") {
			_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"token","expire":7200}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":230099,"msg":"failed to create card content"}`))
	}))
	defer server.Close()
	stream := &ReplyStream{Client: lark.NewClient("cli_test", "secret", lark.WithOpenBaseUrl(server.URL)), messageID: "om_bad"}
	if err := stream.Update(t.Context(), contracts.Reply{Ended: true}); !errors.Is(err, contracts.ErrReplyUpdatePermanent) {
		t.Fatalf("230099 应识别为不可重试错误: %v", err)
	}
}

func TestSendFinalReplyRendersCompactSummaryAndSendsMessage(t *testing.T) {
	var sentBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/tenant_access_token/internal") {
			_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"token","expire":7200}`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &sentBody)
		_, _ = w.Write([]byte(`{"code":0,"data":{"message_id":"om_final_msg"}}`))
	}))
	defer server.Close()
	adapter := &Adapter{Client: lark.NewClient("cli_test", "secret", lark.WithOpenBaseUrl(server.URL))}
	id, err := adapter.SendFinalReply(t.Context(), &contracts.Message{ChatType: "p2p", ChatID: "oc_1"}, contracts.Reply{
		Ended:       true,
		Status:      "已完成",
		Title:       "已完成 · 2s",
		DeliveryKey: "final-abc123",
		Blocks: []contracts.ReplyBlock{
			{Tool: &contracts.ReplyTool{Name: "Bash"}},
			{Text: "结论：问题已经完全修复。"},
		},
	})
	if err != nil || id != "om_final_msg" {
		t.Fatalf("发送最终回复失败: id=%q err=%v", id, err)
	}
	content, _ := sentBody["content"].(string)
	if sentBody["uuid"] != "final-abc123" || !strings.Contains(content, `"summary":{"content":"结论：问题已经完全修复。"}`) || !strings.Contains(content, `"template":"blue"`) || !strings.Contains(content, `"collapsible_panel"`) || strings.Contains(content, "已完成 · 2s") {
		t.Fatalf("最终回复卡片格式不符合预期: uuid=%v content=%s", sentBody["uuid"], content)
	}
}

func TestRenderEmptyEndedProcessCardIsHeaderlessSingleLine(t *testing.T) {
	rendered := Render(contracts.Reply{Ended: true, Status: "已完成", Title: "已完成 · 3s"})
	if strings.Contains(rendered, `"header"`) || !strings.Contains(rendered, `"token":"yes_outlined"`) || !strings.Contains(rendered, `"content":"完成 · 3s"`) {
		t.Fatalf("无工具终态过程卡应为无头原生图标状态卡: %s", rendered)
	}
	stopped := Render(contracts.Reply{Ended: true, Interrupted: true, Status: "已停止", Title: "已停止 · 1m 33s", Blocks: []contracts.ReplyBlock{{Text: "已停止本轮任务。"}}})
	if strings.Contains(stopped, `"header"`) || !strings.Contains(stopped, `"token":"stop_outlined"`) || !strings.Contains(stopped, `"color":"grey"`) || strings.Contains(stopped, "已停止本轮任务。") {
		t.Fatalf("停止状态卡应为无头灰色停止图标单行卡: %s", stopped)
	}
	withTools := Render(contracts.Reply{
		Ended:  true,
		Status: "已完成",
		Title:  "已完成 · 8s",
		Blocks: []contracts.ReplyBlock{{Tool: &contracts.ReplyTool{Name: "Bash"}}},
	})
	var top map[string]any
	if err := json.Unmarshal([]byte(withTools), &top); err != nil {
		t.Fatal(err)
	}
	if top["header"] != nil || !strings.Contains(withTools, `"token":"yes_outlined"`) || !strings.Contains(withTools, `"collapsible_panel"`) {
		t.Fatalf("带工具终态过程卡应保持同一无头原生图标样式并保留折叠面板: %s", withTools)
	}
}
