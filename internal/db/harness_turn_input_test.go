package db

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

func TestHarnessTurnInputInlineJSON(t *testing.T) {
	limit := storage.EventPayloadThreshold - len(`{"text":""}`)
	for _, tc := range []struct {
		name    string
		message HarnessTurnMessage
		inline  bool
	}{
		{"nul", HarnessTurnMessage{Text: "a\x00b"}, false},
		{"metadata", HarnessTurnMessage{Text: "ok", Metadata: json.RawMessage(`{"key":"\u0000"}`)}, false},
		{"document and nul", HarnessTurnMessage{Blocks: []sessioncontract.HarnessUserContentBlock{{Type: "text", Text: "\x00"}, {Type: "document", AttachmentFileID: "file"}}}, false},
		{"embedded image", HarnessTurnMessage{Blocks: []sessioncontract.HarnessUserContentBlock{{Type: "image", Data: strings.Repeat("A", storage.EventPayloadThreshold)}}}, false},
		{"oversize", HarnessTurnMessage{Text: strings.Repeat("a", limit+1)}, false},
		{"limit", HarnessTurnMessage{Text: strings.Repeat("a", limit)}, true},
		{"literal", HarnessTurnMessage{Text: `a\u0000b`}, true},
		{"image ref", HarnessTurnMessage{Blocks: []sessioncontract.HarnessUserContentBlock{{Type: "image", AttachmentSHA256: "sha"}}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := tc.message.inlineJSON()
			if err != nil || (raw != nil) != tc.inline {
				t.Fatalf("size=%d err=%v", len(raw), err)
			}
		})
	}
	if _, err := (HarnessTurnMessage{Metadata: json.RawMessage("{")}).inlineJSON(); err == nil {
		t.Fatal("malformed metadata accepted")
	}
}
