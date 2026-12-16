package main

import (
	"os"
	"testing"
	"time"
)

func TestSandboxLossProfile(t *testing.T) {
	args := []string{"run", "--profile", "sandbox-loss"}
	for _, extra := range [][]string{{"--case", "F09"}, {"--strategy", "fixed"}, {"--rps", "6"}, {"--rounds", "1"}, {"--recovery-only"}} {
		if _, err := parse(append(args, extra...)); err == nil {
			t.Fatal(extra)
		}
	}
	s, err := parse(args)
	if err != nil || len(s.Tasks) != 6 || needsTools(s) || s.validate() == nil {
		t.Fatal(s, err)
	}
	now := time.Now()
	s.ConvergedAt = &now
	for _, p := range s.Tasks {
		proof := sandboxProof{UUID: p.ID, Attempt: 1, Effects: 1, Histories: 2, Retried: true, Conflict: true, NoReclaim: true, State: "succeeded"}
		switch {
		case p.sandboxLost():
			proof.State = "lost"
			proof.Killed = true
			proof.Late = true
		case p.workerCrash():
			proof.WorkerPID = 123
		default:
			proof.Discarded = true
		}
		for _, change := range []func(*sandboxProof){
			func(q *sandboxProof) { q.Attempt++ }, func(q *sandboxProof) { q.Effects++ }, func(q *sandboxProof) { q.NoReclaim = false }, func(q *sandboxProof) { q.Conflict = false }, func(q *sandboxProof) { q.Histories-- }, func(q *sandboxProof) { q.Late = !q.Late }, func(q *sandboxProof) { q.State = "running" }, func(q *sandboxProof) { q.Discarded = !q.Discarded },
		} {
			bad := proof
			change(&bad)
			if bad.valid(p) {
				t.Fatal(p.Fault, bad)
			}
		}
		s.Results = append(s.Results, outcome{ID: p.ID, Fault: p.Fault, Hit: true, Sandbox: &proof})
	}
	if err = s.validate(); err != nil {
		t.Fatal(err)
	}
}

func TestSandboxNoFalseSuccess(t *testing.T) {
	p := task("demo", "sandbox-write-crash", 1)
	events := []event{{ID: "use", Type: "agent.tool_use"}, {ID: "result", ToolUse: "use", Type: "agent.tool_result", Content: []block{{Type: "text", Text: "applied-demo"}}}}
	if checkSandboxEvents(p, events) == nil {
		t.Fatal("accepted false success")
	}
	events[1].Failed = true
	events[1].Content[0].Text = "Remote tool outcome is unknown."
	if checkSandboxEvents(p, append(events, events[1])) == nil {
		t.Fatal("accepted duplicate result")
	}
	if err := checkSandboxEvents(p, events); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for file, content := range map[string]string{"output": "demo", "ledger": "demo\ndemo\n"} {
		if err := os.WriteFile(dir+"/"+file, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if readEffect(dir, p) == nil {
		t.Fatal("missed duplicate overwrite")
	}
}
