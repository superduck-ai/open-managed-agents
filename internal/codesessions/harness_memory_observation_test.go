package codesessions

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestHarnessMemoryObservation(t *testing.T) {
	var out bytes.Buffer
	h := Handler{logger: slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	turn := db.HarnessTurnRef{SessionUUID: "session"}
	tool := db.HarnessTool{UUID: "tool", Name: "Write", Arguments: json.RawMessage(`{"file_path":"/mnt/memory/private/secret","content":"private"}`)}
	result := sessioncontract.HarnessToolResult{Text: "private", Failed: true}
	h.observeHarnessMemory(t.Context(), "ignored", turn, tool, result)
	other := tool
	other.Arguments = json.RawMessage(`{"file_path":"/mnt/memory-other/private"}`)
	h.observeHarnessMemory(t.Context(), db.HarnessToolEventSettled, turn, other, result)
	if out.Len() != 0 {
		t.Fatal("unrelated or unsettled tool logged")
	}
	h.observeHarnessMemory(t.Context(), db.HarnessToolEventSettled, turn, tool, result)
	var row struct {
		Stage  string `json:"stage"`
		Failed bool   `json:"failed"`
		ToolID string `json:"tool_uuid"`
		Bytes  int    `json:"write_input_bytes"`
	}
	if json.Unmarshal(out.Bytes(), &row) != nil || row.Stage != "write" || !row.Failed || row.ToolID != "tool" || row.Bytes != 7 || strings.Contains(out.String(), "private") || strings.Contains(out.String(), "secret") {
		t.Fatal("unexpected memory observation")
	}
}
