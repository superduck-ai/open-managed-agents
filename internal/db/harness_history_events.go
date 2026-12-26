package db

import (
	"context"
	"fmt"
	"slices"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/tokenmeter"
)

type HarnessSummaryFacts struct {
	Model harness.SummaryModel
	Turn  *int64
	Text  string
}

func toolPruneEntries(ctx context.Context, mapper HarnessConversationMapper, key harnessThreadKey, targets []harness.ToolPruneTarget) ([]harness.SequencedEntry, error) {
	entries := make([]harness.SequencedEntry, 0, len(targets)*2)
	seen := make(map[int64]bool, len(targets))
	for _, t := range targets {
		row, found, err := mapper.FindEntryByID(ctx, key, t.MessageID)
		if err != nil {
			return nil, err
		}
		if !found || row.EntrySeq != t.EntrySeq || seen[t.EntrySeq] {
			return nil, ErrInvalidState
		}
		seen[t.EntrySeq] = true
		original, err := decodeHarnessEntryRow(row)
		if err != nil {
			return nil, err
		}
		result, ok := original.Message.(harness.ToolResult)
		if !ok {
			return nil, ErrInvalidState
		}
		price, replacement, err := harness.ToolPrunePair(t, result, tokenmeter.EstimateMessage(result))
		if err != nil {
			return nil, ErrInvalidState
		}
		facts := original.Facts
		facts.SourceEventSeqs = nil
		replacement.ToolReplacement.Facts = facts
		price.ID = fmt.Sprintf("prune:%d", t.EntrySeq)
		replacement.ID = price.ID + ":result"
		entries = append(entries, price, replacement)
	}
	return entries, nil
}

func appendHistoryEvents(ctx context.Context, mapper HarnessConversationMapper, key harnessThreadKey, turnUUID *string, tail int64, events []harness.SequencedEntry) (int64, error) {
	batch := make([]harnessAppendEntry, 0, len(events))
	for _, event := range events {
		data, err := encodeHarnessEntryPayload(event.Kind, event)
		if err != nil {
			return tail, err
		}
		batch = append(batch, harnessAppendEntry{ID: event.ID, Kind: event.Kind, Data: data})
	}
	next, err := appendHarnessEntries(ctx, mapper, key, turnUUID, tail, batch)
	if err == nil && next != tail+int64(len(batch)) {
		return tail, ErrInvalidState
	}
	return next, err
}

func summaryPrice(ctx context.Context, mapper HarnessConversationMapper, key harnessThreadKey, state *harnessThreadState, cut int64) (harness.ShadowPrice, error) {
	var price harness.ShadowPrice
	rows, err := mapper.LoadEntriesRange(ctx, key, &state.CompactedThroughSeq, &state.TailSeq)
	if err != nil {
		return price, err
	}
	entries := make([]harness.SequencedEntry, len(rows))
	replacements := make(map[int64]int64)
	for i, row := range rows {
		entry, err := decodeHarnessEntryRow(row)
		if err != nil {
			return price, err
		}
		if entry.Seq == cut && (entry.Kind == harness.EntryKindToolPrune || entry.Kind == harness.EntryKindCompactionStart || entry.Kind == harness.EntryKindCompactionSummary || entry.Kind == harness.EntryKindCompactionCheckpoint) {
			return price, ErrInvalidState
		}
		entries[i] = entry
		if entry.ToolReplacement != nil {
			replacements[entry.ToolReplacement.SurfaceOp.Start] = entry.Seq
		}
	}
	surface, err := harness.FoldSurfaceWithSummaryFormatter(entries, HarnessSummaryMessage)
	if err != nil {
		return price, err
	}
	return priceSurface(entries, surface, cut, replacements)
}

func priceSurface(entries []harness.SequencedEntry, surface harness.Surface, cut int64, replacements map[int64]int64) (harness.ShadowPrice, error) {
	var price harness.ShadowPrice
	cursor := 0
	for i, seq := range surface.EntrySeqs {
		if seq > cut {
			break
		}
		switch surface.Messages[i].(type) {
		case harness.RequestHeader, harness.UnknownMessage:
			continue
		}
		for cursor < len(entries) && entries[cursor].Seq < seq {
			e := entries[cursor]
			cursor++
			p, ok := e.Message.(harness.PromptChange)
			_, discarded := surface.DiscardedTurns[e.TurnUUID]
			if !ok || discarded || len(price.Seqs) == 0 || p.Replaces > 0 {
				continue
			}
			price.Seqs = append(price.Seqs, e.Seq)
			for _, b := range p.Content {
				if b.Text != nil {
					price.Tokens += tokenmeter.EstimateTextBlockTokens(*b.Text)
				} else {
					price.Tokens += tokenmeter.EstimateTextTokens(b.ToolName)
				}
			}
		}
		if i == 0 && surface.CheckpointSeq > 0 {
			seq = surface.CheckpointSeq
		} else if replacement := replacements[seq]; replacement > 0 {
			seq = replacement
		}
		price.Seqs = append(price.Seqs, seq)
		price.Tokens += tokenmeter.EstimateMessage(surface.Messages[i])
	}
	if len(price.Seqs) == 0 {
		return price, ErrInvalidState
	}
	price.Range = harness.ShadowRange{Start: price.Seqs[0], End: price.Seqs[len(price.Seqs)-1]}
	return price, nil
}

func compactionEntries(ctx context.Context, mapper HarnessConversationMapper, key harnessThreadKey, state *harnessThreadState, id, summary string, cut int64, targets []harness.ToolPruneTarget, facts HarnessSummaryFacts) ([]harness.SequencedEntry, error) {
	price, err := summaryPrice(ctx, mapper, key, state, cut)
	if err != nil {
		return nil, err
	}
	valid, err := filterValidToolPruneTargets(targets, cut, state.TailSeq)
	if err != nil {
		return nil, err
	}
	pairs, err := toolPruneEntries(ctx, mapper, key, valid)
	if err != nil {
		return nil, err
	}
	if facts.Text == "" {
		facts.Text = summary
	}
	if facts.Model.Provider == "" && facts.Model.Model == "" {
		facts.Model = harness.SummaryModel{Provider: "local", Model: "provided-summary"}
	}
	event := harness.SummaryEvent{ShadowPrice: price, SummaryModel: facts.Model, CompactionID: id, Summary: []harness.SummaryBlock{{Type: "text", Text: facts.Text}}}
	group := harness.NewCompactionGroup(state.TailSeq+1, cut, facts.Turn, event, summary, pairs)
	return group, harness.ValidateCompactionGroup(group)
}

func verifyPrunePairs(ctx context.Context, mapper HarnessConversationMapper, key harnessThreadKey, cp harness.SequencedEntry, targets []harness.ToolPruneTarget) error {
	start := cp.Checkpoint.SourceEventSeqs[0]
	want, err := filterValidToolPruneTargets(targets, cp.Checkpoint.CompactedThroughSeq, start-1)
	if err != nil {
		return err
	}
	pairs, err := toolPruneEntries(ctx, mapper, key, want)
	if err != nil {
		return err
	}
	after, end := start-1, cp.Seq+1
	rows, err := mapper.LoadEntriesRange(ctx, key, &after, &end)
	if err != nil {
		return err
	}
	if len(rows) != len(pairs)+4 {
		return ErrInvalidState
	}
	events := make([]harness.SequencedEntry, len(rows))
	for i, row := range rows {
		events[i], err = decodeHarnessEntryRow(row)
		if err != nil {
			return err
		}
	}
	if err := harness.ValidateCompactionGroup(events); err != nil {
		return ErrInvalidState
	}
	for i, event := range pairs {
		actual := events[i+1]
		if actual.ID != event.ID || actual.Kind != event.Kind {
			return ErrInvalidState
		}
		if r := event.ToolReplacement; r != nil && !sameToolReplacement(actual.ToolReplacement, r) {
			return ErrInvalidState
		}
		if p := event.ToolPrune; p != nil && (!slices.Equal(actual.ToolPrune.Seqs, p.Seqs) || actual.ToolPrune.Tokens != p.Tokens) {
			return ErrInvalidState
		}
	}
	return nil
}

func sameToolReplacement(a, b *harness.ToolReplacement) bool {
	return a != nil && b != nil && harness.SameToolFacts(a.Facts, b.Facts) && a.MessageID == b.MessageID && a.Matches(b.Replacement) && a.Result.CallID == b.Result.CallID && a.Result.Text == b.Result.Text && a.Result.Failed == b.Result.Failed && slices.Equal(a.Result.Media, b.Result.Media)
}

func pendingPrunes(ctx context.Context, mapper HarnessConversationMapper, key harnessThreadKey, events []harness.SequencedEntry) ([]harness.SequencedEntry, error) {
	pending := events[:0]
	for i := 0; i < len(events); i += 2 {
		row, found, err := mapper.FindEntryByID(ctx, key, events[i+1].ID)
		if err != nil {
			return nil, err
		}
		if !found {
			pending = append(pending, events[i:i+2]...)
			continue
		}
		stored, err := decodeHarnessEntryRow(row)
		if err != nil {
			return nil, err
		}
		if !sameToolReplacement(stored.ToolReplacement, events[i+1].ToolReplacement) {
			return nil, ErrInvalidState
		}
	}
	return pending, nil
}

func headerEvents(ctx context.Context, mapper HarnessConversationMapper, key harnessThreadKey, turn harnessTurnRow, seq int64, item harness.MessageWithID) ([]harness.MessageWithID, error) {
	header, ok := item.Message.(harness.RequestHeader)
	if !ok {
		return nil, ErrInvalidState
	}
	var prev *harness.RequestHeader
	if header.Reason != harness.RequestHeaderReasonInitial {
		raw, found, err := mapper.FindRequestHeader(ctx, key)
		if err != nil {
			return nil, err
		}
		if found {
			m, err := decodeHarnessMessage(raw)
			if err != nil {
				return nil, err
			}
			h, ok := m.(harness.RequestHeader)
			if !ok {
				return nil, ErrInvalidState
			}
			prev = &h
		}
	}
	if prev == nil || header.Reason == harness.RequestHeaderReasonCompaction {
		header.SystemHead = seq + 1
	} else {
		header.SystemHead = prev.SystemHead
	}
	item.Message = header
	events := []harness.MessageWithID{item}
	for _, p := range harness.PromptChanges(prev, header, seq) {
		events = append(events, harness.MessageWithID{ID: item.ID + ":" + p.Role, Message: p, Facts: harness.EventFacts{Turn: turn.TurnNumber, Step: turn.StepNumber}})
	}
	return events, nil
}

func toolCallEntryID(messageID string, callID harness.ToolCallID) string {
	return messageID + ":tool_call:" + string(callID)
}

func toolCallEntries(messageID string, turn, step int, calls []harness.ToolCall) []harness.SequencedEntry {
	if len(calls) == 0 {
		return nil
	}
	entries := make([]harness.SequencedEntry, 0, len(calls))
	for _, call := range calls {
		entries = append(entries, harness.SequencedEntry{
			ID:   toolCallEntryID(messageID, call.ID),
			Kind: harness.EntryKindToolCall,
			ToolCall: &harness.ToolCallEvent{
				Turn:      turn,
				Step:      step,
				CallID:    call.ID,
				Name:      call.Name,
				Arguments: call.Arguments,
			},
		})
	}
	return entries
}

func toolCallSeqs(ctx context.Context, mapper HarnessConversationMapper, key harnessThreadKey, assistantSeq int64, assistantID string, assistant harness.AssistantMessage) (map[harness.ToolCallID]int64, error) {
	calls := assistant.ToolCalls()
	if len(calls) == 0 {
		return nil, nil
	}
	endSeq := assistantSeq + int64(len(calls))
	rows, err := mapper.LoadEntriesRange(ctx, key, &assistantSeq, &endSeq)
	if err != nil {
		return nil, err
	}
	seqs := make(map[harness.ToolCallID]int64, len(calls))
	for _, row := range rows {
		if row.EntryKind != string(harness.EntryKindToolCall) {
			continue
		}
		entry, err := decodeHarnessEntryRow(row)
		if err != nil {
			return nil, err
		}
		if entry.ToolCall != nil && row.EntryID == toolCallEntryID(assistantID, entry.ToolCall.CallID) {
			seqs[entry.ToolCall.CallID] = row.EntrySeq
		}
	}
	return seqs, nil
}

func positionedToolResults(ctx context.Context, mapper HarnessConversationMapper, key harnessThreadKey, batch []harnessToolRow) ([]harness.MessageWithID, error) {
	messages, err := harnessHistoryToolResults(batch)
	if err != nil {
		return nil, err
	}
	row, found, err := mapper.FindEntryByID(ctx, key, batch[0].MessageID)
	if err != nil {
		return nil, err
	}
	if !found || row.EntryKind != "assistant/message" {
		return nil, ErrInvalidState
	}
	entry, err := decodeHarnessEntryRow(row)
	if err != nil {
		return nil, err
	}
	var callSeqs map[harness.ToolCallID]int64
	if assistant, ok := entry.Message.(harness.AssistantMessage); ok {
		callSeqs, err = toolCallSeqs(ctx, mapper, key, row.EntrySeq, row.EntryID, assistant)
		if err != nil {
			return nil, err
		}
	}
	for i := range messages {
		facts := harness.EventFacts{Turn: entry.Facts.Turn, Step: entry.Facts.Step}
		if seq, ok := callSeqs[harness.ToolCallID(batch[i].CallID)]; ok {
			facts.SourceEventSeqs = []int64{seq}
		}
		messages[i].Facts = facts
	}
	return messages, nil
}
