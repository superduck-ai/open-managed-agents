package tokenmeter

import (
	"encoding/json"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

const (
	CharsPerToken = 4
	BlockOverhead = 4
	RoleOverhead  = 4
)

type ImageOccurrence struct {
	SourceType       string
	MediaType        string
	FileID           string
	URL              string
	AttachmentSHA256 string
	SizeBytes        int64
	Width            int
	Height           int
	Offloaded        bool
}

type FileOccurrence struct {
	SourceType       string
	MediaType        string
	FileID           string
	URL              string
	AttachmentSHA256 string
	SizeBytes        int64
}

type imageReferencePayload struct {
	Type             string `json:"type"`
	SourceType       string `json:"source_type,omitempty"`
	MediaType        string `json:"media_type,omitempty"`
	FileID           string `json:"file_id,omitempty"`
	URL              string `json:"url,omitempty"`
	AttachmentSHA256 string `json:"attachment_sha256,omitempty"`
	SizeBytes        int64  `json:"size_bytes,omitempty"`
	Width            int    `json:"width,omitempty"`
	Height           int    `json:"height,omitempty"`
}

type fileReferencePayload struct {
	Type             string `json:"type"`
	SourceType       string `json:"source_type,omitempty"`
	MediaType        string `json:"media_type,omitempty"`
	FileID           string `json:"file_id,omitempty"`
	URL              string `json:"url,omitempty"`
	AttachmentSHA256 string `json:"attachment_sha256,omitempty"`
	SizeBytes        int64  `json:"size_bytes,omitempty"`
}

type analyzedNode struct {
	heuristicTokens       int64
	imageStructuralTokens int64
	fileStructuralTokens  int64
	images                []ImageOccurrence
	files                 []FileOccurrence
}

func EstimateTextTokens(text string) int64 {
	if text == "" {
		return 0
	}
	return (int64(len(text)) + CharsPerToken - 1) / CharsPerToken
}

func EstimateTextBlockTokens(text string) int64 {
	return EstimateTextTokens(text) + BlockOverhead
}

func EstimateSystemPrompt(systemPrompt, runtimeReminder string) int64 {
	var totalBytes int64
	for _, segment := range []string{systemPrompt, runtimeReminder} {
		if segment == "" {
			continue
		}
		if totalBytes > 0 {
			totalBytes += 2
		}
		totalBytes += int64(len(segment))
	}
	if totalBytes == 0 {
		return 0
	}
	return (totalBytes+CharsPerToken-1)/CharsPerToken + RoleOverhead
}

func EstimateToolsTokens(tools []harness.ToolSchema) int64 {
	if len(tools) == 0 {
		return 0
	}
	encoded, err := json.Marshal(normalizeToolSchemas(tools))
	if err != nil || len(encoded) == 0 {
		return 0
	}
	return (int64(len(encoded))+CharsPerToken-1)/CharsPerToken + BlockOverhead
}

func EstimateImageReference(img ImageOccurrence) int64 {
	return estimateJSONBlock(imageReferencePayload{
		Type:             "image",
		SourceType:       img.SourceType,
		MediaType:        img.MediaType,
		FileID:           img.FileID,
		URL:              img.URL,
		AttachmentSHA256: img.AttachmentSHA256,
		SizeBytes:        img.SizeBytes,
		Width:            img.Width,
		Height:           img.Height,
	})
}

func EstimateFileReference(file FileOccurrence) int64 {
	return estimateJSONBlock(fileReferencePayload{
		Type:             "file",
		SourceType:       file.SourceType,
		MediaType:        file.MediaType,
		FileID:           file.FileID,
		URL:              file.URL,
		AttachmentSHA256: file.AttachmentSHA256,
		SizeBytes:        file.SizeBytes,
	})
}

func EstimateMessage(msg harness.Message) int64 {
	return analyzeMessage(msg).heuristicTokens
}

func UsageTokens(usage harness.Usage) int64 {
	return usage.InputTokens + usage.CachedInputTokens + usage.CacheCreationTokens + usage.OutputTokens
}

func analyzeMessage(msg harness.Message) analyzedNode {
	switch value := msg.(type) {
	case harness.UserMessage:
		return analyzeUserMessage(value)
	case harness.AssistantMessage:
		return analyzeAssistantMessage(value)
	case harness.ToolResult:
		return analyzeToolResult(value)
	default:
		return analyzedNode{}
	}
}

func analyzeUserMessage(value harness.UserMessage) analyzedNode {
	if len(value.Blocks) == 0 {
		if value.Text == "" {
			return analyzedNode{heuristicTokens: RoleOverhead}
		}
		return analyzedNode{heuristicTokens: EstimateTextBlockTokens(value.Text) + RoleOverhead}
	}
	var node analyzedNode
	var contentTokens int64
	for _, block := range value.Blocks {
		switch block.Type {
		case "text":
			contentTokens += EstimateTextBlockTokens(block.Text)
		case "image":
			img := imageOccurrenceFromUserBlock(block)
			structural := EstimateImageReference(img)
			node.images = append(node.images, img)
			node.imageStructuralTokens += structural
			contentTokens += structural
		case "file":
			file := fileOccurrenceFromUserBlock(block)
			structural := EstimateFileReference(file)
			node.files = append(node.files, file)
			node.fileStructuralTokens += structural
			contentTokens += structural
		case "document":
			if block.MediaType == "text/plain" && block.Data != "" {
				contentTokens += EstimateTextBlockTokens(block.Data)
				if block.Title != "" {
					contentTokens += EstimateTextTokens(block.Title)
				}
				if block.Context != "" {
					contentTokens += EstimateTextTokens(block.Context)
				}
				continue
			}
			file := fileOccurrenceFromUserBlock(block)
			if file.FileID == "" {
				file.FileID = block.AttachmentFileID
			}
			structural := EstimateFileReference(file)
			node.files = append(node.files, file)
			node.fileStructuralTokens += structural
			contentTokens += structural
		default:
			contentTokens += estimateJSONBlock(block)
		}
	}
	node.heuristicTokens = contentTokens + RoleOverhead
	return node
}

func analyzeAssistantMessage(value harness.AssistantMessage) analyzedNode {
	blocks := value.ContentBlocks()
	if len(blocks) == 0 {
		return analyzedNode{}
	}
	var contentTokens int64
	for _, block := range blocks {
		switch block.Type {
		case harness.AssistantBlockTypeText:
			if block.Text != "" {
				contentTokens += EstimateTextBlockTokens(block.Text)
			}
		case harness.AssistantBlockTypeReasoning:
			if block.Reasoning == nil {
				continue
			}
			reasoning := *block.Reasoning
			if reasoning.Text != "" {
				contentTokens += EstimateTextBlockTokens(reasoning.Text)
				continue
			}
			if reasoning.Signature != "" || reasoning.RedactedData != "" || reasoning.ResponsesData != nil {
				contentTokens += estimateJSONBlock(reasoning)
			}
		case harness.AssistantBlockTypeToolCall:
			if block.Call != nil {
				contentTokens += EstimateTextTokens(block.Call.Name) + EstimateTextTokens(block.Call.Arguments) + BlockOverhead
			}
		}
	}
	return analyzedNode{heuristicTokens: contentTokens + RoleOverhead}
}

func analyzeToolResult(value harness.ToolResult) analyzedNode {
	var node analyzedNode
	var contentTokens int64
	if value.Text != "" {
		contentTokens += EstimateTextBlockTokens(value.Text)
	}
	if !value.Failed {
		for _, media := range value.Media {
			img := imageOccurrenceFromToolMedia(media)
			structural := EstimateImageReference(img)
			node.images = append(node.images, img)
			node.imageStructuralTokens += structural
			contentTokens += structural
		}
	}
	node.heuristicTokens = contentTokens + RoleOverhead
	return node
}

func imageOccurrenceFromUserBlock(block harness.UserContentBlock) ImageOccurrence {
	return ImageOccurrence{
		SourceType:       block.SourceType,
		MediaType:        block.MediaType,
		FileID:           block.FileID,
		URL:              block.URL,
		AttachmentSHA256: block.AttachmentSHA256,
		SizeBytes:        block.SizeBytes,
		Width:            block.Width,
		Height:           block.Height,
		Offloaded:        block.Offloaded,
	}
}

func fileOccurrenceFromUserBlock(block harness.UserContentBlock) FileOccurrence {
	return FileOccurrence{
		SourceType:       block.SourceType,
		MediaType:        block.MediaType,
		FileID:           block.FileID,
		URL:              block.URL,
		AttachmentSHA256: block.AttachmentSHA256,
		SizeBytes:        block.SizeBytes,
	}
}

func imageOccurrenceFromToolMedia(media harness.ToolMedia) ImageOccurrence {
	return ImageOccurrence{
		MediaType:        media.MediaType,
		AttachmentSHA256: media.AttachmentSHA256,
		SizeBytes:        media.SizeBytes,
		Width:            media.Width,
		Height:           media.Height,
		Offloaded:        media.Offloaded,
	}
}

func estimateJSONBlock(value any) int64 {
	encoded, err := json.Marshal(value)
	if err != nil {
		return BlockOverhead
	}
	return BlockOverhead + (int64(len(encoded))+CharsPerToken-1)/CharsPerToken
}
