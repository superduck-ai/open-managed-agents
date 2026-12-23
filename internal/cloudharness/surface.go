package cloudharness

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

type EntryKind string

const (
	EntryKindMessage              EntryKind = "message"
	EntryKindTurnDiscarded        EntryKind = "turn_discarded"
	EntryKindCompactionCheckpoint EntryKind = "compaction_checkpoint"
	EntryKindImageOffload         EntryKind = "image_offload"
	EntryKindToolPrune            EntryKind = "tool_prune"

	DefaultToolPruneMarker  = "\n\n[... tool result middle pruned ...]\n\n"
	CurrentToolPruneVersion = 1
)

var (
	ErrInvalidEntryOrder   = errors.New("entry sequences must be strictly increasing positive integers")
	ErrInvalidEntryPayload = errors.New("invalid transcript entry payload")
)

func ValidEntryKind(kind EntryKind) bool {
	switch kind {
	case EntryKindMessage,
		EntryKindTurnDiscarded,
		EntryKindCompactionCheckpoint,
		EntryKindImageOffload,
		EntryKindToolPrune:
		return true
	default:
		return false
	}
}

type TurnDiscardedPayload struct {
	TurnUUID string `json:"turn_uuid"`
}

type CompactionCheckpointPayload struct {
	CompactedThroughSeq int64  `json:"compacted_through_seq"`
	Summary             string `json:"summary"`
	CompactionID        string `json:"compaction_id,omitempty"`
}

type ImageOffloadTarget struct {
	EntrySeq     int64 `json:"entry_seq"`
	ImageIndexes []int `json:"image_indexes"`
}

type ImageOffloadPayload struct {
	Targets []ImageOffloadTarget `json:"targets"`
}

type ToolPruneTarget struct {
	EntrySeq      int64  `json:"entry_seq"`
	CallID        string `json:"call_id,omitempty"`
	HeadChars     int    `json:"head_chars"`
	TailChars     int    `json:"tail_chars"`
	Marker        string `json:"marker,omitempty"`
	PrunerVersion int    `json:"pruner_version,omitempty"`
}

type ToolPrunePayload struct {
	Targets []ToolPruneTarget `json:"targets"`
}

type SequencedEntry struct {
	Seq           int64
	ID            string
	Kind          EntryKind
	TurnUUID      string
	TimeMs        int64
	Message       Message
	TurnDiscarded *TurnDiscardedPayload
	Checkpoint    *CompactionCheckpointPayload
	ImageOffload  *ImageOffloadPayload
	ToolPrune     *ToolPrunePayload
}

type HistoryWatermark struct {
	Exists              bool
	TailSeq             int64
	CheckpointSeq       int64
	CompactedThroughSeq int64
}

type Surface struct {
	Messages            []Message
	EntrySeqs           []int64
	EntryTimesMs        []int64
	CheckpointSeq       int64
	CompactedThroughSeq int64
	TailSeq             int64
	ImageOffloads       []ImageOffloadTarget
	ToolPrunes          []ToolPruneTarget
	DiscardedTurns      map[string]struct{}
}

func SummaryMessage(summary string) UserMessage {
	return UserMessage{Text: "[Compacted conversation summary]\n" + summary}
}

func (wm HistoryWatermark) RestoreSurface(entries []SequencedEntry, format func(string) UserMessage) (Surface, error) {
	if wm.CompactedThroughSeq < 0 || wm.TailSeq < wm.CompactedThroughSeq || int64(len(entries)) != wm.TailSeq-wm.CompactedThroughSeq {
		return Surface{}, ErrInvalidHistoryOrder
	}
	for i, entry := range entries {
		if entry.Seq != wm.CompactedThroughSeq+int64(i)+1 {
			return Surface{}, ErrInvalidHistoryOrder
		}
	}
	surface, err := FoldSurfaceWithSummaryFormatter(entries, format)
	if err != nil {
		return Surface{}, err
	}
	if surface.TailSeq != wm.TailSeq || surface.CheckpointSeq != wm.CheckpointSeq || surface.CompactedThroughSeq != wm.CompactedThroughSeq {
		return Surface{}, ErrInvalidHistoryOrder
	}
	return surface, nil
}

func FoldSurface(entries []SequencedEntry) (Surface, error) {
	return FoldSurfaceWithSummaryFormatter(entries, SummaryMessage)
}

func FoldSurfaceWithSummaryFormatter(entries []SequencedEntry, formatSummary func(string) UserMessage) (Surface, error) {
	if formatSummary == nil {
		formatSummary = SummaryMessage
	}
	if len(entries) == 0 {
		return Surface{}, nil
	}
	var prevSeq int64
	var activeCheckpoint *SequencedEntry
	for i := range entries {
		entry := &entries[i]
		if entry.Seq <= 0 || entry.Seq <= prevSeq {
			return Surface{}, fmt.Errorf("%w: seq %d after %d", ErrInvalidEntryOrder, entry.Seq, prevSeq)
		}
		prevSeq = entry.Seq
		if !ValidEntryKind(entry.Kind) {
			return Surface{}, fmt.Errorf("%w: unknown kind %q at seq %d", ErrInvalidEntryPayload, entry.Kind, entry.Seq)
		}
		if entry.Kind == EntryKindCompactionCheckpoint {
			if entry.Checkpoint == nil || entry.Checkpoint.Summary == "" ||
				entry.Checkpoint.CompactedThroughSeq < 0 || entry.Checkpoint.CompactedThroughSeq >= entry.Seq {
				return Surface{}, fmt.Errorf("%w: invalid checkpoint at seq %d", ErrInvalidEntryPayload, entry.Seq)
			}
			if activeCheckpoint != nil && entry.Checkpoint.CompactedThroughSeq < activeCheckpoint.Checkpoint.CompactedThroughSeq {
				return Surface{}, fmt.Errorf("%w: checkpoint compacted_through_seq regressed at seq %d", ErrInvalidEntryPayload, entry.Seq)
			}
			activeCheckpoint = entry
		}
	}

	var cut int64
	var checkpointSeq int64
	if activeCheckpoint != nil {
		cut = activeCheckpoint.Checkpoint.CompactedThroughSeq
		checkpointSeq = activeCheckpoint.Seq
	}

	discardedTurns, imageOffloadMap, toolPruneMap, err := collectActiveControls(entries, cut)
	if err != nil {
		return Surface{}, err
	}

	out := Surface{
		CheckpointSeq:       checkpointSeq,
		CompactedThroughSeq: cut,
		TailSeq:             prevSeq,
		DiscardedTurns:      discardedTurns,
	}

	capacity := len(entries)
	if activeCheckpoint != nil {
		capacity++
	}
	out.Messages = make([]Message, 0, capacity)
	out.EntrySeqs = make([]int64, 0, capacity)
	out.EntryTimesMs = make([]int64, 0, capacity)

	if activeCheckpoint != nil {
		summary := formatSummary(activeCheckpoint.Checkpoint.Summary)
		if summary.Source != nil && summary.Source.Kind == MessageSourceCompactionCheckpoint {
			source := *summary.Source
			source.CompactionID = activeCheckpoint.Checkpoint.CompactionID
			summary.Source = &source
		}
		out.Messages = append(out.Messages, summary)
		out.EntrySeqs = append(out.EntrySeqs, cut)
		out.EntryTimesMs = append(out.EntryTimesMs, activeCheckpoint.TimeMs)
	}

	survivingSeqs := make(map[int64]struct{}, len(entries))
	for i := range entries {
		entry := &entries[i]
		if entry.Seq <= cut || entry.Kind != EntryKindMessage {
			continue
		}
		if entry.TurnUUID != "" {
			if _, discarded := discardedTurns[entry.TurnUUID]; discarded {
				continue
			}
		}
		if entry.Message == nil {
			return Surface{}, fmt.Errorf("%w: nil message at seq %d", ErrInvalidEntryPayload, entry.Seq)
		}
		survivingSeqs[entry.Seq] = struct{}{}
		projected := projectMessageWithOverlays(entry.Message, toolPruneMap[entry.Seq], imageOffloadMap[entry.Seq])
		out.Messages = append(out.Messages, projected)
		out.EntrySeqs = append(out.EntrySeqs, entry.Seq)
		out.EntryTimesMs = append(out.EntryTimesMs, entry.TimeMs)
	}

	out.ImageOffloads = sortedActiveImageOffloads(imageOffloadMap, survivingSeqs)
	out.ToolPrunes = sortedActiveToolPrunes(toolPruneMap, survivingSeqs)
	return out, nil
}

func ValidateCompactionCheckpoint(summary string, compactedThroughSeq, prevCompactedThroughSeq, tailSeq int64) error {
	if summary == "" || compactedThroughSeq < 0 || compactedThroughSeq > tailSeq || compactedThroughSeq < prevCompactedThroughSeq {
		return ErrInvalidHistoryOrder
	}
	return nil
}

func ValidateToolPruneTarget(target ToolPruneTarget) error {
	if target.HeadChars < 0 || target.TailChars < 0 {
		return fmt.Errorf("%w: tool_prune negative budget", ErrInvalidEntryPayload)
	}
	if target.PrunerVersion < 0 || target.PrunerVersion > CurrentToolPruneVersion {
		return fmt.Errorf("%w: unsupported tool_prune version %d", ErrInvalidEntryPayload, target.PrunerVersion)
	}
	return nil
}

func collectActiveControls(
	entries []SequencedEntry,
	cut int64,
) (map[string]struct{}, map[int64][]int, map[int64]ToolPruneTarget, error) {
	discardedTurns := make(map[string]struct{})
	imageOffloads := make(map[int64][]int)
	toolPrunes := make(map[int64]ToolPruneTarget)

	for i := range entries {
		entry := &entries[i]
		if entry.Seq <= cut {
			continue
		}
		switch entry.Kind {
		case EntryKindTurnDiscarded:
			if entry.TurnDiscarded == nil || entry.TurnDiscarded.TurnUUID == "" {
				return nil, nil, nil, fmt.Errorf("%w: empty turn_discarded at seq %d", ErrInvalidEntryPayload, entry.Seq)
			}
			discardedTurns[entry.TurnDiscarded.TurnUUID] = struct{}{}
		case EntryKindImageOffload:
			if entry.ImageOffload == nil {
				return nil, nil, nil, fmt.Errorf("%w: nil image_offload at seq %d", ErrInvalidEntryPayload, entry.Seq)
			}
			for _, target := range entry.ImageOffload.Targets {
				if target.EntrySeq <= 0 || target.EntrySeq >= entry.Seq {
					return nil, nil, nil, fmt.Errorf("%w: image_offload target seq %d invalid for entry %d", ErrInvalidEntryPayload, target.EntrySeq, entry.Seq)
				}
				if target.EntrySeq <= cut || len(target.ImageIndexes) == 0 {
					continue
				}
				imageOffloads[target.EntrySeq] = mergeImageIndexes(imageOffloads[target.EntrySeq], target.ImageIndexes)
			}
		case EntryKindToolPrune:
			if entry.ToolPrune == nil {
				return nil, nil, nil, fmt.Errorf("%w: nil tool_prune at seq %d", ErrInvalidEntryPayload, entry.Seq)
			}
			for _, target := range entry.ToolPrune.Targets {
				if target.EntrySeq <= 0 || target.EntrySeq >= entry.Seq {
					return nil, nil, nil, fmt.Errorf("%w: tool_prune target seq %d invalid for entry %d", ErrInvalidEntryPayload, target.EntrySeq, entry.Seq)
				}
				if err := ValidateToolPruneTarget(target); err != nil {
					return nil, nil, nil, fmt.Errorf("%w at seq %d", err, entry.Seq)
				}
				if target.EntrySeq <= cut {
					continue
				}
				toolPrunes[target.EntrySeq] = mergeToolPruneTarget(toolPrunes[target.EntrySeq], target)
			}
		}
	}
	return discardedTurns, imageOffloads, toolPrunes, nil
}

func mergeImageIndexes(existing, incoming []int) []int {
	merged := make([]int, 0, len(existing)+len(incoming))
	merged = append(merged, existing...)
	for _, idx := range incoming {
		if idx >= 0 {
			merged = append(merged, idx)
		}
	}
	slices.Sort(merged)
	return slices.Compact(merged)
}

func mergeToolPruneTarget(existing, incoming ToolPruneTarget) ToolPruneTarget {
	if existing.EntrySeq == 0 {
		return incoming
	}
	merged := existing
	if merged.CallID == "" {
		merged.CallID = incoming.CallID
	}
	if merged.Marker == "" {
		merged.Marker = incoming.Marker
	}
	if merged.PrunerVersion == 0 {
		merged.PrunerVersion = incoming.PrunerVersion
	}
	return merged
}

func projectMessageWithOverlays(msg Message, prune ToolPruneTarget, imageIndexes []int) Message {
	projected := msg
	if prune.EntrySeq > 0 {
		projected = ApplyToolPruneToMessage(projected, prune)
	}
	if len(imageIndexes) > 0 {
		projected = ApplyImageOffloadToMessage(projected, imageIndexes)
	}
	return projected
}

func ApplyToolPruneToMessage(msg Message, target ToolPruneTarget) Message {
	result, ok := msg.(ToolResult)
	if !ok {
		return msg
	}
	if target.CallID != "" && string(result.CallID) != target.CallID {
		return msg
	}
	marker := target.Marker
	if marker == "" {
		marker = DefaultToolPruneMarker
	}
	pruned, changed := PruneTextWithBudget(result.Text, marker, target.HeadChars, target.TailChars)
	if !changed {
		return msg
	}
	result.Text = pruned
	return result
}

func ApplyImageOffloadToMessage(msg Message, indexes []int) Message {
	if len(indexes) == 0 {
		return msg
	}
	switch value := msg.(type) {
	case UserMessage:
		if len(value.Blocks) == 0 {
			return msg
		}
		blocks := slices.Clone(value.Blocks)
		imageIndex := 0
		selected := 0
		changed := false
		for i, block := range blocks {
			if block.Type != "image" {
				continue
			}
			for selected < len(indexes) && indexes[selected] < imageIndex {
				selected++
			}
			if selected < len(indexes) && indexes[selected] == imageIndex {
				if !block.Offloaded {
					block.Offloaded = true
					blocks[i] = block
					changed = true
				}
				selected++
			}
			imageIndex++
		}
		if !changed {
			return msg
		}
		value.Blocks = blocks
		return value
	case ToolResult:
		if len(value.Media) == 0 {
			return msg
		}
		media := slices.Clone(value.Media)
		changed := false
		for _, idx := range indexes {
			if idx >= 0 && idx < len(media) && !media[idx].Offloaded {
				media[idx].Offloaded = true
				changed = true
			}
		}
		if !changed {
			return msg
		}
		value.Media = media
		return value
	default:
		return msg
	}
}

func sortedActiveImageOffloads(bySeq map[int64][]int, surviving map[int64]struct{}) []ImageOffloadTarget {
	if len(bySeq) == 0 {
		return nil
	}
	seqs := make([]int64, 0, len(bySeq))
	for seq, indexes := range bySeq {
		if len(indexes) == 0 {
			continue
		}
		if _, ok := surviving[seq]; ok {
			seqs = append(seqs, seq)
		}
	}
	if len(seqs) == 0 {
		return nil
	}
	slices.Sort(seqs)
	out := make([]ImageOffloadTarget, 0, len(seqs))
	for _, seq := range seqs {
		out = append(out, ImageOffloadTarget{
			EntrySeq:     seq,
			ImageIndexes: slices.Clone(bySeq[seq]),
		})
	}
	return out
}

func sortedActiveToolPrunes(bySeq map[int64]ToolPruneTarget, surviving map[int64]struct{}) []ToolPruneTarget {
	if len(bySeq) == 0 {
		return nil
	}
	seqs := make([]int64, 0, len(bySeq))
	for seq := range bySeq {
		if _, ok := surviving[seq]; ok {
			seqs = append(seqs, seq)
		}
	}
	if len(seqs) == 0 {
		return nil
	}
	slices.Sort(seqs)
	out := make([]ToolPruneTarget, 0, len(seqs))
	for _, seq := range seqs {
		out = append(out, bySeq[seq])
	}
	return out
}

func PruneTextWithBudget(text, marker string, headChars, tailChars int) (string, bool) {
	if headChars < 0 || tailChars < 0 || len(text) == 0 {
		return "", false
	}
	headEnd, headCount := headByteOffset(text, headChars)
	if headCount < headChars {
		return "", false
	}
	tailStart, tailCount := tailByteOffset(text, tailChars)
	if tailCount < tailChars || headEnd >= tailStart {
		return "", false
	}
	middle := text[headEnd:tailStart]
	if middle == marker || !hasMoreRunesThan(middle, utf8.RuneCountInString(marker)) {
		return "", false
	}
	var b strings.Builder
	b.Grow(headEnd + len(marker) + (len(text) - tailStart))
	b.WriteString(text[:headEnd])
	b.WriteString(marker)
	b.WriteString(text[tailStart:])
	return b.String(), true
}

func headByteOffset(text string, maxRunes int) (int, int) {
	if maxRunes <= 0 {
		return 0, 0
	}
	offset := 0
	count := 0
	for offset < len(text) && count < maxRunes {
		_, size := utf8.DecodeRuneInString(text[offset:])
		offset += size
		count++
	}
	return offset, count
}

func tailByteOffset(text string, maxRunes int) (int, int) {
	if maxRunes <= 0 {
		return len(text), 0
	}
	offset := len(text)
	count := 0
	for offset > 0 && count < maxRunes {
		_, size := utf8.DecodeLastRuneInString(text[:offset])
		offset -= size
		count++
	}
	return offset, count
}

func hasMoreRunesThan(text string, limit int) bool {
	if len(text) <= limit {
		return false
	}
	offset := 0
	count := 0
	for offset < len(text) {
		_, size := utf8.DecodeRuneInString(text[offset:])
		offset += size
		count++
		if count > limit {
			return true
		}
	}
	return false
}
