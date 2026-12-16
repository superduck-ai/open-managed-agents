package agentspans

import (
	"strings"
	"time"
)

type Kind string

const (
	KindTurn         Kind = "turn"
	KindModelRequest Kind = "model_request"
	KindToolUse      Kind = "tool_use"
	KindCompaction   Kind = "compaction"
)

type Status string

const (
	StatusOK    Status = "ok"
	StatusError Status = "error"
	StatusUnset Status = "unset"
)

type Scope struct {
	OrganizationUUID    string
	WorkspaceUUID       string
	WorkspaceExternalID string
	SessionID           string
	CodeSessionID       string
	PrimaryThreadID     string
	ThreadID            string
	SegmentID           string
	SubagentThreadIDs   []string
	AgentID             string
	AgentVersion        int
	IsChild             bool
	AgentName           string
	InlineAgent         bool
}

type Span struct {
	Kind                Kind
	TraceID             string
	SpanID              string
	ParentSpanID        string
	TraceState          string
	Sampled             bool
	Name                string
	Start               time.Time
	CustomerStart       time.Time
	End                 time.Time
	Status              Status
	ErrorType           string
	Turn                int
	Step                int
	Attempt             int
	TurnSegmentKind     string
	StopReason          string
	Model               string
	Provider            string
	ModelPurpose        string
	PromptCacheBucket   string
	PromptCacheHitRatio *float64
	TTFTMs              *int64
	InputTokens         int64
	OutputTokens        int64
	CacheReadTokens     int64
	CacheWriteTokens    int64
	ReasoningTokens     int64
	ToolCallID          string
	ToolName            string
	ToolRawName         string
	MCPServerName       string
	EvaluatedPermission string
	SystemInstructions  string
	InputText           string
	OutputText          string
	ReasoningText       string
	ToolArguments       string
	ToolResultText      string
	ToolCallsJSON       string
	ToolDefinitionsJSON string
	ContextMessagesJSON string
	ExportCustomer      bool
}

type Record struct {
	Scope Scope
	Span  Span
}

func NormalizeModelErrorType(code string) string {
	if code == "" {
		return ""
	}
	normalized := strings.ToUpper(code)
	switch {
	case strings.Contains(normalized, "RATE"):
		return "rate_limit_error"
	case strings.Contains(normalized, "OVERLOAD"):
		return "overloaded_error"
	case strings.Contains(normalized, "AUTH"):
		return "authentication_error"
	case strings.Contains(normalized, "PERMISSION"):
		return "permission_error"
	case strings.Contains(normalized, "TIMEOUT"):
		return "timeout_error"
	case strings.Contains(normalized, "INVALID") || strings.Contains(normalized, "CONTEXT"):
		return "invalid_request_error"
	default:
		return "api_error"
	}
}
