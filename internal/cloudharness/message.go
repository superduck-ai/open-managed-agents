package cloudharness

import "encoding/json"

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

type AssistantMessage struct {
	Text      string
	Reasoning []ReasoningBlock
	Calls     []ToolCall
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
