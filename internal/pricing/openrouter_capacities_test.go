package pricing

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/billing"
)

func TestNarrowsCapacityRefreshSelectsAndPersistsEndpointLimits(t *testing.T) {
	store := testStore(t)
	openRouter, err := Parse([]byte(`{"data":[
		{"id":"deepseek/pro-0813","architecture":{"input_modalities":["text"]},"pricing":{"prompt":"0.000001","completion":"0"}},
		{"id":"deepseek/flash-0731","architecture":{"input_modalities":["text","image","audio"]},"pricing":{"prompt":"0.000001","completion":"0"}},
		{"id":"deepseek/ambiguous","pricing":{"prompt":"0.000001","completion":"0"}},
		{"id":"vendor/ambiguous","pricing":{"prompt":"0.000001","completion":"0"}}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Replace("openrouter", openRouter); err != nil {
		t.Fatal(err)
	}
	narrows, err := ParseNarrows([]byte(`{"rules":[
		{"model":"pro-0813","currency":"CNY","billing_type":"llm","pricing":{"base":[{"key":"input_cost_per_token","per_token":"0.0000072"}]}},
		{"model":"flash-0731","currency":"CNY","billing_type":"llm","pricing":{"base":[{"key":"input_cost_per_token","per_token":"0.0000072"}]}},
		{"model":"flash","currency":"CNY","billing_type":"llm","pricing":{"base":[{"key":"input_cost_per_token","per_token":"0.0000072"}]}},
		{"model":"ambiguous","currency":"CNY","billing_type":"llm","pricing":{"base":[{"key":"input_cost_per_token","per_token":"0.0000072"}]}}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Replace("narrows", narrows); err != nil {
		t.Fatal(err)
	}
	var unavailable atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /models/{author}/{model}/endpoints", func(w http.ResponseWriter, r *http.Request) {
		if unavailable.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		model := r.PathValue("model")
		thirdParty := openRouterEndpoint{Tag: "host", Uptime: 100, ContextLength: 1048576, MaxCompletionTokens: 384000, SupportedParameters: []string{"tools"}}
		endpoints := []openRouterEndpoint{
			{Tag: "without-tools", Uptime: 100, ContextLength: 2000000, MaxCompletionTokens: 1000000},
			{Tag: "unhealthy", Uptime: 50, ContextLength: 2000000, MaxCompletionTokens: 1000000, SupportedParameters: []string{"tools"}},
			{Tag: "without-compaction-headroom", Uptime: 100, ContextLength: 1048576, MaxCompletionTokens: 1048000, SupportedParameters: []string{"tools"}},
			thirdParty,
		}
		if model == "pro-0813" {
			endpoints = append(endpoints, openRouterEndpoint{Tag: "deepseek", ContextLength: 1000000, MaxCompletionTokens: 393216})
		}
		body := struct {
			Data struct {
				ID        string               `json:"id"`
				Endpoints []openRouterEndpoint `json:"endpoints"`
			} `json:"data"`
		}{}
		body.Data.ID = r.PathValue("author") + "/" + model
		body.Data.Endpoints = endpoints
		if err := json.MarshalWrite(w, body); err != nil {
			t.Error(err)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	targets := store.current.Load().narrowsTargets
	if len(targets) != 2 {
		t.Fatalf("非精确或歧义匹配进入目标: %v", targets)
	}
	if err := store.refreshNarrowsCapacities(t.Context(), server.Client(), server.URL+"/models", targets); err != nil {
		t.Fatal(err)
	}
	previous := store.NarrowsCapacities()
	if got, _ := previous.Lookup("pro-0813"); got.Endpoint != "deepseek" || got.ContextWindow != 1000000 || got.MaxOutputTokens != 393216 {
		t.Fatalf("原厂完整上限: %+v", got)
	}
	if got, _ := previous.Lookup("flash-0731"); got.Endpoint != "host" || got.ContextWindow != 1048576 || got.MaxOutputTokens != 384000 {
		t.Fatalf("第三方完整上限: %+v", got)
	}
	flash, _ := previous.Lookup("flash-0731")
	if got := flash.InputModalities(); len(got) != 2 || got[0] != "text" || got[1] != "image" {
		t.Fatalf("输入类型应只保留文本和图片: %v", got)
	}
	unavailable.Store(true)
	if err := store.refreshNarrowsCapacities(t.Context(), server.Client(), server.URL+"/models", targets); err != nil {
		t.Fatal(err)
	}
	readerConfig := store.config
	readerConfig.ReadOnly = true
	reader := NewStore(readerConfig, nil)
	if err := reader.Reload(); err != nil {
		t.Fatal(err)
	}
	for id := range previous.IDs() {
		want, _ := previous.Lookup(id)
		if got, ok := reader.NarrowsCapacities().Lookup(id); !ok || got != want {
			t.Fatalf("刷新失败后快照 %s = %+v, 预期 %+v", id, got, want)
		}
	}
	if reader.Lookup("openrouter", "deepseek/pro-0813") == nil {
		t.Fatal("更新容量后丢失价格")
	}
}

func FuzzCapacityEndpointSelectsBestEligiblePair(f *testing.F) {
	f.Add([]byte{15, 8, 100, 7, 11, 10, 12, 95, 25, 6})
	f.Add([]byte{8, 1, 0, 10, 1, 8, 1, 0, 10, 1})
	f.Fuzz(func(t *testing.T, data []byte) {
		var endpoints []openRouterEndpoint
		for i := 0; i+4 < min(len(data), 250); i += 5 {
			provider := "third"
			if data[i+3]&1 != 0 {
				provider = "official"
			}
			endpoint := openRouterEndpoint{
				Tag: fmt.Sprintf("%s/%d", provider, i), ContextLength: int(data[i]) * 65536,
				MaxCompletionTokens: int(data[i+1]) * 65536, Uptime: float64(data[i+2] % 110),
				Status: int(data[i+3]&2) - 1,
			}
			if data[i+4]&1 != 0 {
				endpoint.SupportedParameters = []string{"tools"}
			}
			endpoints = append(endpoints, endpoint)
		}
		selected := selectCapacityEndpoint("official", endpoints)
		best := [4]int{}
		tag := ""
		for _, endpoint := range endpoints {
			official := strings.HasPrefix(endpoint.Tag, "official/")
			if endpoint.MaxCompletionTokens == 0 || endpoint.ContextLength-endpoint.MaxCompletionTokens <= 65536 ||
				!official && (endpoint.Status < 0 || endpoint.Uptime < 90 || len(endpoint.SupportedParameters) == 0) {
				continue
			}
			rank := [4]int{0, endpoint.ContextLength, int(endpoint.Uptime), -endpoint.MaxCompletionTokens}
			if official {
				rank[0] = 1
			}
			if tag == "" || slices.Compare(rank[:], best[:]) > 0 {
				tag, best = endpoint.Tag, rank
			}
		}
		if selected.Tag != tag {
			t.Fatalf("端点排序错误：选中 %q，预期 %q", selected.Tag, tag)
		}
		if tag != "" && (selected.ContextLength != best[1] || selected.MaxCompletionTokens != -best[3]) {
			t.Fatalf("容量没有来自同一端点：%+v / %v", selected, best)
		}
	})
}

func FuzzNarrowsSnapshotRejectsStaleOrUnsafeCapacity(f *testing.F) {
	f.Add(true, 262144, 32768, true)
	f.Add(false, 262144, 32768, true)
	f.Add(true, 262144, 262143, true)
	f.Add(false, 262144, 32768, false)
	f.Fuzz(func(t *testing.T, exact bool, window, output int, image bool) {
		const id, matched = "flash-0731", "official/flash-0731"
		storedID := "official/flash-0801"
		if exact {
			storedID = matched
		}
		current := snapshot{
			file: fileSnapshot{
				Sources: map[string]sourceSnapshot{"openrouter": {ModelInputs: map[string]modelInputs{matched: {Image: image}}}},
				NarrowsModelCapacities: map[string]ModelCapacity{
					id: {ModelID: storedID, Endpoint: "official", ContextWindow: window, MaxOutputTokens: output},
				},
			},
			indexes: map[string]map[string]billing.ModelPrice{
				"narrows":    {id: {}, "flash": {}},
				"openrouter": {id: {SourceModel: matched}},
			},
		}
		current.indexNarrowsCapacities()
		old := current.narrowsCapacities
		value, exists := old.Lookup(id)
		valid := exact && window >= 65538 && window <= 9007199254740991 && output > 0 && output < window-65536
		if exists != (valid || image) || valid && (value.ContextWindow != window || value.MaxOutputTokens != output) ||
			!valid && (value.ContextWindow != 0 || value.MaxOutputTokens != 0) || slices.Contains(value.InputModalities(), "image") != image {
			t.Fatalf("快照复用了不安全或不同版本的容量：%+v (%v)", value, exists)
		}
		if _, exists := old.Lookup("flash"); exists {
			t.Fatal("模糊匹配了版本")
		}
		clear(current.indexes["openrouter"])
		current.indexNarrowsCapacities()
		original, originalExists := old.Lookup(id)
		if originalExists != exists || original != value {
			t.Fatal("发布新快照改变了已获取的快照")
		}
	})
}

func TestNarrowsCapacityRefreshRetriesOnlyTemporaryFailures(t *testing.T) {
	store := testStore(t)
	openRouter, err := Parse([]byte(`{"data":[
		{"id":"author/ready","pricing":{"prompt":"0.000001","completion":"0"}},
		{"id":"author/retry","pricing":{"prompt":"0.000001","completion":"0"}},
		{"id":"author/missing","pricing":{"prompt":"0.000001","completion":"0"}}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Replace("openrouter", openRouter); err != nil {
		t.Fatal(err)
	}
	narrows, err := ParseNarrows([]byte(`{"rules":[
		{"model":"ready","currency":"CNY","billing_type":"llm","pricing":{"base":[{"key":"input_cost_per_token","per_token":"0.0000072"}]}},
		{"model":"retry","currency":"CNY","billing_type":"llm","pricing":{"base":[{"key":"input_cost_per_token","per_token":"0.0000072"}]}},
		{"model":"missing","currency":"CNY","billing_type":"llm","pricing":{"base":[{"key":"input_cost_per_token","per_token":"0.0000072"}]}}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Replace("narrows", narrows); err != nil {
		t.Fatal(err)
	}
	var ready, retry, missing atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /models/author/{id}/endpoints", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		switch id {
		case "ready":
			ready.Add(1)
		case "retry":
			if retry.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if _, ok := store.NarrowsCapacities().Lookup("ready"); !ok {
				t.Error("成功的容量没有在重试前发布")
			}
		case "missing":
			missing.Add(1)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = fmt.Fprintf(w, `{"data":{"id":"author/%s","endpoints":[{"tag":"author","context_length":200000,"max_completion_tokens":32768}]}}`, id)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	if err := store.refreshNarrowsCapacities(t.Context(), server.Client(), server.URL+"/models", store.current.Load().narrowsTargets); err != nil {
		t.Fatal(err)
	}
	if ready.Load() != 1 || retry.Load() != 2 || missing.Load() != 1 {
		t.Fatalf("端点请求次数不符：%d / %d / %d", ready.Load(), retry.Load(), missing.Load())
	}
	if _, ok := store.NarrowsCapacities().Lookup("retry"); !ok {
		t.Fatal("重试结果未发布")
	}
}

func TestOpenRouterOptionalInputTypesDoNotInvalidatePrices(t *testing.T) {
	entries, err := Parse([]byte(`{"data":[
		{"id":"author/invalid-architecture","pricing":{"prompt":"0.000001","completion":"0"},"architecture":"invalid"},
		{"id":"author/invalid-modalities","pricing":{"prompt":"0.000001","completion":"0"},"architecture":{"input_modalities":["text",42]}},
		{"id":"author/valid","pricing":{"prompt":"0.000001","completion":"0"},"architecture":{"input_modalities":["text","image"]}}
	]}`))
	if err != nil || len(entries) != 3 {
		t.Fatalf("可选字段使价格读取失败：%+v，%v", entries, err)
	}
	if entries[0].inputs != (modelInputs{}) || entries[1].inputs != (modelInputs{}) || entries[2].inputs != (modelInputs{Text: true, Image: true}) {
		t.Fatalf("输入类型与预期不符：%+v", entries)
	}
}
