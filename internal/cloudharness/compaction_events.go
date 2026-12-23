package cloudharness

import (
	"reflect"
	"slices"
	"unicode/utf8"
)

const (
	EntryKindCompactionStart   EntryKind = "compaction/start"
	EntryKindCompactionSummary EntryKind = "compaction/summary"
	EntryKindCompactionEnd     EntryKind = "compaction/end"
	EntryKindToolReplacement   EntryKind = "tool/result"
)

type CompactionBoundary struct {
	CompactionID string `json:"compactionId"`
	Turn         *int64 `json:"turn"`
}

type ShadowRange struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

type ShadowPrice struct {
	Range  ShadowRange `json:"shadowedRange"`
	Seqs   []int64     `json:"shadowedSeqs"`
	Tokens int64       `json:"shadowedTokenCount"`
}

type ReplaceOp struct {
	Op    string `json:"op"`
	Start int64  `json:"startSeq"`
	End   int64  `json:"endSeq"`
}

type Replacement struct {
	SurfaceOp       ReplaceOp `json:"surfaceOp"`
	SourceEventSeqs []int64   `json:"sourceEventSeqs"`
}

func (p ShadowPrice) Replacement(prefix ...int64) Replacement {
	return Replacement{SurfaceOp: ReplaceOp{"replace", p.Range.Start, p.Range.End}, SourceEventSeqs: append(prefix, p.Seqs...)}
}

func (p ShadowPrice) Valid() bool {
	if len(p.Seqs) == 0 || p.Tokens < 0 || p.Range.Start != p.Seqs[0] || p.Range.End != p.Seqs[len(p.Seqs)-1] {
		return false
	}
	seen := make(map[int64]bool, len(p.Seqs))
	for _, seq := range p.Seqs {
		if seq <= 0 || seen[seq] {
			return false
		}
		seen[seq] = true
	}
	return true
}

type SummaryBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type SummaryUsage struct {
	Input      int64 `json:"inputTokens"`
	Output     int64 `json:"outputTokens"`
	Total      int64 `json:"totalTokens"`
	CacheRead  int64 `json:"cacheReadTokens"`
	CacheWrite int64 `json:"cacheWriteTokens"`
}

type SummaryModel struct {
	RawOutput     []SummaryBlock `json:"rawOutput,omitempty"`
	LLMStreamCall bool           `json:"llmStreamCall,omitempty"`
	Provider      string         `json:"provider"`
	Model         string         `json:"model"`
	MaxTokens     int64          `json:"maxTokens,omitempty"`
	Usage         *SummaryUsage  `json:"usage,omitempty"`
}

func NewSummaryModel(provider, model string, limit int64, usage *Usage, output []AssistantBlock) SummaryModel {
	m := SummaryModel{Provider: provider, Model: model, MaxTokens: limit}
	for _, block := range output {
		text := block.Text
		if block.Reasoning != nil {
			text = block.Reasoning.Text
		}
		m.RawOutput = append(m.RawOutput, SummaryBlock{Type: block.Type, Text: text})
	}
	m.LLMStreamCall = len(m.RawOutput) > 0
	if usage != nil {
		total := usage.TotalTokens
		if total == 0 {
			total = usage.InputTokens + usage.CachedInputTokens + usage.CacheCreationTokens + usage.OutputTokens
		}
		m.Usage = &SummaryUsage{Input: usage.InputTokens, Output: usage.OutputTokens, Total: total, CacheRead: usage.CachedInputTokens, CacheWrite: usage.CacheCreationTokens}
	}
	return m
}

type SummaryEvent struct {
	ShadowPrice
	SummaryModel
	CompactionID string         `json:"compactionId"`
	Summary      []SummaryBlock `json:"summary"`
}

type ToolReplacement struct {
	Facts EventFacts `json:"-"`
	Replacement
	MessageID string     `json:"message_id"`
	Result    ToolResult `json:"-"`
}

func (r Replacement) Matches(expected Replacement) bool {
	return r.SurfaceOp == expected.SurfaceOp && slices.Equal(r.SourceEventSeqs, expected.SourceEventSeqs)
}

func ToolPrunePair(target ToolPruneTarget, original ToolResult, tokens int64) (SequencedEntry, SequencedEntry, error) {
	if err := ValidateToolPruneTarget(target); err != nil {
		return SequencedEntry{}, SequencedEntry{}, err
	}
	if target.EntrySeq <= 0 || string(original.CallID) != target.CallID || tokens <= 0 {
		return SequencedEntry{}, SequencedEntry{}, ErrInvalidEntryPayload
	}
	text, changed := PruneTextWithBudget(original.Text, target.Marker, target.HeadChars, target.TailChars)
	if !changed {
		return SequencedEntry{}, SequencedEntry{}, ErrInvalidEntryPayload
	}
	original.Text = text
	price := ShadowPrice{Range: ShadowRange{target.EntrySeq, target.EntrySeq}, Seqs: []int64{target.EntrySeq}, Tokens: tokens}
	return SequencedEntry{Kind: EntryKindToolPrune, ToolPrune: &price}, SequencedEntry{Kind: EntryKindToolReplacement, ToolReplacement: &ToolReplacement{Replacement: price.Replacement(), MessageID: target.MessageID, Result: original}}, nil
}

func validateCompactionEvent(e SequencedEntry) error {
	switch e.Kind {
	case EntryKindCompactionStart, EntryKindCompactionEnd:
		if e.Boundary != nil && e.Boundary.CompactionID != "" {
			return nil
		}
	case EntryKindCompactionSummary:
		if validSummaryEvent(e.SummaryEvent) {
			return nil
		}
	case EntryKindToolPrune:
		if e.ToolPrune != nil && e.ToolPrune.Valid() && len(e.ToolPrune.Seqs) == 1 {
			return nil
		}
	case EntryKindToolReplacement:
		r := e.ToolReplacement
		if r != nil && r.MessageID != "" && r.SurfaceOp.Op == "replace" && r.SurfaceOp.Start > 0 && r.SurfaceOp.Start == r.SurfaceOp.End && slices.Equal(r.SourceEventSeqs, []int64{r.SurfaceOp.Start}) {
			return ValidateMessage(r.Result)
		}
	}
	return ErrInvalidEntryPayload
}

func collectReplacement(entries []SequencedEntry, i int, cut int64, results map[int64]ToolResult) error {
	if i == 0 || entries[i-1].Kind != EntryKindToolPrune || validateCompactionEvent(entries[i-1]) != nil || validateCompactionEvent(entries[i]) != nil {
		return ErrInvalidEntryPayload
	}
	r := entries[i].ToolReplacement
	seq := r.SurfaceOp.Start
	if seq >= entries[i-1].Seq || !r.Matches(entries[i-1].ToolPrune.Replacement()) {
		return ErrInvalidEntryPayload
	}
	if seq <= cut {
		return nil
	}
	msg, err := validateOverlayReference(entries, seq, r.MessageID)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(msg.Facts, r.Facts) {
		return ErrInvalidEntryPayload
	}
	original, ok := msg.Message.(ToolResult)
	if _, exists := results[seq]; exists || !ok || original.CallID != r.Result.CallID {
		return ErrInvalidEntryPayload
	}
	if original.Failed != r.Result.Failed || !slices.Equal(original.Media, r.Result.Media) || utf8.RuneCountInString(r.Result.Text) >= utf8.RuneCountInString(original.Text) {
		return ErrInvalidEntryPayload
	}
	results[seq] = r.Result
	return nil
}

func ValidateCompactionGroup(events []SequencedEntry) error {
	n := len(events)
	if n < 4 || n%2 != 0 || events[0].Kind != EntryKindCompactionStart || events[n-3].Kind != EntryKindCompactionSummary || events[n-2].Kind != EntryKindCompactionCheckpoint || events[n-1].Kind != EntryKindCompactionEnd {
		return ErrInvalidEntryPayload
	}
	if err := validateCompactionEntries(events); err != nil {
		return err
	}
	start, end := events[0].Boundary, events[n-1].Boundary
	cp, summary := events[n-2].Checkpoint, events[n-3].SummaryEvent
	if events[n-2].ID != CheckpointMessageID(cp.CompactionID) || cp.CompactedThroughSeq >= events[0].Seq {
		return ErrInvalidEntryPayload
	}
	for _, seq := range summary.Seqs {
		if seq >= events[0].Seq {
			return ErrInvalidEntryPayload
		}
	}
	if start.CompactionID != end.CompactionID || start.CompactionID != cp.CompactionID || summary.CompactionID != cp.CompactionID || !cp.Matches(summary.Replacement(events[0].Seq, events[n-3].Seq)) {
		return ErrInvalidEntryPayload
	}
	if (start.Turn == nil) != (end.Turn == nil) || start.Turn != nil && *start.Turn != *end.Turn {
		return ErrInvalidEntryPayload
	}
	return nil
}

func NewCompactionGroup(start, cut int64, turn *int64, event SummaryEvent, content string, pairs []SequencedEntry) []SequencedEntry {
	id := event.CompactionID
	prefix := "compaction:" + id
	boundary := &CompactionBoundary{CompactionID: id, Turn: turn}
	entries := []SequencedEntry{{ID: prefix + ":start", Kind: EntryKindCompactionStart, Boundary: boundary}}
	entries = append(entries, pairs...)
	summarySeq := start + int64(len(entries))
	cp := &CompactionCheckpointPayload{CompactionID: id, Summary: content, CompactedThroughSeq: cut, Replacement: event.Replacement(start, summarySeq)}
	entries = append(entries,
		SequencedEntry{ID: prefix + ":summary", Kind: EntryKindCompactionSummary, SummaryEvent: &event},
		SequencedEntry{ID: CheckpointMessageID(id), Kind: EntryKindCompactionCheckpoint, Checkpoint: cp},
		SequencedEntry{ID: prefix + ":end", Kind: EntryKindCompactionEnd, Boundary: boundary})
	for i := range entries {
		entries[i].Seq = start + int64(i)
	}
	return entries
}

func validateHistoryGroups(entries []SequencedEntry) error {
	for i := 0; i < len(entries); i++ {
		switch entries[i].Kind {
		case EntryKindCompactionStart:
			end := i + 1
			for end < len(entries) && entries[end].Kind != EntryKindCompactionEnd {
				end++
			}
			if end == len(entries) || ValidateCompactionGroup(entries[i:end+1]) != nil {
				return ErrInvalidEntryPayload
			}
			i = end
		case EntryKindCompactionSummary, EntryKindCompactionCheckpoint, EntryKindCompactionEnd:
			return ErrInvalidEntryPayload
		}
	}
	return nil
}

func validSummaryEvent(v *SummaryEvent) bool {
	if v == nil || v.CompactionID == "" || !v.Valid() || v.Provider == "" || v.Model == "" || v.MaxTokens < 0 {
		return false
	}
	if v.LLMStreamCall && len(v.RawOutput) == 0 {
		return false
	}
	for _, block := range v.RawOutput {
		if block.Type != "reasoning" && block.Type != "text" {
			return false
		}
	}
	if u := v.Usage; u != nil && (u.Input < 0 || u.Output < 0 || u.Total < 0 || u.CacheRead < 0 || u.CacheWrite < 0) {
		return false
	}
	return len(v.Summary) == 1 && v.Summary[0].Type == "text" && v.Summary[0].Text != ""
}

func validateCompactionEntries(events []SequencedEntry) error {
	n := len(events)
	for i, e := range events {
		if e.Seq != events[0].Seq+int64(i) || ValidateEntryPayload(e) != nil {
			return ErrInvalidEntryPayload
		}
		if i > 0 && i < n-3 {
			if i%2 == 1 && e.Kind != EntryKindToolPrune {
				return ErrInvalidEntryPayload
			}
			if i%2 == 0 && (e.Kind != EntryKindToolReplacement || !e.ToolReplacement.Matches(events[i-1].ToolPrune.Replacement())) {
				return ErrInvalidEntryPayload
			}
		}
	}
	return nil
}
