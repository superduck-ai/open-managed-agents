package cloudharness

import "context"

type Model interface {
	Complete(context.Context, []Message) (ModelCompleted, error)
}

type FinishReason string

const (
	FinishReasonStop      FinishReason = "stop"
	FinishReasonToolCalls FinishReason = "tool_calls"
	FinishReasonMaxTokens FinishReason = "max_tokens"
)

type ModelCompleted struct {
	Stream        []StreamRecord
	Message       AssistantMessage
	FinishReason  FinishReason
	Usage         *Usage
	ContextWindow uint
}

type Usage struct {
	InputTokens         int64
	OutputTokens        int64
	TotalTokens         int64
	CachedInputTokens   int64
	CacheCreationTokens int64
}
