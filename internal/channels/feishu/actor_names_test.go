package feishu

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/larksuite/oapi-sdk-go/v3/channel/normalize"
)

func TestSenderUnionIDDoesNotReplaceOpenID(t *testing.T) {
	event := mergeForwardReceiveEvent("om_test")
	sender := event.Event.Sender.SenderId
	for _, id := range []string{"", " on_user "} {
		sender.UnionId = &id
		msg, err := NormalizeMessage(normalize.ParseMessage(event))
		if err != nil || msg.UserID != "ou_user" || msg.UnionID != strings.TrimSpace(id) {
			t.Fatalf("发送者标识不匹配: %+v %v", msg, err)
		}
	}
}

func TestActorNamesPartialResultsAndCache(t *testing.T) {
	var calls int
	adapter := newTestFeishuAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodPost || r.URL.Path != "/open-apis/contact/v3/users/basic_batch" || r.URL.Query().Get("user_id_type") != "union_id" || r.Header.Get("Authorization") != "Bearer token" {
			t.Errorf("姓名查询请求不符合飞书接口约定")
		}
		var req struct {
			IDs []string `json:"user_ids"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.IDs) > 10 || len(req.IDs) == 0 {
			t.Errorf("分批查询失败: %v %v", req.IDs, err)
		}
		if calls == 1 {
			_, _ = w.Write([]byte(`{"code":99991672,"msg":"forbidden"}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"users":[{"user_id":"on_10","name":" 张三 "},{"user_id":"on_other","name":"李四"},{"user_id":"on_11","name":" "}]}}`))
	}, nil)
	cache, _ := lru.New[string, cachedActorName](8)
	d := directory{client: adapter.Client, names: cache}
	var ids []string
	for i := range 12 {
		ids = append(ids, "on_"+strconv.Itoa(i))
	}
	names := d.actorNames(t.Context(), ids)
	if len(names) != 1 || names["on_10"] != "张三" || calls != 2 {
		t.Fatalf("缺少权限或部分结果错误: %v, %d", names, calls)
	}
	if d.actorNames(t.Context(), []string{"on_10"})["on_10"] != "张三" || calls != 2 {
		t.Fatal("未使用姓名缓存")
	}
	cache.Add("on_10", cachedActorName{"旧名", time.Now().Add(-time.Second)})
	if d.actorNames(t.Context(), []string{"on_10"})["on_10"] != "张三" || calls != 3 {
		t.Fatal("未刷新过期姓名")
	}
}
