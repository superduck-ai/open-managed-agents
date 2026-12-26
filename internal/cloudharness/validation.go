package cloudharness

import (
	"errors"
	"fmt"
)

var (
	ErrInvalidMessage              = errors.New("invalid harness message")
	ErrInvalidToolCallRelationship = errors.New("invalid tool call relationship")
)

func ValidateMessage(msg Message) error {
	switch value := msg.(type) {
	case nil:
		return fmt.Errorf("%w: nil message", ErrInvalidMessage)
	case UserMessage:
		return validateUserMessage(value)
	case AssistantMessage:
		return validateAssistantMessage(value)
	case ToolResult:
		return validateToolResult(value)
	case PromptChange:
		return value.validate()
	case RequestHeader:
		return validateRequestHeader(value)
	case UnknownMessage:
		return validateUnknownMessage(value)
	default:
		return fmt.Errorf("%w: unsupported message type %T", ErrInvalidMessage, msg)
	}
}

func validateUserMessage(msg UserMessage) error {
	if msg.Source == nil || msg.Source.Kind == "" || msg.Source.Kind == "plugin" || msg.Source.Kind == "compaction-checkpoint" {
		return fmt.Errorf("%w: user message requires a producer-owned source kind", ErrInvalidMessage)
	}
	if msg.Source.Kind == MessageSourceAgentMessage && (msg.Source.Form != ContextFormRelay || msg.Source.SenderSessionID == "") {
		return fmt.Errorf("%w: agent-message requires relay form and sender session", ErrInvalidMessage)
	}
	if msg.Source.Form != "" {
		switch msg.Source.Form {
		case ContextFormInstructions, ContextFormCatalog, ContextFormSnapshot, ContextFormNotice, ContextFormRelay, ContextFormRecall:
		default:
			return fmt.Errorf("%w: unsupported user message source form %q", ErrInvalidMessage, msg.Source.Form)
		}
	}
	for i, block := range msg.Blocks {
		if err := validateUserContentBlock(block); err != nil {
			return fmt.Errorf("%w: user block[%d]: %v", ErrInvalidMessage, i, err)
		}
	}
	return nil
}

func validateUserContentBlock(block UserContentBlock) error {
	switch block.Type {
	case "text":
		if hasUserBlockMediaFields(block) || hasUserBlockAttachmentFields(block) {
			return errors.New("text block must not carry media or document fields")
		}
		return nil
	case "image":
		if block.Text != "" || block.Title != "" || block.Context != "" {
			return errors.New("image block must not carry text, title, or context")
		}
		if block.SizeBytes < 0 || block.Width < 0 || block.Height < 0 {
			return errors.New("image block dimensions and size must be non-negative")
		}
		return nil
	case "document":
		if block.Text != "" || block.Width != 0 || block.Height != 0 || block.Offloaded {
			return errors.New("document block must not carry text, image dimensions, or offloaded")
		}
		if block.SizeBytes < 0 {
			return errors.New("document block size must be non-negative")
		}
		return nil
	default:
		return fmt.Errorf("unsupported user content block type %q", block.Type)
	}
}

func hasUserBlockMediaFields(block UserContentBlock) bool {
	return block.SourceType != "" || block.MediaType != "" || block.Data != "" ||
		block.FileID != "" || block.URL != "" || block.Title != "" || block.Context != ""
}

func hasUserBlockAttachmentFields(block UserContentBlock) bool {
	return block.AttachmentFileID != "" || block.SandboxPath != "" ||
		block.UnavailableReason != "" || block.AttachmentSHA256 != "" ||
		block.SizeBytes != 0 || block.Width != 0 || block.Height != 0 || block.Offloaded
}

func validateAssistantMessage(msg AssistantMessage) error {
	if s := msg.Source; s != nil && (s.Kind != MessageSourceModel || s.Provider == "" || s.Model == "") {
		return fmt.Errorf("%w: assistant requires a model source with provider and model", ErrInvalidMessage)
	}
	for i, block := range msg.Blocks {
		if err := validateAssistantBlock(block); err != nil {
			return fmt.Errorf("%w: assistant block[%d]: %v", ErrInvalidMessage, i, err)
		}
	}
	return nil
}

func validateAssistantBlock(block AssistantBlock) error {
	switch block.Type {
	case AssistantBlockTypeText:
		if block.Reasoning != nil || block.Call != nil {
			return errors.New("text block must not carry reasoning or call")
		}
		return nil
	case AssistantBlockTypeReasoning:
		if block.Reasoning == nil {
			return errors.New("reasoning block missing reasoning payload")
		}
		if block.Text != "" || block.Call != nil {
			return errors.New("reasoning block must not carry text or call")
		}
		return nil
	case AssistantBlockTypeToolCall:
		if block.Call == nil {
			return errors.New("tool_call block missing call payload")
		}
		if block.Text != "" || block.Reasoning != nil {
			return errors.New("tool_call block must not carry text or reasoning")
		}
		if block.Call.ID == "" {
			return errors.New("tool_call missing id")
		}
		if block.Call.Name == "" {
			return errors.New("tool_call missing name")
		}
		return nil
	default:
		return fmt.Errorf("unsupported assistant block type %q", block.Type)
	}
}

func validateToolResult(msg ToolResult) error {
	if msg.CallID == "" {
		return fmt.Errorf("%w: tool_result missing call_id", ErrInvalidMessage)
	}
	for i, media := range msg.Media {
		if media.SizeBytes < 0 || media.Width < 0 || media.Height < 0 {
			return fmt.Errorf("%w: tool_result media[%d] has negative size or dimensions", ErrInvalidMessage, i)
		}
	}
	return nil
}

func validateRequestHeader(header RequestHeader) error {
	switch header.Reason {
	case RequestHeaderReasonInitial, RequestHeaderReasonChange, RequestHeaderReasonCompaction:
		return nil
	default:
		return fmt.Errorf("%w: invalid request_header reason %q", ErrInvalidMessage, header.Reason)
	}
}

func validateUnknownMessage(msg UnknownMessage) error {
	if msg.Kind == "" && len(msg.Raw) == 0 {
		return fmt.Errorf("%w: unknown message missing kind and raw payload", ErrInvalidMessage)
	}
	return nil
}

func ValidateEntryPayload(entry SequencedEntry) error {
	switch entry.Kind {
	case EntryKindMessage:
		return ValidateMessage(entry.Message)
	case EntryKindTurnDiscarded:
		if entry.TurnDiscarded == nil || entry.TurnDiscarded.TurnUUID == "" {
			return fmt.Errorf("%w: missing turn_discarded payload", ErrInvalidEntryPayload)
		}
		return nil
	case EntryKindCompactionCheckpoint:
		if entry.Checkpoint == nil || entry.Checkpoint.CompactionID == "" || entry.Checkpoint.Summary == "" || entry.Checkpoint.CompactedThroughSeq <= 0 || entry.Checkpoint.SurfaceOp.Op != "replace" || entry.Checkpoint.SurfaceOp.Start <= 0 || entry.Checkpoint.SurfaceOp.End <= 0 || len(entry.Checkpoint.SourceEventSeqs) < 3 {
			return fmt.Errorf("%w: missing or invalid compaction_checkpoint payload", ErrInvalidEntryPayload)
		}
		return nil
	case EntryKindImageOffload:
		return validateImageOffloadEntry(entry.ImageOffload)
	case EntryKindToolCall:
		return validateToolCallEntry(entry.ToolCall)
	case EntryKindToolPrune, EntryKindToolReplacement, EntryKindCompactionStart, EntryKindCompactionEnd, EntryKindCompactionSummary:
		return validateCompactionEvent(entry)
	default:
		return fmt.Errorf("%w: unsupported entry kind %q", ErrInvalidEntryPayload, entry.Kind)
	}
}

func validateImageOffloadEntry(payload *ImageOffloadPayload) error {
	if payload == nil || len(payload.Targets) == 0 {
		return fmt.Errorf("%w: missing image_offload payload", ErrInvalidEntryPayload)
	}
	for _, target := range payload.Targets {
		if target.EntrySeq <= 0 || target.MessageID == "" || len(target.ImageIndexes) == 0 {
			return fmt.Errorf("%w: image_offload requires message_id, positive entry_seq and indexes", ErrInvalidEntryPayload)
		}
		for _, idx := range target.ImageIndexes {
			if idx < 0 {
				return fmt.Errorf("%w: image_offload target has negative index", ErrInvalidEntryPayload)
			}
		}
	}
	return nil
}

func validateToolCallEntry(payload *ToolCallEvent) error {
	if payload == nil || payload.Turn < 0 || payload.Step < 0 || payload.CallID == "" || payload.Name == "" {
		return fmt.Errorf("%w: invalid tool/call payload", ErrInvalidEntryPayload)
	}
	return nil
}

func ValidateToolCallRelationships(messages []Message) error {
	openCalls := make(map[ToolCallID]struct{})
	for i, msg := range messages {
		switch value := msg.(type) {
		case AssistantMessage:
			for _, block := range value.Blocks {
				if block.Type != AssistantBlockTypeToolCall || block.Call == nil {
					continue
				}
				if block.Call.ID == "" {
					return fmt.Errorf("%w: message[%d] tool_call missing id", ErrInvalidToolCallRelationship, i)
				}
				if _, exists := openCalls[block.Call.ID]; exists {
					return fmt.Errorf("%w: duplicate open tool_call %q at message[%d]", ErrInvalidToolCallRelationship, block.Call.ID, i)
				}
				openCalls[block.Call.ID] = struct{}{}
			}
		case ToolResult:
			if value.CallID == "" {
				return fmt.Errorf("%w: message[%d] tool_result missing call_id", ErrInvalidToolCallRelationship, i)
			}
			if _, exists := openCalls[value.CallID]; !exists {
				return fmt.Errorf("%w: unmatched tool_result %q at message[%d]", ErrInvalidToolCallRelationship, value.CallID, i)
			}
			delete(openCalls, value.CallID)
		}
	}
	return nil
}

func ValidateSequencedEntryRelationships(entries []SequencedEntry) error {
	surface, err := FoldSurface(entries)
	if err != nil {
		return err
	}
	return ValidateToolCallRelationships(surface.Messages)
}
