package codesessions

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sandboxtools"
)

func TestHarnessSubagentToolPolicies(t *testing.T) {
	session := db.Session{AgentSnapshot: json.RawMessage(`{"tools":[{"type":"agent_toolset_20260401","default_config":{"enabled":false},"configs":[{"name":"read","enabled":true}]}]}`)}
	claim := db.HarnessTurnClaim{}
	tools, err := HarnessExecutionTools(session, claim)
	if err != nil || slices.ContainsFunc(tools, func(tool sandboxtools.Definition) bool { return isHarnessDelegationTool(tool.Name) }) {
		t.Fatalf("delegation was offered on a session without a roster: %+v, %v", tools, err)
	}
	claim.CodeSession.Metadata = json.RawMessage(`{"config":{"subagents":{"inlineAgents":false,"agents":[{"name":"Research","description":"Inspect files"}]}}}`)
	tools, err = HarnessExecutionTools(session, claim)
	if err != nil || !slices.ContainsFunc(tools, func(tool sandboxtools.Definition) bool {
		return tool.Name == "subagent" && json.Valid(tool.InputSchema) && !strings.Contains(string(tool.InputSchema), "fresh_context")
	}) || !slices.ContainsFunc(tools, func(tool sandboxtools.Definition) bool {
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

func TestHarnessSubagentPresetValidation(t *testing.T) {
	handler := &Handler{}
	config := &RuntimeSubagentConfig{Agents: []RuntimeSubagentDefinition{
		{Name: "Research", AgentSnapshot: json.RawMessage(`{"name":"Research"}`)},
	}}
	args := harnessDelegationArgs{Description: "Inspect", Prompt: "Read the project", Preset: "Unknown"}
	_, failure, err := handler.buildHarnessDelegation(t.Context(), db.CodeSession{}, config, "subagent", args)
	if err != nil || failure == "" {
		t.Fatalf("unknown specialist was accepted: %q, %v", failure, err)
	}
	args = harnessDelegationArgs{Prompt: "Read the project", Preset: "Research"}
	delegation, failure, err := handler.buildHarnessDelegation(t.Context(), db.CodeSession{}, config, "subagent", args)
	if err != nil || failure != "" || string(delegation.AgentSnapshot) != `{"name":"Research"}` {
		t.Fatalf("could not resolve configured specialist without description: %+v, %q, %v", delegation, failure, err)
	}
}

func TestHarnessSubagentDelegationPreservesPromptWhitespace(t *testing.T) {
	handler := &Handler{}
	config := &RuntimeSubagentConfig{Agents: []RuntimeSubagentDefinition{
		{Name: "Research", AgentSnapshot: json.RawMessage(`{"name":"Research"}`)},
	}}
	rawPrompt := "Run step 1.\nReport TRACE-DONE\n"
	delegation, failure, err := handler.buildHarnessDelegation(t.Context(), db.CodeSession{}, config, "subagent", harnessDelegationArgs{
		Preset: "Research",
		Prompt: rawPrompt,
	})
	if err != nil || failure != "" || delegation.Prompt != rawPrompt {
		t.Fatalf("subagent prompt = %q, failure=%q, err=%v, want %q", delegation.Prompt, failure, err, rawPrompt)
	}
	rawMessage := "Follow up\n"
	delegation, failure, err = handler.buildHarnessDelegation(t.Context(), db.CodeSession{}, config, "send_message", harnessDelegationArgs{
		AgentID: "sthr_child",
		Message: rawMessage,
	})
	if err != nil || failure != "" || delegation.Prompt != rawMessage {
		t.Fatalf("send_message prompt = %q, failure=%q, err=%v, want %q", delegation.Prompt, failure, err, rawMessage)
	}
	if _, failure, err := handler.buildHarnessDelegation(t.Context(), db.CodeSession{}, config, "subagent", harnessDelegationArgs{
		Preset: "Research",
		Prompt: "   \n\t  ",
	}); err != nil || failure == "" {
		t.Fatalf("whitespace-only prompt was accepted: %q, %v", failure, err)
	}
}
