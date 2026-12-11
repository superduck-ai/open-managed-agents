package codesessions

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/skill"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/skill/toolskill"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sandboxtools"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestParseHarnessSkillCatalogRejectsInvalidMetadata(t *testing.T) {
	entry := func(document string) HarnessSkillDocument {
		return HarnessSkillDocument{
			Name:        "pdf",
			Description: "Read PDF",
			Version:     "v1",
			Path:        "/root/.claude/skills/pdf/SKILL.md",
			Document:    document,
		}
	}
	for _, document := range []string{
		"---\nname: pdf\ndisable-model-invocation: yes\n---\nbody",
		"---\nname: pdf\nuser-invocable: 1\n---\nbody",
		"---\nname: pdf\nname: other\n---\nbody",
		"---\nname: Bad Name\n---\nbody",
		"---\nname: pdf\nmodelInvocable: false\n---\nbody",
		"---\nname: pdf\ndisableModelInvocation: true\n---\nbody",
		"---\nname: pdf\nuserInvocable: false\n---\nbody",
		"---\nname: pdf\n",
		"---\n---\nbody",
	} {
		if _, err := ParseHarnessSkillCatalog([]HarnessSkillDocument{entry(document)}); err == nil {
			t.Fatalf("accepted invalid skill metadata %q", document)
		}
	}
	if _, err := ParseHarnessSkillCatalog([]HarnessSkillDocument{entry("body"), entry("other")}); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("accepted duplicate skill names: %v", err)
	}
	for _, invalidPath := range []string{
		"/etc/passwd",
		"/root/.claude/skills/../SKILL.md",
		"/root/.claude/skills/a/b/SKILL.md",
		"/root/.claude/skills/SKILL.md",
	} {
		bad := entry("body")
		bad.Path = invalidPath
		if _, err := ParseHarnessSkillCatalog([]HarnessSkillDocument{bad}); err == nil {
			t.Fatalf("accepted invalid path %q", invalidPath)
		}
	}
}

func TestParseHarnessSkillCatalogMultilineAndLegacy(t *testing.T) {
	doc := HarnessSkillDocument{
		Name:        "pdf",
		Description: "Fallback",
		Path:        "/root/.claude/skills/pdf/SKILL.md",
		Document:    "---\nname: pdf\ndescription: >-\n  Read PDF\n  documents\ndisable-model-invocation: true\nuser-invocable: false\n---\n\nUse references/forms.md.\n",
	}
	parsed, err := ParseHarnessSkillCatalog([]HarnessSkillDocument{doc})
	if err != nil || len(parsed) != 1 {
		t.Fatalf("parse failed: %+v, %v", parsed, err)
	}
	got := parsed[0]
	dirFromPath, dirErr := HarnessSkillDirectory(got.Path)
	if got.Description != "Read PDF documents" || got.IsModelInvocable() || got.IsUserInvocable() ||
		got.ResourceBase == nil || got.ResourceBase.Path != "/root/.claude/skills/pdf" ||
		got.Path != "/root/.claude/skills/pdf/SKILL.md" || dirErr != nil || dirFromPath != "pdf" {
		t.Fatalf("unexpected parsed skill summary: %+v, dir=%q, err=%v", got, dirFromPath, dirErr)
	}
	def, dir, err := ParseHarnessSkillDocument(doc)
	if err != nil || dir != "pdf" || def.Content != "Use references/forms.md." {
		t.Fatalf("unexpected parsed skill document: %+v, dir=%q, err=%v", def, dir, err)
	}
	legacyDoc := HarnessSkillDocument{
		Name:        "pdf",
		Description: "Read PDF",
		Path:        "/root/.claude/skills/pdf/SKILL.md",
		Document:    "# PDF\n\nRead instructions",
	}
	legacy, err := ParseHarnessSkillCatalog([]HarnessSkillDocument{legacyDoc})
	if err != nil || len(legacy) != 1 || !legacy[0].IsModelInvocable() || !legacy[0].IsUserInvocable() {
		t.Fatalf("unexpected legacy skill: %+v, %v", legacy, err)
	}
	legacyDef, _, err := ParseHarnessSkillDocument(legacyDoc)
	if err != nil || legacyDef.Content != "# PDF\n\nRead instructions" {
		t.Fatalf("unexpected legacy skill document: %+v, %v", legacyDef, err)
	}
}

func TestRenderHarnessSkillContentAndCatalog(t *testing.T) {
	content := skill.RenderContent(skill.Definition{
		Summary: skill.Summary{
			Name:         "pdf",
			ResourceBase: &skill.ResourceBase{Kind: skill.ResourceBaseDirectory, Path: "/root/.claude/skills/pdf"},
		},
		Content: "Read references/forms.md.",
	})
	for _, expected := range []string{
		`<skill_content name="pdf">`,
		`<skill_resources>`,
		`Base directory for this skill: /root/.claude/skills/pdf`,
		`</skill_resources>`,
		`<skill_instructions>`,
		`Read references/forms.md.`,
		`</skill_instructions>`,
		`</skill_content>`,
	} {
		if !strings.Contains(content, expected) {
			t.Fatalf("rendered skill content missing %q:\n%s", expected, content)
		}
	}
	longDesc := strings.Repeat("a", 520)
	entries := toolskill.CatalogEntries([]skill.Summary{
		{Name: "alpha", Description: "  Alpha <tag> & more  ", Invocation: skill.DefaultInvocationPolicy()},
		{Name: "hidden", Description: "Secret", Invocation: skill.InvocationPolicy{ModelInvocable: false, UserInvocable: true}},
		{Name: "long", Description: longDesc, Invocation: skill.DefaultInvocationPolicy()},
	}, nil, toolskill.DefaultCatalogDescriptionMaxLength)
	if len(entries) != 2 || entries[0].Name != "alpha" || entries[0].Description != "Alpha <tag> & more" || len(entries[1].Description) != 500 || !strings.HasSuffix(entries[1].Description, "...") {
		t.Fatalf("unexpected catalog entries: %+v", entries)
	}
	initial := toolskill.RenderCatalogMessage(entries, false, false)
	if initial.Source == nil || initial.Source.Kind != harness.MessageSourceSkillCatalog || initial.Source.Form != toolskill.CatalogForm || initial.Source.Update || initial.Source.Incomplete {
		t.Fatalf("unexpected initial catalog source: %+v", initial.Source)
	}
	if !strings.Contains(initial.Text, "- `alpha`: Alpha &lt;tag&gt; &amp; more") || strings.Contains(initial.Text, "hidden") {
		t.Fatalf("unexpected initial catalog text:\n%s", initial.Text)
	}
	incomplete := toolskill.RenderCatalogMessage(nil, true, false)
	if !incomplete.Source.Incomplete || !strings.Contains(incomplete.Text, "No skills could be confirmed") {
		t.Fatalf("unexpected incomplete catalog: %+v", incomplete)
	}
	if toolskill.DigestCatalog(entries, false) == toolskill.DigestCatalog(entries, true) {
		t.Fatal("complete and incomplete digests collided")
	}
	updated := toolskill.RenderCatalogMessage(entries, false, true)
	if !updated.Source.Update || !strings.Contains(updated.Text, "replaces every earlier available-skills list") {
		t.Fatalf("unexpected updated catalog: %+v", updated)
	}
}

func TestExtractHarnessSkillGestures(t *testing.T) {
	got := toolskill.ExtractGestures("Please run /pdf then /my-skill and /pdf again, ignore /usr/bin, 5/8, /pdf., /BadName, and /")
	want := []string{"pdf", "my-skill"}
	if !slices.Equal(got, want) {
		t.Fatalf("gestures = %v, want %v", got, want)
	}
}

func TestHarnessSkillToolVisibilityAndInlineInheritance(t *testing.T) {
	hasSkill := func(tools []sandboxtools.Definition) bool {
		return slices.ContainsFunc(tools, func(tool sandboxtools.Definition) bool {
			return tool.Name == sessioncontract.HarnessSkillTool
		})
	}
	noSkillSession := db.Session{AgentSnapshot: json.RawMessage(`{"tools":[{"type":"agent_toolset_20260401","default_config":{"enabled":false},"configs":[{"name":"read","enabled":true}]}]}`)}
	tools, err := HarnessExecutionTools(noSkillSession, db.HarnessTurnClaim{})
	if err != nil || hasSkill(tools) {
		t.Fatalf("skill tool exposed when agent has no skills: %+v, %v", tools, err)
	}
	skillSession := db.Session{AgentSnapshot: json.RawMessage(`{"skills":[{"type":"custom","skill_id":"skill_pdf","version":"latest"}],"tools":[{"type":"agent_toolset_20260401","default_config":{"enabled":false},"configs":[{"name":"read","enabled":true}]}]}`)}
	tools, err = HarnessExecutionTools(skillSession, db.HarnessTurnClaim{})
	if err != nil || !hasSkill(tools) {
		t.Fatalf("skill tool missing when agent has skills: %+v, %v", tools, err)
	}
	childNoSkills := db.HarnessTurnClaim{Subagent: &db.SessionThread{AgentSnapshot: json.RawMessage(`{"name":"child","skills":[],"tools":[]}`)}}
	tools, err = HarnessExecutionTools(skillSession, childNoSkills)
	if err != nil || hasSkill(tools) {
		t.Fatalf("skill tool exposed on subagent without skills: %+v, %v", tools, err)
	}
	inlineSnapshot, err := harnessInlineSnapshot(skillSession.AgentSnapshot, "helper")
	if err != nil {
		t.Fatal(err)
	}
	var inlineParsed struct {
		MCPServers []any `json:"mcp_servers"`
	}
	if err := json.Unmarshal(inlineSnapshot, &inlineParsed); err != nil || inlineParsed.MCPServers == nil || len(inlineParsed.MCPServers) != 0 {
		t.Fatalf("inline subagent missing default empty mcp_servers: %s, %v", inlineSnapshot, err)
	}
	withMCP, err := harnessInlineSnapshot(json.RawMessage(`{"model":{"id":"m"},"tools":[],"mcp_servers":[{"type":"url","name":"srv","url":"https://example.com"}]}`), "helper")
	if err != nil {
		t.Fatal(err)
	}
	inlineParsed.MCPServers = nil
	if err := json.Unmarshal(withMCP, &inlineParsed); err != nil || len(inlineParsed.MCPServers) != 1 {
		t.Fatalf("inline subagent did not inherit parent mcp_servers: %s, %v", withMCP, err)
	}
	inherited, err := AgentSnapshotHasSkills(inlineSnapshot)
	if err != nil || !inherited {
		t.Fatalf("inline subagent did not inherit parent skills: %s, %v", inlineSnapshot, err)
	}
	childInline := db.HarnessTurnClaim{Subagent: &db.SessionThread{AgentSnapshot: inlineSnapshot}}
	tools, err = HarnessExecutionTools(skillSession, childInline)
	if err != nil || !hasSkill(tools) {
		t.Fatalf("skill tool missing on inline subagent with inherited skills: %+v, %v", tools, err)
	}
}

func TestHarnessSkillToolHiddenFromPublicToolUseAndValidated(t *testing.T) {
	tool := ModelRequestToolUse{ID: "call_skill", Name: sessioncontract.HarnessSkillTool, Input: json.RawMessage(`{"name":"pdf"}`)}
	if !validHarnessTools(ModelRequestResult{ToolUses: []ModelRequestToolUse{tool}, ToolUseIDs: []string{tool.ID}}) {
		t.Fatal("valid skill tool call was rejected")
	}
	payloads, err := (&Service{}).modelToolUsePayloads(t.Context(), &ModelRequest{CodeSessionID: "cse_test"}, []ModelRequestToolUse{tool}, time.Now().UTC(), nil)
	if err != nil || len(payloads) != 0 {
		t.Fatalf("skill tool produced public payload or error: %v, %v", payloads, err)
	}
	validInjected := []harness.MessageWithID{
		{ID: "m1", Message: harness.UserMessage{Text: "<system-reminder>", Source: &harness.UserMessageSource{Kind: harness.MessageSourceSkillCatalog, Form: toolskill.CatalogForm}}},
		{ID: "m2", Message: harness.UserMessage{Text: "<skill_content>", Source: &harness.UserMessageSource{Kind: harness.MessageSourceSkillInvocation, Name: "pdf", Form: skill.InvocationForm}}},
		{ID: "m3", Message: harness.UserMessage{
			Text: "\n\n<system-reminder>\nRuntime time context\n</system-reminder>\n\n",
			Source: &harness.UserMessageSource{
				Kind:        harness.MessageSourceTimeContext,
				Form:        "snapshot",
				SampledAtMs: 1765260000000,
				Sections:    []harness.ContextSection{{Name: "time-context", Text: "\n\n<system-reminder>\nRuntime time context\n</system-reminder>\n\n"}},
			},
		}},
		{ID: "m4", Message: harness.UserMessage{
			Text: "Current runtime context. This snapshot supersedes earlier runtime-context snapshots.\n\nWorking directory: /workspace",
			Source: &harness.UserMessageSource{
				Kind:     harness.MessageSourceRuntimeContext,
				Form:     "snapshot",
				Sections: []harness.ContextSection{{Name: "working-directory", Text: "Working directory: /workspace"}},
			},
		}},
		{ID: "m5", Message: harness.UserMessage{
			Text: "Current runtime context. No runtime context is currently active; this supersedes earlier runtime-context snapshots.",
			Source: &harness.UserMessageSource{
				Kind:   harness.MessageSourceRuntimeContext,
				Form:   "snapshot",
				Update: true,
			},
		}},
	}
	if err := validateHarnessInjectedMessages(validInjected); err != nil {
		t.Fatalf("valid injected messages rejected: %v", err)
	}
	for _, bad := range [][]harness.MessageWithID{
		{{ID: "", Message: harness.UserMessage{Text: "x", Source: &harness.UserMessageSource{Kind: harness.MessageSourceSkillCatalog, Form: toolskill.CatalogForm}}}},
		{{ID: "m", Message: harness.UserMessage{Text: "x", Source: &harness.UserMessageSource{Kind: harness.MessageSourceSkillCatalog}}}},
		{{ID: "m", Message: harness.UserMessage{Text: "x", Source: &harness.UserMessageSource{Kind: harness.MessageSourceSkillCatalog, Form: "snapshot"}}}},
		{{ID: "m", Message: harness.UserMessage{Text: "x"}}},
		{{ID: "m", Message: harness.UserMessage{Text: "x", Source: &harness.UserMessageSource{Kind: "other"}}}},
		{{ID: "m", Message: harness.UserMessage{Text: "x", Source: &harness.UserMessageSource{Kind: harness.MessageSourceSkillInvocation, Name: "pdf"}}}},
		{{ID: "m", Message: harness.UserMessage{Text: "x", Source: &harness.UserMessageSource{Kind: harness.MessageSourceSkillInvocation, Name: "Bad Name", Form: skill.InvocationForm}}}},
		{{ID: "m", Message: harness.UserMessage{Text: "x", Source: &harness.UserMessageSource{Kind: harness.MessageSourceTimeContext}}}},
		{{ID: "m", Message: harness.UserMessage{Text: "x", Source: &harness.UserMessageSource{Kind: harness.MessageSourceTimeContext, Form: "snapshot", SampledAtMs: 1}}}},
		{{ID: "m", Message: harness.UserMessage{Text: "x", Source: &harness.UserMessageSource{Kind: harness.MessageSourceTimeContext, Form: "snapshot", SampledAtMs: 1, Sections: []harness.ContextSection{{Name: "time-context", Text: ""}}}}}},
		{{ID: "m", Message: harness.UserMessage{Text: "x", Source: &harness.UserMessageSource{Kind: harness.MessageSourceRuntimeContext}}}},
		{{ID: "m", Message: harness.UserMessage{Text: "x", Source: &harness.UserMessageSource{Kind: harness.MessageSourceRuntimeContext, Form: "snapshot"}}}},
		{{ID: "m", Message: harness.UserMessage{Text: "x", Source: &harness.UserMessageSource{Kind: harness.MessageSourceRuntimeContext, Form: "snapshot", Sections: []harness.ContextSection{{Name: "cwd", Text: ""}}}}}},
		{{ID: "m", Message: harness.UserMessage{Text: "x", Source: &harness.UserMessageSource{Kind: harness.MessageSourceRuntimeContext, Form: "snapshot", Sections: []harness.ContextSection{{Name: "", Text: "cwd"}}}}}},
	} {
		if err := validateHarnessInjectedMessages(bad); !errors.Is(err, ErrProtocol) {
			t.Fatalf("invalid injected message accepted: %+v, err=%v", bad, err)
		}
	}
}

type mapSkillReader struct {
	files map[string]string
	err   error
}

func (r *mapSkillReader) ReadSessionSkill(_ context.Context, _, _, directory string) ([]byte, error) {
	if r.err != nil {
		return nil, r.err
	}
	content, ok := r.files[directory]
	if !ok {
		return nil, db.ErrNotFound
	}
	return []byte(content), nil
}

func TestResolveHarnessSkillOutcomePoliciesAndVerbatimBody(t *testing.T) {
	largeBody := strings.Repeat("instructions-line\n", 5000)
	reader := &mapSkillReader{files: map[string]string{
		"pdf":      "---\nname: pdf\ndescription: Read PDF\n---\n" + largeBody,
		"disabled": "---\nname: disabled\ndescription: Manual only\ndisable-model-invocation: true\n---\nSECRET_BODY",
	}}
	service := &Service{skillReader: reader}
	record := db.CodeSession{
		WorkspaceUUID:     "ws",
		SessionExternalID: "sess",
		Metadata: json.RawMessage(`{"config":{
			"runtime_skills":[
				{"name":"pdf","description":"Read PDF","path":"/root/.claude/skills/pdf/SKILL.md"},
				{"name":"disabled","description":"Manual only","path":"/root/.claude/skills/disabled/SKILL.md"}
			],
			"skill_directories":{
				"custom:skill_pdf:latest":"pdf",
				"custom:skill_disabled:latest":"disabled"
			}
		}}`),
	}
	snapshot := json.RawMessage(`{"skills":[{"type":"custom","skill_id":"skill_pdf"},{"type":"custom","skill_id":"skill_disabled"}]}`)

	okResult := service.resolveHarnessSkillOutcome(t.Context(), record, snapshot, "", json.RawMessage(`{"name":"pdf"}`))
	if okResult.Failed || !strings.Contains(okResult.Text, strings.TrimSpace(largeBody)) || len(okResult.Text) <= sessioncontract.HarnessToolResultMaxBytes {
		t.Fatalf("expected verbatim large skill content, failed=%t len=%d", okResult.Failed, len(okResult.Text))
	}
	disabledResult := service.resolveHarnessSkillOutcome(t.Context(), record, snapshot, "", json.RawMessage(`{"name":"disabled"}`))
	if !disabledResult.Failed || !strings.Contains(disabledResult.Text, "not available for model invocation") || strings.Contains(disabledResult.Text, "SECRET_BODY") {
		t.Fatalf("unexpected disabled skill result: %+v", disabledResult)
	}
	unknownResult := service.resolveHarnessSkillOutcome(t.Context(), record, snapshot, "", json.RawMessage(`{"name":"missing"}`))
	if !unknownResult.Failed || !strings.Contains(unknownResult.Text, "unknown or no longer available") {
		t.Fatalf("unexpected unknown skill result: %+v", unknownResult)
	}
	invalidName := service.resolveHarnessSkillOutcome(t.Context(), record, snapshot, "", json.RawMessage(`{"name":"Bad Name"}`))
	if !invalidName.Failed || !strings.Contains(invalidName.Text, "invalid skill name") {
		t.Fatalf("unexpected invalid name result: %+v", invalidName)
	}
	reader.err = errors.New("filestore unavailable")
	failedRead := service.resolveHarnessSkillOutcome(t.Context(), record, snapshot, "", json.RawMessage(`{"name":"pdf"}`))
	if !failedRead.Failed {
		t.Fatalf("expected failed tool result when filestore read fails: %+v", failedRead)
	}
}
