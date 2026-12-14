package pruner

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
)

const (
	ExtensionName         = "compaction-tool-result-pruner"
	Marker                = "\n\n[... tool result middle pruned ...]\n\n"
	DefaultThresholdChars = 8192
	DefaultHeadChars      = 4096
	DefaultTailChars      = 1024
)

var ErrInvalidConfig = errors.New("ToolResultPruneConfig")

type Config struct {
	ThresholdChars *int
	HeadChars      *int
	TailChars      *int
}

type ResolvedConfig struct {
	ThresholdChars int
	HeadChars      int
	TailChars      int
}

func DefaultConfig() ResolvedConfig {
	return ResolvedConfig{
		ThresholdChars: DefaultThresholdChars,
		HeadChars:      DefaultHeadChars,
		TailChars:      DefaultTailChars,
	}
}

func CodePointLength(text string) int {
	return utf8.RuneCountInString(text)
}

func ResolveConfig(cfg Config) (ResolvedConfig, error) {
	thresholdChars := DefaultThresholdChars
	if cfg.ThresholdChars != nil {
		thresholdChars = *cfg.ThresholdChars
	}
	headChars := DefaultHeadChars
	if cfg.HeadChars != nil {
		headChars = *cfg.HeadChars
	}
	tailChars := DefaultTailChars
	if cfg.TailChars != nil {
		tailChars = *cfg.TailChars
	}
	if thresholdChars <= 0 {
		return ResolvedConfig{}, fmt.Errorf("%w.thresholdChars (%d) must be a positive integer", ErrInvalidConfig, thresholdChars)
	}
	if headChars < 0 {
		return ResolvedConfig{}, fmt.Errorf("%w.headChars (%d) must be a non-negative integer", ErrInvalidConfig, headChars)
	}
	if tailChars < 0 {
		return ResolvedConfig{}, fmt.Errorf("%w.tailChars (%d) must be a non-negative integer", ErrInvalidConfig, tailChars)
	}
	markerLen := CodePointLength(Marker)
	if headChars+markerLen+tailChars > thresholdChars {
		return ResolvedConfig{}, fmt.Errorf(
			"%w: headChars + marker + tailChars (%d + %d + %d) must not exceed thresholdChars (%d)",
			ErrInvalidConfig, headChars, markerLen, tailChars, thresholdChars,
		)
	}
	return ResolvedConfig{
		ThresholdChars: thresholdChars,
		HeadChars:      headChars,
		TailChars:      tailChars,
	}, nil
}

type Pruner struct {
	config ResolvedConfig
	meter  compaction.TokenMeter
}

func New(cfg Config) (*Pruner, error) {
	resolved, err := ResolveConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &Pruner{
		config: resolved,
		meter:  compaction.DefaultTokenMeter{},
	}, nil
}

func (p *Pruner) WithMeter(meter compaction.TokenMeter) *Pruner {
	if meter != nil {
		p.meter = meter
	}
	return p
}

func (p *Pruner) Config() ResolvedConfig {
	return p.config
}

func (p *Pruner) MeasureText(text string) int {
	return CodePointLength(text)
}

func (p *Pruner) MeasureBlocks(blocks []harness.UserContentBlock) int {
	total := 0
	for _, block := range blocks {
		if block.Type == "text" {
			total += CodePointLength(block.Text)
		}
	}
	return total
}

func (p *Pruner) PruneText(text string) (string, bool) {
	if len(text) <= p.config.ThresholdChars {
		return "", false
	}
	if utf8.RuneCountInString(text) <= p.config.ThresholdChars {
		return "", false
	}
	return PruneTextWithBudget(text, p.config.HeadChars, p.config.TailChars)
}

func PruneTextWithBudget(text string, headChars, tailChars int) (string, bool) {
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
	if middle == Marker || !hasMoreRunesThan(middle, utf8.RuneCountInString(Marker)) {
		return "", false
	}
	var b strings.Builder
	b.Grow(headEnd + len(Marker) + (len(text) - tailStart))
	b.WriteString(text[:headEnd])
	b.WriteString(Marker)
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

func (p *Pruner) PruneBlocks(blocks []harness.UserContentBlock) ([]harness.UserContentBlock, bool) {
	totalChars := p.MeasureBlocks(blocks)
	if totalChars <= p.config.ThresholdChars {
		return nil, false
	}
	headEnd := p.config.HeadChars
	tailStart := totalChars - p.config.TailChars
	out := make([]harness.UserContentBlock, 0, len(blocks))
	offset := 0
	markerEmitted := false
	for _, block := range blocks {
		if block.Type != "text" {
			out = append(out, block)
			continue
		}
		runes := []rune(block.Text)
		start := offset
		end := start + len(runes)
		offset = end
		headSlice := sliceOverlap(runes, start, 0, headEnd)
		tailSlice := sliceOverlap(runes, start, tailStart, totalChars)
		emitMarker := !markerEmitted && end > headEnd
		if emitMarker {
			markerEmitted = true
		}
		switch {
		case emitMarker:
			out = append(out, harness.UserContentBlock{Type: "text", Text: headSlice + Marker + tailSlice})
		case headSlice != "" || tailSlice != "":
			out = append(out, harness.UserContentBlock{Type: "text", Text: headSlice + tailSlice})
		}
	}
	if !markerEmitted {
		out = append(out, harness.UserContentBlock{Type: "text", Text: Marker})
	}
	return out, true
}

func sliceOverlap(runes []rune, start, windowStart, windowEnd int) string {
	from := max(windowStart, start)
	to := min(windowEnd, start+len(runes))
	if from >= to {
		return ""
	}
	return string(runes[from-start : to-start])
}

func (p *Pruner) MeasureToolResult(result harness.ToolResult) int {
	return CodePointLength(result.Text)
}

func (p *Pruner) PruneToolResult(result harness.ToolResult) (harness.ToolResult, bool) {
	prunedText, changed := p.PruneText(result.Text)
	if !changed {
		return result, false
	}
	updated := result
	updated.Text = prunedText
	if len(result.Media) > 0 {
		updated.Media = slices.Clone(result.Media)
	}
	return updated, true
}

func PruneToolResultWithBudget(result harness.ToolResult, headChars, tailChars int) (harness.ToolResult, bool) {
	prunedText, changed := PruneTextWithBudget(result.Text, headChars, tailChars)
	if !changed {
		return result, false
	}
	updated := result
	updated.Text = prunedText
	if len(result.Media) > 0 {
		updated.Media = slices.Clone(result.Media)
	}
	return updated, true
}

func (p *Pruner) PruneHistory(history []harness.Message) ([]harness.Message, compaction.PruneResult) {
	if len(history) == 0 {
		return compaction.CloneHistory(history), compaction.PruneResult{}
	}
	var next []harness.Message
	var out compaction.PruneResult
	meter := p.meter
	if meter == nil {
		meter = compaction.DefaultTokenMeter{}
	}
	for index, msg := range history {
		toolRes, ok := msg.(harness.ToolResult)
		if !ok {
			continue
		}
		if len(toolRes.Text) <= p.config.ThresholdChars {
			continue
		}
		charsBefore := p.MeasureToolResult(toolRes)
		updated, changed := p.PruneToolResult(toolRes)
		if !changed {
			continue
		}
		if next == nil {
			next = compaction.CloneHistory(history)
		}
		charsAfter := p.MeasureToolResult(updated)
		next[index] = updated
		out.Pruned = append(out.Pruned, compaction.PrunedToolResult{
			Index:          index,
			CallID:         toolRes.CallID,
			CharsBefore:    charsBefore,
			CharsAfter:     charsAfter,
			ShadowedTokens: meter.EstimateMessage(toolRes),
		})
		out.CharsRemoved += charsBefore - charsAfter
	}
	if next == nil {
		return compaction.CloneHistory(history), out
	}
	return next, out
}
