package tooleval

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestRejectInvalidEvidence(t *testing.T) {
	use := Event{ID: "a", Type: "agent.tool_use"}
	result := Event{Type: "agent.tool_result", Ref: "a"}
	for _, events := range [][]Event{{use}, {result}, {use, use}, {use, result, result}, {{Type: "agent.mcp_tool_use"}}} {
		if _, err := collect(events); err == nil {
			t.Fatalf("accepted %v", events)
		}
	}
	for _, raw := range []string{`{"mode":"bad","calls":[]}`, `{"mode":"strict","calls":[{"name":"Read","input":{"file_path":"rel"}}]}`, `{"mode":"strict","calls":[],"typo":1}`, `{"mode":"superset","calls":[]}`, `{"mode":"strict","calls":[{"name":"Fake"}]}`} {
		_, enabled, err := Parse([]byte(`{"type":"oma.tool.v1",` + raw[1:]))
		if !enabled || err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}

func TestMatching(t *testing.T) {
	a := Call{"Read", json.RawMessage(`{"file_path":"/a"}`)}
	b := Call{"Read", json.RawMessage(`{"file_path":"/b"}`)}
	for _, tc := range []struct {
		mode   string
		actual []Call
		want   bool
	}{
		{"strict", []Call{b, a}, false}, {"unordered", []Call{a, a}, false}, {"superset", []Call{b}, false}, {"subset", []Call{b, b}, false},
		{"strict", []Call{a, b}, true}, {"unordered", []Call{b, a}, true}, {"superset", []Call{b, b, a}, true}, {"subset", []Call{a}, true},
	} {
		r := Rule{Mode: tc.mode, Calls: []Call{a, b}}
		if r.match(tc.actual) != tc.want {
			t.Errorf("%+v", tc)
		}
	}
	r := Rule{Mode: "superset", Arguments: "superset", Calls: []Call{{"Read", json.RawMessage("{}")}, a}}
	if !r.match([]Call{a, b}) {
		t.Fatal("overlapping matches")
	}
}

func TestRecovery(t *testing.T) {
	r, _, err := Parse([]byte(`{"type":"oma.tool.v1","mode":"superset","arguments":"ignore","calls":[{"name":"Read"}],"recovery_within":1}`))
	if err != nil {
		t.Fatal(err)
	}
	a := Event{ID: "a", Type: "agent.tool_use", Call: Call{"read", json.RawMessage(`{"file_path":"/a"}`)}}
	b := a
	b.ID = "b"
	failed := Event{Ref: "a", Failed: true, Type: "agent.tool_result"}
	success := Event{Ref: "b", Type: "agent.tool_result"}
	for _, tc := range []struct {
		events []Event
		pass   bool
	}{{[]Event{a, b, failed, success}, false}, {[]Event{b, success}, false}, {[]Event{a, failed, b, success}, true}} {
		result, err := r.Score(tc.events, "")
		if err != nil || result.Passed != tc.pass {
			t.Fatalf("%+v %v", result, err)
		}
	}
}

func TestHarbor(t *testing.T) {
	dir := t.TempDir()
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("reward.txt", "NaN")
	if _, err := Rewards(dir); err == nil {
		t.Fatal("accepted NaN")
	}
	write("reward.txt", "1\n")
	values, err := Rewards(dir)
	if err != nil || values["reward"] != 1 {
		t.Fatal(values, err)
	}
	write("reward.json", `{"result":null}`)
	if _, err := Rewards(dir); err == nil {
		t.Fatal("accepted null")
	}
	before, err := Snapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	write("reward.json", `{"result":0}`)
	after, err := Snapshot(dir)
	if err != nil || Verify(before, after, nil) || !Verify(before, after, map[string]string{"reward.json": `{"result":0}`}) {
		t.Fatal(err)
	}
	values, err = Rewards(dir)
	if err != nil || values["result"] != 0 {
		t.Fatal(values, err)
	}
}

func TestArgumentModes(t *testing.T) {
	a := Call{"Bash", json.RawMessage(`{"command":"pwd","env":{"LABEL":"x"}}`)}
	b := Call{"Bash", json.RawMessage(`{"command":"pwd"}`)}
	for _, tc := range []struct {
		mode string
		want bool
	}{
		{"exact", false}, {"subset", false}, {"ignore", true}, {"superset", true},
	} {
		rule := Rule{Arguments: tc.mode}
		if rule.compatible(a, b) != tc.want {
			t.Fatal(tc.mode)
		}
	}
	rule := Rule{Keys: map[string][]string{"Bash": {"env.LABEL"}}}
	if rule.compatible(a, b) || rule.compatible(b, b) || !rule.compatible(a, a) {
		t.Fatal("nested key override")
	}
}

func TestSixContracts(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range []Call{
		invocation("Read", `{"file_path":"/a","start_line":3,"end_line":1}`),
		invocation("Write", `{"file_path":"/a"}`),
		invocation("Edit", `{"file_path":"rel","old_string":"a","new_string":"b"}`),
		invocation("Bash", `{"command":"pwd","timeout":601}`),
		invocation("Glob", `{"pattern":42}`),
		invocation("Grep", `{"pattern":"abc","output_mode":"bad"}`),
	} {
		if c.valid(call) {
			t.Fatal(call.Name)
		}
	}
	for _, item := range Suite("arguments") {
		for _, call := range item.Rule.Calls {
			if !c.valid(call) {
				t.Fatal(item.ID)
			}
		}
	}
}

func TestRequiredOutcome(t *testing.T) {
	use := Event{ID: "u", Type: "agent.tool_use", Call: invocation("Glob", `{"pattern":"missing"}`)}
	done := Event{Type: "agent.tool_result", Ref: "u"}
	rule := Rule{Mode: "strict", Calls: []Call{use.Call}, ExpectEmpty: true}
	for _, tc := range []struct{ empty, failed, want bool }{
		{false, false, false}, {true, true, false}, {true, false, true},
	} {
		done.Empty, done.Failed = tc.empty, tc.failed
		result, err := rule.Score([]Event{use, done}, "")
		if err != nil || result.Passed != tc.want {
			t.Fatal(result, err)
		}
	}
}
