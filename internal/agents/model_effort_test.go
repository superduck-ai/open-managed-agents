package agents

import (
	"encoding/json"
	"errors"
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

func TestRejectUnsupportedModelEffortUsesCatalog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model-capabilities.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"models":[{"id":"glm-5.3","efforts":{"messages":["low","high"],"chat_completions":["max"]}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := modelcaps.NewStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = RejectUnsupportedModelEffort(store, "glm-5.3", "messages", "max")
	if !errors.Is(err, errUnsupportedModelEffort) || err.Error() != "model.effort is not supported by this model (supported values: low, high)" {
		t.Fatalf("messages max error = %v", err)
	}
	if err := RejectUnsupportedModelEffort(store, "gpt-6.3-astra-ptu", "responses", "turbo"); !errors.Is(err, errInvalidModelEffort) {
		t.Fatalf("invalid enum error = %v", err)
	}
	if err := RejectUnsupportedModelEffort(nil, "glm-5.3", "messages", "turbo"); !errors.Is(err, errInvalidModelEffort) {
		t.Fatalf("nil store invalid enum error = %v", err)
	}
	if err := RejectUnsupportedModelEffort(store, "glm-5.3", "messages", "low"); err != nil {
		t.Fatal(err)
	}
	if err := RejectUnsupportedModelEffort(store, "glm-5.3", "chat_completions", "max"); err != nil {
		t.Fatal(err)
	}
	for _, level := range []string{"", "low", "medium", "high", "xhigh", "max"} {
		if err := RejectUnsupportedModelEffort(store, "glm-5.3", "responses", level); err != nil {
			t.Fatalf("missing backend column rejected %q: %v", level, err)
		}
		if err := RejectUnsupportedModelEffort(store, "gpt-6.3-astra-ptu", "responses", level); err != nil {
			t.Fatalf("uncataloged model rejected %q: %v", level, err)
		}
		if err := RejectUnsupportedModelEffort(nil, "glm-5.3", "messages", level); err != nil {
			t.Fatalf("nil store rejected %q: %v", level, err)
		}
	}
}
