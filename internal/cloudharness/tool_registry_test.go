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

func TestToolRegistryOrdersToolsByConfiguredOrderThenPoolAndName(t *testing.T) {
	if err := ValidateToolOrder([]string{}); !errors.Is(err, ErrInvalidToolOrder) {
		t.Fatalf("empty non-nil order err = %v, want ErrInvalidToolOrder", err)
	}
	if err := ValidateToolOrder([]string{"Bash"}); !errors.Is(err, ErrInvalidToolOrder) {
		t.Fatalf("missing rest marker err = %v, want ErrInvalidToolOrder", err)
	}
	if err := ValidateToolOrder([]string{"Bash", "Bash", ToolOrderRest}); !errors.Is(err, ErrInvalidToolOrder) {
		t.Fatalf("duplicate order err = %v, want ErrInvalidToolOrder", err)
	}
	if err := ValidateToolOrder([]string{"", ToolOrderRest}); !errors.Is(err, ErrInvalidToolOrder) {
		t.Fatalf("empty name order err = %v, want ErrInvalidToolOrder", err)
	}
	known := map[string]struct{}{"Bash": {}, "Read": {}}
	if err := ValidateToolOrderAgainst([]string{"Bash", "Unknown", ToolOrderRest}, known); !errors.Is(err, ErrInvalidToolOrder) {
		t.Fatalf("unknown tool order err = %v, want ErrInvalidToolOrder", err)
	}

	root := NewToolRegistry()
	if err := root.Register(ToolDefinition{Name: ToolOrderRest}); !errors.Is(err, ErrInvalidToolRegistration) {
		t.Fatalf("reserved rest name err = %v, want ErrInvalidToolRegistration", err)
	}
	for _, def := range []ToolDefinition{
		{Name: "mcp__z__tool", Pool: ToolPoolMCP},
		{Name: "subagent", Pool: ToolPoolControl},
		{Name: "Glob", Pool: ToolPoolSandbox},
		{Name: "AskUserQuestion", Pool: ToolPoolBuiltin},
		{Name: "mcp__a__tool", Pool: ToolPoolMCP},
		{Name: "skill", Pool: ToolPoolControl},
		{Name: "Read", Pool: ToolPoolSandbox},
		{Name: "CustomSandbox", Pool: ToolPoolSandbox},
		{Name: "Bash", Pool: ToolPoolSandbox},
		{Name: "list_agents", Pool: ToolPoolControl},
	} {
		if err := root.Register(def); err != nil {
			t.Fatal(err)
		}
	}

	defaultOrder := schemaNames(root.Snapshot())
	wantDefault := []string{
		"Bash", "CustomSandbox", "Glob", "Read",
		"AskUserQuestion",
		"list_agents", "skill", "subagent",
		"mcp__a__tool", "mcp__z__tool",
	}
	if !slices.Equal(defaultOrder, wantDefault) {
		t.Fatalf("default order = %v, want %v", defaultOrder, wantDefault)
	}

	if err := root.SetToolOrder([]string{"Bash", "Read", "Write", "Edit", "Grep", "Glob", ToolOrderRest}); err != nil {
		t.Fatal(err)
	}
	configuredOrder := schemaNames(root.Snapshot())
	wantConfigured := []string{
		"Bash", "Read", "Glob",
		"CustomSandbox",
		"AskUserQuestion",
		"list_agents", "skill", "subagent",
		"mcp__a__tool", "mcp__z__tool",
	}
	if !slices.Equal(configuredOrder, wantConfigured) {
		t.Fatalf("configured order = %v, want %v", configuredOrder, wantConfigured)
	}

	derived := root.Derive(ToolRestriction{Deny: []string{"Read", "skill"}})
	derivedOrder := schemaNames(derived.Snapshot())
	wantDerived := []string{
		"Bash", "Glob",
		"CustomSandbox",
		"AskUserQuestion",
		"list_agents", "subagent",
		"mcp__a__tool", "mcp__z__tool",
	}
	if !slices.Equal(derivedOrder, wantDerived) {
		t.Fatalf("derived inherited order = %v, want %v", derivedOrder, wantDerived)
	}
}

func TestMergeToolDefinitionsLayersOrderingAndValidation(t *testing.T) {
	if _, err := MergeToolDefinitions([]ToolDefinition{{}}); !errors.Is(err, ErrInvalidToolRegistration) {
		t.Fatalf("empty name err = %v, want ErrInvalidToolRegistration", err)
	}
	if _, err := MergeToolDefinitions([]ToolDefinition{{Name: ToolOrderRest}}); !errors.Is(err, ErrInvalidToolRegistration) {
		t.Fatalf("reserved rest name err = %v, want ErrInvalidToolRegistration", err)
	}
	if _, err := MergeToolDefinitions([]ToolDefinition{{Name: "bad", InputSchema: json.RawMessage(`{bad`)}}); !errors.Is(err, ErrInvalidToolRegistration) {
		t.Fatalf("invalid schema err = %v, want ErrInvalidToolRegistration", err)
	}
	if _, err := MergeToolDefinitions([]ToolDefinition{{Name: "bad-pool", Pool: ToolPool("unknown")}}); !errors.Is(err, ErrInvalidToolRegistration) {
		t.Fatalf("invalid pool err = %v, want ErrInvalidToolRegistration", err)
	}
	if _, err := MergeToolDefinitions([]ToolDefinition{{Name: "Read", Pool: ToolPoolSandbox}, {Name: "Read", Pool: ToolPoolSandbox}}); !errors.Is(err, ErrInvalidToolRegistration) {
		t.Fatalf("same-layer duplicate err = %v, want ErrInvalidToolRegistration", err)
	}

	merged, err := MergeToolDefinitions(
		[]ToolDefinition{
			{Name: "Bash", Description: "base bash", Pool: ToolPoolSandbox},
			{Name: "AskUserQuestion", Description: "ask"},
		},
		[]ToolDefinition{
			{Name: "Bash", Description: "override bash", Pool: ToolPoolSandbox},
			{Name: "mcp__docs__search", Description: "search", Pool: ToolPoolMCP},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	step, err := NewToolStep(merged, []string{"Bash", ToolOrderRest})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := schemaNames(step), []string{"Bash", "AskUserQuestion", "mcp__docs__search"}; !slices.Equal(got, want) {
		t.Fatalf("merged order = %v, want %v", got, want)
	}
	bash, ok := step.Lookup("Bash")
	if !ok || bash.Description != "override bash" {
		t.Fatalf("Bash = (%+v, %t), want later layer shadow", bash, ok)
	}
	ask, ok := step.Lookup("AskUserQuestion")
	if !ok || ask.Pool != ToolPoolBuiltin {
		t.Fatalf("AskUserQuestion = (%+v, %t), want default builtin pool", ask, ok)
	}
}

func schemaNames(step *ToolStep) []string {
	schemas := step.Schemas()
	names := make([]string, 0, len(schemas))
	for _, schema := range schemas {
		names = append(names, schema.Name)
	}
	return names
}
