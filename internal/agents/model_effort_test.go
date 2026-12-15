package agents

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
)

func TestNormalizeModelRejectsInvalidEffort(t *testing.T) {
	for _, value := range []string{`"none"`, `""`, `"LOW"`, `"invalid"`, `4`, `true`, `[]`, `{}`, `{"type":false}`, `{"type":"unsupported"}`} {
		if _, err := normalizeModel(json.RawMessage(`{"id":"deepseek-flash","effort":` + value + `}`)); err == nil {
			t.Fatalf("invalid effort accepted: %s", value)
		}
	}
}

func TestNormalizeModelPreservesNativeEffortJSON(t *testing.T) {
	for _, level := range []string{"low", "medium", "high", "xhigh", "max"} {
		for _, value := range []string{`"` + level + `"`, `{"type":"` + level + `"}`} {
			raw := json.RawMessage(`{"id":"deepseek-flash","effort":` + value + `,"inference_geo":"us"}`)
			model, err := normalizeModel(raw)
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(model)
			if err != nil {
				t.Fatal(err)
			}
			var stored struct {
				ID     string `json:"id"`
				Speed  string `json:"speed"`
				Effort struct {
					Type string `json:"type"`
				} `json:"effort"`
				Geo string `json:"inference_geo"`
			}
			if err = json.Unmarshal(encoded, &stored); err != nil {
				t.Fatal(err)
			}
			if stored.Effort.Type != level || stored.ID != "deepseek-flash" || stored.Speed != "standard" || stored.Geo != "us" {
				t.Fatalf("model field lost: %s", encoded)
			}
			override, err := NormalizeSessionModelOverride(raw, identityModelID)
			if err != nil || string(override) != string(encoded) {
				t.Fatalf("override normalization differs: %s %v", override, err)
			}
		}
	}
}

func TestModelEffortLevelReadsStoredAgentModel(t *testing.T) {
	if got := ModelEffortLevel(json.RawMessage(`"claude-sonnet-4-6"`)); got != "" {
		t.Fatalf("string model effort = %q", got)
	}
	if got := ModelEffortLevel(json.RawMessage(`{"id":"claude-sonnet-4-6","effort":"low"}`)); got != "low" {
		t.Fatalf("string effort = %q", got)
	}
	if got := SnapshotModelEffort(json.RawMessage(`{"model":{"id":"claude-sonnet-4-6","effort":{"type":"xhigh"}}}`)); got != "xhigh" {
		t.Fatalf("snapshot effort = %q", got)
	}
	for _, raw := range []string{`{"id":"claude-sonnet-4-6"}`, `{"id":"claude-sonnet-4-6","effort":null}`, `{"id":"claude-sonnet-4-6","effort":"none"}`, ``} {
		if got := ModelEffortLevel(json.RawMessage(raw)); got != "" {
			t.Fatalf("default effort = %q from %s", got, raw)
		}
	}
}

func TestNormalizeModelOmittedOrNullEffortUsesDefault(t *testing.T) {
	for _, raw := range []string{`{"id":"deepseek-flash"}`, `{"id":"deepseek-flash","effort":null}`} {
		model, err := normalizeModel(json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(model)
		var fields map[string]json.RawMessage
		if err = json.Unmarshal(encoded, &fields); err != nil {
			t.Fatal(err)
		}
		if _, ok := fields["effort"]; ok {
			t.Fatalf("default effort must stay omitted: %s", encoded)
		}
	}
}

func TestRetainEffortOnSameModelUpdate(t *testing.T) {
	current := json.RawMessage(`{"id":"default/deepseek/deepseek-flash","speed":"standard","effort":{"type":"high"}}`)

	for _, request := range []string{
		`{"id":"default/deepseek/deepseek-flash","speed":"fast"}`,
		`"default/deepseek/deepseek-flash"`,
	} {
		next, err := normalizeModel(json.RawMessage(request))
		if err != nil {
			t.Fatalf("%s failed: %v", request, err)
		}
		got := retainEffortOnSameModelUpdate(current, json.RawMessage(request), next)
		if got.Effort == nil || got.Effort.Type != "high" {
			t.Fatalf("request %s effort = %+v, want high", request, got.Effort)
		}
	}

	clearedReq := json.RawMessage(`{"id":"default/deepseek/deepseek-flash","effort":null}`)
	clearedNext, err := normalizeModel(clearedReq)
	if err != nil {
		t.Fatal(err)
	}
	if got := retainEffortOnSameModelUpdate(current, clearedReq, clearedNext); got.Effort != nil {
		t.Fatalf("explicit null effort was retained: %+v", got.Effort)
	}

	changedReq := json.RawMessage(`{"id":"openai/deepseek/deepseek-flash"}`)
	changedNext, err := normalizeModel(changedReq)
	if err != nil {
		t.Fatal(err)
	}
	if got := retainEffortOnSameModelUpdate(current, changedReq, changedNext); got.Effort != nil {
		t.Fatalf("different model id retained old effort: %+v", got.Effort)
	}
}

func TestRejectUnsupportedModelEffortUsesCatalog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model-capabilities.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"models":[{"id":"glm-5.3","efforts":{"messages":["low","high"],"chat_completions":["max"]}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := modelcaps.NewStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := RejectUnsupportedModelEffort(store, "glm-5.3", "messages", "low"); err != nil {
		t.Fatal(err)
	}
	if err := RejectUnsupportedModelEffort(store, "glm-5.3", "messages", "max"); err == nil {
		t.Fatal("messages max accepted")
	}
	if err := RejectUnsupportedModelEffort(store, "glm-5.3", "chat_completions", "max"); err != nil {
		t.Fatal(err)
	}
	if err := RejectUnsupportedModelEffort(store, "glm-5.3", "responses", "low"); err == nil {
		t.Fatal("responses low accepted")
	}
	if err := RejectUnsupportedModelEffort(store, "other", "messages", "low"); err == nil {
		t.Fatal("unlisted model accepted")
	}
	if err := RejectUnsupportedModelEffort(nil, "glm-5.3", "messages", ""); err != nil {
		t.Fatal(err)
	}
}
