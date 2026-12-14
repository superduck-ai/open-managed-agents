package tokenmeter

import (
	"strings"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

func TestEstimateUserMessageDocuments(t *testing.T) {
	inlineMsg := harness.UserMessage{
		Blocks: []harness.UserContentBlock{
			{
				Type:       "document",
				SourceType: "text",
				MediaType:  "text/plain",
				Title:      "notes",
				Context:    "v1",
				Data:       strings.Repeat("a", 400),
			},
		},
	}
	if got := EstimateMessage(inlineMsg); got < 100 {
		t.Fatalf("inline text document estimate = %d, want >= 100", got)
	}

	pdfMsg := harness.UserMessage{
		Blocks: []harness.UserContentBlock{
			{
				Type:             "document",
				SourceType:       "base64",
				MediaType:        "application/pdf",
				AttachmentFileID: "file_priv_1",
				SandboxPath:      "/mnt/session/uploads/message_attachments/sevt_1/0.pdf",
				SizeBytes:        1 << 20,
			},
		},
	}
	node := analyzeMessage(pdfMsg)
	if len(node.files) != 1 || node.files[0].FileID != "file_priv_1" {
		t.Fatalf("expected 1 file occurrence with attachment id, got %+v", node.files)
	}
	if node.heuristicTokens <= 0 || node.heuristicTokens > 500 {
		t.Fatalf("pdf reference estimate = %d, expected bounded reference token count", node.heuristicTokens)
	}
}
