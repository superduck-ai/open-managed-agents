package feishu

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
)

func TestActorNamesPartialResultsAndCache(t *testing.T) {
	var calls int
	adapter := newTestFeishuAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodPost || r.URL.Path != "/open-apis/contact/v3/users/basic_batch" || r.URL.Query().Get("user_id_type") != "open_id" || r.Header.Get("Authorization") != "Bearer token" {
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
		_, _ = w.Write([]byte(`{"code":0,"data":{"users":[{"user_id":"ou_10","name":" 张三 "},{"user_id":"ou_other","name":"李四"},{"user_id":"ou_11","name":" "}]}}`))
	}, nil)
	adapter.actorNames, _ = lru.New[string, cachedActorName](8)
	var ids []string
	for i := range 12 {
		ids = append(ids, "ou_"+strconv.Itoa(i))
	}
	names := adapter.ActorNames(t.Context(), ids)
	if len(names) != 1 || names["ou_10"] != "张三" || calls != 2 {
		t.Fatalf("缺少权限或部分结果错误: %v, %d", names, calls)
	}
	if adapter.ActorNames(t.Context(), []string{"ou_10"})["ou_10"] != "张三" || calls != 2 {
		t.Fatal("未使用姓名缓存")
	}
	adapter.actorNames.Add("ou_10", cachedActorName{"旧名", time.Now().Add(-time.Second)})
	if adapter.ActorNames(t.Context(), []string{"ou_10"})["ou_10"] != "张三" || calls != 3 {
		t.Fatal("未刷新过期姓名")
	}
}
