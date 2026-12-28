package main

import (
	"encoding/json"
	"github.com/superduck-ai/open-managed-agents/internal/tooleval"
	"os"
	"path/filepath"
	"testing"
)

func TestReportMissingDoesNotPass(t *testing.T) {
	d := t.TempDir()
	if err := report(d); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(d, "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	var results struct {
		Total groupStats `json:"total"`
	}
	if err := json.Unmarshal(b, &results); err != nil || results.Total.N != 432 || results.Total.Valid != 0 {
		t.Fatal(results, err)
	}
}

func TestEvidence(t *testing.T) {
	var messages []message
	if err := json.Unmarshal([]byte(`[{"type":"agent.tool_result","tool_use_id":"a","content":[{"text":"No files found"}]},{"type":"agent.message","content":[{"text":"OK"}]},{"type":"span.model_request_end","model_usage":{"cache_read_input_tokens":9,"input_tokens":10,"output_tokens":2}}]`), &messages); err != nil {
		t.Fatal(err)
	}
	var r record
	r.extract(messages)
	if r.Tokens != 21 || len(r.Events) != 1 || !r.Events[0].Empty || r.Answer != "OK" {
		t.Fatal(r)
	}
}

func TestAllRules(t *testing.T) {
	ids := map[string]bool{}
	for _, suite := range []string{"contract", "selection", "arguments", "understanding", "recovery", "negative", "task"} {
		for _, item := range tooleval.Suite(suite) {
			b, err := json.Marshal(item.Rule)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok, err := tooleval.Parse(b); !ok || err != nil || ids[item.ID] {
				t.Fatal(item.ID, err)
			}
			ids[item.ID] = true
		}
	}
	if len(ids) != 432 {
		t.Fatal(len(ids))
	}
}
