package evaluations

import (
	"encoding/json"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/tooleval"
)

func TestToolRuleImport(t *testing.T) {
	if _, err := normalizeTrace([]byte(`{"type":"oma.tool.v1","mode":"strict","calls":[{"name":"nope"}]}`)); err == nil {
		t.Fatal("accepted unknown tool")
	}
	if isToolEvaluation([]byte(`[{"name":"read"}]`)) {
		t.Fatal("changed legacy judge")
	}
	for _, profile := range []string{"contract", "understanding", "recovery", "selection", "arguments", "task", "negative", "smoke"} {
		cases := tooleval.Suite(profile)
		data, err := json.Marshal(cases)
		if err != nil {
			t.Fatal(err)
		}
		var rows []rawCase
		if err := json.Unmarshal(data, &rows); err != nil {
			t.Fatal(err)
		}
		if _, err := normalizeCaseList(rows); err != nil {
			t.Fatal(profile, err)
		}
	}
}

func TestToolEvaluationScoring(t *testing.T) {
	item := db.EvaluationTaskItem{UUID: "it", SessionExternalID: "s", ExpectedToolTrace: json.RawMessage(`{"type":"oma.tool.v1","calls":[{"name":"Read","input":{"file_path":"/a"}}],"mode":"strict","answer":"42"}`)}
	if !sessionInput(auth.Principal{}, db.EvaluationTask{}, item).CloudHarness {
		t.Fatal("runtime not pinned")
	}
	for _, tc := range []struct {
		runtime, path, status string
		passed                bool
	}{
		{"oma_brain_dsh", "/a", scoreFailed, false},
		{"cloud_harness", "/b", scoreCompleted, false},
		{"cloud_harness", "/a", scoreCompleted, true},
	} {
		store := newSettleStore(item)
		store.sessions["s"] = db.Session{ExecutionRuntime: tc.runtime}
		store.events["s"] = []db.SessionEvent{
			{ExternalID: "u", EventType: "agent.tool_use", Payload: json.RawMessage(`{"name":"read","input":{"file_path":"` + tc.path + `"}}`)},
			{EventType: "agent.tool_result", Payload: json.RawMessage(`{"tool_use_id":"u","is_error":false}`)},
			{EventType: "agent.message", Payload: json.RawMessage(`{"content":[{"type":"text","text":"42"}]}`)},
		}
		if err := newTestRunner(store).scoreItem(t.Context(), store.detail.Task, item, false); err != nil {
			t.Fatal(err)
		}
		score := store.detail.Scores[0]
		if score.Status != tc.status || score.Passed != tc.passed || score.JudgeModel != tooleval.Version {
			t.Fatalf("%+v", score)
		}
	}
}
