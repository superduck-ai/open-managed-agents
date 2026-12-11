package tools_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/tools"
)

func TestRegistryRegistrationIncludeConflictsCyclesAndDerivation(t *testing.T) {
	base := tools.NewRegistry()
	if err := base.Register(harness.ToolDefinition{}); tools.CodeOf(err) != tools.ErrCodeInvalidComposition {
		t.Fatalf("empty name code = %q, err = %v", tools.CodeOf(err), err)
	}
	if err := base.Register(harness.ToolDefinition{Name: harness.ToolOrderRest}); tools.CodeOf(err) != tools.ErrCodeInvalidComposition {
		t.Fatalf("reserved name code = %q, err = %v", tools.CodeOf(err), err)
	}
	if err := base.Register(harness.ToolDefinition{Name: "BadJSON", InputSchema: json.RawMessage("{")}); tools.CodeOf(err) != tools.ErrCodeInvalidComposition {
		t.Fatalf("bad schema code = %q, err = %v", tools.CodeOf(err), err)
	}
	if err := base.Register(harness.ToolDefinition{Name: "BadPool", Pool: harness.ToolPool("invalid")}); tools.CodeOf(err) != tools.ErrCodeInvalidComposition {
		t.Fatalf("bad pool code = %q, err = %v", tools.CodeOf(err), err)
	}
	if err := base.Include(nil); tools.CodeOf(err) != tools.ErrCodeInvalidComposition {
		t.Fatalf("nil include code = %q, err = %v", tools.CodeOf(err), err)
	}

	if err := base.Register(harness.ToolDefinition{
		Name:        "Bash",
		InputSchema: json.RawMessage(`{"type":"object"}`),
		Pool:        harness.ToolPoolSandbox,
		Guidance:    &harness.ToolGuidance{Section: "tool:exec", Order: 200, Text: "Use bash responsibly."},
	}); err != nil {
		t.Fatal(err)
	}
	if err := base.Register(harness.ToolDefinition{Name: "Bash"}); tools.CodeOf(err) != tools.ErrCodeInvalidComposition {
		t.Fatalf("duplicate register code = %q, err = %v", tools.CodeOf(err), err)
	}

	dynamicItems := []harness.ToolDefinition{
		{
			Name:        "Read",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Pool:        harness.ToolPoolSandbox,
			Guidance:    &harness.ToolGuidance{Section: "tool:read", Order: 150, Text: "Read files before editing."},
		},
		{
			Name:        "skill",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Pool:        harness.ToolPoolControl,
			Guidance:    &harness.ToolGuidance{Section: "tool:skill", Order: 250, Text: "Load skills."},
		},
	}
	if err := base.Include(tools.FuncSource(func(context.Context) ([]harness.ToolDefinition, error) {
		return dynamicItems, nil
	})); err != nil {
		t.Fatal(err)
	}
	if err := base.SetToolOrder([]string{"Bash", "Read", harness.ToolOrderRest}); err != nil {
		t.Fatal(err)
	}

	child := base.Derive(harness.ToolRestriction{Deny: []string{"skill"}})
	if err := child.Register(harness.ToolDefinition{
		Name:        "Bash",
		Description: "Child shadowed bash",
		InputSchema: json.RawMessage(`{"type":"object"}`),
		Pool:        harness.ToolPoolSandbox,
	}); err != nil {
		t.Fatal(err)
	}
	if err := child.Include(tools.StaticSource(harness.ToolDefinition{
		Name:        "HostTool",
		InputSchema: json.RawMessage(`{"type":"object"}`),
		Pool:        harness.ToolPoolHost,
	})); err != nil {
		t.Fatal(err)
	}

	step, err := child.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range step.Schemas() {
		names = append(names, s.Name)
	}
	want := []string{"Bash", "Read", "HostTool"}
	if !slices.Equal(names, want) {
		t.Fatalf("snapshot order = %v, want %v", names, want)
	}
	bashDef, ok := step.Lookup("Bash")
	if !ok || bashDef.Description != "Child shadowed bash" {
		t.Fatalf("expected shadowed Bash definition, got (%+v, %t)", bashDef, ok)
	}
	if _, ok := step.Lookup("skill"); ok {
		t.Fatal("denied skill should not be visible in derived snapshot")
	}

	assembler := harness.NewPromptAssembler()
	assembled, err := assembler.Assemble(t.Context(), harness.PromptAssembleInput{Tools: step})
	if err != nil {
		t.Fatal(err)
	}
	if assembled.System != "Read files before editing." {
		t.Fatalf("assembled guidance = %q, want only Read guidance", assembled.System)
	}

	dynamicItems = append(dynamicItems, harness.ToolDefinition{Name: "Grep", Pool: harness.ToolPoolSandbox})
	step2, err := child.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := step2.Lookup("Grep"); !ok {
		t.Fatal("live included source changes should appear in next Snapshot")
	}

	conflictReg := tools.NewRegistry()
	_ = conflictReg.Register(harness.ToolDefinition{Name: "Dup", Pool: harness.ToolPoolBuiltin})
	_ = conflictReg.Include(tools.StaticSource(harness.ToolDefinition{Name: "Dup", Pool: harness.ToolPoolBuiltin}))
	if _, _, err := conflictReg.Resolve(t.Context(), "Dup"); tools.CodeOf(err) != tools.ErrCodeInvalidComposition {
		t.Fatalf("resolve conflict code = %q, err = %v", tools.CodeOf(err), err)
	}
	if _, err := conflictReg.ResolveAll(t.Context()); tools.CodeOf(err) != tools.ErrCodeInvalidComposition {
		t.Fatalf("resolveAll conflict code = %q, err = %v", tools.CodeOf(err), err)
	}

	cycleA := tools.NewRegistry()
	cycleB := tools.NewRegistry()
	_ = cycleA.Include(cycleB)
	_ = cycleB.Include(cycleA)
	if _, err := cycleA.ResolveAll(t.Context()); tools.CodeOf(err) != tools.ErrCodeInvalidComposition {
		t.Fatalf("cycle detection code = %q, err = %v", tools.CodeOf(err), err)
	}
}

func TestCoreRegistrySourceAndPipelineAndExtension(t *testing.T) {
	coreReg := harness.NewToolRegistry()
	_ = coreReg.Register(harness.ToolDefinition{Name: "FromCore", Pool: harness.ToolPoolBuiltin})
	reg := tools.NewRegistry()
	_ = reg.Include(tools.CoreRegistrySource(coreReg))
	step, err := reg.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := step.Lookup("FromCore"); !ok {
		t.Fatal("expected FromCore tool from CoreRegistrySource")
	}

	if err := tools.ValidateArguments(""); err != nil {
		t.Fatalf("empty args err = %v", err)
	}
	if err := tools.ValidateArguments(`{"ok":true}`); err != nil {
		t.Fatalf("valid json err = %v", err)
	}
	if err := tools.ValidateArguments(`{broken`); tools.CodeOf(err) != tools.ErrCodeInvalidArguments {
		t.Fatalf("invalid json code = %q, err = %v", tools.CodeOf(err), err)
	}

	var observed []string
	p, err := tools.NewPipeline(tools.PipelineConfig{
		ValidateJSONArgs: true,
		Pre: []harness.NamedToolPreMiddleware{{
			Name:     "allow-all",
			Priority: 10,
			Middleware: func(ctx context.Context, exec harness.ToolExecution, next harness.PreToolNext) (harness.PreToolDecision, error) {
				if exec.Call.Name == "Blocked" {
					return harness.PreToolDecision{Kind: harness.PreToolDeny, Code: "NO", Reason: "blocked"}, nil
				}
				return next(ctx, exec)
			},
		}},
		Guards: []harness.NamedToolGuard{{
			Name: "floor",
			Guard: func(_ context.Context, exec harness.ToolExecution) *harness.ToolGuardDenial {
				if exec.Call.Name == "Guarded" {
					return &harness.ToolGuardDenial{Code: "GUARD", Reason: "guard denied"}
				}
				return nil
			},
		}},
		Around: []harness.NamedToolExecuteMiddleware{{
			Name:     "wrap",
			Priority: 10,
			Middleware: func(ctx context.Context, exec harness.ToolExecution, next harness.ToolExecuteNext) (harness.ToolResult, error) {
				res, err := next(ctx, exec)
				res.Text = "around:" + res.Text
				return res, err
			},
		}},
		Post: []harness.NamedToolPostMiddleware{{
			Name:     "tag",
			Priority: 10,
			Middleware: func(ctx context.Context, exec harness.ToolExecution, res harness.ToolResult, next harness.PostToolNext) (harness.PostToolDecision, error) {
				dec, err := next(ctx, exec, res)
				dec.Result.Text += ":post"
				return dec, err
			},
		}},
		Observers: []harness.NamedToolObserver{{
			Name: "obs",
			Observer: func(_ context.Context, _ harness.ToolExecution, res harness.ToolResult) {
				observed = append(observed, res.Text)
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	guarded, err := p.BeforeDispatch(t.Context(), harness.ToolExecution{Call: harness.ToolCall{Name: "Guarded"}})
	if err != nil || guarded.Kind != harness.PreToolDeny || guarded.Code != "GUARD" {
		t.Fatalf("guard decision = (%+v, %v)", guarded, err)
	}

	raw, err := p.RunAround(t.Context(), harness.ToolExecution{Call: harness.ToolCall{ID: "c1", Name: "Ok"}}, func(_ context.Context, exec harness.ToolExecution) (harness.ToolResult, error) {
		return harness.ToolResult{CallID: exec.Call.ID, Text: "body"}, nil
	})
	if err != nil || raw.Text != "around:body" {
		t.Fatalf("around result = (%+v, %v)", raw, err)
	}
	outcome := p.AfterResult(t.Context(), harness.ToolExecution{Call: harness.ToolCall{ID: "c1", Name: "Ok"}}, raw)
	if outcome.Result.Text != "around:body:post" {
		t.Fatalf("after result = %+v", outcome)
	}
	finalized := p.FinalizeWithoutPost(t.Context(), harness.ToolExecution{Call: harness.ToolCall{ID: "c2", Name: "Cancel"}}, harness.ToolResult{Text: "cancelled", Failed: true})
	if finalized.Result.Text != "cancelled" {
		t.Fatalf("finalized result = %+v", finalized)
	}
	if !slices.Equal(observed, []string{"around:body:post", "cancelled"}) {
		t.Fatalf("observed = %v", observed)
	}

	extStep, err := harness.NewExtensionBuilder().
		Use(tools.NewExtension(tools.ExtensionConfig{
			ToolOrder:   []string{"First", harness.ToolOrderRest},
			Definitions: []harness.ToolDefinition{{Name: "Second"}, {Name: "First"}},
		})).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	var extNames []string
	for _, s := range extStep.Tools().Snapshot().Schemas() {
		extNames = append(extNames, s.Name)
	}
	if !slices.Equal(extNames, []string{"First", "Second"}) {
		t.Fatalf("extension tool order = %v", extNames)
	}
	if !strings.Contains(tools.NewError(tools.ErrCodeNoRunner, "missing").Error(), "missing") {
		t.Fatal("expected error message")
	}
}
