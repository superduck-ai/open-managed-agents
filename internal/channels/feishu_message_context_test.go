package channels

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	channeltypes "github.com/larksuite/oapi-sdk-go/v3/channel/types"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

func TestFeishuMessageContextReachesAssistant(t *testing.T) {
	const card = `{"schema":"2.0","body":{"elements":[{"tag":"markdown","content":"卡片正文"}]}}`
	const tableCard = `{"schema":"2.0","header":{"title":{"tag":"plain_text","content":"入库单"}},"body":{"elements":[{"tag":"table","columns":[{"name":"item","display_name":"商品","data_type":"text"},{"name":"qty","display_name":"数量","data_type":"number"},{"name":"state","display_name":"状态","data_type":"options"}],"rows":[{"item":"商品A","qty":3,"state":[{"text":"已入库","color":"green"},{"text":"已核对","color":"blue"}]},{"item":"商品B","qty":5},{"item":"商品B","qty":5}]},{"tag":"markdown","content":"合计 13 件"}]}}`
	bigCard := strings.Repeat("卡片长正文", 5000)
	bigQuote := strings.Repeat("引用长正文", 9000) + "结尾标记"
	for _, tc := range []struct {
		name, kind, content, chatType, parent, root, thread, lookup, response string
		want, absent                                                          []string
		lookupStatus                                                          int
	}{
		{
			name: "其他群的引用不可用但本条仍发送", kind: "text", content: `{"text":"当前问题"}`,
			parent: "om_quote", lookup: "om_quote",
			response: `{"code":0,"data":{"items":[{"message_id":"om_quote","chat_id":"other","msg_type":"text","body":{"content":"{\"text\":\"其他群私文\"}"}}]}}`,
			want:     []string{"飞书引用原文", "原消息不可读", "当前问题"}, absent: []string{"其他群私文"},
		},
		{
			name: "详情请求失败时保留回复", kind: "text", content: `{"text":"本条正文"}`,
			parent: "om_quote", lookup: "om_quote", response: `{"code":230027,"msg":"denied"}`,
			want: []string{"飞书引用原文", "暂时无法读取", "本条正文"}, lookupStatus: http.StatusBadRequest,
		},
		{
			name: "引用损坏卡片时保留提问", kind: "text", content: `{"text":"当前问题"}`, parent: "om_quote", lookup: "om_quote",
			response: `{"code":0,"data":{"items":[{"message_id":"om_quote","chat_id":"oc_context","msg_type":"interactive","body":{"content":"{"}}]}}`,
			want:     []string{"原消息不可读", "当前问题"}, absent: []string{"[interactive card]"},
		},
		{
			name: "合并转发中损坏卡片保留占位", kind: "merge_forward", content: "Merged and Forwarded Message", lookup: "om_current",
			response: `{"code":0,"data":{"items":[{"message_id":"om_current","chat_id":"oc_context","msg_type":"merge_forward"},{"message_id":"om_child","upper_message_id":"om_current","msg_type":"interactive","body":{"content":"{"}}]}}`,
			want:     []string{"forwarded_messages", "[interactive card]"}, absent: []string{"原消息不可读"},
		},
		{
			name: "先读卡片事件的原始DSL", kind: "interactive",
			content: `{"elements":[[{"tag":"text","text":"升级客户端"}]],"user_dsl":"{\"schema\":\"2.0\",\"body\":{\"elements\":[{\"tag\":\"markdown\",\"content\":\"卡片正文\"}]}}"}`,
			want:    []string{"飞书交互卡片", "卡片正文"}, absent: []string{"升级客户端", "[interactive card]", `"schema":`, `"tag":`},
		},
		{
			name: "卡片事件正文超限本地截断不回查", kind: "interactive",
			content: `{"user_dsl":"{\"schema\":\"2.0\",\"body\":{\"elements\":[{\"tag\":\"markdown\",\"content\":\"` + bigCard + `\"}]}}"}`,
			want:    []string{"飞书交互卡片", "[其余内容已省略]"}, absent: []string{`"schema":`, "暂时无法读取"},
		},
		{
			name: "降级卡片按本条ID回查", kind: "interactive", content: `{"title":"升级客户端"}`, lookup: "om_current",
			response: `{"code":0,"data":{"items":[{"message_id":"om_current","chat_id":"oc_context","msg_type":"interactive","body":{"content":` + strconv.Quote(card) + `}}]}}`,
			want:     []string{"飞书交互卡片", "卡片正文"}, absent: []string{"升级客户端", "[interactive card]"},
		},
		{
			name: "损坏的卡片DSL按本条ID回查", kind: "interactive", content: `{"user_dsl":"{"}`, lookup: "om_current",
			response: `{"code":0,"data":{"items":[{"message_id":"om_current","chat_id":"oc_context","msg_type":"interactive","body":{"content":` + strconv.Quote(card) + `}}]}}`,
			want:     []string{"飞书交互卡片", "卡片正文"}, absent: []string{"[interactive card]"},
		},
		{
			name: "卡片事件保留表格列名与行内容", kind: "interactive",
			content: `{"user_dsl":` + strconv.Quote(tableCard) + `}`,
			want:    []string{"入库单", "商品", "数量", "状态", "商品A | 3 | 已入库、已核对", "商品B | 5 | \n商品B | 5 |", "合计 13 件"},
		},
		{
			name: "引用卡片保留表格列名与行内容", kind: "text", content: `{"text":"表格里有什么"}`, parent: "om_quote", lookup: "om_quote",
			response: `{"code":0,"data":{"items":[{"message_id":"om_quote","chat_id":"oc_context","msg_type":"interactive","body":{"content":` + strconv.Quote(tableCard) + `}}]}}`,
			want:     []string{"飞书引用原文", "商品A | 3 | 已入库、已核对", "商品B | 5", "表格里有什么"},
		},
		{
			name: "合并转发带上跨群子消息正文和层级", kind: "merge_forward", content: "Merged and Forwarded Message", lookup: "om_current",
			response: `{"code":0,"data":{"items":[{"message_id":"om_current","chat_id":"oc_context","msg_type":"merge_forward"},{"message_id":"om_child","chat_id":"source","upper_message_id":"om_current","msg_type":"interactive","body":{"content":` + strconv.Quote(tableCard) + `}},{"message_id":"om_text","chat_id":"source","upper_message_id":"om_current","msg_type":"text","body":{"content":"{\"text\":\"转发正文\"}"}}]}}`,
			want:     []string{"forwarded_messages", "入库单", "商品A | 3 | 已入库、已核对", "转发正文"}, absent: []string{"Merged and Forwarded Message"},
		},
		{
			name: "引用合并转发沿用子消息展开", kind: "text", content: `{"text":"汇总这些消息"}`, parent: "om_quote", lookup: "om_quote",
			response: `{"code":0,"data":{"items":[{"message_id":"om_quote","chat_id":"oc_context","msg_type":"merge_forward"},{"message_id":"om_text","chat_id":"source","upper_message_id":"om_quote","msg_type":"text","body":{"content":"{\"text\":\"转发正文\"}"}}]}}`,
			want:     []string{"飞书引用原文", "forwarded_messages", "转发正文", "汇总这些消息"},
		},
		{
			name: "群聊普通引用使用parent而非root", kind: "text", content: `{"text":"@_user_1 追问"}`, chatType: "group",
			parent: "om_quote", root: "om_root", lookup: "om_quote",
			response: `{"code":0,"data":{"items":[{"message_id":"om_quote","chat_id":"oc_context","msg_type":"post","body":{"content":"{\"title\":\"引用标题\",\"content\":[[{\"tag\":\"text\",\"text\":\"引用正文\"}]]}"}}]}}`,
			want:     []string{"飞书引用原文", "引用正文", "追问"}, absent: []string{"@_user_1"},
		},
		{
			name: "群聊普通引用的parent等于root仍然回查", kind: "text", content: `{"text":"@_user_1 追问"}`, chatType: "group",
			parent: "om_quote", root: "om_quote", lookup: "om_quote",
			response: `{"code":0,"data":{"items":[{"message_id":"om_quote","chat_id":"oc_context","msg_type":"text","body":{"content":"{\"text\":\"主区引用正文\"}"}}]}}`,
			want:     []string{"主区引用正文", "追问"},
		},
		{
			name: "引用正文超限截断并标记省略", kind: "text", content: `{"text":"继续"}`,
			parent: "om_quote", lookup: "om_quote",
			response: `{"code":0,"data":{"items":[{"message_id":"om_quote","chat_id":"oc_context","msg_type":"text","body":{"content":` + strconv.Quote(`{"text":"`+bigQuote+`"}`) + `}}]}}`,
			want:     []string{"飞书引用原文", "[其余内容已省略]"},
			absent:   []string{"结尾标记"},
		},
		{
			name: "普通话题续聊不反复附上根消息", kind: "text", content: `{"text":"继续"}`,
			parent: "om_root", root: "om_root", thread: "omt_topic", want: []string{"继续"}, absent: []string{"飞书引用原文"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oma, _, recorder := omaTestServer(t, 0)
			worker, fake := testWorker(t, &fakeRuntimeStore{}, oma.URL)
			fake.identity = &channeltypes.BotIdentity{OpenID: "bot"}
			var requests atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/tenant_access_token/internal"):
					_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"token","expire":7200}`))
				case r.Method == http.MethodGet:
					requests.Add(1)
					if r.URL.Path != "/open-apis/im/v1/messages/"+tc.lookup || r.URL.Query().Get("card_msg_content_type") != "user_card_content" {
						t.Errorf("飞书回查请求错误: %s", r.URL)
					}
					if tc.lookupStatus != 0 {
						w.WriteHeader(tc.lookupStatus)
					}
					_, _ = w.Write([]byte(tc.response))
				default:
					_, _ = w.Write([]byte(`{"code":0}`))
				}
			}))
			t.Cleanup(server.Close)
			adapter := worker.adapter.(*feishuChannel)
			adapter.Client = lark.NewClient("cli_test", "secret", lark.WithOpenBaseUrl(server.URL))
			chatType := tc.chatType
			if chatType == "" {
				chatType = "p2p"
			}
			event := &larkim.P2MessageReceiveV1{Event: &larkim.P2MessageReceiveV1Data{
				Sender: &larkim.EventSender{SenderId: &larkim.UserId{OpenId: new("actor")}},
				Message: &larkim.EventMessage{MessageId: new("om_current"), ChatId: new("oc_context"), ChatType: &chatType,
					MessageType: &tc.kind, Content: &tc.content, ParentId: &tc.parent, RootId: &tc.root, ThreadId: &tc.thread},
			}}
			if chatType == "group" {
				event.Event.Message.Mentions = []*larkim.MentionEvent{{Key: new("@_user_1"), Id: &larkim.UserId{OpenId: new("bot")}}}
			}
			if err := adapter.ReceiveEvent(t.Context(), event); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(3 * time.Second)
			for len(recorder.snapshot()) == 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			requestsSent := recorder.snapshot()
			var request struct {
				Events []omaEvent `json:"events"`
			}
			if len(requestsSent) != 1 || json.Unmarshal([]byte(requestsSent[0]), &request) != nil || len(request.Events) != 1 || request.Events[0].Type != "user.message" {
				t.Fatalf("预期提交一条用户消息，实际收到 %v", requestsSent)
			}
			body := eventText(request.Events[0])
			for _, want := range tc.want {
				if !strings.Contains(body, want) {
					t.Fatalf("模型输入缺少 %q: %s", want, body)
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(body, absent) {
					t.Fatalf("模型输入包含 %q: %s", absent, body)
				}
			}
			if (tc.lookup == "" && requests.Load() != 0) || (tc.lookup != "" && requests.Load() != 1) {
				t.Fatalf("飞书回查次数错误: %d", requests.Load())
			}
		})
	}
}
