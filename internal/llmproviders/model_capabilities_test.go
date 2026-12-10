package llmproviders

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
)

const testCapabilitiesCatalog = `{"version":1,"models":[
	{"id":"glm-5.3","context_window":1000000,"max_output_tokens":131072,"input_modalities":["text"]},
	{"id":"kimi-for-coding","context_window":1048576,"max_output_tokens":32768,"input_modalities":["text","image"]},
	{"id":"gateway-glm","context_window":200000}
]}`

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
	if models["glm/plain"].Efforts != nil {
		t.Fatalf("plain = %+v", models["glm/plain"])
	}
}

func TestRuntimeModelsSelectEffortsByBackend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model-capabilities.json")
	catalog := `{"version":1,"models":[{"id":"shared","efforts":{"messages":["low"],"chat_completions":["high"]}}]}`
	if err := os.WriteFile(path, []byte(catalog), 0o600); err != nil {
		t.Fatal(err)
	}
	capabilities, err := modelcaps.NewStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	models, err := NewCatalog([]db.LLMProvider{
		{Slug: "kimi", APIBackend: Messages, Models: db.LLMModels{{ID: "shared"}}},
		{Slug: "deepseek", APIBackend: ChatCompletions, Models: db.LLMModels{{ID: "shared"}}},
	}).RuntimeModels(capabilities)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(models["kimi/shared"].Efforts, []string{"low"}) || !slices.Equal(models["deepseek/shared"].Efforts, []string{"high"}) {
		t.Fatalf("shared = messages %v chat %v", models["kimi/shared"].Efforts, models["deepseek/shared"].Efforts)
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

func runtimeModelsWithCapabilities(t *testing.T, catalog string, models db.LLMModels) map[string]RuntimeModel {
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
	runtime, err := NewCatalog([]db.LLMProvider{{Slug: "glm", APIBackend: Messages, Models: models}}).RuntimeModels(capabilities)
	if err != nil {
		t.Fatal(err)
	}
	return runtime
}
