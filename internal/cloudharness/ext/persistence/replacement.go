package persistence

import (
	"encoding/json"
	"fmt"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

type storedReplacement struct {
	harness.Replacement
	storedTool
	MessageID string `json:"message_id"`
}
type storedTool struct {
	eventPosition
	Message replacementMessage   `json:"message"`
	Error   *harness.ToolFailure `json:"error,omitempty"`
	Meta    json.RawMessage      `json:"meta,omitempty"`
}
type appendedTool struct {
	SurfaceOp       string  `json:"surfaceOp"`
	SourceEventSeqs []int64 `json:"sourceEventSeqs,omitempty"`
	storedTool
}

type replacementMessage struct {
	Role    string             `json:"role"`
	Source  replacementSource  `json:"source"`
	CallID  harness.ToolCallID `json:"toolCallId"`
	IsError *bool              `json:"isError"`
	Content []replacementBlock `json:"content"`
}

type replacementSource struct {
	Kind   string             `json:"kind"`
	CallID harness.ToolCallID `json:"callId"`
}

type replacementBlock struct {
	Type       string                    `json:"type"`
	Input      *harness.UserContentBlock `json:"input,omitempty"`
	Text       *string                   `json:"text,omitempty"`
	Offloaded  bool                      `json:"offloaded,omitempty"`
	Attachment *replacementAttachment    `json:"attachment,omitempty"`
}

type replacementAttachment struct {
	ID        string `json:"attachmentId"`
	MediaType string `json:"mediaType"`
	Bytes     int64  `json:"bytes"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
}

func encodeToolReplacement(r *harness.ToolReplacement) (string, error) {
	tool, err := storeTool(r.Result, r.Facts)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(storedReplacement{r.Replacement, tool, r.MessageID})
	return string(raw), err
}
func storeTool(v harness.ToolResult, f harness.EventFacts) (storedTool, error) {
	message := replacementMessage{Role: "tool", Source: replacementSource{Kind: v.Source().Kind, CallID: v.CallID}, CallID: v.CallID, IsError: &v.Failed, Content: []replacementBlock{{Type: "text", Text: &v.Text}}}
	for i := range v.Media {
		media := v.Media[i]
		if media.AttachmentSHA256 == "" || media.Data != "" {
			return storedTool{}, harness.ErrInvalidEntryPayload
		}
		message.Content = append(message.Content, replacementBlock{Type: "image", Offloaded: media.Offloaded, Attachment: &replacementAttachment{media.AttachmentSHA256, media.MediaType, media.SizeBytes, media.Width, media.Height}})
	}
	t := storedTool{position(f), message, f.Error, f.Meta}
	if !t.validError() {
		return storedTool{}, harness.ErrInvalidMessage
	}
	return t, nil
}
func (t storedTool) validError() bool {
	return t.Error == nil || t.Message.IsError != nil && *t.Message.IsError && t.Error.Name != "" && t.Error.Code != ""
}

func decodeToolReplacement(raw []byte) (*harness.ToolReplacement, error) {
	var r storedReplacement
	if err := decodeStrictJSON(raw, &r); err != nil {
		return nil, fmt.Errorf("%w: %v", harness.ErrInvalidEntryPayload, err)
	}
	var f harness.EventFacts
	result, err := r.result(&f)
	if err != nil || result.Text == "" {
		return nil, harness.ErrInvalidEntryPayload
	}
	return &harness.ToolReplacement{Replacement: r.Replacement, MessageID: r.MessageID, Result: *result, Facts: f}, nil
}
func (t storedTool) result(f *harness.EventFacts) (*harness.ToolResult, error) {
	if t.read(f) != nil || !t.validError() {
		return nil, harness.ErrInvalidEntryPayload
	}
	f.Meta, f.Error = t.Meta, t.Error
	m := t.Message
	if m.Role != "tool" || m.Source.Kind != "tool" || m.Source.CallID != m.CallID || m.IsError == nil || len(m.Content) == 0 || m.Content[0].Type != "text" || m.Content[0].Text == nil || m.Content[0].Input != nil || m.Content[0].Offloaded || m.Content[0].Attachment != nil {
		return nil, harness.ErrInvalidEntryPayload
	}
	result := harness.ToolResult{CallID: m.CallID, Text: *m.Content[0].Text, Failed: *m.IsError}
	for _, block := range m.Content[1:] {
		if block.Type != "image" || block.Attachment == nil || block.Text != nil || block.Input != nil {
			return nil, harness.ErrInvalidEntryPayload
		}
		a := block.Attachment
		if a.ID == "" || a.MediaType == "" {
			return nil, harness.ErrInvalidEntryPayload
		}
		result.Media = append(result.Media, harness.ToolMedia{AttachmentSHA256: a.ID, MediaType: a.MediaType, SizeBytes: a.Bytes, Width: a.Width, Height: a.Height, Offloaded: block.Offloaded})
	}
	return &result, nil
}
