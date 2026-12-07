package platformapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
	"github.com/superduck-ai/open-managed-agents/internal/pricing"
)

func TestLLMModelCapabilitiesRequireVisibleOrganization(t *testing.T) {
	response := serveModelCapabilities(t, "org_other")
	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d", response.Code)
	}
}

func TestLLMModelCapabilitiesListMergedCatalog(t *testing.T) {
	response := serveModelCapabilities(t, "org_test")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d", response.Code)
	}
	var body struct {
		Models       []modelcaps.Model            `json:"models"`
		ModelsByHost map[string][]modelcaps.Model `json:"models_by_host"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Models) != 1 || len(body.ModelsByHost) != 1 {
		t.Fatalf("目录作用域无效: %+v", body)
	}
	scoped := body.ModelsByHost[modelcaps.NarrowsHost]
	if len(scoped) != 2 || scoped[0].ID != "flash-0731" || scoped[0].MaxOutputTokens == nil || *scoped[0].MaxOutputTokens != 393216 || scoped[1].MaxOutputTokens == nil || *scoped[1].MaxOutputTokens != 131072 {
		t.Fatalf("鲸云容量应补齐且人工目录优先: %+v", scoped)
	}
	for _, model := range body.Models {
		if model.ID == "glm-5.3" && *model.MaxOutputTokens == 131072 {
			return
		}
	}
	t.Fatalf("models = %+v", body.Models)
}

func serveModelCapabilities(t *testing.T, principalOrganization string) *httptest.ResponseRecorder {
	t.Helper()
	path := filepath.Join(t.TempDir(), "model-capabilities.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"models":[{"id":"glm-5.3","context_window":1000000,"max_output_tokens":131072}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	capabilities, err := modelcaps.NewStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	capabilities.UseNarrowsCapacities(func() pricing.CapacitySnapshot {
		return pricing.NewCapacitySnapshot(map[string]pricing.ModelCapacity{
			"flash-0731": {ContextWindow: 1048576, MaxOutputTokens: 393216},
			"glm-5.3":    {ContextWindow: 1048576, MaxOutputTokens: 393216},
		})
	})
	router := chi.NewRouter()
	router.Route("/organizations/{orgUuid}", func(r chi.Router) {
		registerConsoleLLMModelCapabilities(r, capabilities)
	})
	request := httptest.NewRequest(http.MethodGet, "/organizations/org_test/llm_model_capabilities", nil)
	request = request.WithContext(auth.WithPrincipal(request.Context(), auth.Principal{OrganizationUUID: principalOrganization}))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}
