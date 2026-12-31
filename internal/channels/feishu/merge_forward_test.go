package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/larksuite/oapi-sdk-go/v3/channel"
	channeltypes "github.com/larksuite/oapi-sdk-go/v3/channel/types"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"github.com/superduck-ai/open-managed-agents/internal/channels/contracts"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (fn roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func newTestFeishuAdapter(t *testing.T, handler http.HandlerFunc, receive func(context.Context, *contracts.Message) error) *Adapter {
	t.Helper()
	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"token","expire":7200}`))
			return
		case "/open-apis/bot/v3/info":
			_, _ = w.Write([]byte(`{"code":0,"bot":{"open_id":"ou_bot","app_name":"OMA"}}`))
			return
		}
		handler(w, r)
	})
	httpClient := &http.Client{
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			recorder := httptest.NewRecorder()
			mux.ServeHTTP(recorder, r)
			return recorder.Result(), nil
		}),
	}
	client := lark.NewClient("cli_test", "secret", lark.WithOpenBaseUrl("https://open.feishu.test"), lark.WithHttpClient(httpClient))
	bot := channel.NewChannel(client, nil, channeltypes.WithPolicyConfig(channeltypes.PolicyConfig{DMMode: "open"}))
	return &Adapter{
		Config:  Config{AppID: "cli_test", Receive: receive},
		Client:  client,
		Channel: bot,
	}
}

func mergeForwardReceiveEvent(messageID string) *larkim.P2MessageReceiveV1 {
	now := strconv.FormatInt(time.Now().UnixMilli(), 10)
	content := "Merged and Forwarded Message"
	return &larkim.P2MessageReceiveV1{
		Event: &larkim.P2MessageReceiveV1Data{
			Sender: &larkim.EventSender{SenderId: &larkim.UserId{OpenId: new("ou_user")}},
			Message: &larkim.EventMessage{
				MessageId:   new(messageID),
				ChatId:      new("oc_p2p"),
				ChatType:    new("p2p"),
				MessageType: new("merge_forward"),
				CreateTime:  new(now),
				Content:     &content,
			},
		},
	}
}

func TestFeishuMergeForwardExpandsSubMessagesAndCards(t *testing.T) {
	var gotQuery string
	var received *contracts.Message
	adapter := newTestFeishuAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/open-apis/im/v1/messages/om_root" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		gotQuery = r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"items": []map[string]any{
					{"message_id": "om_root", "msg_type": "merge_forward", "body": map[string]any{"content": "Merged and Forwarded Message"}},
					{
						"message_id":       "om_2",
						"upper_message_id": "om_root",
						"msg_type":         "post",
						"create_time":      "1796868060000",
						"sender":           map[string]any{"id": "ou_2", "sender_type": "user", "sender_name": "李四"},
						"body":             map[string]any{"content": `{"title":"排查记录","content":[[{"tag":"text","text":"附图如下"},{"tag":"img","image_key":"img_1"}]]}`},
					},
					{
						"message_id":       "om_1",
						"upper_message_id": "om_root",
						"msg_type":         "text",
						"create_time":      "1796868000000",
						"sender":           map[string]any{"id": "ou_1", "sender_type": "user", "sender_name": "张三"},
						"mentions":         []map[string]any{{"key": "@_user_1", "name": "王五"}},
						"body":             map[string]any{"content": `{"text":"@_user_1 看下日志"}`},
					},
					{
						"message_id":       "om_3",
						"upper_message_id": "om_root",
						"msg_type":         "interactive",
						"create_time":      "1796868120000",
						"sender":           map[string]any{"id": "cli_bot", "sender_type": "app", "sender_name": "OMA 构建"},
						"body": map[string]any{
							"content": `{"schema":"2.0","header":{"title":{"tag":"plain_text","content":"已完成"}},"body":{"elements":[{"tag":"markdown","content":"根因已定位"}]}}`,
						},
					},
					{
						"message_id":       "om_4",
						"upper_message_id": "om_root",
						"msg_type":         "file",
						"create_time":      "1796868180000",
						"sender":           map[string]any{"id": "ou_3", "sender_type": "user"},
						"body":             map[string]any{"content": `{"file_key":"file_1","file_name":"report.pdf"}`},
					},
					{
						"message_id":       "om_5",
						"upper_message_id": "om_root",
						"msg_type":         "text",
						"create_time":      "1796868240000",
						"deleted":          true,
						"sender":           map[string]any{"id": "ou_4", "sender_type": "user", "sender_name": "赵六"},
						"body":             map[string]any{"content": `{"text":"secret"}`},
					},
				},
			},
		})
	}, func(_ context.Context, msg *contracts.Message) error {
		received = msg
		return nil
	})
	if err := adapter.ReceiveEvent(t.Context(), mergeForwardReceiveEvent("om_root")); err != nil {
		t.Fatalf("ReceiveEvent() error = %v", err)
	}
	if !strings.Contains(gotQuery, "user_id_type=open_id") || !strings.Contains(gotQuery, "card_msg_content_type=user_card_content") || !strings.Contains(gotQuery, "with_sender_name=true") {
		t.Fatalf("unexpected query params: %s", gotQuery)
	}
	if received == nil {
		t.Fatal("expected normalized message")
	}
	if len(received.Resources) != 0 {
		t.Fatalf("merge_forward must not populate required resources, got %+v", received.Resources)
	}
	for _, want := range []string{
		"<forwarded_messages>",
		"</forwarded_messages>",
		"张三:",
		"@王五 看下日志",
		"李四:",
		"排查记录",
		"附图如下",
		"[图片]",
		"OMA 构建:",
		"已完成",
		"根因已定位",
		"ou_3:",
		"[文件: report.pdf]",
		"赵六:",
		"[已撤回消息]",
	} {
		if !strings.Contains(received.Content, want) {
			t.Fatalf("expanded content missing %q:\n%s", want, received.Content)
		}
	}
	if strings.Index(received.Content, "张三:") > strings.Index(received.Content, "李四:") {
		t.Fatalf("messages should be sorted by create_time:\n%s", received.Content)
	}
	if strings.Contains(received.Content, "secret") {
		t.Fatalf("deleted message body leaked:\n%s", received.Content)
	}
}

func TestFeishuMergeForwardNestedFetchAndFallback(t *testing.T) {
	var received *contracts.Message
	adapter := newTestFeishuAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open-apis/im/v1/messages/om_root":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []map[string]any{
						{"message_id": "om_root", "msg_type": "merge_forward"},
						{
							"message_id":       "om_nested_ok",
							"upper_message_id": "om_root",
							"msg_type":         "merge_forward",
							"create_time":      "1796868000000",
							"sender":           map[string]any{"id": "ou_1", "sender_type": "user", "sender_name": "甲"},
						},
						{
							"message_id":       "om_nested_fail",
							"upper_message_id": "om_root",
							"msg_type":         "merge_forward",
							"create_time":      "1796868060000",
							"sender":           map[string]any{"id": "ou_2", "sender_type": "user", "sender_name": "乙"},
						},
					},
				},
			})
		case "/open-apis/im/v1/messages/om_nested_ok":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []map[string]any{
						{"message_id": "om_nested_ok", "msg_type": "merge_forward"},
						{
							"message_id":       "om_leaf",
							"upper_message_id": "om_nested_ok",
							"msg_type":         "text",
							"create_time":      "1796867900000",
							"sender":           map[string]any{"id": "ou_3", "sender_type": "user", "sender_name": "丙"},
							"body":             map[string]any{"content": `{"text":"内层消息"}`},
						},
					},
				},
			})
		case "/open-apis/im/v1/messages/om_nested_fail":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":230001,"msg":"bad request"}`))
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}, func(_ context.Context, msg *contracts.Message) error {
		received = msg
		return nil
	})
	if err := adapter.ReceiveEvent(t.Context(), mergeForwardReceiveEvent("om_root")); err != nil {
		t.Fatalf("ReceiveEvent() error = %v", err)
	}
	if received == nil {
		t.Fatal("expected normalized message")
	}
	for _, want := range []string{"丙:", "内层消息", `<forwarded_messages status="fetch_failed"/>`} {
		if !strings.Contains(received.Content, want) {
			t.Fatalf("nested content missing %q:\n%s", want, received.Content)
		}
	}
}

func TestFeishuMergeForwardRetriesTransientFailureAndRejectsEmptyOrPermanentError(t *testing.T) {
	originalDelays := messageLookupRetryDelays
	messageLookupRetryDelays = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { messageLookupRetryDelays = originalDelays })

	t.Run("transient 500 succeeds on retry", func(t *testing.T) {
		var attempts atomic.Int32
		var received *contracts.Message
		adapter := newTestFeishuAdapter(t, func(w http.ResponseWriter, _ *http.Request) {
			if attempts.Add(1) == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"code":99991400,"msg":"internal error"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []map[string]any{
						{"message_id": "om_retry", "msg_type": "merge_forward"},
						{
							"message_id":       "om_child",
							"upper_message_id": "om_retry",
							"msg_type":         "text",
							"create_time":      "1796868000000",
							"sender":           map[string]any{"id": "ou_1", "sender_type": "user", "sender_name": "张三"},
							"body":             map[string]any{"content": `{"text":"重试成功"}`},
						},
					},
				},
			})
		}, func(_ context.Context, msg *contracts.Message) error {
			received = msg
			return nil
		})
		if err := adapter.ReceiveEvent(t.Context(), mergeForwardReceiveEvent("om_retry")); err != nil {
			t.Fatalf("ReceiveEvent() error = %v", err)
		}
		if attempts.Load() != 2 || received == nil || !strings.Contains(received.Content, "重试成功") {
			t.Fatalf("unexpected retry result: attempts=%d received=%+v", attempts.Load(), received)
		}
	})

	t.Run("empty sub-messages rejected", func(t *testing.T) {
		called := false
		adapter := newTestFeishuAdapter(t, func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []map[string]any{{"message_id": "om_empty", "msg_type": "merge_forward"}},
				},
			})
		}, func(_ context.Context, _ *contracts.Message) error {
			called = true
			return nil
		})
		if err := adapter.ReceiveEvent(t.Context(), mergeForwardReceiveEvent("om_empty")); err == nil || called {
			t.Fatalf("empty merge_forward must fail without forwarding placeholder: err=%v called=%v", err, called)
		}
	})

	t.Run("400 does not retry", func(t *testing.T) {
		var attempts atomic.Int32
		called := false
		adapter := newTestFeishuAdapter(t, func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":230001,"msg":"bad request"}`))
		}, func(_ context.Context, _ *contracts.Message) error {
			called = true
			return nil
		})
		if err := adapter.ReceiveEvent(t.Context(), mergeForwardReceiveEvent("om_400")); err == nil || called || attempts.Load() != 1 {
			t.Fatalf("400 must fail immediately: err=%v called=%v attempts=%d", err, called, attempts.Load())
		}
	})
}

func TestFormatInteractiveCardContentHandlesUserDSLAndRawFallback(t *testing.T) {
	userDSL := `{"elements":[{"tag":"div","text":{"tag":"lark_md","content":"请升级客户端"}}],"user_dsl":"{\"schema\":\"2.0\",\"header\":{\"title\":{\"tag\":\"plain_text\",\"content\":\"审批结果\"}},\"body\":{\"elements\":[{\"tag\":\"markdown\",\"content\":\"已通过\"}]}}"}`
	got := formatInteractiveCardContent(userDSL, false)
	if !strings.Contains(got, "审批结果") || !strings.Contains(got, "已通过") || strings.Contains(got, "请升级客户端") {
		t.Fatalf("expected user_dsl content, got: %s", got)
	}
	buttonOnly := `{"elements":[{"tag":"action","actions":[{"tag":"button","value":{"k":"v"}}]}]}`
	gotFallback := formatInteractiveCardContent(buttonOnly, false)
	if !strings.Contains(gotFallback, "<interactive_card>") || !strings.Contains(gotFallback, `"button"`) {
		t.Fatalf("expected raw interactive_card fallback, got: %s", gotFallback)
	}
}

func TestMergeForwardChildBodyReplacesWholeMentionTokens(t *testing.T) {
	body := `{"text":"@_user_1 和 @_user_10 都在"}`
	item := &larkim.Message{
		MsgType:  new("text"),
		Body:     &larkim.MessageBody{Content: new(body)},
		Mentions: []*larkim.Mention{{Key: new("@_user_1"), Name: new("甲")}, {Key: new("@_user_10"), Name: new("癸")}},
	}
	if got := formatMessageBody("text", item); got != "@甲 和 @癸 都在" {
		t.Fatalf("mention tokens must be replaced as whole tokens, got: %q", got)
	}
}

func TestMergeForwardChildBodyKeepsAttachmentZoneFileNames(t *testing.T) {
	cases := map[string]string{
		"attachment zone only": `{"content":[],"files":[{"file_key":"file_1","file_name":"data.csv"}]}`,
		"with title":           `{"title":"验收","content":[],"files":[{"file_key":"file_1","file_name":"data.csv"}]}`,
		"inline duplicate":     `{"content":[[{"tag":"media","file_key":"file_1"}]],"files":[{"file_key":"file_1","file_name":"data.csv"}]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			item := &larkim.Message{MsgType: new("post"), Body: &larkim.MessageBody{Content: new(body)}}
			got := formatMessageBody("post", item)
			if strings.Count(got, "[文件: data.csv]") != 1 {
				t.Fatalf("expected exactly one file placeholder, got: %q", got)
			}
			if strings.Contains(got, "[rich text message]") {
				t.Fatalf("attachment-only post must not leak the sdk placeholder, got: %q", got)
			}
		})
	}
}

func TestFormatInteractiveCardContentIncludesLegacyActionText(t *testing.T) {
	card := `{"header":{"title":{"tag":"plain_text","content":"组织邀请"}},"elements":[{"tag":"action","actions":[{"tag":"button","text":{"tag":"plain_text","content":"查看邀请"}}]}]}`
	got := formatInteractiveCardContent(card, false)
	if !strings.Contains(got, "组织邀请") || !strings.Contains(got, "查看邀请") {
		t.Fatalf("legacy card action text missing, got: %q", got)
	}
}

func TestFormatInteractiveCardContentTruncatesOnRuneBoundary(t *testing.T) {
	raw := `{"elements":[{"tag":"note","value":"` + strings.Repeat("中", 3000) + `"}]}`
	if utf8.ValidString(raw[:maxMergeForwardCardRawBytes]) {
		raw = `{"elements": [{"tag":"note","value":"` + strings.Repeat("中", 3000) + `"}]}`
	}
	if utf8.ValidString(raw[:maxMergeForwardCardRawBytes]) {
		t.Fatal("test card must be cut inside a rune")
	}
	got := formatInteractiveCardContent(raw, false)
	if !utf8.ValidString(got) || !strings.HasSuffix(got, "...\n</interactive_card>") || !strings.Contains(got, "中") {
		t.Fatalf("truncated card must stay valid UTF-8, got: %q", got)
	}
}

func TestMergeForwardFetchErrorDropsRawResponseBody(t *testing.T) {
	adapter := newTestFeishuAdapter(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("SECRET-RESPONSE-BODY"))
	}, nil)
	_, err := adapter.fetchMessageItems(t.Context(), "om_secret")
	if !errors.Is(err, errMessageLookupFailed) || strings.Contains(err.Error(), "SECRET-RESPONSE-BODY") {
		t.Fatalf("fetch error must stay classifiable without raw response body, got: %v", err)
	}
}
