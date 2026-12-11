package tooldelegation_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/preset"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/subagent"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/subagent/tooldelegation"
)

type fakeProvider struct {
	name     string
	caps     subagent.Capabilities
	inherits bool
	mode     subagent.DeliveryMode
	lastReq  subagent.StartRequest
	result   subagent.DispatchResult
	err      error
}

func (p *fakeProvider) Name() string                        { return p.name }
func (p *fakeProvider) Capabilities() subagent.Capabilities { return p.caps }
func (p *fakeProvider) InheritsParentContext() bool         { return p.inherits }
func (p *fakeProvider) DeliveryMode() subagent.DeliveryMode { return p.mode }
func (p *fakeProvider) Start(_ context.Context, req subagent.StartRequest) (subagent.DispatchResult, error) {
	p.lastReq = req
	if p.err != nil {
		return subagent.DispatchResult{}, p.err
	}
	return p.result, nil
}

type presetCatalogAdapter struct {
	reg *preset.Registry
}

func (a presetCatalogAdapter) ResolvePreset(id string) (subagent.PresetSummary, json.RawMessage, bool) {
	def, ok := a.reg.Get(id)
	if !ok {
		return subagent.PresetSummary{}, nil, false
	}
	return subagent.PresetSummary{ID: def.ID, Name: def.Name, Description: def.Description}, def.Opaque, true
}

func (a presetCatalogAdapter) ListPresets() []subagent.PresetSummary {
	defs := a.reg.List()
	out := make([]subagent.PresetSummary, 0, len(defs))
	for _, def := range defs {
		out = append(out, subagent.PresetSummary{ID: def.ID, Name: def.Name, Description: def.Description})
	}
	return out
}

func TestToolDelegationSchemaGuidanceAndDispatch(t *testing.T) {
	provider := &fakeProvider{
		name:   "distributed-spawn",
		caps:   subagent.Capabilities{AgentPreset: true, DepthLimit: true, Interrupt: true},
		mode:   subagent.DeliveryParkedToolResult,
		result: subagent.ParkedResult("sthr_child_1"),
	}
	reg, err := subagent.NewRegistry(provider)
	if err != nil {
		t.Fatal(err)
	}
	presets, err := preset.NewRegistry(
		preset.Definition{ID: "researcher", Name: "researcher", Description: "Inspect repository", Opaque: json.RawMessage(`{"name":"researcher"}`)},
	)
	if err != nil {
		t.Fatal(err)
	}
	maxDepth := 1
	cfg := tooldelegation.Config{
		ProviderName:     "distributed-spawn",
		Registry:         reg,
		Presets:          presetCatalogAdapter{reg: presets},
		AllowInline:      false,
		IncludeInterrupt: true,
		MaxChildThreads:  25,
		MaxDepth:         &maxDepth,
		GuidanceOrder:    3000,
		ContextOrder:     120,
		ResolveScope: func(context.Context) tooldelegation.Scope {
			return tooldelegation.Scope{ThreadID: "root", CurrentDepth: 1}
		},
	}

	ext, err := tooldelegation.New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	pipeline, err := harness.NewExtensionBuilder().Use(ext).Build()
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	step := pipeline.Tools().Snapshot()
	def, ok := step.Lookup("subagent")
	if !ok {
		t.Fatal("subagent tool not registered")
	}
	if !strings.Contains(def.Description, "Available presets:\n- researcher: Inspect repository") {
		t.Fatalf("unexpected description: %q", def.Description)
	}
	var schema struct {
		Required   []string `json:"required"`
		Properties map[string]struct {
			Enum []string `json:"enum"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(def.InputSchema, &schema); err != nil {
		t.Fatalf("invalid input schema: %v", err)
	}
	if len(schema.Properties["agent_preset"].Enum) != 1 || schema.Properties["agent_preset"].Enum[0] != "researcher" {
		t.Fatalf("agent_preset enum = %v, want [researcher]", schema.Properties["agent_preset"].Enum)
	}

	assembled, err := pipeline.AssemblePrompt(t.Context(), harness.PromptAssembleInput{
		ThreadID: "root",
		Tools:    step,
	})
	if err != nil {
		t.Fatalf("AssemblePrompt() error = %v", err)
	}
	if !strings.Contains(assembled.System, "## Delegating to subagents") ||
		!strings.Contains(assembled.System, "interrupt_agent") ||
		!strings.Contains(assembled.System, "25 non-archived child threads") ||
		!strings.Contains(assembled.System, "You cannot define inline agents.") {
		t.Fatalf("unexpected assembled guidance:\n%s", assembled.System)
	}
	if !strings.Contains(assembled.RuntimeReminder, "remaining levels 0") {
		t.Fatalf("expected depth reminder, got %q", assembled.RuntimeReminder)
	}

	res, err := tooldelegation.Dispatch(t.Context(), cfg, "call_1", json.RawMessage(`{"prompt":"  Keep whitespace\n","agent_preset":"researcher"}`), tooldelegation.Scope{ThreadID: "root"})
	if err != nil {
		t.Fatalf("Dispatch() error = %v", err)
	}
	if res.Kind != subagent.DispatchParked || res.ChildThreadID != "sthr_child_1" {
		t.Fatalf("Dispatch() = %+v, want parked sthr_child_1", res)
	}
	if provider.lastReq.Prompt != "  Keep whitespace\n" || provider.lastReq.PresetID != "researcher" || string(provider.lastReq.PresetOpaque) != `{"name":"researcher"}` {
		t.Fatalf("provider received unexpected request: %+v", provider.lastReq)
	}

	rejected, err := tooldelegation.Dispatch(t.Context(), cfg, "call_2", json.RawMessage(`{"prompt":"No preset"}`), tooldelegation.Scope{ThreadID: "root"})
	if err != nil || rejected.Kind != subagent.DispatchImmediate || !rejected.ToolResult.Failed {
		t.Fatalf("inline call should fail immediately: %+v, %v", rejected, err)
	}

	depthRejected, err := tooldelegation.Dispatch(t.Context(), cfg, "call_3", json.RawMessage(`{"prompt":"Nested","agent_preset":"researcher"}`), tooldelegation.Scope{ThreadID: "child", CurrentDepth: 1})
	if err != nil || depthRejected.Kind != subagent.DispatchImmediate || !depthRejected.ToolResult.Failed {
		t.Fatalf("nested delegation should fail immediately: %+v, %v", depthRejected, err)
	}
}
