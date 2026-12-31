package feishu

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/superduck-ai/open-managed-agents/internal/channels/contracts"
)

func TestReplyMessageRequestsThreadReply(t *testing.T) {
	var replyBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/tenant_access_token/internal"):
			_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"token","expire":7200}`))
		case r.URL.Path == "/open-apis/im/v1/messages/om_anchor/reply":
			body, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(body, &replyBody); err != nil {
				t.Errorf("解析回复请求: %v", err)
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"message_id":"om_2"}}`))
		default:
			t.Errorf("未预期的请求 %s", r.URL.Path)
			_, _ = w.Write([]byte(`{"code":0}`))
		}
	}))
	defer server.Close()
	adapter := &Adapter{Client: lark.NewClient("cli_test", "secret", lark.WithOpenBaseUrl(server.URL)), Config: Config{ReplyInThread: true}}
	stream, err := adapter.OpenReply(t.Context(), &contracts.Message{ChatType: "p2p", MessageID: "om_input", ThreadReplyTo: "om_anchor"}, contracts.Reply{DeliveryKey: "oauth_key"})
	if err != nil {
		t.Fatal(err)
	}
	if stream.Receipt() != "om_2" {
		t.Fatalf("回复消息 ID = %q", stream.Receipt())
	}
	if replyBody["reply_in_thread"] != true || replyBody["uuid"] != "oauth_key" || replyBody["msg_type"] != "interactive" {
		t.Fatalf("话题卡片必须使用话题回复并透传去重键，实际 %v", replyBody)
	}
}

func TestOAuthCardByOpenIDWithoutDirectChat(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/tenant_access_token/internal") {
			_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"token","expire":7200}`))
			return
		}
		var body struct {
			Recipient string `json:"receive_id"`
			UUID      string `json:"uuid"`
			Type      string `json:"msg_type"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || r.URL.Path != "/open-apis/im/v1/messages" || r.URL.Query().Get("receive_id_type") != "open_id" || body.Recipient != "ou_actor" || body.UUID != "input" || body.Type != "interactive" {
			t.Errorf("授权卡私发请求错误 %+v %v", body, err)
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"message_id":"om_private"}}`))
	}))
	defer server.Close()
	a := &Adapter{Client: lark.NewClient("cli_private", "secret", lark.WithOpenBaseUrl(server.URL)), Config: Config{ReplyInThread: true}}
	stream, err := a.OpenReply(t.Context(), &contracts.Message{ChatType: "p2p", UserID: "ou_actor"}, contracts.Reply{DeliveryKey: "input"})
	if err != nil || stream.Receipt() != "om_private" {
		t.Fatalf("私聊卡片发送失败 %v", err)
	}
}

func TestThreadReplyTargetUsesRestoredTarget(t *testing.T) {
	adapter := &Adapter{Config: Config{ReplyInThread: true}}
	if got := adapter.threadReplyTarget(&contracts.Message{ChatType: "group", MessageID: "oauth:source", ThreadReplyTo: "om_origin"}); got != "om_origin" {
		t.Fatalf("恢复消息未沿用原回复目标: %q", got)
	}
	if got := adapter.threadReplyTarget(&contracts.Message{ChatType: "group", MessageID: "oauth:source", OAuthTurn: &contracts.OAuthTurn{ReplyTo: "om_origin"}}); got != "om_origin" {
		t.Fatalf("OAuth 续办未使用原回复目标: %q", got)
	}
	if got := adapter.threadReplyTarget(&contracts.Message{ChatType: "group", MessageID: "om_direct"}); got != "om_direct" {
		t.Fatalf("普通群消息回退目标错误: %q", got)
	}
}

func TestRenderBoundsCardJSONSize(t *testing.T) {
	blocks := make([]contracts.ReplyBlock, 0, 160)
	for i := range 150 {
		blocks = append(blocks, contracts.ReplyBlock{
			Tool: &contracts.ReplyTool{
				ID:     "tool",
				Name:   "Bash",
				Input:  `{"command":"python3 /root/very/long/script/path/check_scheduler.py --step=` + strings.Repeat("x", 60) + `"}`,
				Output: strings.Repeat("output ", 200),
				Status: "done",
			},
		})
		if i == 100 {
			blocks = append(blocks, contracts.ReplyBlock{Text: strings.Repeat("很长的中间分析正文内容。", 1200)})
		}
	}
	blocks = append(blocks, contracts.ReplyBlock{Text: "最终核实结论：德国调度已切换完成"})
	rendered := Render(contracts.Reply{Ended: true, Status: "已完成", Blocks: blocks})
	if len(rendered) > maxCardBytes {
		t.Fatalf("卡片 JSON 超过体积上限: got=%d max=%d", len(rendered), maxCardBytes)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(rendered), &parsed); err != nil {
		t.Fatalf("截断后卡片不是合法 JSON: %v", err)
	}
	if !strings.Contains(rendered, "最终核实结论：德国调度已切换完成") {
		t.Fatalf("截断后应保留最终结论正文: %s", rendered)
	}
	singleBlock := Render(contracts.Reply{
		Ended:  true,
		Status: "已完成",
		Blocks: []contracts.ReplyBlock{{Text: strings.Repeat("很长的单块分析内容。", 3000) + "单块最终结论"}},
	})
	if len(singleBlock) > maxCardBytes || !strings.Contains(singleBlock, "单块最终结论") {
		t.Fatalf("单块超长文本也必须截断在上限内并保留尾部结论: len=%d max=%d", len(singleBlock), maxCardBytes)
	}
	interleaved := make([]contracts.ReplyBlock, 0, 65)
	for range 30 {
		interleaved = append(interleaved,
			contracts.ReplyBlock{Text: "中间说明：" + strings.Repeat("记录步骤", 20)},
			contracts.ReplyBlock{Tool: &contracts.ReplyTool{
				ID:     "t",
				Name:   "Bash",
				Input:  `{"command":"echo ` + strings.Repeat("a", 500) + `"}`,
				Output: strings.Repeat("stdout ", 180),
				Status: "done",
			}},
		)
	}
	interleaved = append(interleaved, contracts.ReplyBlock{Text: "交替工具最终结论"})
	interleavedCard := Render(contracts.Reply{Ended: true, Status: "已完成", Blocks: interleaved})
	if len(interleavedCard) > maxCardBytes || !strings.Contains(interleavedCard, "交替工具最终结论") {
		t.Fatalf("交替工具与文本超限时必须兜底省略历史工具并控制在上限内: len=%d max=%d", len(interleavedCard), maxCardBytes)
	}
}

func TestPatchClassifiesPermanentFeishuErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/tenant_access_token/internal"):
			_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"token","expire":7200}`))
		case r.URL.Path == "/open-apis/im/v1/messages/om_deleted":
			_, _ = w.Write([]byte(`{"code":230011,"msg":"message withdrawn"}`))
		default:
			_, _ = w.Write([]byte(`{"code":230020,"msg":"rate limit"}`))
		}
	}))
	defer server.Close()
	client := lark.NewClient("cli_test", "secret", lark.WithOpenBaseUrl(server.URL))
	deleted := &ReplyStream{Client: client, messageID: "om_deleted"}
	if err := deleted.Update(t.Context(), contracts.Reply{Ended: true}); !errors.Is(err, contracts.ErrReplyUpdatePermanent) {
		t.Fatalf("消息撤回错误应标记为不可重试: %v", err)
	}
	limited := &ReplyStream{Client: client, messageID: "om_limited"}
	if err := limited.Update(t.Context(), contracts.Reply{Ended: true}); err == nil || errors.Is(err, contracts.ErrReplyUpdatePermanent) {
		t.Fatalf("限频错误应保持可重试: %v", err)
	}
}
