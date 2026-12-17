package feishu

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	channeltypes "github.com/larksuite/oapi-sdk-go/v3/channel/types"
	"github.com/superduck-ai/open-managed-agents/internal/channels/contracts"
)

const nativeExample = `{"schema":"2.0","config":{"update_multi":false,"wide_screen_mode":true},"header":{"title":{"tag":"plain_text","content":"日报"},"template":"wathet"},"body":{"elements":[{"tag":"markdown","content":"结果"},{"tag":"table","columns":[{"name":"day","display_name":"日期","data_type":"text"}],"rows":[{"day":"A"}]},{"tag":"hr"},{"tag":"chart","chart_spec":{"type":"line","data":{"values":[{"x":"A","y":1}]},"xField":"x","yField":"y"}}]}}`

func nativeReply(text string) contracts.Reply {
	return contracts.Reply{Ended: true, Status: "已完成", Blocks: []contracts.ReplyBlock{{Text: text}}}
}

func hasMarkdown(content, text string) bool {
	var doc struct {
		Body struct {
			Elements []struct {
				Tag     string `json:"tag"`
				Content string `json:"content"`
			} `json:"elements"`
		} `json:"body"`
	}
	if json.Unmarshal([]byte(content), &doc) != nil || len(doc.Body.Elements) != 1 {
		return false
	}
	element := doc.Body.Elements[0]
	return element.Tag == "markdown" && element.Content == text
}

func TestNativeCardRecognition(t *testing.T) {
	for _, text := range []string{nativeExample, " \n" + nativeExample + " ", "```json\n" + nativeExample + "\n```", "```\n" + nativeExample + "\n```"} {
		reply := nativeReply(text)
		reply.Blocks = append([]contracts.ReplyBlock{{Tool: &contracts.ReplyTool{Name: "Read"}}}, reply.Blocks...)
		reply.Blocks = append(reply.Blocks, contracts.ReplyBlock{Text: " "})
		got, ok := RenderWithMeta(reply)
		var card cardDocument
		if !ok || json.Unmarshal([]byte(got), &card) != nil || card.Schema != "2.0" || len(card.Body.Elements) != 4 || !card.Config.UpdateMulti || card.Config.Summary.Content != "日报" || !strings.Contains(got, "wide_screen_mode") || strings.Contains(got, "Read") || !strings.Contains(got, `"tag":"chart"`) {
			t.Fatal(got)
		}
	}
	for _, text := range []string{"正文", `{"body":{"elements":[{"tag":"hr"}]}}`, `{"schema":"2.0","body":{"elements":[]}}`, strings.Replace(nativeExample, "2.0", "1.0", 1), nativeExample + " 后记", "说明 " + nativeExample, "```js\n" + nativeExample + "\n```", "```json\n" + nativeExample, `{"schema":"2.0",`} {
		reply := nativeReply(text)
		if got, ok := RenderWithMeta(reply); ok || !hasMarkdown(got, text) {
			t.Fatal(got)
		}
	}
}

func TestNativeCardStreaming(t *testing.T) {
	for _, partial := range []string{`{`, `{"sch`, `{"schema":`, "```json\n{\"body\":{", "```\n" + nativeExample} {
		r := nativeReply(partial)
		r.Ended = false
		r.StopValue = &contracts.ActionValue{Kind: "stop"}
		got, custom := RenderWithMeta(r)
		if custom || !strings.Contains(got, "正在生成卡片") || !strings.Contains(got, "停止对话") || strings.Contains(got, `\\"schema`) || r.Blocks[0].Text != partial {
			t.Fatal(got)
		}
	}
	r := nativeReply(nativeExample)
	r.Ended = false
	r.StopValue = &contracts.ActionValue{Kind: "stop"}
	r.Interactions = []contracts.Interaction{{Kind: "approval", Name: "Read"}, {Kind: "question", Questions: []contracts.Question{{ID: "q", Title: "确认范围"}}}}
	got := Render(r)
	for _, part := range []string{"wathet", "停止对话", "允许", "确认范围", "chart_spec"} {
		if !strings.Contains(got, part) {
			t.Fatal(got)
		}
	}
	r.Ended = true
	if got := Render(r); strings.Contains(got, "停止对话") || strings.Contains(got, "确认范围") || strings.Contains(got, "允许") {
		t.Fatal(got)
	}
	for _, status := range []string{"出错", "已停止"} {
		r := nativeReply(nativeExample)
		r.Status = status
		r.Interrupted = status == "已停止"
		r.Blocks = append(r.Blocks, contracts.ReplyBlock{Text: "任务" + status})
		got, ok := RenderWithMeta(r)
		if !ok || !strings.Contains(got, "任务"+status) || strings.Count(got, `"tag":"hr"`) != 2 || !strings.Contains(got, "chart_spec") {
			t.Fatal(got)
		}
	}
}

func TestNativeCardLimits(t *testing.T) {
	repeated := func(item string, n int) string { return strings.TrimSuffix(strings.Repeat(item+",", n), ",") }
	chart := `{"tag":"chart","chart_spec":{"type":"line"}}`
	wrap := func(elements string) string { return `{"schema":"2.0","body":{"elements":[` + elements + `]}}` }
	for _, elements := range []string{
		`{}`, `{"tag":"form"}`, `{"tag":"input"}`, `{"tag":"select_static"}`, `{"tag":"date_picker"}`, `{"tag":"chart","chart_spec":{"type":" "}}`,
		`{"tag":"column_set","columns":[{"tag":"column","elements":[{"tag":"markdown","behaviors":[{"type":"callback"}]}]}]}`,
		`{"tag":"button","behaviors":[{"type":"open_url","default_url":"https://example.com","ios_url":"javascript:alert(1)"}]}`,
		`{"tag":"img","img_key":"https://example.com"}`, `{"tag":"chart","chart_spec":{}}`, `{"tag":"markdown","content":"` + strings.Repeat("汉", 10000) + `"}`,
		`{"tag":"collapsible_panel","elements":[` + repeated(chart, 6) + `]}`, repeated(`{"tag":"hr"}`, 191),
	} {
		r := nativeReply(wrap(elements))
		if got, ok := RenderWithMeta(r); ok || !hasMarkdown(got, wrap(elements)) {
			t.Fatalf("unexpected card %.100s", elements)
		}
	}
	for _, elements := range []string{repeated(chart, 5), repeated(`{"tag":"hr"}`, 190), `{"tag":"button","behaviors":[{"type":"open_url","default_url":"https://example.com"}]}`, `{"tag":"img","img_key":"img_v3_foo"}`} {
		r := nativeReply(wrap(elements))
		r.Ended = false
		r.Status = "生成中"
		if got, ok := RenderWithMeta(r); !ok || !strings.Contains(got, `"template":"blue"`) || !strings.Contains(got, `"summary":{"content":"生成中"}`) {
			t.Fatal(got)
		}
	}
}

type cardTestChannel struct {
	channeltypes.Channel
	sends int
}

func (c *cardTestChannel) Send(_ context.Context, input *channeltypes.SendInput) (*channeltypes.SendResult, error) {
	c.sends++
	return &channeltypes.SendResult{MessageID: "om_test"}, nil
}

func TestNativeCardPatch(t *testing.T) {
	for _, test := range []struct {
		name, chat           string
		reject, failFallback bool
	}{
		{"direct", "p2p", false, false}, {"thread", "group", false, false}, {"rejected", "group", true, false}, {"both rejected", "p2p", true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var patches []string
			replies := 0
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/tenant_access_token/internal") {
					_, _ = w.Write([]byte(`{"code":0,"tenant_access_token":"token","expire":7200}`))
					return
				}
				var body struct {
					Content string `json:"content"`
					Thread  bool   `json:"reply_in_thread"`
					Type    string `json:"msg_type"`
				}
				if err := json.UnmarshalRead(r.Body, &body); err != nil {
					t.Error(err)
				}
				switch {
				case r.Method == "POST" && r.URL.Path == "/open-apis/im/v1/messages/om_input/reply" && body.Thread && body.Type == "interactive":
					replies++
					_, _ = w.Write([]byte(`{"code":0,"data":{"message_id":"om_test"}}`))
				case r.Method == "PATCH" && r.URL.Path == "/open-apis/im/v1/messages/om_test":
					patches = append(patches, body.Content)
					if test.reject && (strings.Contains(body.Content, `"tag":"chart"`) || test.failFallback && len(patches) > 1) {
						_, _ = w.Write([]byte(`{"code":230099,"msg":"invalid chart_spec"}`))
						return
					}
					_, _ = w.Write([]byte(`{"code":0}`))
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
			}))
			defer api.Close()
			ch := &cardTestChannel{}
			a := Adapter{Channel: ch, Config: Config{ReplyInThread: true}, Client: lark.NewClient("example", "secret", lark.WithOpenBaseUrl(api.URL))}
			stream, err := a.OpenReply(t.Context(), &contracts.Message{ChatID: "oc_test", MessageID: "om_input", ChatType: test.chat})
			if err != nil {
				t.Fatal(err)
			}
			if replies+ch.sends != 1 || (test.chat == "group") != (replies == 1) {
				t.Fatal("expected one reply in the original conversation")
			}
			if err := stream.Update(t.Context(), contracts.Reply{Blocks: []contracts.ReplyBlock{{Text: `{"schema":`}}}); err != nil {
				t.Fatal(err)
			}
			reply := nativeReply(nativeExample)
			err = a.ResumeReply(stream.Receipt()).Update(t.Context(), reply)
			if (err != nil) != test.failFallback || len(patches) < 2 || !strings.Contains(patches[0], "正在生成卡片") || !strings.Contains(patches[1], `"tag":"chart"`) {
				t.Fatal(err, patches)
			}
			if test.reject {
				if len(patches) != 3 || !hasMarkdown(patches[2], nativeExample) {
					t.Fatal(patches)
				}
			} else if len(patches) != 2 {
				t.Fatal(patches)
			}
		})
	}
}
