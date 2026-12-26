package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	h "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
)

func TestRejectIncomplete(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bad")
	if err := os.WriteFile(p, []byte(`{"entry_seq":2,"entry_kind":"tool/result"}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{`[[""]]`, `[["fact"]]`} {
		var out bytes.Buffer
		if run([]string{"-writer", p, "-reader", p}, strings.NewReader(input), &out) == nil || out.Len() != 0 {
			t.Fatal("invalid input produced a report")
		}
	}
}

func export(t *testing.T, name string, messages ...h.Message) string {
	t.Helper()
	var buf bytes.Buffer
	for i, msg := range messages {
		data, err := (persistence.JSONMessageCodec{}).EncodeMessage(msg)
		if err != nil {
			t.Fatal(err)
		}
		rec := record{Seq: i + 1, Kind: string(persistence.MessageKind(msg)), Data: data}
		if err := json.NewEncoder(&buf).Encode(rec); err != nil {
			t.Fatal(err)
		}
	}
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestEvidenceStages(t *testing.T) {
	write := h.NewAssistantMessage([]h.AssistantBlock{
		h.ToolCallAssistantBlock(h.ToolCall{ID: "a", Name: "edit", Arguments: `{"file_path":"/mnt/memory/demo/file","old_string":"alpha","new_string":"bravo charlie delta"}`}),
	})
	write.Source = h.ModelSource("test/model")
	writer := export(t, "writer", h.NewUserMessage("alpha bravo charlie delta", nil), write, h.ToolResult{CallID: "a", Text: "updated"})
	read := h.NewAssistantMessage([]h.AssistantBlock{
		h.ToolCallAssistantBlock(h.ToolCall{ID: "a", Name: "read", Arguments: `{"file_path":"/mnt/memory/demo/file"}`}),
		h.ToolCallAssistantBlock(h.ToolCall{ID: "b", Name: "grep", Arguments: `{"path":"/mnt/memory/demo","output_mode":"content"}`}),
		h.ToolCallAssistantBlock(h.ToolCall{ID: "c", Name: "glob", Arguments: `{"path":"/mnt/memory/demo","pattern":"*"}`}),
	})
	read.Source = h.ModelSource("test/model")
	reader := export(t, "reader", h.NewUserMessage("charlie", nil), read,
		h.ToolResult{CallID: "c", Text: "charlie"},
		h.ToolResult{CallID: "b", Text: "charlie", Failed: true},
		h.ToolResult{CallID: "a", Text: "DELTA"})
	snap := filepath.Join(t.TempDir(), "snapshot")
	if err := os.WriteFile(snap, []byte(`["charlie delta"]`), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"-writer", writer, "-reader", reader, "-verdict", "fail"}
	for _, withSnapshot := range []bool{false, true} {
		if withSnapshot {
			args = append(args, "-snapshot", snap)
		}
		var out bytes.Buffer
		if err := run(args, strings.NewReader(`[["alpha"],["bravo"],["charlie"],["alternative","delta"]] `), &out); err != nil {
			t.Fatal(err)
		}
		var r report
		if json.Unmarshal(out.Bytes(), &r) != nil || len(r.Evidence) != 4 || r.Reader.Failed != 1 || r.Reader.Searches != 2 || strings.Contains(out.String(), "charlie") {
			t.Fatal(out.String())
		}
		want := []string{"no_write_or_snapshot_match", "written_without_snapshot_match", "retained_without_retrieval_match", "retrieved_with_wrong_answer"}
		for i, e := range r.Evidence {
			if !withSnapshot && i < 3 {
				want[i] = "retention_unknown"
			}
			if e.Stage != want[i] {
				t.Fatalf("evidence %d: got %s, want %s", i, e.Stage, want[i])
			}
		}
	}
}
