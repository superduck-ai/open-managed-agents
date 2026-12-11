package cloudharness

import (
	"context"
	"encoding/json"
)

type ThreadID string
type ToolCallID string
type ChoiceID string

type MessageWithID struct {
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

type ConversationStore interface {
	EnsureRootThread(ctx context.Context, threadID ThreadID) error
	ThreadExists(ctx context.Context, threadID ThreadID) (bool, error)
	LoadHistoryUpTo(ctx context.Context, threadID ThreadID, startFrom, upTo *int64) ([]Message, error)
	LoadHistory(ctx context.Context, threadID ThreadID) (history []Message, compactedUpTo *int64, err error)
	AppendMessages(ctx context.Context, threadID ThreadID, messages []MessageWithID) error
	SpawnThread(ctx context.Context, parentThreadID ThreadID, spawnToolCallID ToolCallID) (ThreadID, error)
	IsThreadClosed(ctx context.Context, threadID ThreadID) (bool, error)
	CloseThread(ctx context.Context, threadID ThreadID) error
	GetThreadParentInfo(ctx context.Context, threadID ThreadID) (*ThreadParentInfo, error)
	GetAncestorChain(ctx context.Context, threadID ThreadID) ([]Ancestor, error)
	MarkThreadAsCompaction(ctx context.Context, threadID ThreadID) error
	IsCompactionThread(ctx context.Context, threadID ThreadID) (bool, error)
	SaveCompactionSummary(ctx context.Context, threadID ThreadID, summary string, upToOrder int64) error
	LoadLatestCompactionSummaryUpTo(ctx context.Context, threadID ThreadID, upToOrder *int64) (*CompactionSummary, error)
}

type StateStore interface {
	GetMetadata(ctx context.Context, rootThreadID ThreadID) (json.RawMessage, error)
	SetMetadata(ctx context.Context, rootThreadID ThreadID, metadata json.RawMessage) error
	AddPendingUserChoice(ctx context.Context, threadID ThreadID, choice UserChoice) error
	RemovePendingUserChoice(ctx context.Context, threadID ThreadID, choiceID ChoiceID) error
	GetPendingUserChoices(ctx context.Context, threadID ThreadID) ([]UserChoice, error)
	IsThreadStopped(ctx context.Context, threadID ThreadID) (bool, error)
}
