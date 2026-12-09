package cloudharness

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestToolRegistryRejectsInvalidRegistrations(t *testing.T) {
	registry := NewToolRegistry()
	if err := registry.Register(ToolDefinition{}); !errors.Is(err, ErrInvalidToolRegistration) {
		t.Fatalf("empty name err = %v, want ErrInvalidToolRegistration", err)
	}
	if err := registry.Register(ToolDefinition{Name: "bad", InputSchema: json.RawMessage(`{bad`)}); !errors.Is(err, ErrInvalidToolRegistration) {
		t.Fatalf("invalid schema err = %v, want ErrInvalidToolRegistration", err)
	}
	if err := registry.Register(ToolDefinition{Name: "bad-pool", Pool: ToolPool("unknown")}); !errors.Is(err, ErrInvalidToolRegistration) {
		t.Fatalf("invalid pool err = %v, want ErrInvalidToolRegistration", err)
	}
}

func TestToolRegistryScopingRestrictionsAndGuidanceVisibility(t *testing.T) {
	root := NewToolRegistry()
	for _, def := range []ToolDefinition{
		{
			Name:        "Bash",
			Description: "Run bash",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Pool:        ToolPoolSandbox,
			Guidance:    &ToolGuidance{Section: "tool:exec", Order: 200, Render: func(avail []string) string { return "Exec tools: " + strings.Join(avail, ",") }},
		},
		{
			Name:        "Read",
			Description: "Read file",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Pool:        ToolPoolSandbox,
			Guidance:    &ToolGuidance{Section: "tool:fs", Order: 150, Text: "Read before edit."},
			IsConcurrencySafe: func(string) bool {
				return true
			},
		},
		{
			Name:        "subagent",
			Description: "Delegate",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Pool:        ToolPoolControl,
			Guidance:    &ToolGuidance{Order: 300, Text: "Use subagent carefully."},
		},
	} {
		if err := root.Register(def); err != nil {
			t.Fatal(err)
		}
	}

	subagentScope := root.Derive(ToolRestriction{Deny: []string{"subagent"}})
	if err := subagentScope.Register(ToolDefinition{
		Name:        "mcp__docs__search",
		Description: "Search docs",
		InputSchema: json.RawMessage(`{"type":"object"}`),
		Pool:        ToolPoolMCP,
	}); err != nil {
		t.Fatal(err)
	}

	step := subagentScope.Snapshot()
	names := make([]string, 0, len(step.Schemas()))
	for _, schema := range step.Schemas() {
		names = append(names, schema.Name)
	}
	if !slices.Equal(names, []string{"Bash", "Read", "mcp__docs__search"}) {
		t.Fatalf("scoped schemas = %v", names)
	}
	readDef, ok := step.Lookup("Read")
	if !ok || !readDef.ConcurrencySafe(`{"path":"/a"}`) {
		t.Fatalf("Read definition = (%+v, %t), want concurrency-safe", readDef, ok)
	}
	bashDef, ok := step.Lookup("Bash")
	if !ok || bashDef.ConcurrencySafe(`{"command":"ls"}`) {
		t.Fatalf("Bash should default to exclusive")
	}
	if _, ok := step.Lookup("subagent"); ok {
		t.Fatal("denied tool subagent remained visible")
	}

	assembler := NewPromptAssembler()
	if err := assembler.RegisterSection(PromptSection{Name: "system:base", Order: 100, Render: staticPrompt("Base.")}); err != nil {
		t.Fatal(err)
	}
	assembled, err := assembler.Assemble(t.Context(), PromptAssembleInput{Tools: step})
	if err != nil {
		t.Fatal(err)
	}
	if assembled.System != "Base.\n\nRead before edit.\n\nExec tools: Bash" {
		t.Fatalf("assembled system with guidance = %q", assembled.System)
	}
	if strings.Contains(assembled.System, "Use subagent carefully.") {
		t.Fatal("guidance for denied tool leaked into prompt")
	}

	rootStep := root.Snapshot()
	if _, ok := rootStep.Lookup("mcp__docs__search"); ok {
		t.Fatal("child registration leaked into parent registry")
	}
}
