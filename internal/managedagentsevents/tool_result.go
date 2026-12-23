package managedagentsevents

import (
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/messagemedia"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

type ToolResultBlock struct {
	Type   string               `json:"type"`
	Text   *string              `json:"text,omitempty"`
	Source *messagemedia.Source `json:"source,omitempty"`
}

type ToolResultEvent struct {
	ID            string            `json:"id"`
	Type          string            `json:"type"`
	ToolUseID     string            `json:"tool_use_id,omitempty"`
	MCPToolUseID  string            `json:"mcp_tool_use_id,omitempty"`
	Content       []ToolResultBlock `json:"content"`
	IsError       bool              `json:"is_error"`
	ProcessedAt   time.Time         `json:"processed_at,omitzero"`
	OwnerThreadID string            `json:"_owner_session_thread_id,omitempty"`
}

func NewToolResultEvent(id, useID, name string, result sessioncontract.HarnessToolResult) ToolResultEvent {
	event := ToolResultEvent{ID: id, Content: toolResultContent(result), IsError: result.Failed}
	if sessioncontract.IsMCPToolName(name) {
		event.Type, event.MCPToolUseID = "agent.mcp_tool_result", useID
	} else {
		event.Type, event.ToolUseID = "agent.tool_result", useID
	}
	return event
}

func toolResultContent(result sessioncontract.HarnessToolResult) []ToolResultBlock {
	content := make([]ToolResultBlock, 0, len(result.Media)+1)
	if result.Text != "" || len(result.Media) == 0 {
		text := result.Text
		content = append(content, ToolResultBlock{Type: "text", Text: &text})
	}
	for _, media := range result.Media {
		if media.Data == "" || media.MediaType == "" {
			continue
		}
		content = append(content, ToolResultBlock{
			Type: messagemedia.BlockImage,
			Source: &messagemedia.Source{
				Type:      messagemedia.SourceBase64,
				MediaType: media.MediaType,
				Data:      media.Data,
			},
		})
	}
	return content
}
