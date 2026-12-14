package toolcontrol

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/subagent"
)

const (
	ExtensionName       = "tool-subagent-control"
	ToolSendMessage     = "send_message"
	ToolListAgents      = "list_agents"
	ToolInterruptAgent  = "interrupt_agent"
	IdentityContextName = "subagent:identity"
	DefaultTargetParam  = "agent"
)

type Scope struct {
	ThreadID      harness.ThreadID
	SelfName      string
	ParentName    string
	Disabled      bool
	DisableReport bool
}

type Config struct {
	Controller      subagent.Controller
	DeliveryMode    subagent.DeliveryMode
	EnableInterrupt bool
	MaxPromptBytes  int
	MaxResultBytes  int
	ContextOrder    int
	IncludeIdentity bool
	ResolveScope    func(ctx context.Context) Scope
}

type sendMessageArgs struct {
	Agent   string `json:"agent"`
	Message string `json:"message"`
}

type interruptArgs struct {
	Agent string `json:"agent"`
}

type schemaProperty struct {
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
}

type toolInputSchema struct {
	Type       string                    `json:"type"`
	Required   []string                  `json:"required,omitempty"`
	Properties map[string]schemaProperty `json:"properties"`
}

type resolvedConfig struct {
	controller      subagent.Controller
	deliveryMode    subagent.DeliveryMode
	enableInterrupt bool
	maxPromptBytes  int
	maxResultBytes  int
	contextOrder    int
	includeIdentity bool
	resolveScope    func(ctx context.Context) Scope
}

func resolveConfig(cfg Config) (resolvedConfig, error) {
	if cfg.Controller == nil {
		return resolvedConfig{}, subagent.NewError(subagent.ErrCodeNoProvider, "subagent controller is required")
	}
	deliveryMode := cfg.DeliveryMode
	if deliveryMode == "" {
		deliveryMode = subagent.DeliveryParkedToolResult
	}
	maxPrompt := cfg.MaxPromptBytes
	if maxPrompt <= 0 {
		maxPrompt = subagent.DefaultMaxPromptBytes
	}
	maxResult := cfg.MaxResultBytes
	if maxResult <= 0 {
		maxResult = subagent.DefaultMaxResultBytes
	}
	return resolvedConfig{
		controller:      cfg.Controller,
		deliveryMode:    deliveryMode,
		enableInterrupt: cfg.EnableInterrupt,
		maxPromptBytes:  maxPrompt,
		maxResultBytes:  maxResult,
		contextOrder:    cfg.ContextOrder,
		includeIdentity: cfg.IncludeIdentity,
		resolveScope:    cfg.ResolveScope,
	}, nil
}

func IsControlToolName(name string, includeInterrupt bool) bool {
	if name == ToolSendMessage || name == ToolListAgents {
		return true
	}
	return includeInterrupt && name == ToolInterruptAgent
}

func BuildToolDefinitions(cfg Config) ([]harness.ToolDefinition, error) {
	rc, err := resolveConfig(cfg)
	if err != nil {
		return nil, err
	}
	sendSchema, err := json.Marshal(toolInputSchema{
		Type:     "object",
		Required: []string{DefaultTargetParam, "message"},
		Properties: map[string]schemaProperty{
			DefaultTargetParam: {
				Type:        "string",
				Description: "The agent thread identifier returned by subagent or list_agents.",
			},
			"message": {
				Type:        "string",
				Description: "The message to deliver to the subagent.",
			},
		},
	})
	if err != nil {
		return nil, err
	}
	listSchema, err := json.Marshal(toolInputSchema{
		Type:       "object",
		Properties: map[string]schemaProperty{},
	})
	if err != nil {
		return nil, err
	}
	sendDesc := "Give an existing subagent another task in its original thread and wait for its final report, which is returned directly in the tool result."
	if rc.deliveryMode == subagent.DeliveryAsyncNotice {
		sendDesc = "Send a message to an agent. A working agent receives it at its next step; an idle agent starts a new turn with it. Returns delivery confirmation."
	}
	defs := []harness.ToolDefinition{
		{
			Name:        ToolSendMessage,
			Description: sendDesc,
			InputSchema: sendSchema,
			Pool:        harness.ToolPoolControl,
			Execute:     makeExecuteFunc(rc, ToolSendMessage),
		},
		{
			Name:        ToolListAgents,
			Description: "List subagent threads already started in this session with their agent IDs, names, status, and thread capacity. Does not list configured agent_preset definitions; check the subagent tool for available presets.",
			InputSchema: listSchema,
			Pool:        harness.ToolPoolControl,
			IsConcurrencySafe: func(string) bool {
				return true
			},
			Execute: makeExecuteFunc(rc, ToolListAgents),
		},
	}
	if rc.enableInterrupt {
		interruptSchema, err := json.Marshal(toolInputSchema{
			Type:     "object",
			Required: []string{DefaultTargetParam},
			Properties: map[string]schemaProperty{
				DefaultTargetParam: {
					Type:        "string",
					Description: "The agent thread identifier of a subagent to interrupt, as shown by list_agents.",
				},
			},
		})
		if err != nil {
			return nil, err
		}
		defs = append(defs, harness.ToolDefinition{
			Name:        ToolInterruptAgent,
			Description: "Ask a subagent to stop its current work. Interrupting an idle subagent is an accepted no-op, and you can continue it later with send_message.",
			InputSchema: interruptSchema,
			Pool:        harness.ToolPoolControl,
			Execute:     makeExecuteFunc(rc, ToolInterruptAgent),
		})
	}
	return defs, nil
}

func makeExecuteFunc(rc resolvedConfig, toolName string) harness.ToolExecuteFunc {
	return func(ctx context.Context, exec harness.ToolExecution) (harness.ToolResult, error) {
		scope := Scope{ThreadID: exec.ThreadID}
		if rc.resolveScope != nil {
			scope = rc.resolveScope(ctx)
			if scope.ThreadID == "" {
				scope.ThreadID = exec.ThreadID
			}
		}
		res, err := dispatchResolved(ctx, rc, toolName, exec.Call.ID, json.RawMessage(exec.Call.Arguments), scope)
		if err != nil {
			return harness.ToolResult{}, err
		}
		if res.Kind == subagent.DispatchParked {
			return harness.ToolResult{
				CallID: exec.Call.ID,
				Text:   fmt.Sprintf("message dispatched to agent %s", res.ChildThreadID),
			}, nil
		}
		result := res.ToolResult
		if result.CallID == "" {
			result.CallID = exec.Call.ID
		}
		return result, nil
	}
}

func Dispatch(ctx context.Context, cfg Config, toolName string, callID harness.ToolCallID, rawArgs json.RawMessage, scope Scope) (subagent.DispatchResult, error) {
	rc, err := resolveConfig(cfg)
	if err != nil {
		return subagent.DispatchResult{}, err
	}
	return dispatchResolved(ctx, rc, toolName, callID, rawArgs, scope)
}

func dispatchResolved(ctx context.Context, rc resolvedConfig, toolName string, callID harness.ToolCallID, rawArgs json.RawMessage, scope Scope) (subagent.DispatchResult, error) {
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
	switch toolName {
	case ToolListAgents:
		return dispatchListAgents(ctx, rc, callID, scope, fail)
	case ToolSendMessage:
		return dispatchSendMessage(ctx, rc, callID, rawArgs, scope, fail)
	case ToolInterruptAgent:
		if !rc.enableInterrupt {
			return fail("interrupt_agent is not enabled for this thread."), nil
		}
		return dispatchInterruptAgent(ctx, rc, callID, rawArgs, scope, fail)
	default:
		return fail("Unknown subagent control tool."), nil
	}
}

func dispatchListAgents(ctx context.Context, rc resolvedConfig, callID harness.ToolCallID, scope Scope, fail func(string) subagent.DispatchResult) (subagent.DispatchResult, error) {
	listed, err := rc.controller.ListAgents(ctx, subagent.ListRequest{CallerThreadID: scope.ThreadID})
	if err != nil {
		if _, isSubErr := subagent.ErrorCodeOf(err); isSubErr {
			return fail(err.Error()), nil
		}
		return subagent.DispatchResult{}, err
	}
	if listed.Agents == nil {
		listed.Agents = make([]subagent.AgentSummary, 0)
	}
	raw, err := json.Marshal(listed)
	if err != nil {
		return subagent.DispatchResult{}, err
	}
	if len(raw) > rc.maxResultBytes {
		return fail("The subagent list is too large to return."), nil
	}
	return subagent.ImmediateResult(harness.ToolResult{
		CallID: callID,
		Text:   string(raw),
	}), nil
}

func dispatchSendMessage(ctx context.Context, rc resolvedConfig, callID harness.ToolCallID, rawArgs json.RawMessage, scope Scope, fail func(string) subagent.DispatchResult) (subagent.DispatchResult, error) {
	var args sendMessageArgs
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return fail("Invalid subagent arguments."), nil
	}
	target := strings.TrimSpace(args.Agent)
	if target == "" || subagent.ValidatePrompt(args.Message, rc.maxPromptBytes) != nil {
		return fail(fmt.Sprintf("Provide a target agent and a nonempty message of at most %d KiB.", rc.maxPromptBytes>>10)), nil
	}
	res, err := rc.controller.SendMessage(ctx, subagent.SendRequest{
		CallerThreadID: scope.ThreadID,
		ToolCallID:     callID,
		TargetAgentID:  target,
		Message:        args.Message,
	})
	if err != nil {
		if _, isSubErr := subagent.ErrorCodeOf(err); isSubErr {
			return fail(err.Error()), nil
		}
		return subagent.DispatchResult{}, err
	}
	return res, nil
}

func dispatchInterruptAgent(ctx context.Context, rc resolvedConfig, callID harness.ToolCallID, rawArgs json.RawMessage, scope Scope, fail func(string) subagent.DispatchResult) (subagent.DispatchResult, error) {
	var args interruptArgs
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return fail("Invalid interrupt_agent arguments."), nil
	}
	target := strings.TrimSpace(args.Agent)
	if target == "" {
		return fail("Provide the target agent to interrupt."), nil
	}
	if err := rc.controller.Interrupt(ctx, subagent.InterruptRequest{
		CallerThreadID: scope.ThreadID,
		TargetAgentID:  target,
	}); err != nil {
		if _, isSubErr := subagent.ErrorCodeOf(err); isSubErr {
			return fail(err.Error()), nil
		}
		return subagent.DispatchResult{}, err
	}
	return subagent.ImmediateResult(harness.ToolResult{
		CallID: callID,
		Text:   fmt.Sprintf("interrupt requested for agent %s", target),
	}), nil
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

func (extension) Name() string {
	return ExtensionName
}

func (e extension) Register(b *harness.ExtensionBuilder) error {
	defs, err := BuildToolDefinitions(Config{
		Controller:      e.rc.controller,
		DeliveryMode:    e.rc.deliveryMode,
		EnableInterrupt: e.rc.enableInterrupt,
		MaxPromptBytes:  e.rc.maxPromptBytes,
		MaxResultBytes:  e.rc.maxResultBytes,
		ContextOrder:    e.rc.contextOrder,
		IncludeIdentity: e.rc.includeIdentity,
		ResolveScope:    e.rc.resolveScope,
	})
	if err != nil {
		return err
	}
	for _, def := range defs {
		b.Tool(def)
	}
	if e.rc.includeIdentity && e.rc.resolveScope != nil {
		resolveScope := e.rc.resolveScope
		b.PromptContext(harness.PromptContext{
			Name:     IdentityContextName,
			Order:    e.rc.contextOrder,
			Required: true,
			Render: func(ctx context.Context, _ harness.PromptAssembleInput) (string, error) {
				scope := resolveScope(ctx)
				if scope.SelfName == "" {
					return "", nil
				}
				if scope.ParentName == "" {
					return fmt.Sprintf("You are the root agent. Your name is %q.\nUse send_message to message another agent and list_agents to inspect collaborator agents.", scope.SelfName), nil
				}
				text := fmt.Sprintf("You are a subagent delegated by agent %q.\nYour name is %q.\nThe root agent of your collaboration tree is %q.", scope.ParentName, scope.SelfName, subagent.RootAgentName)
				if !scope.DisableReport {
					text += "\nWhen you finish, report your findings clearly to the agent that delegated you."
				}
				return text, nil
			},
		})
	}
	return nil
}
