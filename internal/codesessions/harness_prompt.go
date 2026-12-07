package codesessions

import (
	"cmp"
	"embed"
	"encoding/json"
	"fmt"
	"strings"
	"text/template"
	"time"
	"unicode"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

//go:embed templates/harness_*.md.tpl
var harnessPromptSources embed.FS

var harnessPromptTemplates = template.Must(template.ParseFS(harnessPromptSources, "templates/harness_*.md.tpl"))

type harnessSystemPromptData struct {
	SubagentName      string
	DelegationEnabled bool
	InlineAgents      bool
	SkillsEnabled     bool
	Environment       string
	Instructions      string
	WorkDir           string
	MemoryCatalog     string
}

func HarnessModelConfiguration(claim db.HarnessTurnClaim, rootSnapshot json.RawMessage) (string, string, error) {
	var metadata struct {
		Config managedAgentRuntimeConfigSchema `json:"config"`
	}
	code := claim.CodeSession
	if err := json.Unmarshal(code.Metadata, &metadata); err != nil {
		return "", "", fmt.Errorf("decode harness session configuration: %w", err)
	}
	config := metadata.Config
	model, instructions := code.Model, cmp.Or(config.SystemPrompt, config.CustomSystemPrompt)
	skillsEnabled := len(config.RuntimeSkills) > 0
	if claim.Subagent == nil && len(rootSnapshot) > 0 {
		var err error
		skillsEnabled, err = AgentSnapshotHasSkills(rootSnapshot)
		if err != nil {
			return "", "", err
		}
	}
	data := harnessSystemPromptData{
		DelegationEnabled: config.Subagents != nil,
		InlineAgents:      config.Subagents != nil && config.Subagents.InlineAgents,
		SkillsEnabled:     skillsEnabled,
		Environment:       strings.TrimSpace(config.AppendSystemPrompt),
		WorkDir:           code.WorkDir,
		MemoryCatalog:     strings.TrimSpace(config.MemoryCatalogPrompt),
	}
	if claim.Subagent != nil {
		var snapshot runtimeAgentSnapshot
		if err := json.Unmarshal(claim.Subagent.AgentSnapshot, &snapshot); err != nil {
			return "", "", err
		}
		definition, err := runtimeSubagentDefinition(snapshot, builtinToolCatalog{})
		if err != nil {
			return "", "", err
		}
		childSkills, err := AgentSnapshotHasSkills(claim.Subagent.AgentSnapshot)
		if err != nil {
			return "", "", err
		}
		model, instructions = cmp.Or(definition.Model, model), definition.SystemPrompt
		data.SubagentName = definition.Name
		data.SkillsEnabled = childSkills
	}
	data.Instructions = strings.TrimRightFunc(instructions, unicode.IsSpace)
	prompt, err := renderHarnessPrompt("harness_system.md.tpl", data)
	if err != nil {
		return "", "", err
	}
	return model, prompt, nil
}

func HarnessModelEffort(claim db.HarnessTurnClaim, rootSnapshot json.RawMessage) (string, error) {
	if claim.Subagent != nil && len(claim.Subagent.AgentSnapshot) > 0 {
		effort, hasModel, err := snapshotModelEffort(claim.Subagent.AgentSnapshot)
		if err != nil {
			return "", err
		}
		if hasModel {
			return effort, nil
		}
	}
	effort, _, err := snapshotModelEffort(rootSnapshot)
	return effort, err
}

func snapshotModelEffort(raw json.RawMessage) (string, bool, error) {
	if len(raw) == 0 {
		return "", false, nil
	}
	var snapshot struct {
		Model json.RawMessage `json:"model"`
	}
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return "", false, err
	}
	if len(snapshot.Model) == 0 || string(snapshot.Model) == "null" {
		return "", false, nil
	}
	var modelID string
	if json.Unmarshal(snapshot.Model, &modelID) == nil {
		return "", modelID != "", nil
	}
	var model struct {
		ID     string          `json:"id"`
		Effort json.RawMessage `json:"effort"`
	}
	if err := json.Unmarshal(snapshot.Model, &model); err != nil {
		return "", false, err
	}
	if len(model.Effort) == 0 || string(model.Effort) == "null" {
		return "", model.ID != "", nil
	}
	var effort string
	if json.Unmarshal(model.Effort, &effort) == nil {
		return effort, model.ID != "" || effort != "", nil
	}
	var effortObject struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(model.Effort, &effortObject); err != nil {
		return "", false, err
	}
	return effortObject.Type, model.ID != "" || effortObject.Type != "", nil
}

func HarnessTimeReminder(now time.Time) (string, error) {
	beijing := now.In(time.FixedZone("Asia/Shanghai", 8*60*60))
	data := struct{ Timestamp string }{Timestamp: beijing.Format(time.RFC3339) + "[" + beijing.Location().String() + "]"}
	return renderHarnessPrompt("harness_time_reminder.md.tpl", data)
}

func HarnessSummaryPrompt() (string, error) {
	return renderHarnessPrompt("harness_summary.md.tpl", nil)
}

func HarnessSummaryUserPrompt() string {
	return "Provide a detailed summary of our conversation above."
}

func renderHarnessPrompt(name string, data any) (string, error) {
	var prompt strings.Builder
	if err := harnessPromptTemplates.ExecuteTemplate(&prompt, name, data); err != nil {
		return "", fmt.Errorf("render harness prompt %s: %w", name, err)
	}
	return strings.TrimSuffix(prompt.String(), "\n"), nil
}
