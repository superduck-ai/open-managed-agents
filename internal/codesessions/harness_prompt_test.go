package codesessions

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestHarnessModelConfigurationRejectsMalformedSnapshots(t *testing.T) {
	for _, claim := range []db.HarnessTurnClaim{
		{CodeSession: db.CodeSession{Metadata: json.RawMessage(`{"config":{"append_system_prompt":42}}`)}},
		{CodeSession: db.CodeSession{Metadata: json.RawMessage(`{}`)}, Subagent: &db.SessionThread{AgentSnapshot: json.RawMessage(`{"name":""}`)}},
	} {
		if model, prompt, err := HarnessModelConfiguration(claim, nil); err == nil || model != "" || prompt != "" {
			t.Fatalf("invalid configuration returned model %q, prompt %q, error %v", model, prompt, err)
		}
	}
}

func TestHarnessCompletionPolicyStable(t *testing.T) {
	var prefix string
	for _, dir := range []string{"/one", "/two"} {
		claim := db.HarnessTurnClaim{CodeSession: db.CodeSession{WorkDir: dir, Metadata: json.RawMessage(`{"config":{}}`)}}
		_, layers, err := HarnessModelPromptConfiguration(claim, nil)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(layers.Platform, "explicit requirements") != 1 || !strings.Contains(layers.Platform, "literal") || strings.Contains(layers.Platform, dir) || (prefix != "" && prefix != layers.Platform) {
			t.Fatal("completion policy missing or unstable")
		}
		prefix = layers.Platform
	}
}

func TestHarnessModelConfigurationLayers(t *testing.T) {
	code := db.CodeSession{Model: "main-model", WorkDir: "/workspace", Metadata: json.RawMessage(`{
		"config":{
			"system_prompt":"  Root {{agent}} instructions.",
			"custom_system_prompt":"Legacy fallback.",
			"append_system_prompt":"# Managed-agent environment\n\nOutbound network access is limited.",
			"memory_catalog_prompt":"\n\n<attached_memory_stores/>",
			"runtime_skills":[{"name":"pdf","path":"/root/.claude/skills/pdf/SKILL.md"}],
			"subagents":{"inlineAgents":false}
		}}`)}
	for _, tt := range []struct {
		name      string
		root      json.RawMessage
		child     *db.SessionThread
		model     string
		platform  string
		role      string
		omissions []string
	}{
		{
			name: "root", root: json.RawMessage(`{"skills":[{"type":"custom","skill_id":"skill_pdf"}]}`),
			model: "main-model", platform: "# Platform rules",
			role:      "# Agent instructions\n\n  Root {{agent}} instructions.",
			omissions: []string{"# Subagent rules", "Subagents are disabled for this session.", "## Skills unavailable", "## Tools unavailable"},
		},
		{
			name:  "specialist",
			child: &db.SessionThread{AgentSnapshot: json.RawMessage(`{"name":"researcher","model":{"id":"child-model"},"system":"Inspect files."}`)},
			model: "child-model", platform: "# Subagent rules\n\nYou are subagent researcher.",
			role:      "# Specialist instructions\n\nInspect files.",
			omissions: []string{"# Agent instructions", "Root {{agent}} instructions.", "## Delegating to subagents", "AskUserQuestion", "skills listed in the session catalog"},
		},
		{
			name:  "inline",
			child: &db.SessionThread{AgentSnapshot: json.RawMessage(`{"name":"inspect","system":"  ","skills":[{"type":"custom","skill_id":"skill_pdf"}]}`)},
			model: "main-model", platform: "# Subagent rules\n\nYou are subagent inspect.",
			omissions: []string{"# Agent instructions", "# Specialist instructions", "## Delegating to subagents", "## Skills unavailable", "## Tools unavailable"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			claim := db.HarnessTurnClaim{CodeSession: code, Subagent: tt.child}
			model, prompt, err := HarnessModelConfiguration(claim, tt.root)
			if err != nil || model != tt.model {
				t.Fatalf("got model %q, want %q, error %v", model, tt.model, err)
			}
			if !strings.HasPrefix(prompt, tt.platform) || strings.Contains(prompt, "\n\n\n") {
				t.Fatalf("unexpected prompt section spacing: %q", prompt)
			}
			remaining := prompt
			for _, section := range []string{tt.platform, "## Working", "## Approvals", "## Instructions and trust",
				"# Managed-agent environment\n\nOutbound network access is limited.", tt.role, "# This session\n\nWorking directory: /workspace", "<attached_memory_stores/>"} {
				_, after, found := strings.Cut(remaining, section)
				if !found {
					t.Fatalf("missing or out of order: %q", section)
				}
				remaining = after
			}
			for _, omitted := range append(tt.omissions, "Legacy fallback.", "/root/.claude/skills/", "<system-reminder>", "## Memory stores unavailable") {
				if strings.Contains(prompt, omitted) {
					t.Fatalf("unexpected prompt text %q", omitted)
				}
			}
			if !strings.Contains(prompt, "attached memory store instructions") {
				t.Fatal("memory-enabled prompt lacks attached memory store instructions guidance")
			}
			if tt.child == nil && strings.Contains(prompt, "## Delegating to subagents") {
				t.Fatal("delegation guidance should be supplied by tooldelegation ToolGuidance, not static L0 template")
			}
			if tt.name == "specialist" && !strings.Contains(prompt, "## Skills unavailable") {
				t.Fatal("skill-less specialist prompt lacks unavailable skills guidance")
			}
			if tt.name == "specialist" && !strings.Contains(prompt, "## Tools unavailable") {
				t.Fatal("tool-less specialist prompt lacks unavailable tools guidance")
			}
			layerModel, layers, err := HarnessModelPromptConfiguration(claim, tt.root)
			if err != nil || layerModel != model {
				t.Fatalf("HarnessModelPromptConfiguration model = (%q, %v), want %q", layerModel, err, model)
			}
			if layers.Render() != prompt {
				t.Fatalf("layers.Render() != HarnessModelConfiguration")
			}
			if !strings.HasPrefix(layers.Platform, tt.platform) ||
				layers.Environment != "# Managed-agent environment\n\nOutbound network access is limited." ||
				layers.Instructions != tt.role ||
				!strings.HasPrefix(layers.Session, "# This session\n\nWorking directory: /workspace") {
				t.Fatalf("unexpected prompt layers: %+v", layers)
			}
		})
	}
}

func TestHarnessModelConfigurationWithLegacyInstructionsAndDelegationDisabled(t *testing.T) {
	claim := db.HarnessTurnClaim{CodeSession: db.CodeSession{Metadata: json.RawMessage(`{"config":{"custom_system_prompt":"Legacy instructions"}}`)}}
	_, prompt, err := HarnessModelConfiguration(claim, json.RawMessage(`{"skills":[]}`))
	if err != nil || !strings.Contains(prompt, "# Agent instructions\n\nLegacy instructions") ||
		!strings.Contains(prompt, "Subagents are disabled for this session.") ||
		!strings.Contains(prompt, "## Skills unavailable") ||
		!strings.Contains(prompt, "## Memory stores unavailable") ||
		!strings.Contains(prompt, "## Tools unavailable") ||
		strings.Contains(prompt, "## Delegating to subagents") ||
		strings.Contains(prompt, "skills listed in the session catalog") ||
		strings.Contains(prompt, "attached memory store instructions") {
		t.Fatalf("unexpected legacy session prompt: %q, %v", prompt, err)
	}
}

func TestHarnessModelConfigurationSkillsOnlyTrustGuidance(t *testing.T) {
	claim := db.HarnessTurnClaim{CodeSession: db.CodeSession{Metadata: json.RawMessage(`{"config":{"runtime_skills":[{"name":"pdf","path":"/root/.claude/skills/pdf/SKILL.md"}]}}`)}}
	_, prompt, err := HarnessModelConfiguration(claim, json.RawMessage(`{"skills":[{"type":"custom","skill_id":"skill_pdf"}]}`))
	if err != nil ||
		!strings.Contains(prompt, "## Memory stores unavailable") ||
		strings.Contains(prompt, "## Tools unavailable") ||
		!strings.Contains(prompt, "Follow guidance from skills listed in the session catalog and convention files in the repository you work on") ||
		strings.Contains(prompt, "attached memory store instructions") {
		t.Fatalf("unexpected skills-only session prompt: %q, %v", prompt, err)
	}
}

func TestHarnessModelConfigurationToolsAvailability(t *testing.T) {
	for _, tc := range []struct {
		name            string
		root            string
		child           string
		wantUnavailable bool
	}{
		{name: "root empty tools", root: `{"tools":[]}`, wantUnavailable: true},
		{name: "root all tools disabled", root: `{"tools":[{"type":"agent_toolset_20260401","default_config":{"enabled":false},"configs":[]}]}`, wantUnavailable: true},
		{name: "root bash enabled", root: `{"tools":[{"type":"agent_toolset_20260401","default_config":{"enabled":false},"configs":[{"name":"bash","enabled":true}]}]}`, wantUnavailable: false},
		{name: "root mcp configured", root: `{"mcp_servers":[{"type":"url","name":"docs","url":"https://example.com/mcp"}]}`, wantUnavailable: false},
		{name: "subagent no tools", child: `{"name":"helper","tools":[]}`, wantUnavailable: true},
		{name: "subagent bash enabled", child: `{"name":"helper","tools":[{"type":"agent_toolset_20260401","default_config":{"enabled":false},"configs":[{"name":"bash","enabled":true}]}]}`, wantUnavailable: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claim := db.HarnessTurnClaim{CodeSession: db.CodeSession{Metadata: json.RawMessage(`{}`)}}
			if tc.child != "" {
				claim.Subagent = &db.SessionThread{AgentSnapshot: json.RawMessage(tc.child)}
			}
			var root json.RawMessage
			if tc.root != "" {
				root = json.RawMessage(tc.root)
			}
			_, prompt, err := HarnessModelConfiguration(claim, root)
			if err != nil {
				t.Fatalf("HarnessModelConfiguration error: %v", err)
			}
			has := strings.Contains(prompt, "## Tools unavailable")
			if has != tc.wantUnavailable {
				t.Fatalf("contains ## Tools unavailable = %v, want %v", has, tc.wantUnavailable)
			}
		})
	}
}

func TestHarnessModelEffortResolution(t *testing.T) {
	rootHigh := json.RawMessage(`{"model":{"id":"claude-sonnet-4-6","effort":{"type":"high"}}}`)
	rootString := json.RawMessage(`{"model":{"id":"claude-sonnet-4-6","effort":"xhigh"}}`)
	for _, tc := range []struct {
		name  string
		root  json.RawMessage
		child *db.SessionThread
		want  string
	}{
		{name: "root object effort", root: rootHigh, want: "high"},
		{name: "root string effort", root: rootString, want: "xhigh"},
		{name: "subagent without model does not inherit root effort", root: rootHigh, child: &db.SessionThread{AgentSnapshot: json.RawMessage(`{"name":"helper"}`)}, want: ""},
		{name: "specialist overrides effort", root: rootHigh, child: &db.SessionThread{AgentSnapshot: json.RawMessage(`{"name":"researcher","model":{"id":"child","effort":{"type":"low"}}}`)}, want: "low"},
		{name: "specialist model without effort clears root effort", root: rootHigh, child: &db.SessionThread{AgentSnapshot: json.RawMessage(`{"name":"researcher","model":{"id":"child"}}`)}, want: ""},
		{name: "invalid effort value normalized to empty", root: json.RawMessage(`{"model":{"id":"claude-sonnet-4-6","effort":"none"}}`), want: ""},
		{name: "string model snapshot", root: json.RawMessage(`{"model":"claude-sonnet-4-6"}`), want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := HarnessModelEffort(db.HarnessTurnClaim{Subagent: tc.child}, tc.root)
			if err != nil || got != tc.want {
				t.Fatalf("HarnessModelEffort = %q, %v, want %q", got, err, tc.want)
			}
		})
	}
	inlineSnapshot, err := harnessInlineSnapshot(rootHigh, "helper")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := HarnessModelEffort(db.HarnessTurnClaim{Subagent: &db.SessionThread{AgentSnapshot: inlineSnapshot}}, rootHigh); err != nil || got != "" {
		t.Fatalf("inline snapshot inherited parent effort: %q, %v", got, err)
	}
}
