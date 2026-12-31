package llmproviders

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
	"github.com/superduck-ai/open-managed-agents/internal/pricing"
)

const testCapabilitiesCatalog = `{"version":1,"models":[
	{"id":"glm-5.3","context_window":1000000,"max_output_tokens":131072,"input_modalities":["text"]},
	{"id":"kimi-for-coding","context_window":1048576,"max_output_tokens":32768,"input_modalities":["text","image"]},
	{"id":"gateway-glm","context_window":200000}
]}`

func TestApplyNewModelDefaults(t *testing.T) {
	store := newTestCapabilitiesStore(t, testCapabilitiesCatalog)
	for _, tc := range []struct {
		name           string
		model          db.LLMModel
		existing       db.LLMModels
		window, output int
		inputs         []string
	}{
		{name: "已保存条目不回填", model: db.LLMModel{ID: "glm-5.3", MaxOutputTokens: new(8192)}, existing: db.LLMModels{{ID: "glm-5.3"}}, output: 8192},
		{name: "手填字段优先", model: db.LLMModel{ID: "kimi-for-coding", MaxOutputTokens: new(50000), InputModalities: []string{"text"}}, window: 1048576, output: 50000, inputs: []string{"text"}},
		{name: "手填容量与推荐不兼容", model: db.LLMModel{ID: "glm-5.3", ContextWindow: new(65536)}, window: 65536, inputs: []string{"text"}},
		{name: "添加时保存三项", model: db.LLMModel{ID: "kimi-for-coding"}, window: 1048576, output: 32768, inputs: []string{"text", "image"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := ApplyNewModelDefaults(db.LLMModels{tc.model}, tc.existing, store)[0]
			if model.ContextWindow == nil && tc.window != 0 || model.ContextWindow != nil && *model.ContextWindow != tc.window ||
				model.MaxOutputTokens == nil && tc.output != 0 || model.MaxOutputTokens != nil && *model.MaxOutputTokens != tc.output ||
				!slices.Equal(model.InputModalities, tc.inputs) {
				t.Fatalf("保存的模型参数与预期不符: %+v", model)
			}
		})
	}
}

func TestRuntimeModelsLeaveUnknownModelsWithoutCapabilities(t *testing.T) {
	models := runtimeModelsWithCapabilities(t, testCapabilitiesCatalog, db.LLMModels{{ID: "unlisted-model"}})
	model := models["unlisted-model"]
	if model.ContextWindow != nil || model.MaxOutputTokens != nil || model.InputModalities != nil {
		t.Fatalf("unlisted model = %+v", model)
	}
}

func TestRuntimeModelsWithoutCatalogKeepSavedFieldsOnly(t *testing.T) {
	models := runtimeModelsWithCapabilities(t, "", db.LLMModels{{ID: "glm-5.3", MaxOutputTokens: new(8192)}})
	model := models["glm-5.3"]
	if model.ContextWindow != nil || *model.MaxOutputTokens != 8192 || model.InputModalities != nil {
		t.Fatalf("glm-5.3 = %+v", model)
	}
}

func TestRuntimeModelsKeepCatalogOutputWhenWindowSaved(t *testing.T) {
	models := runtimeModelsWithCapabilities(t, testCapabilitiesCatalog, db.LLMModels{{ID: "glm-5.3", ContextWindow: new(200000)}})
	model := models["glm/glm-5.3"]
	if *model.ContextWindow != 200000 || model.MaxOutputTokens != nil || !slices.Equal(model.InputModalities, []string{"text"}) {
		t.Fatalf("glm-5.3 = %+v", model)
	}
}

func TestRuntimeModelsKeepCatalogWindowWhenOutputSaved(t *testing.T) {
	models := runtimeModelsWithCapabilities(t, testCapabilitiesCatalog, db.LLMModels{{ID: "kimi-for-coding", MaxOutputTokens: new(16384)}})
	model := models["glm/kimi-for-coding"]
	if model.ContextWindow != nil || *model.MaxOutputTokens != 16384 || !slices.Equal(model.InputModalities, []string{"text", "image"}) {
		t.Fatalf("kimi-for-coding = %+v", model)
	}
}

func TestRuntimeModelsPreferSavedCapabilities(t *testing.T) {
	saved := db.LLMModel{ID: "glm-5.3", ContextWindow: new(64000), MaxOutputTokens: new(65536), InputModalities: []string{"text", "image"}}
	models := runtimeModelsWithCapabilities(t, testCapabilitiesCatalog, db.LLMModels{saved})
	for _, id := range []string{"glm/glm-5.3", "glm-5.3"} {
		model := models[id]
		if *model.ContextWindow != 64000 || *model.MaxOutputTokens != 65536 || !slices.Equal(model.InputModalities, []string{"text", "image"}) {
			t.Fatalf("%s = %+v", id, model)
		}
	}
}

func TestRuntimeModelsFillCapacityPairFromCatalog(t *testing.T) {
	models := runtimeModelsWithCapabilities(t, testCapabilitiesCatalog, db.LLMModels{{ID: "glm-5.3"}, {ID: "gateway-glm"}})
	glm := models["glm/glm-5.3"]
	if *glm.ContextWindow != 1000000 || *glm.MaxOutputTokens != 131072 || !slices.Equal(glm.InputModalities, []string{"text"}) {
		t.Fatalf("glm-5.3 = %+v", glm)
	}
	gateway := models["glm/gateway-glm"]
	if *gateway.ContextWindow != 200000 || gateway.MaxOutputTokens != nil || gateway.InputModalities != nil {
		t.Fatalf("gateway-glm = %+v", gateway)
	}
}

func TestRuntimeModelsCopyEffortsIndependently(t *testing.T) {
	models := runtimeModelsWithCapabilities(t, `{"version":1,"models":[
		{"id":"glm-5.3","context_window":1000000,"max_output_tokens":131072,"efforts":{"messages":["low","high"],"chat_completions":["max"]}},
		{"id":"plain","context_window":200000}
	]}`, db.LLMModels{
		{ID: "glm-5.3", ContextWindow: new(64000), MaxOutputTokens: new(8192)},
		{ID: "plain"},
	})
	glm := models["glm/glm-5.3"]
	if *glm.ContextWindow != 64000 || *glm.MaxOutputTokens != 8192 || !slices.Equal(glm.Efforts, []string{"low", "high"}) {
		t.Fatalf("glm-5.3 = %+v", glm)
	}
	if !slices.Equal(models["glm/plain"].Efforts, modelcaps.AllEffortLevels()) {
		t.Fatalf("plain = %+v", models["glm/plain"])
	}
}

func TestRuntimeModelsSelectEffortsByBackend(t *testing.T) {
	catalog := `{"version":1,"models":[{"id":"shared","efforts":{"messages":["low"],"chat_completions":["high"]}}]}`
	capabilities := newTestCapabilitiesStore(t, catalog)
	models, err := NewCatalog([]db.LLMProvider{
		{Slug: "kimi", APIBackend: Messages, Models: db.LLMModels{{ID: "shared"}}},
		{Slug: "deepseek", APIBackend: ChatCompletions, Models: db.LLMModels{{ID: "shared"}}},
		{Slug: "pro", APIBackend: Responses, Models: db.LLMModels{{ID: "shared"}, {ID: "gpt-6.3-astra-ptu"}}},
	}).RuntimeModels(capabilities)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(models["kimi/shared"].Efforts, []string{"low"}) || !slices.Equal(models["deepseek/shared"].Efforts, []string{"high"}) {
		t.Fatalf("shared = messages %v chat %v", models["kimi/shared"].Efforts, models["deepseek/shared"].Efforts)
	}
	if !slices.Equal(models["pro/shared"].Efforts, modelcaps.AllEffortLevels()) {
		t.Fatalf("missing backend column efforts = %v", models["pro/shared"].Efforts)
	}
	if !slices.Equal(models["pro/gpt-6.3-astra-ptu"].Efforts, modelcaps.AllEffortLevels()) {
		t.Fatalf("uncataloged efforts = %v", models["pro/gpt-6.3-astra-ptu"].Efforts)
	}
	if _, ok := models["shared"]; ok {
		t.Fatal("ambiguous bare id published")
	}
}

func TestRuntimeModelsFillModalitiesIndependently(t *testing.T) {
	models := runtimeModelsWithCapabilities(t, testCapabilitiesCatalog, db.LLMModels{
		{ID: "kimi-for-coding", ContextWindow: new(64000), MaxOutputTokens: new(8192)},
		{ID: "glm-5.3", InputModalities: []string{"text", "image"}},
	})
	kimi := models["glm/kimi-for-coding"]
	if *kimi.ContextWindow != 64000 || *kimi.MaxOutputTokens != 8192 || !slices.Equal(kimi.InputModalities, []string{"text", "image"}) {
		t.Fatalf("kimi-for-coding = %+v", kimi)
	}
	glm := models["glm/glm-5.3"]
	if *glm.ContextWindow != 1000000 || *glm.MaxOutputTokens != 131072 || !slices.Equal(glm.InputModalities, []string{"text", "image"}) {
		t.Fatalf("glm-5.3 = %+v", glm)
	}
}

func newTestCapabilitiesStore(t testing.TB, catalog string) *modelcaps.Store {
	t.Helper()
	path := ""
	if catalog != "" {
		path = filepath.Join(t.TempDir(), "model-capabilities.json")
		if err := os.WriteFile(path, []byte(catalog), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	capabilities, err := modelcaps.NewStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	return capabilities
}

func runtimeModelsWithCapabilities(t *testing.T, catalog string, models db.LLMModels) map[string]RuntimeModel {
	t.Helper()
	capabilities := newTestCapabilitiesStore(t, catalog)
	runtime, err := NewCatalog([]db.LLMProvider{{Slug: "glm", APIBackend: Messages, Models: models}}).RuntimeModels(capabilities)
	if err != nil {
		t.Fatal(err)
	}
	return runtime
}

func FuzzNewModelDefaultsPreserveSavedValues(f *testing.F) {
	f.Add(0, 0, false, false)
	f.Add(200000, 32768, true, false)
	f.Add(200000, 200000, false, false)
	f.Add(200000, 250000, true, false)
	f.Add(65536, 0, true, true)
	f.Add(0, 1100000, false, false)
	store := newTestCapabilitiesStore(f, testCapabilitiesCatalog)
	f.Fuzz(func(t *testing.T, window, output int, image, existing bool) {
		window = max(0, window%2000000)
		output = max(0, output%2000000)
		model := db.LLMModel{ID: "kimi-for-coding"}
		if window > 0 {
			model.ContextWindow = &window
		}
		if output > 0 {
			model.MaxOutputTokens = &output
		}
		if image {
			model.InputModalities = []string{"image"}
		}
		var saved db.LLMModels
		if existing {
			saved = db.LLMModels{model}
		}
		filled := ApplyNewModelDefaults(db.LLMModels{model}, saved, store)[0]
		if existing && !reflect.DeepEqual(model, filled) ||
			model.ContextWindow != nil && filled.ContextWindow != model.ContextWindow ||
			model.MaxOutputTokens != nil && filled.MaxOutputTokens != model.MaxOutputTokens ||
			image && !slices.Equal(filled.InputModalities, model.InputModalities) {
			t.Fatalf("已保存字段被覆盖：%+v / %+v", model, filled)
		}
		if (model.ContextWindow == nil || model.MaxOutputTokens == nil) &&
			filled.ContextWindow != nil && filled.MaxOutputTokens != nil && *filled.ContextWindow <= *filled.MaxOutputTokens {
			t.Fatalf("补值产生了无效的容量组合：%+v", filled)
		}
		if !reflect.DeepEqual(filled, ApplyNewModelDefaults(db.LLMModels{filled}, saved, store)[0]) {
			t.Fatal("重复应用推荐值改变结果")
		}
	})
}

func TestOpenRouterFillsOnlyMissingCapabilities(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prices.json")
	prices := pricing.NewStore(config.PricingConfig{SnapshotFile: path}, nil)
	entries, err := pricing.Parse([]byte(`{"data":[{"id":"vendor/model","pricing":{"prompt":"0.000001"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err = prices.Replace("openrouter", entries); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Sources map[string]map[string]json.RawMessage `json:"sources"`
		Version int                                   `json:"schema_version"`
	}
	if err = json.Unmarshal(body, &file); err != nil {
		t.Fatal(err)
	}
	file.Sources["openrouter"]["recommendations"] = json.RawMessage(`{"vendor/model":{"context_window":200000,"max_output_tokens":200000,"text":true,"image":true}}`)
	body, err = json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	if err = prices.Reload(); err != nil {
		t.Fatal(err)
	}
	store := newTestCapabilitiesStore(t, `{"version":1,"models":[{"id":"model","context_window":300000,"input_modalities":["text"],"efforts":{"messages":["low"]}}]}`)
	store.UseOpenRouter(prices)
	manual, ok := store.Lookup("model")
	if !ok || *manual.ContextWindow != 300000 || *manual.MaxOutputTokens != 200000 || !slices.Equal(manual.InputModalities, []string{"text"}) || !slices.Equal(store.EffortsFor("model", "messages"), []string{"low"}) {
		t.Fatalf("manual precedence: %+v", manual)
	}
	models := store.Models()
	if len(models) != 2 || models[0].ID != "model" || models[1].ID != "vendor/model" || !reflect.DeepEqual(models[0].Capabilities, manual) {
		t.Fatalf("merged catalog: %+v", models)
	}
	models[1].InputModalities[0] = "changed"
	*models[1].ContextWindow = 1
	empty := db.LLMModel{ID: "vendor/model"}
	defaults := ApplyNewModelDefaults(db.LLMModels{empty}, nil, store)[0]
	runtime := runtimeModel(empty, Messages, store.Snapshot())
	if *defaults.ContextWindow != 200000 || *defaults.MaxOutputTokens != 200000 || !slices.Equal(defaults.InputModalities, []string{"text", "image"}) || !reflect.DeepEqual(runtime.LLMModel, defaults) {
		t.Fatalf("catalog or runtime lost declared values: %+v %+v", defaults, runtime)
	}
	partial := db.LLMModel{ID: "vendor/model", MaxOutputTokens: new(8192), InputModalities: []string{"text"}}
	filled := ApplyNewModelDefaults(db.LLMModels{partial}, nil, store)[0]
	if *filled.ContextWindow != 200000 || *filled.MaxOutputTokens != 8192 || !slices.Equal(filled.InputModalities, partial.InputModalities) {
		t.Fatalf("overwrote provider: %+v", filled)
	}
	if _, ok := store.Lookup("model-2026"); ok {
		t.Fatal("matched another version")
	}
}

func TestDiscoveredDefaultsConsiderSavedAndUpstreamValues(t *testing.T) {
	view := newTestCapabilitiesStore(t, testCapabilitiesCatalog)
	saved := db.LLMModels{
		{ID: "glm-5.3", MaxOutputTokens: new(1000), InputModalities: []string{"text", "image"}},
		{ID: "kimi-for-coding", ContextWindow: new(500000)},
	}
	live := db.LLMModels{
		{ID: "gateway-glm"},
		{ID: "glm-5.3", ContextWindow: new(150000)},
		{ID: "kimi-for-coding", InputModalities: []string{"text"}},
	}
	ApplyDiscoveredDefaults(live, saved, 0, view)
	if live[0].ContextWindow != nil || live[1].MaxOutputTokens != nil || live[1].InputModalities != nil || live[2].ContextWindow != nil {
		t.Fatalf("filled saved or excluded fields: %+v", live)
	}
	merged := MergeModels(saved, live, len(saved))
	if *merged[0].ContextWindow != 150000 || *merged[0].MaxOutputTokens != 1000 || !slices.Equal(merged[0].InputModalities, saved[0].InputModalities) ||
		*merged[1].ContextWindow != 500000 || *merged[1].MaxOutputTokens != 32768 || !slices.Equal(merged[1].InputModalities, []string{"text"}) {
		t.Fatalf("wrong merged capabilities: %+v", merged)
	}
}
