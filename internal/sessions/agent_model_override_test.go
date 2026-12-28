package sessions

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/agents"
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

func TestSessionModelOverrideEffortValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model-capabilities.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"models":[{"id":"glm-5.3","efforts":{"messages":["low","high"]}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := modelcaps.NewStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := agents.RejectUnsupportedModelEffort(store, "glm-5.3", "messages", "max"); err == nil || !strings.Contains(err.Error(), "supported values: low, high") {
		t.Fatalf("cataloged unsupported effort error = %v", err)
	}
	for _, level := range []string{"", "low", "medium", "high", "xhigh", "max"} {
		if err := agents.RejectUnsupportedModelEffort(store, "gpt-6.3-astra-ptu", "responses", level); err != nil {
			t.Fatalf("uncataloged override effort %q rejected: %v", level, err)
		}
	}
}
