package cloudharness

import (
	"context"
	"errors"
)

var (
	ErrInvalidHistoryOrder = errors.New("history bounds must be nonnegative")
	ErrHistoryPruned       = errors.New("requested history range has been pruned")
)

type ThreadID string
type ToolCallID string
type ChoiceID string

type MessageWithID struct {
	Facts   EventFacts
	Message Message
	ID      string
}

type ThreadParentInfo struct {
	ThreadID   ThreadID   `json:"thread_id"`
	ToolCallID ToolCallID `json:"tool_call_id"`
}

type Ancestor struct {
	ThreadID ThreadID
}

type CompactionSummary struct {
	Summary   string `json:"summary"`
	UpToOrder int64  `json:"up_to_order"`
}

type UserChoiceQuestion struct {
	ID          string   `json:"id"`
	Header      string   `json:"header,omitempty"`
	Question    string   `json:"question"`
	Options     []string `json:"options,omitempty"`
	MultiSelect bool     `json:"multi_select,omitempty"`
}

type UserChoice struct {
	ID          ChoiceID             `json:"id"`
	Prompt      string               `json:"prompt"`
	Choices     []string             `json:"choices,omitempty"`
	Default     uint                 `json:"default"`
	ResponseURL string               `json:"response_url"`
	Questions   []UserChoiceQuestion `json:"questions,omitempty"`
}

type InputSender interface {
	SendToInputQueue(ctx context.Context, message InputMessage, dedupID string) error
}
