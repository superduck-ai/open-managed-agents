package tiered

import harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"

const (
	userContentBlockOverhead  int64 = 240
	userMessageSourceOverhead int64 = 176
	reasoningBlockOverhead    int64 = 112
	toolCallOverhead          int64 = 48
	assistantBlockOverhead    int64 = 48
	toolMediaOverhead         int64 = 80
	requestHeaderOverhead     int64 = 160
	toolSchemaOverhead        int64 = 64
	unknownMessageOverhead    int64 = 48
)

func estimateSequencedEntryBytes(entry harness.SequencedEntry) int64 {
	switch entry.Kind {
	case harness.EntryKindMessage, "":
		size := estimateMessageBytes(entry.Message) + int64(len(entry.Facts.Meta))
		for _, r := range entry.Facts.Stream {
			size += int64(144 + len(r.DT)*8 + len(r.Name) + len(r.ID))
			for _, v := range r.Texts {
				size += int64(16 + len(v))
			}
			for _, v := range r.Args {
				size += int64(16 + len(v))
			}
		}
		return size
	case harness.EntryKindCompactionCheckpoint:
		if entry.Checkpoint != nil {
			return int64(len(entry.Checkpoint.Summary)+len(entry.Checkpoint.CompactionID)+len(entry.Checkpoint.SourceEventSeqs)*8) + 64
		}
	case harness.EntryKindTurnDiscarded:
		if entry.TurnDiscarded != nil {
			return int64(len(entry.TurnDiscarded.TurnUUID)) + 32
		}
	case harness.EntryKindImageOffload:
		if entry.ImageOffload != nil {
			return int64(len(entry.ImageOffload.Targets)) * 48
		}
	case harness.EntryKindToolReplacement:
		if entry.ToolReplacement != nil {
			return estimateMessageBytes(entry.ToolReplacement.Result) + 96
		}
	case harness.EntryKindCompactionSummary:
		if e := entry.SummaryEvent; e != nil && len(e.Summary) > 0 {
			total := int64(len(e.Summary[0].Text)+len(e.Seqs)*8) + 160
			for _, block := range e.RawOutput {
				total += int64(len(block.Text) + len(block.Type) + 32)
			}
			return total
		}
	case harness.EntryKindToolPrune:
		if entry.ToolPrune != nil {
			return int64(len(entry.ToolPrune.Seqs)) * 64
		}
	}
	return 0
}

func estimateMessageBytes(msg harness.Message) int64 {
	switch value := msg.(type) {
	case harness.PromptChange:
		size := int64(96)
		for _, b := range value.Content {
			size += int64(48 + len(b.ToolName))
			if b.Text != nil {
				size += int64(len(*b.Text))
			}
		}
		return size
	case harness.UserMessage:
		return estimateUserMessageBytes(value)
	case harness.AssistantMessage:
		return estimateAssistantMessageBytes(value)
	case harness.ToolResult:
		return estimateToolResultBytes(value)
	case harness.RequestHeader:
		return estimateRequestHeaderBytes(value)
	case harness.UnknownMessage:
		return int64(len(value.Kind)+len(value.Raw)) + unknownMessageOverhead
	default:
		return 0
	}
}

func estimateUserMessageBytes(msg harness.UserMessage) int64 {
	total := int64(len(msg.Text))
	for _, block := range msg.Blocks {
		total += userContentBlockOverhead +
			int64(len(block.Type)+len(block.Text)+len(block.SourceType)+len(block.MediaType)+
				len(block.Data)+len(block.FileID)+len(block.URL)+len(block.Title)+len(block.Context)+
				len(block.AttachmentFileID)+len(block.SandboxPath)+len(block.UnavailableReason)+len(block.AttachmentSHA256))
	}
	if msg.Source != nil {
		total += estimateUserMessageSourceBytes(msg.Source)
	}
	return total
}

func estimateUserMessageSourceBytes(src *harness.UserMessageSource) int64 {
	total := userMessageSourceOverhead +
		int64(len(src.SenderSessionID)+len(src.Kind)+len(src.Name)+len(src.Form)+len(src.CompactionID)+len(src.SourceCommandID))
	for _, entry := range src.Entries {
		total += 32 + int64(len(entry.Name)+len(entry.Description))
	}
	for _, server := range src.MCPServers {
		total += 32 + int64(len(server.ServerName)+len(server.Digest))
	}
	for _, section := range src.Sections {
		total += 32 + int64(len(section.Name)+len(section.Text))
	}
	return total
}

func estimateAssistantMessageBytes(msg harness.AssistantMessage) int64 {
	var total int64
	if s := msg.Source; s != nil {
		total += 48 + int64(len(s.Kind)+len(s.Model)+len(s.Provider))
	}
	for _, block := range msg.Blocks {
		total += assistantBlockOverhead + int64(len(block.Type)+len(block.Text))
		if block.Reasoning != nil {
			total += estimateReasoningBlockBytes(*block.Reasoning)
		}
		if block.Call != nil {
			total += toolCallOverhead + int64(len(block.Call.ID)+len(block.Call.Name)+len(block.Call.Arguments))
		}
	}
	return total
}

func estimateReasoningBlockBytes(block harness.ReasoningBlock) int64 {
	total := reasoningBlockOverhead +
		int64(len(block.Text)+len(block.Signature)+len(block.RedactedData)+
			len(block.Provider)+len(block.Model)+len(block.PrefixDigest))
	if block.ResponsesData != nil {
		total += 56 + int64(len(block.ResponsesData.ItemID))
		if block.ResponsesData.EncryptedContent != nil {
			total += 16 + int64(len(*block.ResponsesData.EncryptedContent))
		}
		for _, item := range block.ResponsesData.Summary {
			total += 16 + int64(len(item))
		}
	}
	return total
}

func estimateToolResultBytes(msg harness.ToolResult) int64 {
	total := int64(len(msg.CallID) + len(msg.Text))
	for _, media := range msg.Media {
		total += toolMediaOverhead + int64(len(media.MediaType)+len(media.Data)+len(media.AttachmentSHA256))
	}
	return total
}

func estimateRequestHeaderBytes(msg harness.RequestHeader) int64 {
	total := requestHeaderOverhead +
		int64(len(msg.Reason)+len(msg.Digest)+len(msg.System)+
			len(msg.Config.Provider)+len(msg.Config.Model)+len(msg.Config.APIBackend)+len(msg.Config.Effort))
	for _, tool := range msg.Tools {
		total += toolSchemaOverhead + int64(len(tool.Name)+len(tool.Description)+len(tool.InputSchema))
	}
	return total
}
