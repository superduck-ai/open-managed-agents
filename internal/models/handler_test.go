package models

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/apperr"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
)

func TestModelResponsesContainOnlyConfiguredIDs(t *testing.T) {
	models := modelResponses(llmproviders.NewCatalog([]db.LLMProvider{{Slug: "test", Models: db.LLMModels{{ID: "kimi-k2.5", Name: "Kimi"}, {ID: "qwen3-coder-plus"}}}}), nil)
	if len(models) != 2 {
		t.Fatalf("modelResponses() len = %d", len(models))
	}
	if models[0].Type != "model" || models[0].ID != "test/kimi-k2.5" ||
		models[0].DisplayName != "Kimi" || models[0].CreatedAt != unknownModelCreatedAt ||
		models[0].Capabilities != nil || models[0].MaxInputTokens != nil || models[0].MaxTokens != nil ||
		models[0].OMAEffort.Status != llmproviders.EffortStatusUnknown || models[0].OMAEffort.Levels != nil ||
		models[1].Type != "model" || models[1].ID != "test/qwen3-coder-plus" ||
		models[1].DisplayName != "test/qwen3-coder-plus" || models[1].CreatedAt != unknownModelCreatedAt {
		t.Fatalf("models = %#v", models)
	}
}

func TestModelUnavailableDistinguishesMissingProviderFromLoadFailure(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantKind apperr.Kind
		wantMsg  string
	}{
		{
			name:     "missing provider",
			err:      llmproviders.ErrNotConfigured,
			wantKind: apperr.Unavailable,
			wantMsg:  "This workspace has no LLM provider configured",
		},
		{
			name:     "load failure",
			err:      errors.New("database unavailable"),
			wantKind: apperr.Internal,
			wantMsg:  "Workspace model configuration is unavailable",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var appErr *apperr.Error
			if !errors.As(modelUnavailable(test.err), &appErr) {
				t.Fatal("expected application error")
			}
			if appErr.Kind != test.wantKind || appErr.PublicMessage != test.wantMsg {
				t.Fatalf("error = %+v", appErr)
			}
		})
	}
}

func retrieveTestCatalog() llmproviders.Catalog {
	return llmproviders.NewCatalog([]db.LLMProvider{
		{Slug: "test", Models: db.LLMModels{{ID: "kimi-k2.5", Name: "Kimi"}, {ID: "shared"}}},
		{Slug: "other", Models: db.LLMModels{{ID: "shared"}}},
		{Slug: "router", Models: db.LLMModels{{ID: "moonshotai/kimi"}}},
	})
}

func serveModels(t *testing.T, loader catalogLoader, capabilities *modelcaps.Store, authenticated bool, path string) (int, map[string]any) {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	if authenticated {
		request = request.WithContext(auth.WithPrincipal(request.Context(), auth.Principal{OrganizationUUID: "org-uuid"}))
	}
	recorder := httptest.NewRecorder()
	http.StripPrefix("/v1/models", newHandler(loader).WithModelCapabilities(capabilities)).ServeHTTP(recorder, request)
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", recorder.Body.String(), err)
	}
	return recorder.Code, body
}

func TestRetrieveModelFailures(t *testing.T) {
	staticCatalog := func(context.Context, string) (llmproviders.Catalog, error) { return retrieveTestCatalog(), nil }
	tests := []struct {
		name          string
		loader        catalogLoader
		authenticated bool
		path          string
		wantStatus    int
		wantType      string
		wantMessage   string
	}{
		{
			name:        "missing api key",
			loader:      staticCatalog,
			path:        "/v1/models/test/kimi-k2.5",
			wantStatus:  http.StatusUnauthorized,
			wantType:    "authentication_error",
			wantMessage: "Missing API key",
		},
		{
			name: "workspace has no provider",
			loader: func(context.Context, string) (llmproviders.Catalog, error) {
				return llmproviders.Catalog{}, llmproviders.ErrNotConfigured
			},
			authenticated: true,
			path:          "/v1/models/test/kimi-k2.5",
			wantStatus:    http.StatusServiceUnavailable,
			wantType:      "api_error",
			wantMessage:   "This workspace has no LLM provider configured",
		},
		{
			name:          "unknown qualified model",
			loader:        staticCatalog,
			authenticated: true,
			path:          "/v1/models/test/missing",
			wantStatus:    http.StatusNotFound,
			wantType:      "not_found_error",
			wantMessage:   "model: test/missing",
		},
		{
			name:          "unknown provider slug",
			loader:        staticCatalog,
			authenticated: true,
			path:          "/v1/models/missing/kimi-k2.5",
			wantStatus:    http.StatusNotFound,
			wantType:      "not_found_error",
			wantMessage:   "model: missing/kimi-k2.5",
		},
		{
			name:          "escaped percent is decoded once",
			loader:        staticCatalog,
			authenticated: true,
			path:          "/v1/models/test%25zz",
			wantStatus:    http.StatusNotFound,
			wantType:      "not_found_error",
			wantMessage:   "model: test%zz",
		},
		{
			name:          "ambiguous unqualified model",
			loader:        staticCatalog,
			authenticated: true,
			path:          "/v1/models/shared",
			wantStatus:    http.StatusBadRequest,
			wantType:      "invalid_request_error",
			wantMessage:   "test/shared, other/shared",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			status, body := serveModels(t, test.loader, nil, test.authenticated, test.path)
			errorBody, _ := body["error"].(map[string]any)
			message, _ := errorBody["message"].(string)
			if status != test.wantStatus || errorBody["type"] != test.wantType || !strings.Contains(message, test.wantMessage) {
				t.Fatalf("status = %d, body = %#v", status, body)
			}
		})
	}
}

func TestRetrieveModelReturnsQualifiedModel(t *testing.T) {
	staticCatalog := func(context.Context, string) (llmproviders.Catalog, error) { return retrieveTestCatalog(), nil }
	tests := []struct {
		name            string
		path            string
		wantID          string
		wantDisplayName string
	}{
		{name: "qualified id", path: "/v1/models/test/kimi-k2.5", wantID: "test/kimi-k2.5", wantDisplayName: "Kimi"},
		{name: "unqualified unique id", path: "/v1/models/kimi-k2.5", wantID: "test/kimi-k2.5", wantDisplayName: "Kimi"},
		{name: "percent encoded slash", path: "/v1/models/test%2Fkimi-k2.5", wantID: "test/kimi-k2.5", wantDisplayName: "Kimi"},
		{name: "qualified ambiguous name", path: "/v1/models/other/shared", wantID: "other/shared", wantDisplayName: "other/shared"},
		{name: "upstream id with slash", path: "/v1/models/router/moonshotai/kimi", wantID: "router/moonshotai/kimi", wantDisplayName: "router/moonshotai/kimi"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			status, body := serveModels(t, staticCatalog, nil, true, test.path)
			if status != http.StatusOK || body["type"] != "model" || body["id"] != test.wantID ||
				body["display_name"] != test.wantDisplayName || body["created_at"] != unknownModelCreatedAt || body["api_backend"] != "" {
				t.Fatalf("status = %d, body = %#v", status, body)
			}
			for _, field := range []string{"capabilities", "max_input_tokens", "max_tokens"} {
				if value, exists := body[field]; !exists || value != nil {
					t.Fatalf("%s = %#v, want explicit null", field, value)
				}
			}
		})
	}
}

func TestListModelsRouteStillServesCollection(t *testing.T) {
	staticCatalog := func(context.Context, string) (llmproviders.Catalog, error) { return retrieveTestCatalog(), nil }
	status, body := serveModels(t, staticCatalog, nil, true, "/v1/models")
	data, _ := body["data"].([]any)
	if status != http.StatusOK || len(data) != 4 || body["first_id"] != "test/kimi-k2.5" || body["last_id"] != "router/moonshotai/kimi" {
		t.Fatalf("status = %d, body = %#v", status, body)
	}
}

func TestModelsAPIIncludesOMAEffortOnListAndRetrieve(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model-capabilities.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"models":[{"id":"glm-5.3","efforts":{"messages":["low","high"]}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := modelcaps.NewStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	catalog := llmproviders.NewCatalog([]db.LLMProvider{
		{Slug: "zai", APIBackend: llmproviders.Messages, Models: db.LLMModels{{ID: "glm-5.3"}}},
		{Slug: "pro", APIBackend: llmproviders.Responses, Models: db.LLMModels{{ID: "glm-5.3"}, {ID: "gpt-6.3-astra-ptu"}}},
	})
	loader := func(context.Context, string) (llmproviders.Catalog, error) { return catalog, nil }

	status, listBody := serveModels(t, loader, store, true, "/v1/models")
	if status != http.StatusOK {
		t.Fatalf("list status = %d, body = %#v", status, listBody)
	}
	data, _ := listBody["data"].([]any)
	if len(data) != 3 {
		t.Fatalf("data len = %d", len(data))
	}
	assertModelOMAEffort(t, data[0].(map[string]any), "zai/glm-5.3", "supported", []string{"low", "high"})
	assertModelOMAEffort(t, data[1].(map[string]any), "pro/glm-5.3", "unknown", nil)
	assertModelOMAEffort(t, data[2].(map[string]any), "pro/gpt-6.3-astra-ptu", "unknown", nil)

	status, supportedBody := serveModels(t, loader, store, true, "/v1/models/zai/glm-5.3")
	if status != http.StatusOK {
		t.Fatalf("retrieve supported status = %d", status)
	}
	assertModelOMAEffort(t, supportedBody, "zai/glm-5.3", "supported", []string{"low", "high"})

	status, unknownBody := serveModels(t, loader, store, true, "/v1/models/pro/gpt-6.3-astra-ptu")
	if status != http.StatusOK {
		t.Fatalf("retrieve unknown status = %d", status)
	}
	assertModelOMAEffort(t, unknownBody, "pro/gpt-6.3-astra-ptu", "unknown", nil)
}

func assertModelOMAEffort(t *testing.T, item map[string]any, wantID, wantStatus string, wantLevels []string) {
	t.Helper()
	if item["id"] != wantID {
		t.Fatalf("id = %#v, want %q", item["id"], wantID)
	}
	if value, exists := item["capabilities"]; !exists || value != nil {
		t.Fatalf("capabilities = %#v, want explicit null", value)
	}
	effort, ok := item["oma_effort"].(map[string]any)
	if !ok || effort["status"] != wantStatus {
		t.Fatalf("%s oma_effort = %#v, want status %q", wantID, item["oma_effort"], wantStatus)
	}
	if wantLevels == nil {
		if _, exists := effort["levels"]; exists {
			t.Fatalf("%s unknown oma_effort should omit levels: %#v", wantID, effort)
		}
		return
	}
	rawLevels, ok := effort["levels"].([]any)
	if !ok {
		t.Fatalf("%s levels = %#v", wantID, effort["levels"])
	}
	levels := make([]string, len(rawLevels))
	for i, level := range rawLevels {
		levels[i], _ = level.(string)
	}
	if !slices.Equal(levels, wantLevels) {
		t.Fatalf("%s levels = %v, want %v", wantID, levels, wantLevels)
	}
}

func TestModelResponsesPinsSingleCapabilitiesSnapshotUnderHotReload(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "model-capabilities.json")
	versionA := `{"version":1,"models":[
		{"id":"model-a","efforts":{"messages":["low"]}},
		{"id":"model-b","efforts":{"messages":["low"]}}
	]}`
	versionB := `{"version":1,"models":[
		{"id":"model-a","efforts":{"messages":["high"]}},
		{"id":"model-b","efforts":{"messages":["high"]}}
	]}`
	if err := os.WriteFile(path, []byte(versionA), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := modelcaps.NewStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	catalog := llmproviders.NewCatalog([]db.LLMProvider{
		{Slug: "pro", APIBackend: llmproviders.Messages, Models: db.LLMModels{{ID: "model-a"}, {ID: "model-b"}}},
	})

	done := make(chan struct{})
	var writer sync.WaitGroup
	writer.Add(1)
	go func() {
		defer writer.Done()
		for i := 0; ; i++ {
			select {
			case <-done:
				return
			default:
			}
			body := versionA
			if i%2 == 1 {
				body = versionB
			}
			tmp := filepath.Join(dir, "tmp.json")
			if writeErr := os.WriteFile(tmp, []byte(body), 0o600); writeErr != nil {
				continue
			}
			if renameErr := os.Rename(tmp, path); renameErr != nil {
				continue
			}
			_, _ = store.Reload()
		}
	}()

	for range 200 {
		responses := modelResponses(catalog, store)
		if len(responses) != 2 {
			close(done)
			writer.Wait()
			t.Fatalf("len = %d", len(responses))
		}
		if !slices.Equal(responses[0].OMAEffort.Levels, responses[1].OMAEffort.Levels) {
			close(done)
			writer.Wait()
			t.Fatalf("mixed snapshot in list response: %+v vs %+v", responses[0].OMAEffort, responses[1].OMAEffort)
		}
	}
	close(done)
	writer.Wait()
}
