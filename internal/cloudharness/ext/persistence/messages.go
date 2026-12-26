package persistence

import (
	"encoding/json"
	"fmt"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"strings"
)

type userSource struct {
	RepeatLevel     harness.RepeatLevel           `json:"repeatLevel,omitempty"`
	SenderSessionID string                        `json:"senderSessionId,omitempty"`
	Kind            string                        `json:"kind"`
	Name            string                        `json:"name,omitempty"`
	Form            string                        `json:"form,omitempty"`
	SampledAtMs     int64                         `json:"sampledAtMs,omitempty"`
	Update          bool                          `json:"update,omitempty"`
	Incomplete      bool                          `json:"incomplete,omitempty"`
	CompactionID    string                        `json:"compactionId,omitempty"`
	SourceCommandID string                        `json:"sourceCommandId,omitempty"`
	Entries         []harness.SkillCatalogEntry   `json:"entries,omitempty"`
	MCPServers      []harness.MCPInstructionEntry `json:"mcpServers,omitempty"`
	Sections        []harness.ContextSection      `json:"sections,omitempty"`
}

type storedUser struct {
	SurfaceOp string             `json:"surfaceOp"`
	Role      string             `json:"role"`
	Source    *userSource        `json:"source"`
	Content   []replacementBlock `json:"content"`
	InputText *string            `json:"inputText,omitempty"`
}

func storeUser(v harness.UserMessage) storedUser {
	m := storedUser{SurfaceOp: "append", Role: "user", Source: (*userSource)(v.Source)}
	if len(v.Blocks) == 0 {
		m.Content = []replacementBlock{{Type: "text", Text: &v.Text}}
		return m
	}
	for _, b := range v.Blocks {
		item := replacementBlock{Type: b.Type}
		if b.Type == "text" {
			item.Text = new(b.Text)
			b.Text = ""
		}
		if b.Type == "image" && b.AttachmentSHA256 != "" {
			item.Attachment = &replacementAttachment{b.AttachmentSHA256, b.MediaType, b.SizeBytes, b.Width, b.Height}
			b.AttachmentSHA256, b.MediaType, b.SizeBytes, b.Width, b.Height = "", "", 0, 0, 0
		}
		b.Type = ""
		if item.Attachment != nil && b == (harness.UserContentBlock{SourceType: "base64"}) {
			item.Input = nil
		} else if b != (harness.UserContentBlock{}) || item.Attachment != nil {
			item.Input = &b
		}
		m.Content = append(m.Content, item)
	}
	if v.Text != userText(v.Blocks) || len(v.Blocks) == 1 && v.Blocks[0].Type == "text" {
		m.InputText = &v.Text
	}
	return m
}

func userText(blocks []harness.UserContentBlock) string {
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func readUser(raw []byte) (harness.Message, error) {
	var m storedUser
	if err := decodeStrictJSON(raw, &m); err != nil {
		return nil, err
	}
	if m.SurfaceOp != "append" || m.Role != "user" || len(m.Content) == 0 {
		return nil, harness.ErrInvalidMessage
	}
	v := harness.UserMessage{Source: (*harness.UserMessageSource)(m.Source)}
	for _, item := range m.Content {
		var b harness.UserContentBlock
		if item.Input != nil {
			b = *item.Input
		}
		if b.Type != "" || item.Offloaded || (item.Type == "text") != (item.Text != nil) {
			return nil, harness.ErrInvalidMessage
		}
		b.Type = item.Type
		if item.Text != nil {
			b.Text = *item.Text
		}
		if a := item.Attachment; a != nil {
			if b.Type != "image" || a.ID == "" || a.MediaType == "" {
				return nil, harness.ErrInvalidMessage
			}
			if item.Input == nil {
				b.SourceType = "base64"
			}
			b.AttachmentSHA256, b.MediaType, b.SizeBytes, b.Width, b.Height = a.ID, a.MediaType, a.Bytes, a.Width, a.Height
		} else if item.Type != "text" && item.Input == nil {
			return nil, harness.ErrInvalidMessage
		}
		v.Blocks = append(v.Blocks, b)
	}
	v.Text = userText(v.Blocks)
	if m.InputText != nil {
		v.Text = *m.InputText
	} else if len(v.Blocks) == 1 && v.Blocks[0].Type == "text" {
		v.Blocks = nil
	}
	return v, nil
}

type eventPosition struct {
	Turn *int `json:"turn"`
	Step *int `json:"step"`
}

func position(f harness.EventFacts) eventPosition { return eventPosition{&f.Turn, &f.Step} }
func (p eventPosition) read(f *harness.EventFacts) error {
	if p.Turn == nil || p.Step == nil || *p.Turn < 0 || *p.Step < 0 {
		return harness.ErrInvalidMessage
	}
	f.Turn, f.Step = *p.Turn, *p.Step
	return nil
}

type storedPrompt struct {
	SurfaceOp       json.RawMessage `json:"surfaceOp"`
	SourceEventSeqs []int64         `json:"sourceEventSeqs,omitempty"`
	eventPosition
	Message   harness.PromptChange `json:"message"`
	HeaderSeq int64                `json:"headerSeq,omitempty"`
}

type storedAssistant struct {
	SurfaceOp string `json:"surfaceOp"`
	eventPosition
	Message     assistantBody          `json:"message"`
	Stream      []harness.StreamRecord `json:"stream"`
	Usage       *harness.SummaryUsage  `json:"usage,omitempty"`
	Interrupted bool                   `json:"interrupted,omitempty"`
}

type assistantBody struct {
	Role    string             `json:"role"`
	Source  assistantSource    `json:"source"`
	Content []assistantContent `json:"content"`
}

type assistantSource struct {
	harness.ModelMessageSource
	Replay map[int]harness.ReasoningBlock `json:"replayState,omitempty"`
}

type assistantContent struct {
	Type      string             `json:"type"`
	Text      *string            `json:"text,omitempty"`
	ID        harness.ToolCallID `json:"id,omitempty"`
	Name      string             `json:"name,omitempty"`
	Arguments *string            `json:"arguments,omitempty"`
}

func storeAssistant(v harness.AssistantMessage, f harness.EventFacts) storedAssistant {
	m := assistantBody{Role: "assistant", Source: assistantSource{*v.Source, make(map[int]harness.ReasoningBlock)}}
	for i, b := range v.Blocks {
		c := assistantContent{Type: b.Type}
		switch b.Type {
		case "text":
			c.Text = &b.Text
		case "reasoning":
			c.Text = &b.Reasoning.Text
			state := *b.Reasoning
			state.Text = ""
			if state != (harness.ReasoningBlock{}) {
				m.Source.Replay[i] = state
			}
		case harness.AssistantBlockTypeToolCall:
			c.Type, c.ID, c.Name, c.Arguments = "tool-call", b.Call.ID, b.Call.Name, &b.Call.Arguments
		}
		m.Content = append(m.Content, c)
	}
	if f.Stream == nil {
		f.Stream = []harness.StreamRecord{}
	}
	return storedAssistant{"append", position(f), m, f.Stream, f.Usage, v.Interrupted}
}

func readAssistant(raw []byte, f *harness.EventFacts) (harness.Message, error) {
	var a storedAssistant
	if err := decodeStrictJSON(raw, &a); err != nil {
		return nil, err
	}
	if !validStream(a.Stream) || a.SurfaceOp != "append" || a.Stream == nil || a.Message.Role != "assistant" || a.read(f) != nil {
		return nil, harness.ErrInvalidMessage
	}
	f.Stream, f.Usage = a.Stream, a.Usage
	v := harness.AssistantMessage{Source: &a.Message.Source.ModelMessageSource, Interrupted: a.Interrupted}
	replay := a.Message.Source.Replay
	for i, c := range a.Message.Content {
		var b harness.AssistantBlock
		if c.Type == "tool-call" {
			if c.Arguments == nil || c.Text != nil {
				return nil, harness.ErrInvalidMessage
			}
			b = harness.ToolCallAssistantBlock(harness.ToolCall{ID: c.ID, Name: c.Name, Arguments: *c.Arguments})
		} else {
			if c.Text == nil || c.ID != "" || c.Name != "" || c.Arguments != nil {
				return nil, harness.ErrInvalidMessage
			}
			switch c.Type {
			case "text":
				b = harness.TextAssistantBlock(*c.Text)
			case "reasoning":
				r := replay[i]
				delete(replay, i)
				r.Text = *c.Text
				b = harness.ReasoningAssistantBlock(r)
			default:
				return nil, harness.ErrInvalidMessage
			}
		}
		v.Blocks = append(v.Blocks, b)
	}
	if len(replay) != 0 {
		return nil, harness.ErrInvalidMessage
	}
	return v, nil
}

func MessageKind(msg harness.Message) harness.EntryKind {
	switch m := msg.(type) {
	case harness.PromptChange:
		return harness.EntryKind(m.Role + "/message")
	case harness.UserMessage:
		return "user/message"
	case harness.AssistantMessage:
		return "assistant/message"
	case harness.ToolResult:
		return "tool/result"
	case harness.RequestHeader:
		return "request/header"
	default:
		return "extension"
	}
}

func StorageKind(e harness.SequencedEntry) harness.EntryKind {
	if e.Kind == harness.EntryKindMessage {
		return MessageKind(e.Message)
	}
	return e.Kind
}

func DecodeRecord(codec MessageCodec, kind harness.EntryKind, raw []byte) (harness.SequencedEntry, error) {
	var out harness.SequencedEntry
	switch kind {
	case "user/message", "tool/result":
		var env struct {
			SurfaceOp json.RawMessage `json:"surfaceOp"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return out, err
		}
		if len(env.SurfaceOp) > 0 && env.SurfaceOp[0] == '{' {
			return DecodeEntryPayload(codec, kind, raw)
		}
	case "system/message", "developer/message", "assistant/message", "request/header", "extension":
	case harness.EntryKindMessage:
		return out, harness.ErrInvalidEntryPayload
	default:
		return DecodeEntryPayload(codec, kind, raw)
	}
	out.Kind = harness.EntryKindMessage
	msg, err := decodeMessage(raw, &out.Facts)
	if err != nil {
		return out, fmt.Errorf("%w: %w", harness.ErrInvalidEntryPayload, err)
	}
	if MessageKind(msg) != kind {
		return out, harness.ErrInvalidEntryPayload
	}
	out.Message = msg
	return out, nil
}

func validStream(records []harness.StreamRecord) bool {
	for _, r := range records {
		if r.Index < 0 || r.Time < 0 || r.DT == nil {
			return false
		}
		switch r.Type {
		case "text-chunks", "reasoning-chunks":
			if r.ID != "" || r.Name != "" || r.Args != nil || len(r.Texts) != len(r.DT)+1 {
				return false
			}
		case "tool-call-chunks":
			if r.ID == "" || r.Texts != nil || len(r.Args) != len(r.DT)+1 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func storePrompt(p harness.PromptChange, f harness.EventFacts) (storedPrompt, error) {
	v := storedPrompt{SurfaceOp: json.RawMessage(`"append"`), eventPosition: position(f), Message: p, HeaderSeq: p.HeaderSeq}
	if p.Replaces == 0 {
		return v, nil
	}
	v.SourceEventSeqs = []int64{p.Replaces}
	op, err := json.Marshal(harness.ReplaceOp{Op: "replace", Start: p.Replaces, End: p.Replaces})
	v.SurfaceOp = op
	return v, err
}

func readPrompt(raw []byte, f *harness.EventFacts) (harness.Message, error) {
	var v storedPrompt
	if err := decodeStrictJSON(raw, &v); err != nil {
		return nil, err
	}
	if v.read(f) != nil {
		return nil, harness.ErrInvalidMessage
	}
	p := v.Message
	p.HeaderSeq = v.HeaderSeq
	if string(v.SurfaceOp) == `"append"` {
		if len(v.SourceEventSeqs) != 0 {
			return nil, harness.ErrInvalidMessage
		}
	} else {
		var op harness.ReplaceOp
		if decodeStrictJSON(v.SurfaceOp, &op) != nil || op.Op != "replace" || op.Start <= 0 || op.Start != op.End || len(v.SourceEventSeqs) != 1 || v.SourceEventSeqs[0] != op.Start {
			return nil, harness.ErrInvalidMessage
		}
		p.Replaces = op.Start
	}
	return p, nil
}

type storedRequestHeaderData struct {
	Header     *epochHeader                `json:"header"`
	Reason     harness.RequestHeaderReason `json:"reason"`
	Digest     string                      `json:"digest"`
	SystemText string                      `json:"systemText,omitempty"`
	SystemHead int64                       `json:"systemHeadSeq,omitempty"`
}

type epochHeader struct {
	Config harness.RequestModelConfig `json:"config"`
	Tools  []headerTool               `json:"tools,omitempty"`
}

type headerTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"parameters"`
}

func storeHeader(h harness.RequestHeader) storedRequestHeaderData {
	v := storedRequestHeaderData{Header: &epochHeader{Config: h.Config}, Reason: h.Reason, Digest: h.Digest, SystemText: h.System, SystemHead: h.SystemHead}
	if v.Reason == harness.RequestHeaderReasonCompaction {
		v.Reason = "resume"
	}
	for _, t := range h.Tools {
		v.Header.Tools = append(v.Header.Tools, headerTool(t))
	}
	return v
}
func readHeader(raw []byte) (harness.Message, error) {
	var v storedRequestHeaderData
	if err := decodeStrictJSON(raw, &v); err != nil {
		return nil, err
	}
	if v.Header == nil || v.SystemHead < 0 || v.Reason == harness.RequestHeaderReasonCompaction {
		return nil, harness.ErrInvalidMessage
	}
	h := harness.RequestHeader{Reason: v.Reason, Digest: v.Digest, System: v.SystemText, SystemHead: v.SystemHead, Config: v.Header.Config}
	if v.Reason == "resume" {
		h.Reason = harness.RequestHeaderReasonCompaction
	}
	for _, t := range v.Header.Tools {
		if string(t.InputSchema) == "null" {
			t.InputSchema = nil
		}
		h.Tools = append(h.Tools, harness.ToolSchema(t))
	}
	return h, nil
}
