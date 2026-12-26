package cloudharness

import (
	"bytes"
	"encoding/json"
)

const EntryKindToolCall EntryKind = "tool/call"

type ToolCallEvent struct {
	Turn      int        `json:"turn"`
	Step      int        `json:"step"`
	CallID    ToolCallID `json:"callId"`
	Name      string     `json:"name"`
	Arguments string     `json:"arguments"`
}

type EventFacts struct {
	Turn            int             `json:"turn"`
	Step            int             `json:"step"`
	SourceEventSeqs []int64         `json:"sourceEventSeqs,omitempty"`
	Usage           *SummaryUsage   `json:"usage,omitempty"`
	Stream          []StreamRecord  `json:"stream,omitempty"`
	Error           *ToolFailure    `json:"error,omitempty"`
	Meta            json.RawMessage `json:"meta,omitempty"`
}

func SameToolFacts(a, b EventFacts) bool {
	if a.Turn != b.Turn || a.Step != b.Step || !bytes.Equal(a.Meta, b.Meta) {
		return false
	}
	if (a.Error == nil) != (b.Error == nil) {
		return false
	}
	return a.Error == nil || *a.Error == *b.Error
}

type ToolFailure struct {
	Name   string `json:"name"`
	Code   string `json:"code"`
	Reason string `json:"reason,omitempty"`
}

type StreamRecord struct {
	Type  string     `json:"type"`
	Time  int64      `json:"time0"`
	Index int        `json:"index"`
	DT    []int64    `json:"dt"`
	Texts []string   `json:"texts,omitempty"`
	ID    ToolCallID `json:"id,omitempty"`
	Name  string     `json:"name,omitempty"`
	Args  []string   `json:"args,omitempty"`
}

type PromptChange struct {
	Replaces  int64         `json:"-"`
	Role      string        `json:"role"`
	Source    PromptSource  `json:"source"`
	Content   []PromptBlock `json:"content"`
	HeaderSeq int64         `json:"-"`
}

type PromptSource struct {
	Kind     string         `json:"kind"`
	Reset    bool           `json:"reset,omitempty"`
	Sections []EventSection `json:"sections,omitempty"`
}

type EventSection struct {
	Name         string `json:"name"`
	State        string `json:"state"`
	Order        int    `json:"order"`
	ContentIndex int    `json:"contentIndex"`
}

type PromptBlock struct {
	Type     string  `json:"type"`
	Text     *string `json:"text,omitempty"`
	ToolName string  `json:"toolName,omitempty"`
}

func (PromptChange) conversationMessage() {}

func (p PromptChange) validate() error {
	if p.Role == "system" {
		if p.Replaces < 0 || p.Source.Reset != (p.Replaces > 0) {
			return ErrInvalidMessage
		}
		if p.Source.Kind != "system-prompt" || len(p.Content) != 1 || p.Content[0].Type != "text" || p.Content[0].Text == nil || p.Content[0].ToolName != "" || p.HeaderSeq != 0 || len(p.Source.Sections) != 1 || p.Source.Sections[0].ContentIndex != 0 || p.Source.Sections[0].State != "active" || p.Source.Sections[0].Name == "" {
			return ErrInvalidMessage
		}
		return nil
	}
	if p.Replaces != 0 || p.Role != "developer" || p.Source.Kind != "tool-registry" || p.Source.Reset || len(p.Source.Sections) != 0 || len(p.Content) == 0 {
		return ErrInvalidMessage
	}
	added := false
	for _, b := range p.Content {
		if b.ToolName == "" || b.Text != nil || (b.Type != "tool-addition" && b.Type != "tool-removal") {
			return ErrInvalidMessage
		}
		added = added || b.Type == "tool-addition"
	}
	if p.HeaderSeq < 0 || added != (p.HeaderSeq > 0) {
		return ErrInvalidMessage
	}
	return nil
}

func PromptChanges(prev *RequestHeader, next RequestHeader, headerSeq int64) []PromptChange {
	var out []PromptChange
	reset := prev == nil || next.Reason == RequestHeaderReasonCompaction
	if reset || prev.System != next.System {
		var target int64
		if reset && prev != nil {
			target = prev.SystemHead
		}
		out = append(out, PromptChange{Role: "system", Replaces: target, Source: PromptSource{Kind: "system-prompt", Reset: target > 0, Sections: []EventSection{{Name: "system", State: "active"}}}, Content: []PromptBlock{{Type: "text", Text: &next.System}}})
	}
	if prev == nil {
		return out
	}
	dev := PromptChange{Role: "developer", Source: PromptSource{Kind: "tool-registry"}}
	dev.Content = toolDelta(next.Tools, prev.Tools, "tool-addition")
	if len(dev.Content) > 0 {
		dev.HeaderSeq = headerSeq
	}
	dev.Content = append(dev.Content, toolDelta(prev.Tools, next.Tools, "tool-removal")...)
	if len(dev.Content) > 0 {
		out = append(out, dev)
	}
	return out
}

func toolDelta(current, baseline []ToolSchema, kind string) []PromptBlock {
	names := make(map[string]bool, len(baseline))
	for _, t := range baseline {
		names[t.Name] = true
	}
	var out []PromptBlock
	for _, t := range current {
		if !names[t.Name] {
			out = append(out, PromptBlock{Type: kind, ToolName: t.Name})
		}
	}
	return out
}
