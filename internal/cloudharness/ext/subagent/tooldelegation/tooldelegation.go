package tooldelegation

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/subagent"
)

const (
	DefaultToolName = "subagent"
	GuidanceSection = "tool:subagent"
	ExtensionName   = "tool-subagent"
	DefaultMaxDepth = 1
)

type Scope struct {
	ThreadID     harness.ThreadID
	CurrentDepth int
	Disabled     bool
}

type Config struct {
	ToolName            string
	ProviderName        string
	Registry            *subagent.Registry
	Presets             subagent.PresetCatalog
	AllowInline         bool
	AllowedPresetIDs    []string
	ExposeName          bool
	IncludeInterrupt    bool
	MaxChildThreads     int
	MaxDepth            *int
	MaxPromptBytes      int
	MaxDescriptionBytes int
	GuidanceOrder       int
	DisableGuidance     bool
	ContextOrder        int
	DisableDepthContext bool
	ResolveScope        func(ctx context.Context) Scope
}

type delegationArgs struct {
	Description string `json:"description"`
	Name        string `json:"name"`
	Prompt      string `json:"prompt"`
	AgentPreset string `json:"agent_preset"`
}

type schemaProperty struct {
	Type        string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Enum        []string `json:"enum,omitempty"`
}

type toolInputSchema struct {
	Type       string                    `json:"type"`
	Required   []string                  `json:"required,omitempty"`
	Properties map[string]schemaProperty `json:"properties"`
}

type resolvedConfig struct {
	toolName            string
	provider            subagent.Provider
	selection           *subagent.PresetSelection
	exposeName          bool
	includeInterrupt    bool
	maxChildThreads     int
	maxDepth            *int
	maxPromptBytes      int
	maxDescriptionBytes int
	guidanceOrder       int
	disableGuidance     bool
	contextOrder        int
	disableDepthContext bool
	resolveScope        func(ctx context.Context) Scope
}

func resolveConfig(cfg Config) (resolvedConfig, error) {
	toolName := cfg.ToolName
	if toolName == "" {
		toolName = DefaultToolName
	}
	if cfg.Registry == nil {
		return resolvedConfig{}, subagent.NewError(subagent.ErrCodeNoProvider, "subagent registry is required")
	}
	provider, err := cfg.Registry.Require(cfg.ProviderName)
	if err != nil {
		return resolvedConfig{}, err
	}
	selection, err := subagent.NewPresetSelection(cfg.AllowInline, cfg.AllowedPresetIDs, cfg.Presets)
	if err != nil {
		return resolvedConfig{}, err
	}
	requiredCaps := subagent.Capabilities{
		AgentPreset: len(selection.Choices()) > 0,
		DepthLimit:  cfg.MaxDepth != nil,
	}
	if err := subagent.AssertCapabilities(provider, requiredCaps); err != nil {
		return resolvedConfig{}, err
	}
	if cfg.MaxDepth != nil && *cfg.MaxDepth < 0 {
		return resolvedConfig{}, subagent.NewError(subagent.ErrCodeInvalidDepth, "maximum delegation depth must be non-negative")
	}
	maxPrompt := cfg.MaxPromptBytes
	if maxPrompt <= 0 {
		maxPrompt = subagent.DefaultMaxPromptBytes
	}
	maxDesc := cfg.MaxDescriptionBytes
	if maxDesc <= 0 {
		maxDesc = subagent.DefaultMaxDescBytes
	}
	return resolvedConfig{
		toolName:            toolName,
		provider:            provider,
		selection:           selection,
		exposeName:          cfg.ExposeName,
		includeInterrupt:    cfg.IncludeInterrupt,
		maxChildThreads:     cfg.MaxChildThreads,
		maxDepth:            cfg.MaxDepth,
		maxPromptBytes:      maxPrompt,
		maxDescriptionBytes: maxDesc,
		guidanceOrder:       cfg.GuidanceOrder,
		disableGuidance:     cfg.DisableGuidance,
		contextOrder:        cfg.ContextOrder,
		disableDepthContext: cfg.DisableDepthContext,
		resolveScope:        cfg.ResolveScope,
	}, nil
}

func buildDescription(rc resolvedConfig) string {
	var b strings.Builder
	switch rc.provider.DeliveryMode() {
	case subagent.DeliveryAsyncNotice:
		if rc.provider.InheritsParentContext() {
			b.WriteString("Delegate a task to a subagent that inherits completed parent turns. Starts an independently managed subagent and returns its identifier immediately; its completion notice arrives asynchronously.")
		} else {
			b.WriteString("Delegate a self-contained task to a subagent in its own isolated context. Starts an independently managed subagent and returns its identifier immediately; its completion notice arrives asynchronously.")
		}
	default:
		if rc.provider.InheritsParentContext() {
			b.WriteString("Delegate a task to a subagent that inherits completed parent turns and receive its report.")
		} else {
			b.WriteString("Delegate a task and receive the subagent's report. Include the task, relevant context, and all applicable limits in prompt.")
		}
	}
	if !rc.selection.AllowInline() {
		b.WriteString(" Select a configured agent_preset.")
	}
	choices := rc.selection.Choices()
	if len(choices) > 0 {
		b.WriteString("\nAvailable presets:")
		for _, item := range choices {
			b.WriteString("\n- ")
			b.WriteString(item.Name)
			if item.Description != "" {
				b.WriteString(": ")
				b.WriteString(item.Description)
			}
		}
	}
	return b.String()
}

func buildInputSchema(rc resolvedConfig) (json.RawMessage, error) {
	promptDesc := "The complete, self-contained task for the subagent. Include all relevant context and limits."
	if rc.provider.InheritsParentContext() {
		promptDesc = "The task for the subagent. It already sees completed parent turns; state what is new."
	}
	props := map[string]schemaProperty{
		"description": {
			Type:        "string",
			Description: "A short (3-5 word) description of the delegated task, for display.",
		},
		"prompt": {
			Type:        "string",
			Description: promptDesc,
		},
	}
	required := []string{"prompt"}
	if rc.exposeName {
		props["name"] = schemaProperty{
			Type:        "string",
			Description: "Optional short name for the subagent: lowercase letters, digits, or hyphens starting with a letter (max 32 chars, not lead).",
		}
	}
	choiceIDs := rc.selection.ChoiceIDs()
	if len(choiceIDs) > 0 || !rc.selection.AllowInline() {
		presetDesc := "Configured agent preset to run for this subagent."
		if rc.selection.AllowInline() {
			presetDesc += " Omit to run an inline subagent."
		}
		props["agent_preset"] = schemaProperty{
			Type:        "string",
			Description: presetDesc,
			Enum:        choiceIDs,
		}
		if !rc.selection.AllowInline() && len(choiceIDs) > 0 {
			required = append(required, "agent_preset")
		}
	}
	raw, err := json.Marshal(toolInputSchema{
		Type:       "object",
		Required:   required,
		Properties: props,
	})
	if err != nil {
		return nil, err
	}
	return raw, nil
}

func buildGuidanceText(rc resolvedConfig, available []string) string {
	toolNames := strings.Join(available, " or ")
	if toolNames == "" {
		toolNames = rc.toolName
	}
	var b strings.Builder
	b.WriteString("## Delegating to subagents\n\n")
	if rc.includeInterrupt {
		fmt.Fprintf(&b, "Subagents share your sandbox and run in their own threads. Use %s to start a task, send_message with agent to continue an existing thread, list_agents to inspect subagent threads already started in this session, and interrupt_agent to stop a running subagent thread.\n", toolNames)
	} else {
		fmt.Fprintf(&b, "Subagents share your sandbox and run in their own threads. Use %s to start a task, send_message with agent to continue an existing thread, and list_agents to inspect subagent threads already started in this session.\n", toolNames)
	}
	b.WriteString("- list_agents returns only subagent threads already created in this session (empty before the first delegation) and does not list configured presets. Check the subagent tool description for available agent_preset names.\n")
	b.WriteString("- Describe the task and pass on every applicable limit, including authorised scope, prohibited actions and data-handling restrictions. Delegation never widens what you are allowed to do.\n")
	if rc.provider.InheritsParentContext() {
		b.WriteString("- New threads inherit completed parent turns.\n")
	} else {
		b.WriteString("- New threads start with an isolated context containing only the task you send.\n")
	}
	if rc.maxChildThreads > 0 {
		fmt.Fprintf(&b, "- A session can have at most %d non-archived child threads at a time (including idle threads). Archiving is managed through the session API.\n", rc.maxChildThreads)
	}
	if rc.provider.DeliveryMode() == subagent.DeliveryAsyncNotice {
		b.WriteString("- Delegations return immediately and completion notices arrive asynchronously; collect required results before answering the user.")
	} else {
		b.WriteString("- Delegations and send_message wait for the subagent to finish and return its final report directly in the tool result; once the tool result arrives, use it directly to answer the user rather than sending a placeholder waiting reply.")
	}
	if rc.maxDepth != nil && *rc.maxDepth <= 1 {
		b.WriteString(" Subagents cannot delegate further.")
	}
	if !rc.selection.AllowInline() {
		b.WriteString("\n- Only configured predefined agents may be used. Select an allowed agent_preset. You cannot define inline agents.")
	}
	return b.String()
}

func BuildToolDefinition(cfg Config) (harness.ToolDefinition, error) {
	rc, err := resolveConfig(cfg)
	if err != nil {
		return harness.ToolDefinition{}, err
	}
	schema, err := buildInputSchema(rc)
	if err != nil {
		return harness.ToolDefinition{}, err
	}
	var guidance *harness.ToolGuidance
	if !rc.disableGuidance {
		guidance = &harness.ToolGuidance{
			Section: GuidanceSection,
			Order:   rc.guidanceOrder,
			Render: func(available []string) string {
				return buildGuidanceText(rc, available)
			},
		}
	}
	return harness.ToolDefinition{
		Name:        rc.toolName,
		Description: buildDescription(rc),
		InputSchema: schema,
		Pool:        harness.ToolPoolControl,
		Guidance:    guidance,
		IsConcurrencySafe: func(string) bool {
			return true
		},
		Execute: func(ctx context.Context, exec harness.ToolExecution) (harness.ToolResult, error) {
			scope := Scope{ThreadID: exec.ThreadID}
			if rc.resolveScope != nil {
				scope = rc.resolveScope(ctx)
				if scope.ThreadID == "" {
					scope.ThreadID = exec.ThreadID
				}
			}
			res, err := dispatchResolved(ctx, rc, exec.Call.ID, json.RawMessage(exec.Call.Arguments), scope)
			if err != nil {
				return harness.ToolResult{}, err
			}
			if res.Kind == subagent.DispatchParked {
				return harness.ToolResult{
					CallID: exec.Call.ID,
					Text:   fmt.Sprintf("delegated to subagent %s", res.ChildThreadID),
				}, nil
			}
			result := res.ToolResult
			if result.CallID == "" {
				result.CallID = exec.Call.ID
			}
			return result, nil
		},
	}, nil
}

func Dispatch(ctx context.Context, cfg Config, callID harness.ToolCallID, rawArgs json.RawMessage, scope Scope) (subagent.DispatchResult, error) {
	rc, err := resolveConfig(cfg)
	if err != nil {
		return subagent.DispatchResult{}, err
	}
	return dispatchResolved(ctx, rc, callID, rawArgs, scope)
}

func dispatchResolved(ctx context.Context, rc resolvedConfig, callID harness.ToolCallID, rawArgs json.RawMessage, scope Scope) (subagent.DispatchResult, error) {
	fail := func(msg string) subagent.DispatchResult {
		return subagent.ImmediateResult(harness.ToolResult{
			CallID: callID,
			Text:   msg,
			Failed: true,
		})
	}
	if scope.Disabled {
		return fail("Subagent delegation is disabled for this thread."), nil
	}
	if err := subagent.CheckDepth(scope.CurrentDepth, rc.maxDepth); err != nil {
		return fail("Subagent delegation is disabled for this thread."), nil
	}
	var args delegationArgs
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return fail("Invalid subagent arguments."), nil
	}
	if err := subagent.ValidatePrompt(args.Prompt, rc.maxPromptBytes); err != nil {
		return fail(fmt.Sprintf("Provide a nonempty task of at most %d KiB.", rc.maxPromptBytes>>10)), nil
	}
	description := strings.TrimSpace(args.Description)
	if err := subagent.ValidateDescription(description, rc.maxDescriptionBytes); err != nil {
		return fail(fmt.Sprintf("Provide a short description of at most %d bytes.", rc.maxDescriptionBytes)), nil
	}
	name := strings.TrimSpace(args.Name)
	if name != "" {
		if !rc.exposeName {
			return fail("Explicit subagent name is not enabled for this tool."), nil
		}
		if err := subagent.ValidateAgentName(name); err != nil {
			return fail(err.Error()), nil
		}
	}
	presetID := strings.TrimSpace(args.AgentPreset)
	summary, opaque, inline, err := rc.selection.Resolve(presetID)
	if err != nil {
		return fail(err.Error()), nil
	}
	res, err := rc.provider.Start(ctx, subagent.StartRequest{
		ParentThreadID: scope.ThreadID,
		ToolCallID:     callID,
		Description:    description,
		Name:           name,
		Prompt:         args.Prompt,
		PresetID:       summary.ID,
		PresetOpaque:   opaque,
		Inline:         inline,
		CurrentDepth:   scope.CurrentDepth,
		MaxDepth:       rc.maxDepth,
	})
	if err != nil {
		if _, isSubErr := subagent.ErrorCodeOf(err); isSubErr {
			return fail(err.Error()), nil
		}
		return subagent.DispatchResult{}, err
	}
	return res, nil
}

type extension struct {
	rc resolvedConfig
}

func New(cfg Config) (harness.Extension, error) {
	rc, err := resolveConfig(cfg)
	if err != nil {
		return nil, err
	}
	return extension{rc: rc}, nil
}

func (e extension) Name() string {
	if e.rc.toolName == DefaultToolName {
		return ExtensionName
	}
	return ExtensionName + ":" + e.rc.toolName
}

func (e extension) Register(b *harness.ExtensionBuilder) error {
	def, err := BuildToolDefinition(Config{
		ToolName:            e.rc.toolName,
		ProviderName:        e.rc.provider.Name(),
		Registry:            registryWithSingle(e.rc.provider),
		Presets:             selectionCatalogAdapter{selection: e.rc.selection},
		AllowInline:         e.rc.selection.AllowInline(),
		AllowedPresetIDs:    e.rc.selection.ChoiceIDs(),
		ExposeName:          e.rc.exposeName,
		IncludeInterrupt:    e.rc.includeInterrupt,
		MaxChildThreads:     e.rc.maxChildThreads,
		MaxDepth:            e.rc.maxDepth,
		MaxPromptBytes:      e.rc.maxPromptBytes,
		MaxDescriptionBytes: e.rc.maxDescriptionBytes,
		GuidanceOrder:       e.rc.guidanceOrder,
		DisableGuidance:     e.rc.disableGuidance,
		ContextOrder:        e.rc.contextOrder,
		DisableDepthContext: e.rc.disableDepthContext,
		ResolveScope:        e.rc.resolveScope,
	})
	if err != nil {
		return err
	}
	b.Tool(def)
	if !e.rc.disableDepthContext && e.rc.maxDepth != nil && e.rc.resolveScope != nil {
		maxDepth := *e.rc.maxDepth
		toolName := e.rc.toolName
		resolveScope := e.rc.resolveScope
		b.PromptContext(harness.PromptContext{
			Name:  "tool:" + toolName + ":depth",
			Order: e.rc.contextOrder,
			Render: func(ctx context.Context, _ harness.PromptAssembleInput) (string, error) {
				scope := resolveScope(ctx)
				if scope.Disabled || scope.CurrentDepth < maxDepth {
					return "", nil
				}
				return fmt.Sprintf("Delegation depth for `%s`: current %d, maximum %d, remaining levels 0. Do not call `%s` at this depth; carry out the work directly.", toolName, scope.CurrentDepth, maxDepth, toolName), nil
			},
		})
	}
	return nil
}

func registryWithSingle(provider subagent.Provider) *subagent.Registry {
	reg, _ := subagent.NewRegistry(provider)
	return reg
}

type selectionCatalogAdapter struct {
	selection *subagent.PresetSelection
}

func (a selectionCatalogAdapter) ResolvePreset(id string) (subagent.PresetSummary, json.RawMessage, bool) {
	summary, opaque, inline, err := a.selection.Resolve(id)
	if err != nil || inline {
		return subagent.PresetSummary{}, nil, false
	}
	return summary, opaque, true
}

func (a selectionCatalogAdapter) ListPresets() []subagent.PresetSummary {
	return a.selection.Choices()
}
