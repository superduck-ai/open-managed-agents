package environments

import (
	"encoding/json"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"testing"
)

func TestSandboxManagerBudgetVariables(t *testing.T) {
	if _, err := sandboxManagerVariables(db.Environment{Config: json.RawMessage("{")}, nil); err == nil {
		t.Fatal("expected invalid config")
	}
	env := db.Environment{Config: json.RawMessage(`{"type":"cloud","environment":{"OTHER":"drop","OMA_BASH_PREVIEW_BYTES":"8192","OMA_BASH_INLINE_BYTES":"20480","OMA_BASH_PERSIST_OUTPUT":"1"}}`)}
	got, err := sandboxManagerVariables(env, map[string]string{"P": "placeholder"})
	if err != nil || len(got) != 3 || got["P"] != "placeholder" || got["OMA_BASH_PREVIEW_BYTES"] != "8192" || got["OMA_BASH_INLINE_BYTES"] != "20480" || got["OMA_BASH_PERSIST_OUTPUT"] != "" || got["OTHER"] != "" {
		t.Fatal(got, err)
	}
}
