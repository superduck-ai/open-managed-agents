package fantasy

import (
	"encoding/json"
	"strings"
	"testing"

	fantasysdk "charm.land/fantasy"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

func TestFantasyUserMessageDocuments(t *testing.T) {
	msg, err := fantasyUserMessage(harness.UserMessage{
		Blocks: []harness.UserContentBlock{
			{
				Type:       "document",
				SourceType: "text",
				MediaType:  "text/plain",
				Title:      "spec",
				Context:    "draft",
				Data:       "code=42",
			},
			{
				Type:             "document",
				SourceType:       "file",
				MediaType:        "application/pdf",
				Title:            "report",
				Context:          "quarterly",
				AttachmentFileID: "file_priv_1",
				SandboxPath:      "/mnt/session/uploads/message_attachments/sevt_1/1.pdf",
				SizeBytes:        512,
			},
			{
				Type:              "document",
				SourceType:        "file",
				UnavailableReason: "the referenced file was not found",
			},
		},
	})
	if err != nil {
		t.Fatalf("fantasyUserMessage() error = %v", err)
	}
	if len(msg.Content) != 3 {
		t.Fatalf("len(msg.Content) = %d, want 3", len(msg.Content))
	}
	textPart, ok := msg.Content[0].(fantasysdk.TextPart)
	if !ok {
		t.Fatalf("part[0] type = %T, want TextPart", msg.Content[0])
	}
	var decoded inlineDocumentPayload
	if err := json.Unmarshal([]byte(textPart.Text), &decoded); err != nil {
		t.Fatalf("unmarshal inline document JSON: %v", err)
	}
	if decoded.Type != "document" || decoded.Title != "spec" || decoded.Context != "draft" || decoded.Content != "code=42" {
		t.Fatalf("decoded = %+v", decoded)
	}

	pdfPart, ok := msg.Content[1].(fantasysdk.TextPart)
	if !ok {
		t.Fatalf("part[1] type = %T, want TextPart", msg.Content[1])
	}
	if !strings.Contains(pdfPart.Text, "/mnt/session/uploads/message_attachments/sevt_1/1.pdf") || !strings.Contains(pdfPart.Text, `title: "report"`) {
		t.Fatalf("unexpected pdf projection text: %q", pdfPart.Text)
	}

	unavailPart, ok := msg.Content[2].(fantasysdk.TextPart)
	if !ok {
		t.Fatalf("part[2] type = %T, want TextPart", msg.Content[2])
	}
	if !strings.Contains(unavailPart.Text, "unavailable: the referenced file was not found") {
		t.Fatalf("unexpected unavailable projection text: %q", unavailPart.Text)
	}
}
