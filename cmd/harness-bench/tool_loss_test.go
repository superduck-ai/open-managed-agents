package main

import (
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestToolLossProfile(t *testing.T) {
	args := []string{"run", "--profile", "tool-loss"}
	for _, extra := range [][]string{{"--case", "F09"}, {"--strategy", "fixed"}, {"--rps", "6"}, {"--rounds", "1"}, {"--recovery-only"}} {
		if _, err := parse(append(args, extra...)); err == nil {
			t.Fatal(extra)
		}
	}
	s, err := parse(args)
	if err != nil || len(s.Tasks) != 5 || !needsTools(s) || s.validate() == nil {
		t.Fatal(s, err)
	}
	for i, p := range s.Tasks {
		if !isTool(p.Fault) || p.Fault != toolLossCases[i] || p.Turns != 1 {
			t.Fatal(p)
		}
	}
}

func TestToolLossEvidence(t *testing.T) {
	now := time.Now()
	p := toolLossProof{ToolUUID: "uuid", PID: 1, AppliedAt: now, FaultAt: now.Add(time.Second), StateAtKill: db.HarnessMCPCallStateRunning, FinalState: db.HarnessMCPCallStateLost, Attempts: 1, Applied: 1}
	if p.valid("tool-after-save") || p.valid("F09-idempotent") || p.valid("tool-disconnect") {
		t.Fatal(p)
	}
	if !p.valid("tool-before-save") || !p.valid("F09") {
		t.Fatal(p)
	}
	p.Attempts = 2
	p.Applied = 2
	if p.valid("F09-idempotent") {
		t.Fatal("duplicate write accepted")
	}
	p.Applied = 1
	if !p.valid("F09-idempotent") {
		t.Fatal(p)
	}
	p.Attempts = 1
	p.StateAtKill = ""
	p.FinalState = db.HarnessMCPCallStateConnectionFailed
	if !p.valid("tool-disconnect") {
		t.Fatal(p)
	}
	p.FinalState = db.HarnessMCPCallStateSucceeded
	p.StateAtKill = p.FinalState
	if !p.valid("tool-after-save") {
		t.Fatal(p)
	}
}

func TestToolLossRequiresCorrectPublicOutcome(t *testing.T) {
	result := event{Failed: true, Content: []block{{Text: "HTTP 502"}}}
	for _, name := range []string{"tool-before-save", "tool-disconnect"} {
		p := task("abc", name, 1)
		if checkToolResult(p, result, 1) == nil {
			t.Fatal("ambiguous failure")
		}
		unknown := event{Failed: true, Content: []block{{Text: "Remote tool outcome is unknown."}}}
		if err := checkToolResult(p, unknown, 1); err != nil {
			t.Fatal(err)
		}
	}
	p := task("abc", "tool-after-save", 1)
	if checkToolResult(p, result, 1) == nil {
		t.Fatal("lost persisted result")
	}
	if err := checkToolResult(p, event{Content: []block{{Text: "recorded-abc-a"}}}, 1); err != nil {
		t.Fatal(err)
	}
}
