package cloudharness

import "encoding/json"

type Message interface {
	conversationMessage()
}

type Input interface {
	stepInput()
}

const (
	MessageSourceSkillCatalog    = "skill-catalog"
	MessageSourceSkillInvocation = "skill-invocation"
)

type SkillCatalogEntry struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type UserMessageSource struct {
	Kind       string              `json:"kind"`
	Name       string              `json:"name,omitempty"`
	Update     bool                `json:"update,omitempty"`
	Incomplete bool                `json:"incomplete,omitempty"`
	Entries    []SkillCatalogEntry `json:"entries,omitempty"`
}

type UserMessage struct {
	Text   string
	Source *UserMessageSource
}

type ChoiceResponse struct{}

type ToolResultReady struct{}

type SubagentResultReady struct{}

type ResumeThread struct{}

type AssistantMessage struct {
	Text  string
	Calls []ToolCall
}

type ToolCall struct {
	ID        ToolCallID `json:"id"`
	Name      string     `json:"name"`
	Arguments string     `json:"arguments"`
}

type ToolResult struct {
	CallID ToolCallID `json:"call_id"`
	Text   string     `json:"text"`
	Failed bool       `json:"failed"`
}

type Approval struct {
	CallID  ToolCallID
	Granted bool
}

func (UserMessage) conversationMessage()      {}
func (AssistantMessage) conversationMessage() {}
func (ToolResult) conversationMessage()       {}

func (ChoiceResponse) stepInput()      {}
func (ToolResultReady) stepInput()     {}
func (SubagentResultReady) stepInput() {}

func (UserMessage) stepInput()  {}
func (ResumeThread) stepInput() {}
func (Approval) stepInput()     {}
func (ToolResult) stepInput()   {}

type InputMessage struct {
	GroupID   ThreadID
	Content   Input
	Metadata  json.RawMessage
	Synthetic bool
}
