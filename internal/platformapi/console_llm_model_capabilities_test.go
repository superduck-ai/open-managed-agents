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
		Models []modelcaps.Model `json:"models"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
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
