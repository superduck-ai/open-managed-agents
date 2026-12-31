package sessions

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
)

func TestSessionModelOverrideReferenceRecognizesPublicType(t *testing.T) {
	for _, kind := range []string{"", "agent", "agent_with_overrides"} {
		raw := json.RawMessage(`{"type":"` + kind + `","id":"agent_fixture","version":3,"model":{"id":"fixture","inference_geo":"us"}}`)
		var ref sessionAgentReference
		if err := json.Unmarshal(raw, &ref); err != nil {
			t.Fatal(err)
		}
		if err := ref.validateType(); err != nil {
			t.Fatal(kind, err)
		}
		if ref.ID != "agent_fixture" || *ref.Version != 3 || len(ref.Model) == 0 {
			t.Fatal(ref)
		}
	}
	if (sessionAgentReference{Type: "future"}).validateType() == nil {
		t.Fatal("unknown type accepted")
	}
	if err := (sessionAgentReference{Type: "agent_with_overrides", Skills: json.RawMessage(`[]`)}).validateType(); err != nil {
		t.Fatal("implemented public skills field rejected", err)
	}
}

func TestApplySessionModelOverrideEffortValidationAndHTTPMapping(t *testing.T) {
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
		{Slug: "pro", APIBackend: llmproviders.Responses, Models: db.LLMModels{{ID: "gpt-6.3-astra-ptu"}}},
	})
	lookup := func(modelID string) (llmproviders.CatalogModel, error) {
		return catalog.Lookup(modelID)
	}
	baseAgent := db.Agent{Model: json.RawMessage(`"zai/glm-5.3"`)}

	t.Run("failure cataloged unsupported effort via HTTP POST maps to HTTP 400 invalid_request_error", func(t *testing.T) {
		handler := NewHandler(config.Config{}, nil, &codesessions.Service{}, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil))).
			WithModelCapabilities(store)
		handler.loadAgent = func(context.Context, string, string, int) (db.Agent, error) {
			return baseAgent, nil
		}
		handler.lookupModel = func(_ context.Context, _ string, modelID string) (llmproviders.CatalogModel, error) {
			return catalog.Lookup(modelID)
		}
		payload := `{"agent":{"type":"agent_with_overrides","id":"agent_fixture","model":{"id":"zai/glm-5.3","effort":"max"}},"environment_id":"env_fixture"}`
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(payload))
		req = req.WithContext(auth.WithPrincipal(req.Context(), auth.Principal{
			CredentialType:   auth.CredentialTypeAPIKey,
			OrganizationUUID: "org-uuid",
			WorkspaceUUID:    "ws-uuid",
		}))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
		}
		var body struct {
			Type  string `json:"type"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		wantMessage := "model.effort is not supported by this model (supported values: low, high)"
		if body.Type != "error" || body.Error.Type != "invalid_request_error" || body.Error.Message != wantMessage {
			t.Fatalf("error body = %+v", body)
		}
	})

	t.Run("success uncataloged model override allows all valid effort levels", func(t *testing.T) {
		for _, level := range []string{"low", "medium", "high", "xhigh", "max"} {
			effective, overrideErr := applySessionModelOverrideWithLookup(
				baseAgent,
				json.RawMessage(`{"id":"pro/gpt-6.3-astra-ptu","effort":"`+level+`"}`),
				store,
				lookup,
			)
			if overrideErr != nil {
				t.Fatalf("uncataloged override effort %q rejected: %v", level, overrideErr)
			}
			var stored struct {
				ID     string `json:"id"`
				Effort struct {
					Type string `json:"type"`
				} `json:"effort"`
			}
			if err := json.Unmarshal(effective.Model, &stored); err != nil {
				t.Fatal(err)
			}
			if stored.ID != "pro/gpt-6.3-astra-ptu" || stored.Effort.Type != level {
				t.Fatalf("stored model = %s", effective.Model)
			}
		}
	})

	t.Run("success cataloged model override allows supported level", func(t *testing.T) {
		effective, overrideErr := applySessionModelOverrideWithLookup(
			baseAgent,
			json.RawMessage(`{"id":"zai/glm-5.3","effort":"high"}`),
			store,
			lookup,
		)
		if overrideErr != nil {
			t.Fatalf("supported effort rejected: %v", overrideErr)
		}
		var stored struct {
			ID     string `json:"id"`
			Effort struct {
				Type string `json:"type"`
			} `json:"effort"`
		}
		if err := json.Unmarshal(effective.Model, &stored); err != nil {
			t.Fatal(err)
		}
		if stored.ID != "zai/glm-5.3" || stored.Effort.Type != "high" {
			t.Fatalf("stored model = %s", effective.Model)
		}
	})
}
