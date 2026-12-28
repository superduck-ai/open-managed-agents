package codesessions

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/toolpolicy"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestBashOutputPolicyFallback(t *testing.T) {
	for _, v := range []string{"", "/tmp/tool-outputs/../bash_a", "/tmp/tool-outputs/bash_a\n", "/home/bash_a"} {
		if localBashFile(v) {
			t.Fatal(v)
		}
	}
	s := sandboxBashSummary{Status: "completed", OutputFile: "/tmp/tool-outputs/bash_1.log", StdoutBytes: 12, CombinedBase64: "eA=="}
	a := &recordingToolSpillAttachments{}
	st := NewFilestoreToolSpillStore(a, "w", "s", nil)
	if path, _, temporary := bashOutputReference(t.Context(), s, st, "s", "call"); path != s.OutputFile || !temporary || len(a.targets) != 0 {
		t.Fatal(path, temporary)
	}
	s.StdoutBytes = 1
	a.err = errors.New("storage failed")
	if path, _, temporary := bashOutputReference(t.Context(), s, st, "s", "call"); path != s.OutputFile || !temporary {
		t.Fatal(path, temporary)
	}
	s.OutputFile = "/mnt/user-data/tool_results/bash_2.log"
	a.err = nil
	if path, _, temporary := bashOutputReference(t.Context(), s, st, "s", "call"); path != s.OutputFile || temporary || len(a.targets) != 0 {
		t.Fatal(path, temporary, len(a.targets))
	}
	s.Status = "running"
	if path, _, temporary := bashOutputReference(t.Context(), s, st, "s", "call"); path != "" || temporary {
		t.Fatal(path, temporary)
	}
}

func TestBashOutputPolicyReference(t *testing.T) {
	full := "{\"ok\":true}"
	file := "/tmp/tool-outputs/bash_123.log"
	a := &recordingToolSpillAttachments{}
	store := NewFilestoreToolSpillStore(a, "w", "s", nil)
	s := sandboxBashSummary{Status: "completed", OutputFile: file, StdoutBytes: len(full)}
	call := db.SandboxToolCall{UUID: "call", ToolName: "bash"}
	preview := "start" + strings.Repeat("x", 5000) + "[full output in " + file + "]" + strings.Repeat("y", 5000) + "end"
	got := limitBashBody(t.Context(), call, s, preview, store, "s", 2048)
	if len(got) > 2048 || !strings.Contains(got, file) || !strings.Contains(got, localBashFallbackNotice) || !strings.HasPrefix(got, "start") || !strings.Contains(got, "end") || len(a.targets) != 0 {
		t.Fatal(got)
	}
	s.CombinedBase64 = base64.StdEncoding.EncodeToString([]byte(full))
	got = limitBashBody(t.Context(), call, s, preview, store, "s", 2048)
	if len(a.targets) != 1 || a.bodies["/tool_results/bash-call.json"] != full || !strings.Contains(got, "Full output saved to: /mnt/user-data/tool_results/bash-call.json") || !strings.Contains(got, "jq") || strings.Contains(got, file) || strings.Contains(got, localBashFallbackNotice) {
		t.Fatal(got)
	}
	a.err = errors.New("storage failed")
	got = limitBashBody(t.Context(), call, s, preview, store, "s", 2048)
	if !strings.Contains(got, file) || !strings.Contains(got, localBashFallbackNotice) {
		t.Fatal(got)
	}
	persisted := "/mnt/user-data/tool_results/bash_999.log"
	sPersisted := sandboxBashSummary{Status: "completed", OutputFile: persisted, StdoutBytes: len(full)}
	persistedPreview := "start\n[output truncated: full output in " + persisted + "]\nend"
	got = limitBashBody(t.Context(), call, sPersisted, persistedPreview, store, "s", 2048)
	if !strings.Contains(got, persisted) || strings.Contains(got, localBashFallbackNotice) {
		t.Fatal(got)
	}
}

func TestBatchReadContinuation(t *testing.T) {
	share := toolpolicy.BatchShare(2)
	if toolpolicy.BatchShare(1) != 0 || share != 24576 {
		t.Fatal(share)
	}
	text := "15\t" + strings.Repeat("x", 20000) + "\n16\t" + strings.Repeat("y", 20000)
	if got := pagedRead(text, share); !strings.HasSuffix(got, "start_line=15.]") || len(got) > share {
		t.Fatal(len(got))
	}
	if got := pagedRead(strings.Repeat("x", 40000), share); len(got) != 40000 {
		t.Fatal("lost long line")
	}
}

func TestManagerBudgetProjection(t *testing.T) {
	const path = "/tmp/tool-outputs/bash_13.log"
	const body = `line1\n[output truncated: full output in ` + path + `]\nline2`
	raw := []byte(`{"content":[{"type":"text","text":"` + body + `"}],"structuredContent":{"stdout":"tail","stderr":"","stdout_bytes":44100,"stderr_bytes":0,"status":"completed","duration_ms":44000,"output_file":"` + path + `","inline_bytes":30000,"preview_bytes":8192,"exit_code":0}}`)
	call := db.SandboxToolCall{UUID: "test", ToolName: "bash", State: "succeeded", Result: raw}
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	got := sandboxBudgetResult(t.Context(), call, nil, "session", 0, logger)
	if got.Failed || strings.Count(got.Text, path) != 1 || strings.Contains(got.Text, "tail") || !strings.Contains(got.Text, "[wall_time:") || !strings.Contains(got.Text, localBashFallbackNotice) {
		t.Fatal(got)
	}
	var record struct {
		Original int `json:"original_bytes"`
		Visible  int `json:"visible_bytes"`
		Preview  int `json:"preview_bytes"`
		Inline   int `json:"inline_bytes"`
	}
	if err := json.Unmarshal(logs.Bytes(), &record); err != nil || record.Original != 44100 || record.Visible != len(got.Text) || record.Preview != 8192 || record.Inline != 30000 || strings.Contains(logs.String(), path) || strings.Contains(logs.String(), "line1") {
		t.Fatal(logs.String())
	}
}
