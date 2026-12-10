package codesessions

import (
	"cmp"
	"embed"
	"encoding/json"
	"fmt"
	"strings"
	"text/template"
	"unicode"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

//go:embed templates/harness_*.md.tpl
var harnessPromptSources embed.FS

var harnessPromptTemplates = template.Must(template.ParseFS(harnessPromptSources, "templates/harness_*.md.tpl"))

type harnessPlatformPromptData struct {
	SubagentName      string
	DelegationEnabled bool
	InlineAgents      bool
	SkillsEnabled     bool
}

type HarnessSystemPromptLayers struct {
	Platform     string
	Environment  string
	Instructions string
	Session      string
}

func (l HarnessSystemPromptLayers) IsEmpty() bool {
	return l.Platform == "" && l.Environment == "" && l.Instructions == "" && l.Session == ""
}

func (l HarnessSystemPromptLayers) Render() string {
	parts := make([]string, 0, 4)
	for _, part := range []string{l.Platform, l.Environment, l.Instructions, l.Session} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, "\n\n")
}

func HarnessModelPromptConfiguration(claim db.HarnessTurnClaim, rootSnapshot json.RawMessage) (string, HarnessSystemPromptLayers, error) {
	var metadata struct {
		Config managedAgentRuntimeConfigSchema `json:"config"`
	}
	code := claim.CodeSession
	if err := json.Unmarshal(code.Metadata, &metadata); err != nil {
		return "", HarnessSystemPromptLayers{}, fmt.Errorf("decode harness session configuration: %w", err)
	}
	config := metadata.Config
	model, instructions := code.Model, cmp.Or(config.SystemPrompt, config.CustomSystemPrompt)
	skillsEnabled := len(config.RuntimeSkills) > 0
	if claim.Subagent == nil && len(rootSnapshot) > 0 {
		var err error
		skillsEnabled, err = AgentSnapshotHasSkills(rootSnapshot)
		if err != nil {
			return "", HarnessSystemPromptLayers{}, err
		}
	}
	data := harnessPlatformPromptData{
		DelegationEnabled: config.Subagents != nil,
		InlineAgents:      config.Subagents != nil && config.Subagents.InlineAgents,
		SkillsEnabled:     skillsEnabled,
	}
	if claim.Subagent != nil {
		var snapshot runtimeAgentSnapshot
		if err := json.Unmarshal(claim.Subagent.AgentSnapshot, &snapshot); err != nil {
			return "", HarnessSystemPromptLayers{}, err
		}
		definition, err := runtimeSubagentDefinition(snapshot, builtinToolCatalog{})
		if err != nil {
			return "", HarnessSystemPromptLayers{}, err
		}
		childSkills, err := AgentSnapshotHasSkills(claim.Subagent.AgentSnapshot)
		if err != nil {
			return "", HarnessSystemPromptLayers{}, err
		}
		model, instructions = cmp.Or(definition.Model, model), definition.SystemPrompt
		data.SubagentName = definition.Name
		data.SkillsEnabled = childSkills
	}
	platform, err := renderHarnessPrompt("harness_system.md.tpl", data)
	if err != nil {
		return "", HarnessSystemPromptLayers{}, err
	}
	layers := HarnessSystemPromptLayers{
		Platform:    platform,
		Environment: strings.TrimSpace(config.AppendSystemPrompt),
	}
	if body := strings.TrimRightFunc(instructions, unicode.IsSpace); body != "" {
		heading := "# Agent instructions"
		if data.SubagentName != "" {
			heading = "# Specialist instructions"
		}
		layers.Instructions = heading + "\n\n" + body
	}
	sessionText := "# This session\n\nWorking directory:"
	if code.WorkDir != "" {
		sessionText += " " + code.WorkDir
	}
	if memoryCatalog := strings.TrimSpace(config.MemoryCatalogPrompt); memoryCatalog != "" {
		sessionText += "\n\n" + memoryCatalog
	}
	layers.Session = sessionText
	return model, layers, nil
}

func HarnessModelConfiguration(claim db.HarnessTurnClaim, rootSnapshot json.RawMessage) (string, string, error) {
	model, layers, err := HarnessModelPromptConfiguration(claim, rootSnapshot)
	if err != nil {
		return "", "", err
	}
	return model, layers.Render(), nil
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
