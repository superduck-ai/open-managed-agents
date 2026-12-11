package subagent_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/subagent"
)

type stubProvider struct {
	name     string
	caps     subagent.Capabilities
	inherits bool
	mode     subagent.DeliveryMode
}

func (p stubProvider) Name() string                        { return p.name }
func (p stubProvider) Capabilities() subagent.Capabilities { return p.caps }
func (p stubProvider) InheritsParentContext() bool         { return p.inherits }
func (p stubProvider) DeliveryMode() subagent.DeliveryMode { return p.mode }
func (p stubProvider) Start(context.Context, subagent.StartRequest) (subagent.DispatchResult, error) {
	return subagent.ParkedResult("child-1"), nil
}

type mapCatalog map[string]struct {
	summary subagent.PresetSummary
	opaque  json.RawMessage
}

func (c mapCatalog) ResolvePreset(id string) (subagent.PresetSummary, json.RawMessage, bool) {
	entry, ok := c[id]
	return entry.summary, entry.opaque, ok
}

func (c mapCatalog) ListPresets() []subagent.PresetSummary {
	out := make([]subagent.PresetSummary, 0, len(c))
	for _, entry := range c {
		out = append(out, entry.summary)
	}
	return out
}

func TestRegistryAndCapabilities(t *testing.T) {
	spawn := stubProvider{
		name: "spawn",
		caps: subagent.Capabilities{AgentPreset: true, DepthLimit: true, Interrupt: true},
		mode: subagent.DeliveryParkedToolResult,
	}
	fork := stubProvider{
		name:     "fork",
		caps:     subagent.Capabilities{AgentPreset: true, DepthLimit: true},
		inherits: true,
		mode:     subagent.DeliveryParkedToolResult,
	}
	reg, err := subagent.NewRegistry(spawn, fork)
	if err != nil {
		t.Fatalf("NewRegistry() error = %v", err)
	}
	if err := reg.Register(spawn); err == nil {
		t.Fatal("duplicate registration succeeded")
	} else if code, ok := subagent.ErrorCodeOf(err); !ok || code != subagent.ErrCodeDuplicateProvider {
		t.Fatalf("duplicate code = (%q, %v), want DUPLICATE_PROVIDER", code, ok)
	}
	if _, err := reg.Require("missing"); err == nil {
		t.Fatal("Require(missing) succeeded")
	} else if code, ok := subagent.ErrorCodeOf(err); !ok || code != subagent.ErrCodeNoProvider {
		t.Fatalf("missing code = (%q, %v), want NO_PROVIDER", code, ok)
	}
	if err := subagent.AssertCapabilities(spawn, subagent.Capabilities{AgentPreset: true, DepthLimit: true}); err != nil {
		t.Fatalf("AssertCapabilities(spawn) error = %v", err)
	}
	if err := subagent.AssertCapabilities(fork, subagent.Capabilities{AgentPreset: true}); err == nil {
		t.Fatal("fork provider should reject independent preset selection")
	}
}

func TestDepthAndInputValidation(t *testing.T) {
	maxOne := 1
	if err := subagent.CheckDepth(0, &maxOne); err != nil {
		t.Fatalf("CheckDepth(0, 1) error = %v", err)
	}
	if err := subagent.CheckDepth(1, &maxOne); err == nil {
		t.Fatal("CheckDepth(1, 1) should fail")
	} else if code, _ := subagent.ErrorCodeOf(err); code != subagent.ErrCodeDepthExceeded {
		t.Fatalf("code = %q, want DEPTH_EXCEEDED", code)
	}
	if err := subagent.ValidatePrompt("  hello\n", 1024); err != nil {
		t.Fatalf("ValidatePrompt valid error = %v", err)
	}
	if err := subagent.ValidatePrompt("   \n\t ", 1024); err == nil {
		t.Fatal("whitespace-only prompt accepted")
	}
	if err := subagent.ValidatePrompt("a\x00b", 1024); err == nil {
		t.Fatal("NUL prompt accepted")
	}
	if err := subagent.ValidateDescription(strings.Repeat("a", 257), 256); err == nil {
		t.Fatal("oversized description accepted")
	}
	for _, valid := range []string{"a", "researcher", "agent-1", "a1-b2"} {
		if err := subagent.ValidateAgentName(valid); err != nil {
			t.Fatalf("ValidateAgentName(%q) error = %v", valid, err)
		}
	}
	for _, invalid := range []string{"", "lead", "1abc", "Upper", "a_b", strings.Repeat("a", 33)} {
		if err := subagent.ValidateAgentName(invalid); err == nil {
			t.Fatalf("ValidateAgentName(%q) accepted invalid name", invalid)
		}
	}
}

func TestPresetSelection(t *testing.T) {
	catalog := mapCatalog{
		"research": {
			summary: subagent.PresetSummary{ID: "research", Name: "research", Description: "Inspect files"},
			opaque:  json.RawMessage(`{"name":"research"}`),
		},
	}
	sel, err := subagent.NewPresetSelection(false, []string{"research"}, catalog)
	if err != nil {
		t.Fatalf("NewPresetSelection() error = %v", err)
	}
	if _, _, _, err := sel.Resolve(""); err == nil {
		t.Fatal("empty preset accepted when inline disabled")
	} else if code, _ := subagent.ErrorCodeOf(err); code != subagent.ErrCodeInlineDisabled {
		t.Fatalf("code = %q, want INLINE_DISABLED", code)
	}
	summary, opaque, inline, err := sel.Resolve("research")
	if err != nil || inline || summary.ID != "research" || string(opaque) != `{"name":"research"}` {
		t.Fatalf("Resolve(research) = (%+v, %q, %v, %v)", summary, string(opaque), inline, err)
	}
	if _, _, _, err := sel.Resolve("other"); err == nil {
		t.Fatal("unknown preset accepted")
	}
	wrapped := subagent.WrapError(subagent.ErrCodeUnknownAgent, "missing", errors.New("not found"))
	if !strings.Contains(wrapped.Error(), "missing") || wrapped.Unwrap() == nil {
		t.Fatalf("WrapError mismatch: %v", wrapped)
	}
}
