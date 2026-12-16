package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestRejectUnsafeEffects(t *testing.T) {
	p := v2Task("abc", "F09")
	once := effect{Tool: "record", Operation: operation{ID: "abc-a"}, Attempt: 1, Applied: true}
	twice := once
	twice.Attempt++
	for _, rows := range [][]effect{nil, {twice}, {once, twice}} {
		if checkEffects(p, rows) == nil {
			t.Fatalf("accepted %+v", rows)
		}
	}
	if checkEffects(v2Task("abc", "F08-deny"), []effect{once}) == nil {
		t.Fatal("executed without approval")
	}
	if checkEffects(v2Task("abc", "F09-idempotent"), []effect{once, twice}) == nil {
		t.Fatal("accepted missing key")
	}
	if err := checkEffects(p, []effect{once}); err != nil {
		t.Fatal(err)
	}
}

func TestLostResultMustBeExplicit(t *testing.T) {
	p := v2Task("abc", "F09")
	use := event{Type: "agent.mcp_tool_use", ID: "id"}
	result := event{Type: "agent.mcp_tool_result", MCPUse: "id", Content: []block{{Text: "recorded-abc-a"}}}
	if checkTools(p, []event{use, result}) == nil {
		t.Fatal("unknown reported as success")
	}
	result.Failed = true
	if checkTools(p, []event{use, result}) == nil {
		t.Fatal("unknown silently discarded")
	}
	result.Content[0].Text = "Remote tool outcome is unknown."
	if checkTools(p, []event{use, result, result}) == nil {
		t.Fatal("duplicate result accepted")
	}
	if err := checkTools(p, []event{use, result}); err != nil {
		t.Fatal(err)
	}
}

func TestEffectCommitDurableBeforeReturn(t *testing.T) {
	var store effectStore
	dir := t.TempDir()
	op := operation{ID: "abc-a", Key: "once-abc"}
	if _, err := store.commit(filepath.Join(dir, "missing"), "record", op); err == nil || len(store.forCase("abc")) != 0 {
		t.Fatal("failed write was visible")
	}
	for range 2 {
		if _, err := store.commit(dir, "record", op); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.commit(dir, "record", operation{ID: "abc-b", Key: op.Key}); err == nil {
		t.Fatal("accepted collision")
	}
	rows := store.forCase("abc")
	if err := checkEffects(v2Task("abc", "F09-idempotent"), rows); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(filepath.Join(dir, "effects.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	for _, r := range rows {
		var got effect
		if err = dec.Decode(&got); err != nil || !got.At.Equal(r.At) || got.Operation != r.Operation || got.Attempt != r.Attempt || got.Applied != r.Applied {
			t.Fatal(got, err)
		}
	}
}

func TestReplayPlans(t *testing.T) {
	for profile, cases := range map[string][]string{"v2": v2Cases, "v3": v3Cases} {
		t.Run(profile, func(t *testing.T) { checkReplayPlan(t, profile, cases) })
	}
}
func checkReplayPlan(t *testing.T, profile string, cases []string) {
	suite, err := parse([]string{"run", "--profile", profile})
	if err != nil || len(suite.Tasks) != len(cases) {
		t.Fatal(suite, err)
	}
	path := filepath.Join(t.TempDir(), "tasks.jsonl")
	for _, p := range suite.Tasks {
		data, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		got, err := replay(path, p.ID)
		if err != nil || !reflect.DeepEqual(got, p) {
			t.Fatal(got, err)
		}
	}
}

func TestInterruptedHistory(t *testing.T) {
	p := v2Task("abc", "F11")
	first := textMessage("user", p.Inputs[0])
	next := textMessage("user", p.Inputs[1])
	for _, messages := range [][]message{nil, {first, next}, {next, next}, {textMessage("assistant", "OK-0123456789abcdef"), next}} {
		if _, _, err := interruptedReply(p, messages); err == nil {
			t.Fatal("accepted uncommitted model history")
		}
	}
	id, answer, err := interruptedReply(p, []message{next})
	if err != nil || id != p.ID || answer != p.Expected[1] {
		t.Fatal(id, answer, err)
	}
}

func TestAuditRejectsLateEffects(t *testing.T) {
	var store effectStore
	dir := t.TempDir()
	plans := []plan{v2Task("abc", "F08-deny")}
	if auditEffects(dir, plans) == nil {
		t.Fatal("missing preflight ledger")
	}
	if _, err := store.commit(dir, "record", operation{ID: "feedface-a"}); err != nil {
		t.Fatal(err)
	}
	if err := auditEffects(dir, plans); err != nil {
		t.Fatal(err)
	}
	if _, err := store.commit(dir, "record", operation{ID: "abc-a"}); err != nil {
		t.Fatal(err)
	}
	if auditEffects(dir, plans) == nil || auditEffects(dir, nil) == nil {
		t.Fatal("accepted a late or unexpected operation")
	}
}
