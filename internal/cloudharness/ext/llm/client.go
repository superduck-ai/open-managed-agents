package llm

import (
	"context"
	"net/http"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

const (
	APIBackendMessages        = "messages"
	APIBackendChatCompletions = "chat_completions"
	APIBackendResponses       = "responses"
	DefaultStreamIdleTimeout  = 5 * time.Minute
)

type StreamCallbacks struct {
	OnTextDelta      func(id, delta string) error
	OnReasoningStart func(id, text string) error
	OnReasoningDelta func(id, delta string) error
	OnReasoningEnd   func(id, text string) error
}

type CallRequest struct {
	BaseURL           string
	APIKey            string
	APIBackend        string
	Provider          string
	ModelID           string
	ThreadID          string
	Effort            string
	Purpose           string
	Prompt            harness.AssembledPrompt
	History           []harness.Message
	Tools             []harness.ToolSchema
	MaxOutputTokens   *int64
	Temperature       *float64
	TopP              *float64
	TopK              *int64
	PresencePenalty   *float64
	FrequencyPenalty  *float64
	Headers           map[string]string
	UserAgent         string
	HTTPClient        *http.Client
	Callbacks         StreamCallbacks
	AllowMaxTokens    bool
	DisableToolCalls  bool
	DisableReasoning  bool
	PrefixBinding     *bool
	FirstTokenTimeout time.Duration
	RequestTimeout    time.Duration
	StreamIdleTimeout time.Duration
}

type Caller interface {
	Complete(ctx context.Context, req CallRequest) (harness.ModelCompleted, error)
}

type CallerFunc func(ctx context.Context, req CallRequest) (harness.ModelCompleted, error)

func (fn CallerFunc) Complete(ctx context.Context, req CallRequest) (harness.ModelCompleted, error) {
	return fn(ctx, req)
}
