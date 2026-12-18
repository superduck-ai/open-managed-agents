package codesessions

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sandboxtools"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

type fakeHarnessSubagentSink struct {
	PublicEventSink
	delegations []db.HarnessDelegation
	delegErr    error
	interrupted []string
	intErr      error
}

func (s *fakeHarnessSubagentSink) PublishHarnessDelegation(_ context.Context, _ db.CodeSession, _ db.HarnessTurnLease, _ db.HarnessTool, delegation db.HarnessDelegation) error {
	if s.delegErr != nil {
		return s.delegErr
	}
	s.delegations = append(s.delegations, delegation)
	return nil
}

func (s *fakeHarnessSubagentSink) PublishHarnessSubagentInterrupt(_ context.Context, _ db.CodeSession, _ db.HarnessTurnLease, threadExternalID string) error {
	if s.intErr != nil {
		return s.intErr
	}
	s.interrupted = append(s.interrupted, threadExternalID)
	return nil
}

func TestHarnessSubagentToolPolicies(t *testing.T) {
	session := db.Session{AgentSnapshot: json.RawMessage(`{"tools":[{"type":"agent_toolset_20260401","default_config":{"enabled":false},"configs":[{"name":"read","enabled":true}]}]}`)}
	claim := db.HarnessTurnClaim{}
	tools, err := HarnessExecutionTools(session, claim)
	if err != nil || slices.ContainsFunc(tools, func(tool sandboxtools.Definition) bool { return isHarnessDelegationTool(tool.Name) }) {
		t.Fatalf("delegation was offered on a session without a roster: %+v, %v", tools, err)
	}
	claim.CodeSession.Metadata = json.RawMessage(`{"config":{"subagents":{"inlineAgents":false,"agents":[{"name":"Research","description":"Inspect files"}]}}}`)
	tools, err = HarnessExecutionTools(session, claim)
	if err != nil ||
		!slices.ContainsFunc(tools, func(tool sandboxtools.Definition) bool {
			return tool.Name == "subagent" && json.Valid(tool.InputSchema) && !strings.Contains(string(tool.InputSchema), "fresh_context") && strings.Contains(string(tool.InputSchema), `"enum":["Research"]`)
		}) ||
		!slices.ContainsFunc(tools, func(tool sandboxtools.Definition) bool {
			return tool.Name == "send_message" && strings.Contains(string(tool.InputSchema), `"required":["agent","message"]`)
		}) ||
		!slices.ContainsFunc(tools, func(tool sandboxtools.Definition) bool {
			return tool.Name == "interrupt_agent" && strings.Contains(string(tool.InputSchema), `"required":["agent"]`)
		}) ||
		!slices.ContainsFunc(tools, func(tool sandboxtools.Definition) bool {
			return tool.Name == "list_agents" && strings.Contains(tool.Description, "Does not list configured agent_preset definitions")
		}) {
		t.Fatalf("delegation tool is missing or invalid: %+v, %v", tools, err)
	}
	claim.Subagent = &db.SessionThread{AgentSnapshot: json.RawMessage(`{"name":"Research","model":{"id":"specialist"},"system":"Examine files","tools":[{"type":"agent_toolset_20260401","default_config":{"enabled":false},"configs":[{"name":"read","enabled":true},{"name":"bash","enabled":true,"permission_policy":{"type":"always_ask"}},{"name":"ask_user_question","enabled":true}]}]}`)}
	tools, err = HarnessExecutionTools(db.Session{AgentSnapshot: json.RawMessage(`{"tools":[]}`)}, claim)
	if err != nil || len(tools) != 2 ||
		!slices.ContainsFunc(tools, func(tool sandboxtools.Definition) bool { return tool.Name == "Read" }) ||
		!slices.ContainsFunc(tools, func(tool sandboxtools.Definition) bool { return tool.Name == "Bash" }) {
		t.Fatalf("predefined subagent tools did not preserve own always_allow and always_ask tools: %+v, %v", tools, err)
	}
}

func TestHarnessSubagentPresetValidationAndInterrupt(t *testing.T) {
	sink := &fakeHarnessSubagentSink{}
	handler := &Handler{service: &Service{sink: sink}}
	code := db.CodeSession{
		Metadata: json.RawMessage(`{"config":{"subagents":{"inlineAgents":false,"agents":[{"name":"Research","description":"Inspect","agentSnapshot":{"name":"Research"}}]}}}`),
	}
	lease := db.HarnessTurnLease{
		Ref: db.HarnessTurnRef{SessionUUID: "sess-1", ThreadUUID: "sess-1"},
	}

	res, started, err := handler.harnessDelegationOutcome(t.Context(), code, lease, db.HarnessTool{
		Name:      "subagent",
		CallID:    "call_1",
		Arguments: json.RawMessage(`{"description":"Inspect","prompt":"Read the project","agent_preset":"Unknown"}`),
	})
	if err != nil || started || !res.Failed {
		t.Fatalf("unknown specialist was accepted: res=%+v started=%v err=%v", res, started, err)
	}

	res, started, err = handler.harnessDelegationOutcome(t.Context(), code, lease, db.HarnessTool{
		Name:      "subagent",
		CallID:    "call_2",
		Arguments: json.RawMessage(`{"prompt":"Read the project","agent_preset":"Research"}`),
	})
	if err != nil || !started || res.Failed || len(sink.delegations) != 1 || string(sink.delegations[0].AgentSnapshot) != `{"name":"Research"}` {
		t.Fatalf("could not resolve configured specialist without description: res=%+v started=%v delegations=%+v err=%v", res, started, sink.delegations, err)
	}

	sink.delegErr = db.ErrSubagentCapacityReached
	res, started, err = handler.harnessDelegationOutcome(t.Context(), code, lease, db.HarnessTool{
		Name:      "subagent",
		CallID:    "call_cap",
		Arguments: json.RawMessage(`{"prompt":"Read the project","agent_preset":"Research"}`),
	})
	if err != nil || started || !res.Failed || !strings.Contains(res.Text, "25") {
		t.Fatalf("capacity limit should fail cleanly: res=%+v started=%v err=%v", res, started, err)
	}
	sink.delegErr = db.ErrHarnessTurnQueueFull
	res, started, err = handler.harnessDelegationOutcome(t.Context(), code, lease, db.HarnessTool{
		Name:      "subagent",
		CallID:    "call_queue_full",
		Arguments: json.RawMessage(`{"prompt":"Read the project","agent_preset":"Research"}`),
	})
	if err != nil || started || !res.Failed || !strings.Contains(res.Text, "64 queued turns") {
		t.Fatalf("queue limit on delegate should fail cleanly: res=%+v started=%v err=%v", res, started, err)
	}
	res, started, err = handler.harnessDelegationOutcome(t.Context(), code, lease, db.HarnessTool{
		Name:      "send_message",
		CallID:    "call_send_queue_full",
		Arguments: json.RawMessage(`{"agent":"sthr_child_1","message":"Continue"}`),
	})
	if err != nil || started || !res.Failed || !strings.Contains(res.Text, "64 queued turns") {
		t.Fatalf("queue limit on send_message should fail cleanly: res=%+v started=%v err=%v", res, started, err)
	}
	sink.delegErr = nil

	res, started, err = handler.harnessDelegationOutcome(t.Context(), code, lease, db.HarnessTool{
		Name:      "interrupt_agent",
		CallID:    "call_int",
		Arguments: json.RawMessage(`{"agent":" sthr_child_1 "}`),
	})
	if err != nil || started || res.Failed || !slices.Equal(sink.interrupted, []string{"sthr_child_1"}) {
		t.Fatalf("interrupt_agent failed: res=%+v started=%v interrupted=%v err=%v", res, started, sink.interrupted, err)
	}

	sink.intErr = db.ErrNotFound
	res, started, err = handler.harnessDelegationOutcome(t.Context(), code, lease, db.HarnessTool{
		Name:      "interrupt_agent",
		CallID:    "call_int_missing",
		Arguments: json.RawMessage(`{"agent":"sthr_missing"}`),
	})
	if err != nil || started || !res.Failed || !strings.Contains(res.Text, "Unknown subagent thread") {
		t.Fatalf("missing interrupt target should fail: res=%+v started=%v err=%v", res, started, err)
	}
}

func TestHarnessSubagentDelegationPreservesPromptWhitespace(t *testing.T) {
	sink := &fakeHarnessSubagentSink{}
	handler := &Handler{service: &Service{sink: sink}}
	code := db.CodeSession{
		Metadata: json.RawMessage(`{"config":{"subagents":{"inlineAgents":false,"agents":[{"name":"Research","agentSnapshot":{"name":"Research"}}]}}}`),
	}
	lease := db.HarnessTurnLease{
		Ref: db.HarnessTurnRef{SessionUUID: "sess-1", ThreadUUID: "sess-1"},
	}

	rawPrompt := "Run step 1.\nReport TRACE-DONE\n"
	argsRaw, _ := json.Marshal(map[string]string{"agent_preset": "Research", "prompt": rawPrompt})
	res, started, err := handler.harnessDelegationOutcome(t.Context(), code, lease, db.HarnessTool{
		Name:      "subagent",
		CallID:    "call_1",
		Arguments: argsRaw,
	})
	if err != nil || !started || res.Failed || len(sink.delegations) != 1 || sink.delegations[0].Prompt != rawPrompt {
		t.Fatalf("subagent prompt = %+v, started=%v, res=%+v, err=%v", sink.delegations, started, res, err)
	}

	rawMessage := "Follow up\n"
	msgRaw, _ := json.Marshal(map[string]string{"agent": "sthr_child", "message": rawMessage})
	res, started, err = handler.harnessDelegationOutcome(t.Context(), code, lease, db.HarnessTool{
		Name:      "send_message",
		CallID:    "call_2",
		Arguments: msgRaw,
	})
	if err != nil || !started || res.Failed || len(sink.delegations) != 2 || sink.delegations[1].ThreadID != "sthr_child" || sink.delegations[1].Prompt != rawMessage {
		t.Fatalf("send_message = %+v, started=%v, res=%+v, err=%v", sink.delegations, started, res, err)
	}

	wsRaw, _ := json.Marshal(map[string]string{"agent_preset": "Research", "prompt": "   \n\t  "})
	res, started, err = handler.harnessDelegationOutcome(t.Context(), code, lease, db.HarnessTool{
		Name:      "subagent",
		CallID:    "call_3",
		Arguments: wsRaw,
	})
	if err != nil || started || !res.Failed {
		t.Fatalf("whitespace-only prompt was accepted: res=%+v started=%v err=%v", res, started, err)
	}
	if sessioncontract.HarnessMaxSubagentThreads != 25 {
		t.Fatalf("HarnessMaxSubagentThreads = %d, want 25", sessioncontract.HarnessMaxSubagentThreads)
	}
}
