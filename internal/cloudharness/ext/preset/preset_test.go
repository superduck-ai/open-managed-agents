package preset_test

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/preset"
)

func TestRegistryLifecycleAndOrdering(t *testing.T) {
	reg, err := preset.NewRegistry(
		preset.Definition{
			ID:          "writer",
			Description: "Write docs",
			Order:       20,
			Opaque:      json.RawMessage(`{"name":"writer"}`),
			ToolRestriction: &harness.ToolRestriction{
				Allow: []string{"Read", "Write"},
			},
		},
		preset.Definition{
			ID:          "alpha",
			Name:        "Alpha Reviewer",
			Description: "Inspect code",
			Order:       10,
		},
		preset.Definition{
			ID:    "beta",
			Order: 10,
		},
	)
	if err != nil {
		t.Fatalf("NewRegistry() error = %v", err)
	}
	if reg.Len() != 3 {
		t.Fatalf("Len() = %d, want 3", reg.Len())
	}

	listed := reg.List()
	ids := make([]string, 0, len(listed))
	for _, item := range listed {
		ids = append(ids, item.ID)
	}
	if !slices.Equal(ids, []string{"alpha", "beta", "writer"}) {
		t.Fatalf("List() order = %v, want [alpha beta writer]", ids)
	}

	got, err := reg.Resolve("writer")
	if err != nil {
		t.Fatalf("Resolve(writer) error = %v", err)
	}
	if got.Name != "writer" {
		t.Fatalf("defaulted Name = %q, want writer", got.Name)
	}
	got.Opaque[0] = 'X'
	got.ToolRestriction.Allow[0] = "Bash"

	again, ok := reg.Get("writer")
	if !ok || string(again.Opaque) != `{"name":"writer"}` || again.ToolRestriction.Allow[0] != "Read" {
		t.Fatalf("registry state was mutated through returned copy: %+v", again)
	}

	if err := reg.ValidateAllowlist([]string{"alpha", "writer"}); err != nil {
		t.Fatalf("ValidateAllowlist() error = %v", err)
	}
	if err := reg.ValidateAllowlist([]string{"alpha", "alpha"}); !errors.Is(err, preset.ErrDuplicatePreset) {
		t.Fatalf("duplicate allowlist error = %v, want ErrDuplicatePreset", err)
	}
	if err := reg.ValidateAllowlist([]string{"missing"}); !errors.Is(err, preset.ErrPresetNotFound) {
		t.Fatalf("missing allowlist error = %v, want ErrPresetNotFound", err)
	}
}

func TestRegistryValidationErrors(t *testing.T) {
	if _, err := preset.NewRegistry(preset.Definition{}); !errors.Is(err, preset.ErrInvalidPreset) {
		t.Fatalf("empty ID error = %v, want ErrInvalidPreset", err)
	}
	if _, err := preset.NewRegistry(preset.Definition{ID: "bad", Opaque: json.RawMessage(`{`)}); !errors.Is(err, preset.ErrInvalidPreset) {
		t.Fatalf("invalid opaque JSON error = %v, want ErrInvalidPreset", err)
	}
	if _, err := preset.NewRegistry(preset.Definition{ID: "dup"}, preset.Definition{ID: "dup"}); !errors.Is(err, preset.ErrDuplicatePreset) {
		t.Fatalf("duplicate ID error = %v, want ErrDuplicatePreset", err)
	}
}
