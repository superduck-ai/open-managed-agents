package db

import (
	"encoding/json"
	"fmt"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

type harnessMessageData struct {
	Kind            string                     `json:"kind"`
	Text            string                     `json:"text,omitempty"`
	Blocks          []harness.UserContentBlock `json:"blocks,omitempty"`
	AssistantBlocks []harness.AssistantBlock   `json:"assistant_blocks,omitempty"`
	Reasoning       []harness.ReasoningBlock   `json:"reasoning,omitempty"`
	Interrupted     bool                       `json:"interrupted,omitempty"`
	Source          *harness.UserMessageSource `json:"source,omitempty"`
	Call            harness.ToolCall           `json:"call,omitzero"`
	Calls           []harness.ToolCall         `json:"calls,omitempty"`
	CallID          harness.ToolCallID         `json:"call_id,omitempty"`
	Media           []harness.ToolMedia        `json:"media,omitempty"`
	Failed          bool                       `json:"failed,omitempty"`
}

func encodeHarnessToolMedia(media []sessioncontract.HarnessToolMedia) (*string, error) {
	if len(media) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(media)
	if err != nil {
		return nil, err
	}
	encoded := string(raw)
	return &encoded, nil
}

func decodeHarnessToolMedia(raw *string) []sessioncontract.HarnessToolMedia {
	if raw == nil || *raw == "" {
		return nil
	}
	var media []sessioncontract.HarnessToolMedia
	if json.Unmarshal([]byte(*raw), &media) != nil || len(media) == 0 {
		return nil
	}
	return media
}

func EncodeHarnessConversationMessage(message harness.Message) (string, error) {
	return encodeHarnessMessage(message)
}

func DecodeHarnessConversationMessage(raw string) (harness.Message, error) {
	return decodeHarnessMessageBytes([]byte(raw))
}

func DecodeHarnessConversationMessageBytes(raw []byte) (harness.Message, error) {
	return decodeHarnessMessageBytes(raw)
}

func encodeHarnessMessage(message harness.Message) (string, error) {
	var data harnessMessageData
	switch value := message.(type) {
	case harness.UserMessage:
		data = harnessMessageData{Kind: "user", Text: value.Text, Blocks: value.Blocks, Source: value.Source}
	case harness.AssistantMessage:
		if len(value.Blocks) > 0 {
			data = harnessMessageData{Kind: "assistant", AssistantBlocks: value.Blocks, Interrupted: value.Interrupted}
		} else {
			data = harnessMessageData{Kind: "assistant", Text: value.Text, Reasoning: value.Reasoning, Calls: value.Calls, Interrupted: value.Interrupted}
		}
	case harness.ToolResult:
		data = harnessMessageData{Kind: "tool_result", CallID: value.CallID, Text: value.Text, Media: value.Media, Failed: value.Failed}
	default:
		return "", fmt.Errorf("unsupported harness conversation message %T", message)
	}
	raw, err := json.Marshal(data)
	return string(raw), err
}

func decodeHarnessMessage(raw string) (harness.Message, error) {
	return decodeHarnessMessageBytes([]byte(raw))
}

func decodeHarnessMessageBytes(raw []byte) (harness.Message, error) {
	var data harnessMessageData
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, err
	}
	switch data.Kind {
	case "user":
		return harness.UserMessage{Text: data.Text, Blocks: data.Blocks, Source: data.Source}, nil
	case "assistant":
		if len(data.AssistantBlocks) > 0 {
			msg := harness.NewAssistantMessage(data.AssistantBlocks)
			msg.Interrupted = data.Interrupted
			return msg, nil
		}
		calls := data.Calls
		if len(calls) == 0 && data.Call != (harness.ToolCall{}) {
			calls = []harness.ToolCall{data.Call}
		}
		return harness.AssistantMessage{Text: data.Text, Reasoning: data.Reasoning, Calls: calls, Interrupted: data.Interrupted}, nil
	case "tool_result":
		return harness.ToolResult{CallID: data.CallID, Text: data.Text, Media: data.Media, Failed: data.Failed}, nil
	default:
		return nil, fmt.Errorf("unsupported stored harness message kind %q", data.Kind)
	}
}
