package llm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

type digestToolSchema struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

type digestUserBlock struct {
	Type             string `json:"type"`
	Text             string `json:"text,omitempty"`
	SourceType       string `json:"source_type,omitempty"`
	MediaType        string `json:"media_type,omitempty"`
	DataSHA256       string `json:"data_sha256,omitempty"`
	FileID           string `json:"file_id,omitempty"`
	URL              string `json:"url,omitempty"`
	AttachmentSHA256 string `json:"attachment_sha256,omitempty"`
	SizeBytes        int64  `json:"size_bytes,omitempty"`
	Width            int    `json:"width,omitempty"`
	Height           int    `json:"height,omitempty"`
	Offloaded        bool   `json:"offloaded,omitempty"`
}

type digestToolMedia struct {
	MediaType        string `json:"media_type"`
	DataSHA256       string `json:"data_sha256,omitempty"`
	AttachmentSHA256 string `json:"attachment_sha256,omitempty"`
	SizeBytes        int64  `json:"size_bytes,omitempty"`
	Width            int    `json:"width,omitempty"`
	Height           int    `json:"height,omitempty"`
	Offloaded        bool   `json:"offloaded,omitempty"`
}

type digestAssistantBlock struct {
	Type string            `json:"type"`
	Text string            `json:"text,omitempty"`
	Call *harness.ToolCall `json:"call,omitempty"`
}

type digestMessage struct {
	Kind            string                     `json:"kind"`
	Text            string                     `json:"text,omitempty"`
	Blocks          []digestUserBlock          `json:"blocks,omitempty"`
	AssistantBlocks []digestAssistantBlock     `json:"assistant_blocks,omitempty"`
	Source          *harness.UserMessageSource `json:"source,omitempty"`
	CallID          harness.ToolCallID         `json:"call_id,omitempty"`
	Media           []digestToolMedia          `json:"media,omitempty"`
	Failed          bool                       `json:"failed,omitempty"`
}

type digestEnvelope struct {
	System string             `json:"system,omitempty"`
	Tools  []digestToolSchema `json:"tools,omitempty"`
	Prefix []digestMessage    `json:"prefix,omitempty"`
}

func ComputePrefixDigest(systemPrompt string, tools []harness.ToolSchema, prefix []harness.Message) string {
	env := digestEnvelope{
		System: systemPrompt,
		Tools:  make([]digestToolSchema, 0, len(tools)),
		Prefix: make([]digestMessage, 0, len(prefix)),
	}
	for _, tool := range tools {
		env.Tools = append(env.Tools, digestToolSchema{
			Name:        tool.Name,
			Description: tool.Description,
			InputSchema: tool.InputSchema,
		})
	}
	for _, msg := range prefix {
		switch msg.(type) {
		case harness.RequestHeader, harness.UnknownMessage:
			continue
		}
		env.Prefix = append(env.Prefix, canonicalizeDigestMessage(msg))
	}
	encoded, err := json.Marshal(env)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func canonicalizeDigestMessage(msg harness.Message) digestMessage {
	switch value := msg.(type) {
	case harness.UserMessage:
		var blocks []digestUserBlock
		if len(value.Blocks) > 0 {
			blocks = make([]digestUserBlock, 0, len(value.Blocks))
			for _, block := range value.Blocks {
				var dataHash string
				if !block.Offloaded && block.Data != "" {
					dataHash = stringSHA256(block.Data)
				}
				blocks = append(blocks, digestUserBlock{
					Type:             block.Type,
					Text:             block.Text,
					SourceType:       block.SourceType,
					MediaType:        block.MediaType,
					DataSHA256:       dataHash,
					FileID:           block.FileID,
					URL:              block.URL,
					AttachmentSHA256: block.AttachmentSHA256,
					SizeBytes:        block.SizeBytes,
					Width:            block.Width,
					Height:           block.Height,
					Offloaded:        block.Offloaded,
				})
			}
		}
		return digestMessage{
			Kind:   "user",
			Text:   value.Text,
			Blocks: blocks,
			Source: value.Source,
		}
	case harness.AssistantMessage:
		rawBlocks := value.ContentBlocks()
		var blocks []digestAssistantBlock
		if len(rawBlocks) > 0 {
			blocks = make([]digestAssistantBlock, 0, len(rawBlocks))
			for _, block := range rawBlocks {
				switch block.Type {
				case harness.AssistantBlockTypeText:
					blocks = append(blocks, digestAssistantBlock{Type: block.Type, Text: block.Text})
				case harness.AssistantBlockTypeReasoning:
					var text string
					if block.Reasoning != nil {
						text = block.Reasoning.Text
					}
					blocks = append(blocks, digestAssistantBlock{Type: block.Type, Text: text})
				case harness.AssistantBlockTypeToolCall:
					if block.Call != nil {
						copied := *block.Call
						blocks = append(blocks, digestAssistantBlock{Type: block.Type, Call: &copied})
					}
				}
			}
		}
		return digestMessage{
			Kind:            "assistant",
			AssistantBlocks: blocks,
		}
	case harness.ToolResult:
		var media []digestToolMedia
		if len(value.Media) > 0 {
			media = make([]digestToolMedia, 0, len(value.Media))
			for _, item := range value.Media {
				var dataHash string
				if !item.Offloaded && item.Data != "" {
					dataHash = stringSHA256(item.Data)
				}
				media = append(media, digestToolMedia{
					MediaType:        item.MediaType,
					DataSHA256:       dataHash,
					AttachmentSHA256: item.AttachmentSHA256,
					SizeBytes:        item.SizeBytes,
					Width:            item.Width,
					Height:           item.Height,
					Offloaded:        item.Offloaded,
				})
			}
		}
		return digestMessage{
			Kind:   "tool_result",
			CallID: value.CallID,
			Text:   value.Text,
			Media:  media,
			Failed: value.Failed,
		}
	default:
		return digestMessage{Kind: "unknown"}
	}
}

func stringSHA256(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}
