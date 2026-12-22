package platformapi

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
)

func TestProviderSyncDetectsCapabilityChangesWithoutNewIDs(t *testing.T) {
	discovery := providerModelDiscovery{}
	provider := db.LLMProvider{Models: db.LLMModels{{ID: "model"}}}
	for _, incoming := range []db.LLMModel{
		{ID: "model", ContextWindow: new(200000)},
		{ID: "model", MaxOutputTokens: new(32768)},
		{ID: "model", InputModalities: []string{"text"}},
	} {
		if !discovery.mergeProviderModels(&provider, db.LLMModels{incoming}) {
			t.Fatalf("未检测到同名模型的能力更新：%+v", incoming)
		}
	}
	if discovery.mergeProviderModels(&provider, db.LLMModels{{ID: "model", ContextWindow: new(400000), MaxOutputTokens: new(65536), InputModalities: []string{"text", "image"}}}) {
		t.Fatal("已有值不应触发重复写入")
	}
}

func TestPreviewRejectsInvalidProviderURLs(t *testing.T) {
	discovery := providerModelDiscovery{client: http.DefaultClient}
	for _, tc := range []struct{ address, code string }{
		{"invalid", llmProviderCodeBaseURLInvalid},
		{"https://gateway.example.com/?query=value", llmProviderCodeBaseURLUnsafe},
	} {
		body := strings.NewReader(`{"base_url":"` + tc.address + `","api_key":"test"}`)
		response := httptest.NewRecorder()
		discovery.previewProviderModels(response, httptest.NewRequest(http.MethodPost, "/", body))
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), tc.code) {
			t.Fatalf("地址错误响应不符：%d %s", response.Code, response.Body)
		}
	}
}

func TestProviderModelPreviewReadsMappedCapabilitiesAndFillsMissingFields(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gateway/v1/v1/models" && r.URL.Path != "/other/v1/models" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"business-model","limits":{"context":200000,"output":"invalid"},"input_modalities":["text","image","audio","image"]}]}`)
	}))
	t.Cleanup(upstream.Close)

	optionalPath := filepath.Join(t.TempDir(), "optional.yaml")
	if err := os.WriteFile(optionalPath, []byte(`llm_providers:
  model_list_capabilities:
    - base_url: `+upstream.URL+`/gateway/v1/v1/
      fields:
        context_window: limits.context
        max_output_tokens: limits.output
        input_modalities: input_modalities
`), 0600); err != nil {
		t.Fatal(err)
	}
	optional, err := (config.Config{OptionalConfigFile: optionalPath}).ReadOptionalConfig()
	if err != nil {
		t.Fatal(err)
	}
	catalogPath := filepath.Join(t.TempDir(), "capabilities.json")
	if err := os.WriteFile(catalogPath, []byte(`{"version":1,"models":[{"id":"business-model","context_window":256000,"max_output_tokens":32768,"input_modalities":["text"]}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	catalog, err := modelcaps.NewStore(catalogPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	discovery := providerModelDiscovery{client: upstream.Client(), capabilities: catalog, settings: optional.LLMProviders}
	for _, tc := range []struct {
		path       string
		context    int
		modalities []string
	}{
		{"/gateway/v1/v1", 200000, []string{"text", "image"}},
		{"/gateway/v1/v1/messages", 200000, []string{"text", "image"}},
		{"/other", 256000, []string{"text"}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			raw := upstream.URL + tc.path
			_, saved, _, ok := validateLLMProviderInput(httptest.NewRecorder(), llmProviderRequest{BaseURL: raw}, "gateway")
			if !ok {
				t.Fatal("模型地址保存失败")
			}
			for _, address := range []string{raw, saved} {
				body := strings.NewReader(`{"base_url":"` + address + `","api_key":"test","api_backend":"chat_completions"}`)
				request := httptest.NewRequest(http.MethodPost, "/", body)
				response := httptest.NewRecorder()
				discovery.previewProviderModels(response, request)
				var preview previewLLMProviderModelsResponse
				if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &preview) != nil ||
					len(preview.Models) != 1 || !slices.Equal(preview.ModelIDs, []string{"business-model"}) {
					t.Fatalf("模型预览失败：%d %s", response.Code, response.Body)
				}
				model := preview.Models[0]
				if model.ContextWindow == nil || *model.ContextWindow != tc.context ||
					model.MaxOutputTokens == nil || *model.MaxOutputTokens != 32768 ||
					!slices.Equal(model.InputModalities, tc.modalities) {
					t.Fatalf("模型能力不符：%s", response.Body)
				}
			}
		})
	}
}

func TestProviderModelsValidation(t *testing.T) {
	for _, models := range []string{`[{"id":"model","image_input":{"max_images":-1}}]`, `[{"id":"model","image_input":{"max_image_bytes":33554433}}]`, `[{"id":"model","image_input":{"max_pixels":1.5}}]`, `[{"id":"model","context_window":0}]`, `[{"id":"model","max_output_tokens":0}]`, `[{"id":"model","context_window":-1}]`, `[{"id":"model","max_output_tokens":1.5}]`, `[{"id":"model","context_window":9007199254740992}]`, `[{"id":"model","input_modalities":[]}]`, `[{"id":"model","input_modalities":["audio"]}]`, `[{"id":"model","input_modalities":["text","text"]}]`, `[{"id":""}]`, `[{"id":"model"},{"id":"model"}]`} {
		request := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"name":"Provider","base_url":"https://models.example.com","models":`+models+`}`))
		response := httptest.NewRecorder()
		body, ok := decodeLLMProviderRequest(response, request)
		if ok {
			_, _, _, ok = validateLLMProviderInput(response, body, "my-provider")
		}
		if ok || response.Code != http.StatusBadRequest {
			t.Fatalf("accepted %s", models)
		}
	}
	for _, models := range []string{`[{"id":"model","image_input":{"max_images":3,"max_pixels":1048576}}]`, `[]`, `[{"id":"model"}]`, `[{"id":"model","context_window":1000000,"max_output_tokens":128000,"input_modalities":["text","image"]}]`, `[{"id":"model","input_modalities":["image"]}]`} {
		request := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"name":"Provider","base_url":"https://models.example.com","models":`+models+`}`))
		response := httptest.NewRecorder()
		body, ok := decodeLLMProviderRequest(response, request)
		if ok {
			_, _, _, ok = validateLLMProviderInput(response, body, "my-provider")
		}
		if !ok {
			t.Fatalf("rejected %s: %s", models, response.Body.String())
		}
	}
	request := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"models":[],"model_ids":[]}`))
	if _, ok := decodeLLMProviderRequest(httptest.NewRecorder(), request); ok {
		t.Fatal("accepted two writable sources")
	}
}

func TestProviderEmptyModelsResponse(t *testing.T) {
	for _, fields := range []string{"", `,"models":null`, `,"models":[]`, `,"model_ids":[]`} {
		request := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"name":"Provider","base_url":"https://models.example.com"`+fields+`}`))
		response := httptest.NewRecorder()
		body, ok := decodeLLMProviderRequest(response, request)
		if !ok {
			t.Fatal(response.Body.String())
		}
		_, _, models, ok := validateLLMProviderInput(response, body, "my-provider")
		if !ok {
			t.Fatal(response.Body.String())
		}
		writeJSON(response, http.StatusOK, formatLLMProvider(db.LLMProvider{Models: models}, consoleLLMProviderActor{}))
		var encoded struct {
			Models json.RawMessage `json:"models"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &encoded); err != nil {
			t.Fatal(err)
		}
		if string(encoded.Models) != "[]" {
			t.Fatalf("models response: %s", encoded.Models)
		}
	}
}

func TestProviderNameRejectsLongValuesAndDefaultsToFinalID(t *testing.T) {
	response := httptest.NewRecorder()
	if _, _, _, ok := validateLLMProviderInput(response, llmProviderRequest{Name: strings.Repeat("x", 101), BaseURL: "https://example.test"}, "my-provider"); ok || response.Code != http.StatusBadRequest {
		t.Fatal("overlong display name was accepted")
	}
	for _, test := range []struct{ name, slug, want string }{
		{"", "my-provider", "my-provider"},
		{"  ", "default-2", "default-2"},
		{"", "organization", "organization"},
		{" Research ", "my-provider", "Research"},
	} {
		response := httptest.NewRecorder()
		name, _, _, ok := validateLLMProviderInput(response, llmProviderRequest{Name: test.name, BaseURL: "https://example.test"}, test.slug)
		if !ok || name != test.want {
			t.Fatalf("name %q with ID %q=%q (%v)", test.name, test.slug, name, ok)
		}
	}
}

func TestPreviewRecommendsAllSelectableCandidatesAndKeepsSavedTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "capabilities.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"models":[{"id":"second","context_window":200000},{"id":"last","context_window":250000}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	catalog, err := modelcaps.NewStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	discovery := providerModelDiscovery{capabilities: catalog}
	saved := make(db.LLMModels, 0, maxLLMProviderModels)
	for i := range maxLLMProviderModels - 1 {
		saved = append(saved, db.LLMModel{ID: fmt.Sprintf("saved-%d", i)})
	}
	preview := func(models db.LLMModels) db.LLMModels {
		w := httptest.NewRecorder()
		discovery.writePreview(w, models, saved)
		var reply previewLLMProviderModelsResponse
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
			t.Fatal(err)
		}
		return reply.Models
	}
	candidates := preview(db.LLMModels{{ID: "first"}, {ID: "second"}})
	if len(candidates) != 2 || candidates[1].ContextWindow == nil {
		t.Fatal("second candidate was skipped with one free slot")
	}
	saved = append(saved, db.LLMModel{ID: "last"})
	live := append(db.LLMModels{{ID: "second"}}, saved...)
	matches := preview(live)
	if len(matches) != maxLLMProviderModels || matches[len(matches)-1].ID != "last" || matches[len(matches)-1].ContextWindow == nil {
		t.Fatal("saved model beyond preview cutoff was skipped")
	}
}
