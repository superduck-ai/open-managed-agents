package main

import (
	"encoding/json"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

func TestDeriveRejectsBrokenHistory(t *testing.T) {
	p := task("abc", "baseline", 3)
	user := func(i int) message { return textMessage("user", p.Inputs[i]) }
	reply := textMessage("assistant", p.Expected[0])
	for _, messages := range [][]message{
		nil, {user(1)}, {user(0), user(1)}, {user(0), reply, user(0)}, {user(0), reply, user(2)},
		{user(0), textMessage("assistant", "OK-0000000000000000"), user(1)},
		{user(0), reply, textMessage("user", "BENCH-def-2")},
		{user(0), reply, textMessage("assistant", "partial"), user(1)},
	} {
		if _, _, err := derive(messages); err == nil {
			t.Errorf("accepted %v", messages)
		}
	}
}

func textMessage(role, text string) message {
	b, _ := json.Marshal([]block{{Type: "text", Text: text}})
	return message{role, b}
}

func TestOracleRejectsBadLedger(t *testing.T) {
	p := task("abc", "baseline", 1)
	at := "now"
	input := event{Type: "user.message", ID: "in", Processed: &at, Content: []block{{Text: p.Inputs[0]}}}
	reply := event{Type: "agent.message", ID: "out", Content: []block{{Text: p.Expected[0]}}}
	for _, events := range [][]event{{input}, {reply}, {input, input, reply}, {input, reply, reply}, {input, reply, {Type: "event_delta"}}, {input, {Type: "agent.message", ID: "out", Content: []block{{Text: "half"}}}}, {reply, input}} {
		if _, err := checkHistory(p, []string{"in"}, events, false); err == nil {
			t.Errorf("accepted %+v", events)
		}
	}
	if _, err := checkHistory(p, []string{"in"}, []event{input, reply}, false); err != nil {
		t.Fatal(err)
	}
}

func TestMissingEvidenceFails(t *testing.T) {
	trial := newTrial(task("abc", "F05", 1))
	if _, err := trial.wait(t.Context(), "partial", time.Millisecond); err == nil {
		t.Fatal("miss accepted")
	}
	old := probe.Event{PID: 10, Delivery: 1}
	trial.events <- probe.Event{PID: 11, Delivery: 2, Point: "claim"}
	if _, err := trial.redelivery(t.Context(), old, "claim"); err == nil {
		t.Fatal("same epoch accepted")
	}
}

func TestProfilesAndReplay(t *testing.T) {
	for _, args := range [][]string{{"run", "--timing", "fast-timing"}, {"run", "--case", "unknown"}, {"replay", "../x", "--case", "x"}} {
		if _, err := parse(args); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	suite, err := parse([]string{"run", "--profile", "standard"})
	if err != nil {
		t.Fatal(err)
	}
	covered := map[string]int{}
	for _, p := range suite.Tasks {
		covered[p.Fault] |= 1 << p.Turns
	}
	for _, point := range faults {
		if covered[point] != 10 {
			t.Fatal(point)
		}
	}
	p := suite.Tasks[1]
	path := filepath.Join(t.TempDir(), "tasks.jsonl")
	data, _ := json.Marshal(p)
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := replay(path, p.ID)
	if err != nil || !reflect.DeepEqual(got, p) {
		t.Fatal(got, err)
	}
}

func TestModelOnlyUsesHistory(t *testing.T) {
	p := task("abc", "baseline", 30)
	var history []message
	for i, text := range p.Inputs {
		history = append(history, textMessage("user", text))
		for range 2 {
			id, answer, err := derive(history)
			if err != nil || id != p.ID || answer != p.Expected[i] {
				t.Fatal(id, answer, err)
			}
		}
		history = append(history, textMessage("assistant", p.Expected[i]))
	}
}

func TestBuildOverlayMatchesSource(t *testing.T) {
	for _, name := range append([]string{outageCommitPath, toolWorkerPath}, overlayPaths...) {
		for _, loss := range []bool{false, true} {
			src, err := instrument("../../"+name, loss, !loss)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = parser.ParseFile(token.NewFileSet(), name, src, 0); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestIncompleteResultsBlockPass(t *testing.T) {
	s := suite{Tasks: []plan{task("abc", "F05", 3)}}
	if s.validate() == nil {
		t.Fatal("incomplete suite passed")
	}
	s.Results = []outcome{{ID: "abc", Fault: "F05"}}
	if s.validate() == nil {
		t.Fatal("missed window passed")
	}
	s.Results[0].Hit = true
	if err := s.validate(); err != nil {
		t.Fatal(err)
	}
	got := summarize([]int64{90, 35, 50})
	if got.P50MS != 50 || got.P99MS != 90 || got.Count != 3 {
		t.Fatal(got)
	}
}
