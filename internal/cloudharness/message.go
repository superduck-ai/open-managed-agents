package cloudharness

import (
	"encoding/json"
	"slices"
	"strings"
)

type Message interface {
	conversationMessage()
}

type Input interface {
	stepInput()
}

const (
	MessageSourceSkillCatalog         = "skill-catalog"
	MessageSourceSkillInvocation      = "skill-invocation"
	MessageSourceMCPInstructions      = "mcp-instructions"
	MessageSourceCompactionCheckpoint = "compaction-checkpoint"
	MessageSourceTimeContext          = "time-context"
	MessageSourceRuntimeContext       = "runtime-context"
)

type ContextSection struct {
	Name string `json:"name"`
	Text string `json:"text"`
}

type SkillCatalogEntry struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type MCPInstructionEntry struct {
	ServerName string `json:"server_name"`
	Digest     string `json:"digest"`
}

type UserMessageSource struct {
	Kind            string                `json:"kind"`
	Name            string                `json:"name,omitempty"`
	Form            string                `json:"form,omitempty"`
	SampledAtMs     int64                 `json:"sampled_at_ms,omitempty"`
	Update          bool                  `json:"update,omitempty"`
	Incomplete      bool                  `json:"incomplete,omitempty"`
	CompactionID    string                `json:"compaction_id,omitempty"`
	SourceCommandID string                `json:"source_command_id,omitempty"`
	Entries         []SkillCatalogEntry   `json:"entries,omitempty"`
	MCPServers      []MCPInstructionEntry `json:"mcp_servers,omitempty"`
	Sections        []ContextSection      `json:"sections,omitempty"`
}

type UserContentBlock struct {
	Type             string `json:"type"`
	Text             string `json:"text,omitempty"`
	SourceType       string `json:"source_type,omitempty"`
	MediaType        string `json:"media_type,omitempty"`
	Data             string `json:"data,omitempty"`
	FileID           string `json:"file_id,omitempty"`
	URL              string `json:"url,omitempty"`
	AttachmentSHA256 string `json:"attachment_sha256,omitempty"`
	SizeBytes        int64  `json:"size_bytes,omitempty"`
	Width            int    `json:"width,omitempty"`
	Height           int    `json:"height,omitempty"`
	Offloaded        bool   `json:"offloaded,omitempty"`
}

type UserMessage struct {
	Text   string
	Blocks []UserContentBlock
	Source *UserMessageSource
}

type ChoiceResponse struct{}

type ToolResultReady struct{}

type SubagentResultReady struct{}

type ResumeThread struct{}

type ReasoningResponsesData struct {
	ItemID           string   `json:"item_id,omitempty"`
	EncryptedContent *string  `json:"encrypted_content,omitempty"`
	Summary          []string `json:"summary,omitempty"`
}

type ReasoningBlock struct {
	Text          string                  `json:"text,omitempty"`
	Signature     string                  `json:"signature,omitempty"`
	RedactedData  string                  `json:"redacted_data,omitempty"`
	ResponsesData *ReasoningResponsesData `json:"responses_data,omitempty"`
	Provider      string                  `json:"provider,omitempty"`
	Model         string                  `json:"model,omitempty"`
	PrefixDigest  string                  `json:"prefix_digest,omitempty"`
}

const (
	AssistantBlockTypeText      = "text"
	AssistantBlockTypeReasoning = "reasoning"
	AssistantBlockTypeToolCall  = "tool_call"
)

type AssistantBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	Reasoning *ReasoningBlock `json:"reasoning,omitempty"`
	Call      *ToolCall       `json:"call,omitempty"`
}

type AssistantMessage struct {
	Text        string
	Reasoning   []ReasoningBlock
	Calls       []ToolCall
	Blocks      []AssistantBlock
	Interrupted bool
}

func TextAssistantBlock(text string) AssistantBlock {
	return AssistantBlock{
		Type: AssistantBlockTypeText,
		Text: text,
	}
}

func ReasoningAssistantBlock(block ReasoningBlock) AssistantBlock {
	cloned := cloneReasoningBlock(block)
	return AssistantBlock{
		Type:      AssistantBlockTypeReasoning,
		Reasoning: &cloned,
	}
}

func ToolCallAssistantBlock(call ToolCall) AssistantBlock {
	copied := call
	return AssistantBlock{
		Type: AssistantBlockTypeToolCall,
		Call: &copied,
	}
}

func NewAssistantMessage(blocks []AssistantBlock) AssistantMessage {
	return AssistantMessage{
		Blocks: cloneAssistantBlocks(blocks),
	}
}

func NewInterruptedAssistantMessage(blocks []AssistantBlock) AssistantMessage {
	return AssistantMessage{
		Blocks:      cloneAssistantBlocks(blocks),
		Interrupted: true,
	}
}

func (m AssistantMessage) ContentBlocks() []AssistantBlock {
	if len(m.Blocks) > 0 {
		return cloneAssistantBlocks(m.Blocks)
	}
	total := len(m.Reasoning) + len(m.Calls)
	if m.Text != "" {
		total++
	}
	if total == 0 {
		return nil
	}
	blocks := make([]AssistantBlock, 0, total)
	for _, block := range m.Reasoning {
		blocks = append(blocks, ReasoningAssistantBlock(block))
	}
	if m.Text != "" {
		blocks = append(blocks, TextAssistantBlock(m.Text))
	}
	for _, call := range m.Calls {
		blocks = append(blocks, ToolCallAssistantBlock(call))
	}
	return blocks
}

func (m AssistantMessage) HasContent() bool {
	if len(m.Blocks) > 0 {
		for _, block := range m.Blocks {
			switch block.Type {
			case AssistantBlockTypeText:
				if block.Text != "" {
					return true
				}
			case AssistantBlockTypeReasoning:
				if block.Reasoning != nil {
					return true
				}
			case AssistantBlockTypeToolCall:
				if block.Call != nil {
					return true
				}
			}
		}
		return false
	}
	return m.Text != "" || len(m.Reasoning) > 0 || len(m.Calls) > 0
}

func (m AssistantMessage) TextContent(separator string) string {
	if len(m.Blocks) == 0 {
		return m.Text
	}
	var parts []string
	for _, block := range m.Blocks {
		if block.Type == AssistantBlockTypeText && block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, separator)
}

func (m AssistantMessage) ReasoningBlocks() []ReasoningBlock {
	if len(m.Blocks) == 0 {
		return cloneReasoningBlocks(m.Reasoning)
	}
	var out []ReasoningBlock
	for _, block := range m.Blocks {
		if block.Type == AssistantBlockTypeReasoning && block.Reasoning != nil {
			out = append(out, cloneReasoningBlock(*block.Reasoning))
		}
	}
	return out
}

func (m AssistantMessage) ToolCalls() []ToolCall {
	if len(m.Blocks) == 0 {
		return slices.Clone(m.Calls)
	}
	var out []ToolCall
	for _, block := range m.Blocks {
		if block.Type == AssistantBlockTypeToolCall && block.Call != nil {
			out = append(out, *block.Call)
		}
	}
	return out
}

func (m AssistantMessage) WithoutToolCalls() AssistantMessage {
	if len(m.Blocks) == 0 {
		return AssistantMessage{
			Text:        m.Text,
			Reasoning:   cloneReasoningBlocks(m.Reasoning),
			Interrupted: m.Interrupted,
		}
	}
	kept := make([]AssistantBlock, 0, len(m.Blocks))
	for _, block := range m.Blocks {
		if block.Type == AssistantBlockTypeToolCall {
			continue
		}
		kept = append(kept, cloneAssistantBlock(block))
	}
	if len(kept) == 0 {
		return AssistantMessage{}
	}
	return AssistantMessage{Blocks: kept, Interrupted: m.Interrupted}
}

func cloneAssistantBlocks(blocks []AssistantBlock) []AssistantBlock {
	if len(blocks) == 0 {
		return nil
	}
	out := make([]AssistantBlock, len(blocks))
	for i, block := range blocks {
		out[i] = cloneAssistantBlock(block)
	}
	return out
}

func cloneAssistantBlock(block AssistantBlock) AssistantBlock {
	out := AssistantBlock{
		Type: block.Type,
		Text: block.Text,
	}
	if block.Reasoning != nil {
		cloned := cloneReasoningBlock(*block.Reasoning)
		out.Reasoning = &cloned
	}
	if block.Call != nil {
		copied := *block.Call
		out.Call = &copied
	}
	return out
}

func cloneReasoningBlocks(blocks []ReasoningBlock) []ReasoningBlock {
	if len(blocks) == 0 {
		return nil
	}
	out := make([]ReasoningBlock, len(blocks))
	for i, block := range blocks {
		out[i] = cloneReasoningBlock(block)
	}
	return out
}

func cloneReasoningBlock(block ReasoningBlock) ReasoningBlock {
	out := block
	if block.ResponsesData != nil {
		data := &ReasoningResponsesData{
			ItemID:  block.ResponsesData.ItemID,
			Summary: slices.Clone(block.ResponsesData.Summary),
		}
		if block.ResponsesData.EncryptedContent != nil {
			value := *block.ResponsesData.EncryptedContent
			data.EncryptedContent = &value
		}
		out.ResponsesData = data
	}
	return out
}

type ToolCall struct {
	ID        ToolCallID `json:"id"`
	Name      string     `json:"name"`
	Arguments string     `json:"arguments"`
}

type ToolMedia struct {
	MediaType        string `json:"media_type"`
	Data             string `json:"data,omitempty"`
	AttachmentSHA256 string `json:"attachment_sha256,omitempty"`
	SizeBytes        int64  `json:"size_bytes,omitempty"`
	Width            int    `json:"width,omitempty"`
	Height           int    `json:"height,omitempty"`
	Offloaded        bool   `json:"offloaded,omitempty"`
}

type ToolResult struct {
	CallID ToolCallID  `json:"call_id"`
	Text   string      `json:"text"`
	Media  []ToolMedia `json:"media,omitempty"`
	Failed bool        `json:"failed"`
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
