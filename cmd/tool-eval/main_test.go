package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/tooleval"
)

func TestWorkspaceGate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "fixture")
	if err := fixture(dir); err != nil {
		t.Fatal(err)
	}
	if err := fixture(dir); err == nil {
		t.Fatal("replaced existing workspace")
	}
	check := func(want bool) {
		t.Helper()
		ok, err := verify("task-edit-01", dir)
		if err != nil || ok != want {
			t.Fatalf("verify = %v, %v", ok, err)
		}
	}
	check(false)
	if err := os.WriteFile(filepath.Join(dir, "config.ini"), []byte("[dev]\nport=8080\n[prod]\nport=9091\n"), 0600); err != nil {
		t.Fatal(err)
	}
	check(true)
	if err := os.WriteFile(filepath.Join(dir, "other"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	check(false)
}

func TestCLIComparison(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "trial.json")
	var paths []string
	for _, answer := range []string{"wrong", "row-0001"} {
		data := `[{"id":"arguments-read-00","execution_runtime":"cloud_harness","answer":"` + answer + `","events":[{"type":"agent.tool_use","id":"u","name":"read","input":{"file_path":"/tmp/oma-eval/rows.txt","end_line":1,"start_line":0}},{"type":"agent.tool_result","tool_use_id":"u","is_error":false}]}]`
		if err := os.WriteFile(input, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		err := run([]string{"score", input}, &out)
		if (err == nil) != (answer == "row-0001") {
			t.Fatalf("%s %v", out.String(), err)
		}
		dest := filepath.Join(dir, answer+".json")
		if err = os.WriteFile(dest, out.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, dest)
	}
	var out bytes.Buffer
	if err := run(append([]string{"compare"}, paths...), &out); err != nil || !bytes.Contains(out.Bytes(), []byte("arguments-read-00")) {
		t.Fatal(out.String(), err)
	}
}

func TestHarborVerifier(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "fixture")
	if err := fixture(dir); err != nil {
		t.Fatal(err)
	}
	for _, answer := range []string{"row-0001\n", "row-0001"} {
		if err := os.WriteFile(filepath.Join(dir, "answer.txt"), []byte(answer), 0600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := run([]string{"harbor-verify", "task-read-00", dir}, &out); err != nil {
			t.Fatal(err)
		}
		var reward map[string]int
		if json.Unmarshal(out.Bytes(), &reward) != nil || (reward["reward"] == 1) != (answer == "row-0001") {
			t.Fatal(out.String())
		}
	}
}

func TestExports(t *testing.T) {
	for name, count := range map[string]int{"contract": 120, "recovery": 60, "understanding": 30, "selection": 60, "arguments": 60, "smoke": 24, "task": 90, "negative": 12} {
		var out bytes.Buffer
		if err := run([]string{"export", name}, &out); err != nil {
			t.Fatal(err)
		}
		var dataset struct {
			Cases []tooleval.Case `json:"cases"`
		}
		if err := json.Unmarshal(out.Bytes(), &dataset); err != nil || len(dataset.Cases) != count {
			t.Fatal(name, err)
		}
	}
}
