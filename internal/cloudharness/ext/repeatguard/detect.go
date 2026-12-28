package repeatguard

import (
	"bytes"
	"encoding/json/jsontext"
	"slices"
	"strings"

	h "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/pruner"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/toolpolicy"
)

const (
	maxTurns          = 5
	maxMessages       = 128
	maxResults        = 64
	maxResultBytes    = 64 << 10
	maxArgBytes       = 8 << 10
	maxBytes          = 256 << 10
	threshold         = 3
	replanThreshold   = 5
	progressWindow    = 10
	stalledBatches    = 8
	relapseTurns      = 2
	minCurrentBatches = 3
)

type repetition struct {
	call  h.ToolCall
	turns int
	tools []string
	level h.RepeatLevel
}

type observation struct {
	call     *h.ToolCall
	result   h.ToolResult
	turn     int
	batch    int
	notified h.RepeatLevel
}

func detect(history []h.Message) *repetition {
	if len(history) == 0 {
		return nil
	}
	if _, ok := history[len(history)-1].(h.ToolResult); !ok {
		return nil
	}
	history = history[max(0, len(history)-maxMessages):]
	var buffer [maxResults]observation
	records := recent(history, buffer[:0])
	if len(records) == 0 {
		return nil
	}
	var level h.RepeatLevel
	recentL3 := false
	for i := range records {
		o := &records[i]
		if o.turn > relapseTurns {
			break
		}
		if o.turn == 0 {
			level = max(level, o.notified)
		} else if o.notified == h.RepeatSummarize {
			recentL3 = true
		}
	}
	if level >= h.RepeatSummarize {
		return nil
	}
	budget := maxBytes
	var best *repetition
	latestKnown := true
	i := 0
	for i < len(records) && records[i].batch == 0 {
		current := &records[i]
		i++
		if !current.eligible() {
			latestKnown = false
			continue
		}
		evidence := current.count(records[i:], &budget)
		if budget < 0 {
			return best
		}
		latestKnown = latestKnown && (evidence.sameTurn > 1 || evidence.turns > 1)
		next := evidence.level()
		if next > level && (best == nil || next > best.level) {
			best = &repetition{call: *current.call, turns: evidence.turns, level: next}
			if evidence.sameTurn >= threshold {
				best.turns = 1
			}
		}
	}
	if latestKnown {
		if window := windowLevel(records, i, level, recentL3, &budget); window != nil {
			return window
		}
	}
	return best
}

func recent(history []h.Message, records []observation) []observation {
	notices := make(map[h.ToolCallID]h.RepeatLevel)
	turn, batch := 0, 0
	for i := len(history) - 1; i >= 0 && turn < maxTurns && len(records) < maxResults; i-- {
		switch msg := history[i].(type) {
		case h.UserMessage:
			if msg.IsCompactionCheckpoint() {
				return records
			}
			if src := msg.Source; src != nil && src.Kind == h.MessageSourceRepeatGuard && src.Form == h.ContextFormNotice {
				notices[h.ToolCallID(src.Name)] = max(h.RepeatReuse, src.RepeatLevel)
			}
			if msg.IsTurnPrompt() {
				turn++
			}
		case h.ToolResult:
			end := i + 1
			for i >= 0 {
				if _, ok := history[i].(h.ToolResult); !ok {
					break
				}
				i--
			}
			if i < 0 {
				return records
			}
			assistant, ok := history[i].(h.AssistantMessage)
			if !ok || assistant.Interrupted || len(assistant.Blocks) > maxMessages {
				return records
			}
			results := history[i+1 : end]
			matched := pairBatch(assistant, results, records, turn, batch, notices)
			if matched == nil {
				return records
			}
			records = matched
			batch++
		}
	}
	return records
}

func pairBatch(a h.AssistantMessage, results []h.Message, records []observation, turn, batch int, notices map[h.ToolCallID]h.RepeatLevel) []observation {
	if len(results) > maxResults-len(records) {
		return nil
	}
	pending := make(map[h.ToolCallID]*h.ToolCall)
	for _, b := range a.Blocks {
		if b.Type != h.AssistantBlockTypeToolCall {
			continue
		}
		if b.Call == nil || b.Call.ID == "" || pending[b.Call.ID] != nil {
			return nil
		}
		pending[b.Call.ID] = b.Call
	}
	if len(pending) != len(results) {
		return nil
	}
	for _, m := range results {
		result := m.(h.ToolResult)
		call := pending[result.CallID]
		if call == nil {
			return nil
		}
		delete(pending, result.CallID)
		records = append(records, observation{call, result, turn, batch, notices[call.ID]})
	}
	return records
}

func stripWallTimeFooter(text string) string {
	if !strings.HasSuffix(text, "]") {
		return text
	}
	if idx := strings.LastIndex(text, "\n[wall_time: "); idx >= 0 && !strings.ContainsRune(text[idx+1:], '\n') {
		return text[:idx]
	}
	if strings.HasPrefix(text, "[wall_time: ") && !strings.ContainsRune(text, '\n') {
		return ""
	}
	return text
}

func (o *observation) eligible() bool {
	switch o.call.Name {
	case "", "TaskOutput", "TaskStop", "TodoRead", "list_agents", "wait_agent":
		return false
	}
	text := stripWallTimeFooter(o.result.Text)
	return len(o.call.Arguments) <= maxArgBytes && len(o.result.Media) == 0 &&
		text != "" && len(text) <= maxResultBytes &&
		!strings.Contains(text, pruner.Marker) && !toolpolicy.HasSpillNotice(text)
}

func (o *observation) matches(p *observation, canonical *jsontext.Value, budget *int) bool {
	ownText := stripWallTimeFooter(o.result.Text)
	peerText := stripWallTimeFooter(p.result.Text)
	if p.call.Name != o.call.Name || p.result.Failed != o.result.Failed || len(p.result.Media) != 0 || len(peerText) != len(ownText) || len(p.call.Arguments) > maxArgBytes {
		return false
	}
	*budget -= len(peerText) + len(o.call.Arguments) + len(p.call.Arguments)
	if *budget < 0 || peerText != ownText {
		return false
	}
	if o.call.Arguments == p.call.Arguments {
		return true
	}
	if *canonical == nil {
		*canonical = ordered(o.call.Arguments)
	}
	return *canonical != nil && bytes.Equal(*canonical, ordered(p.call.Arguments))
}

type evidence struct {
	sameTurn, turns int
	prior           h.RepeatLevel
}

func (o *observation) count(previous []observation, budget *int) evidence {
	result := evidence{sameTurn: 1, turns: 1}
	lastTurn, lastBatch := 0, 0
	var canonical jsontext.Value
	for i := range previous {
		p := &previous[i]
		if p.batch == lastBatch || !o.matches(p, &canonical, budget) {
			continue
		}
		result.prior = max(result.prior, p.notified)
		lastBatch = p.batch
		if p.turn == 0 {
			result.sameTurn++
		}
		if p.turn != lastTurn {
			result.turns++
			lastTurn = p.turn
		}
	}
	return result
}

func (e evidence) level() h.RepeatLevel {
	if e.prior == h.RepeatReuse && (e.sameTurn >= replanThreshold || e.turns >= replanThreshold) {
		return h.RepeatReplan
	}
	if e.prior == 0 && (e.sameTurn == threshold || e.turns == threshold && e.sameTurn == 1) {
		return h.RepeatReuse
	}
	return 0
}

func windowLevel(records []observation, latestEnd int, level h.RepeatLevel, recentL3 bool, budget *int) *repetition {
	older := records[latestEnd:]
	available := records[len(records)-1].batch + 1
	if available < minCurrentBatches || available < progressWindow && !recentL3 {
		return nil
	}
	limit := min(progressWindow, available)
	var known [progressWindow]bool
	known[0] = true
	fresh := 0
	for batch := 1; batch < limit; batch++ {
		if batch < minCurrentBatches && older[0].turn != 0 {
			return nil
		}
		end := 1
		for end < len(older) && older[end].batch == batch {
			end++
		}
		known[batch] = knownBatch(older[:end], older[end:], budget)
		if !known[batch] {
			fresh++
		}
		if *budget < 0 || fresh > progressWindow-stalledBatches || level == h.RepeatReplan && fresh > 0 {
			return nil
		}
		if batch == minCurrentBatches-1 && recentL3 && fresh == 0 {
			return windowNotice(records, known[:minCurrentBatches], h.RepeatSummarize)
		}
		older = older[end:]
	}
	if limit < progressWindow {
		return nil
	}
	next := h.RepeatReplan
	if level == h.RepeatReplan {
		next = h.RepeatSummarize
	}
	return windowNotice(records, known[:], next)
}

func windowNotice(records []observation, known []bool, level h.RepeatLevel) *repetition {
	match := &repetition{call: *records[0].call, level: level}
	for i := range records {
		o := &records[i]
		if o.batch >= len(known) {
			break
		}
		if known[o.batch] && !slices.Contains(match.tools, o.call.Name) {
			match.tools = append(match.tools, o.call.Name)
		}
	}
	return match
}

func knownBatch(batch, previous []observation, budget *int) bool {
	for i := range batch {
		o := &batch[i]
		if !o.eligible() {
			return false
		}
		var canonical jsontext.Value
		found := false
		for j := range previous {
			if o.matches(&previous[j], &canonical, budget) {
				found = true
				break
			}
			if *budget < 0 {
				return false
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func ordered(args string) jsontext.Value {
	v := jsontext.Value(args)
	if v.Format(jsontext.ReorderRawObjects(true)) != nil {
		return nil
	}
	return v
}
