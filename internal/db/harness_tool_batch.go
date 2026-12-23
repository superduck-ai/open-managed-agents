package db

import (
	"context"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

func loadHarnessToolBatch(ctx context.Context, mapper CloudHarnessMapper, ref HarnessTurnRef, anchor string) ([]harnessToolRow, error) {
	batch, err := mapper.ListToolBatch(ctx, ref, anchor)
	if err != nil {
		return nil, err
	}
	slots := make([]harness.ToolBatchSlot, len(batch))
	for i, tool := range batch {
		slots[i] = harness.ToolBatchSlot{ToolUUID: tool.UUID, MessageID: tool.MessageID, CallIndex: tool.CallIndex, CallID: harness.ToolCallID(tool.CallID)}
	}
	if !harness.ValidToolBatch(slots, anchor) {
		return nil, ErrInvalidState
	}
	return batch, nil
}

func HarnessBatchResults(batch []HarnessTool, anchor string) ([]harness.SettledToolResult, error) {
	slots := make([]harness.ToolBatchSlot, len(batch))
	ordered := make([]harness.SettledToolResult, len(batch))
	for _, tool := range batch {
		i := tool.CallIndex
		if i < 0 || i >= len(batch) || tool.Result == nil {
			return nil, ErrInvalidState
		}
		slots[i] = harness.ToolBatchSlot{ToolUUID: tool.UUID, MessageID: tool.MessageID, CallIndex: i, CallID: harness.ToolCallID(tool.CallID)}
		ordered[i] = harness.SettledToolResult{ID: harness.ToolResultID(tool.UUID), Result: tool.modelResult()}
	}
	if !harness.ValidToolBatch(slots, anchor) {
		return nil, ErrInvalidState
	}
	return ordered, nil
}

func (t HarnessTool) modelResult() harness.ToolResult {
	result := harness.ToolResult{CallID: harness.ToolCallID(t.CallID), Text: *t.Result, Failed: t.Failed}
	for _, item := range t.Media {
		result.Media = append(result.Media, harness.ToolMedia{MediaType: item.MediaType, Data: item.Data, AttachmentSHA256: item.AttachmentSHA256, SizeBytes: item.SizeBytes, Width: item.Width, Height: item.Height})
	}
	return result
}

func harnessHistoryToolResults(batch []harnessToolRow) ([]harness.MessageWithID, error) {
	if len(batch) == 0 {
		return nil, ErrInvalidState
	}
	tools := make([]HarnessTool, len(batch))
	for i, row := range batch {
		tools[i] = row.tool()
	}
	results, err := HarnessBatchResults(tools, batch[0].UUID)
	if err != nil {
		return nil, err
	}
	messages := make([]harness.MessageWithID, len(results))
	for i, item := range results {
		messages[i] = harness.MessageWithID{ID: item.ID, Message: item.Result}
	}
	return messages, nil
}
