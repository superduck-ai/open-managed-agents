package main

import (
	"testing"
	"time"
)

func TestChildEvidence(t *testing.T) {
	valid := []event{{Type: "agent.tool_use", ID: "delegate"}, {Type: "session.thread_created"}, {Type: "agent.thread_message_received"}, {Type: "agent.tool_result", ToolUse: "delegate", Content: []block{{Text: "RESULT-abc"}}}, {Type: "agent.message"}}
	for i := range valid[:4] {
		bad := append([]event{}, valid[:i]...)
		if checkChild("abc", append(bad, valid[i+1:]...)) == nil || checkChild("abc", append(valid, valid[i])) == nil {
			t.Fatal(i)
		}
	}
	if checkChild("xyz", valid) == nil {
		t.Fatal("wrong result")
	}
	if err := checkChild("abc", valid); err != nil {
		t.Fatal(err)
	}
}

func TestSoakSchedule(t *testing.T) {
	for _, args := range [][]string{{"--duration", "73h"}, {"--interval", "0s"}, {"--interval", "100ms"}, {"--case", "baseline"}, {"--duration", "1s", "--interval", "2s"}} {
		if _, err := parse(append([]string{"run", "--profile", "soak"}, args...)); err == nil {
			t.Fatal(args)
		}
	}
	s, err := parse([]string{"run", "--profile", "soak", "--duration", "5s", "--interval", "2s"})
	if err != nil || len(s.Tasks) != 3 || s.Interval != 2*time.Second {
		t.Fatal(err)
	}
	for _, p := range s.Tasks {
		if p.Fault != "baseline" || p.Turns != 1 {
			t.Fatal(p)
		}
	}
}

func TestMissingCanaryFails(t *testing.T) {
	p := v2Task("abc", "rolling")
	now := time.Now()
	s := suite{Tasks: []plan{p}, Results: []outcome{{ID: p.ID, Fault: p.Fault, Hit: true, CanaryMS: []int64{1, 2}}}}
	if s.validate() == nil {
		t.Fatal("incomplete rollout")
	}
	s.Results[0].CanaryMS = append(s.Results[0].CanaryMS, 3)
	if s.validate() == nil {
		t.Fatal("accepted canaries without handoff")
	}
	s.Results[0].Phases = &phases{Attempts: 2, Fault: &now, Redelivery: &now, Takeover: &now, Progress: &now, Completed: &now, Shutdown: &shutdownTrace{Owner: 2, Stages: map[string]time.Time{"signal": now, "released": now}}}
	s.Results[0].Replacements = []replacement{{"w1", 1, 4, now, now, now}, {"w2", 2, 5, now, now, now}, {"w3", 3, 6, now, now, now}}
	if err := s.validate(); err != nil {
		t.Fatal(err)
	}
}
