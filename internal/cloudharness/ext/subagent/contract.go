package subagent

import (
	"context"
	"encoding/json"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

type DeliveryMode string

const (
	DeliveryParkedToolResult DeliveryMode = "parked_tool_result"
	DeliverySyncResult       DeliveryMode = "sync_result"
	DeliveryAsyncNotice      DeliveryMode = "async_notice"
)

type Capabilities struct {
	AgentOptions bool
	AgentPreset  bool
	OutputSchema bool
	DepthLimit   bool
	Steering     bool
	Interrupt    bool
}

type PresetSummary struct {
	ID          string
	Name        string
	Description string
}

type PresetCatalog interface {
	ResolvePreset(id string) (PresetSummary, json.RawMessage, bool)
	ListPresets() []PresetSummary
}

type DispatchKind string

const (
	DispatchImmediate DispatchKind = "immediate"
	DispatchParked    DispatchKind = "parked"
)

type DispatchResult struct {
	Kind          DispatchKind
	ChildThreadID harness.ThreadID
	ToolResult    harness.ToolResult
}

func ImmediateResult(result harness.ToolResult) DispatchResult {
	return DispatchResult{
		Kind:       DispatchImmediate,
		ToolResult: result,
	}
}

func ParkedResult(childThreadID harness.ThreadID) DispatchResult {
	return DispatchResult{
		Kind:          DispatchParked,
		ChildThreadID: childThreadID,
	}
}

type StartRequest struct {
	ParentThreadID harness.ThreadID
	ToolCallID     harness.ToolCallID
	Description    string
	Name           string
	Prompt         string
	PresetID       string
	PresetOpaque   json.RawMessage
	Inline         bool
	CurrentDepth   int
	MaxDepth       *int
}

type Provider interface {
	Name() string
	Capabilities() Capabilities
	InheritsParentContext() bool
	DeliveryMode() DeliveryMode
	Start(ctx context.Context, req StartRequest) (DispatchResult, error)
}

type SendRequest struct {
	CallerThreadID harness.ThreadID
	ToolCallID     harness.ToolCallID
	TargetAgentID  string
	Message        string
}

type ListRequest struct {
	CallerThreadID harness.ThreadID
}

type AgentSummary struct {
	Agent  string `json:"agent"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

type ListResult struct {
	Active int            `json:"active"`
	Limit  int            `json:"limit,omitempty"`
	Agents []AgentSummary `json:"agents"`
}

type InterruptRequest struct {
	CallerThreadID harness.ThreadID
	TargetAgentID  string
}

type Controller interface {
	SendMessage(ctx context.Context, req SendRequest) (DispatchResult, error)
	ListAgents(ctx context.Context, req ListRequest) (ListResult, error)
	Interrupt(ctx context.Context, req InterruptRequest) error
}
