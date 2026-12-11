package codesessions

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/skill"
	"go.yaml.in/yaml/v3"
)

const (
	HarnessSkillProviderName = "oma"

	harnessSkillMountPrefix = "/root/.claude/skills/"
	harnessSkillFileSuffix  = "/SKILL.md"
)

type HarnessSkillDocument struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Version     string `json:"version,omitempty"`
	Path        string `json:"path"`
	Document    string `json:"document"`
}

type HarnessSkillCatalogResponse struct {
	Skills []HarnessSkillDocument `json:"skills"`
}

func AgentSnapshotHasSkills(snapshot json.RawMessage) (bool, error) {
	if len(snapshot) == 0 || string(snapshot) == "null" {
		return false, nil
	}
	var agent struct {
		Skills []json.RawMessage `json:"skills"`
	}
	if err := json.Unmarshal(snapshot, &agent); err != nil {
		return false, err
	}
	return len(agent.Skills) > 0, nil
}

func ParseHarnessSkillCatalog(documents []HarnessSkillDocument) ([]skill.Summary, error) {
	seen := make(map[string]struct{}, len(documents))
	result := make([]skill.Summary, 0, len(documents))
	for _, entry := range documents {
		definition, _, err := ParseHarnessSkillDocument(entry)
		if err != nil {
			return nil, err
		}
		if _, duplicate := seen[definition.Name]; duplicate {
			return nil, fmt.Errorf("duplicate session skill name: %s", definition.Name)
		}
		seen[definition.Name] = struct{}{}
		result = append(result, definition.Summary)
	}
	slices.SortFunc(result, func(a, b skill.Summary) int {
		return strings.Compare(a.Name, b.Name)
	})
	return result, nil
}

func ParseHarnessSkillDocument(entry HarnessSkillDocument) (skill.Definition, string, error) {
	directory, resourceDir, err := parseHarnessSkillPath(entry.Path)
	if err != nil {
		return skill.Definition{}, "", err
	}
	text := strings.ReplaceAll(entry.Document, "\r\n", "\n")
	frontmatter, body, hasFrontmatter, err := splitHarnessSkillFrontmatter(text)
	if err != nil {
		return skill.Definition{}, "", err
	}
	name := strings.TrimSpace(entry.Name)
	description := strings.TrimSpace(entry.Description)
	modelInvocable := true
	userInvocable := true
	if hasFrontmatter {
		fields, err := parseHarnessSkillFrontmatter(frontmatter)
		if err != nil {
			return skill.Definition{}, "", err
		}
		if fields.hasName {
			name = fields.name
		}
		if fields.hasDescription {
			description = fields.description
		}
		if fields.hasDisableModelInvocation {
			modelInvocable = !fields.disableModelInvocation
		}
		if fields.hasUserInvocable {
			userInvocable = fields.userInvocable
		}
	}
	if !skill.IsName(name) || description == "" {
		return skill.Definition{}, "", errors.New("skill requires a valid name and description")
	}
	return skill.Definition{
		Summary: skill.Summary{
			Name:        name,
			Description: description,
			Path:        entry.Path,
			Invocation: skill.InvocationPolicy{
				ModelInvocable: modelInvocable,
				UserInvocable:  userInvocable,
			},
			Source:   HarnessSkillProviderName,
			Provider: HarnessSkillProviderName,
			ResourceBase: &skill.ResourceBase{
				Kind: skill.ResourceBaseDirectory,
				Path: resourceDir,
			},
		},
		Content: strings.TrimSpace(body),
	}, directory, nil
}

func HarnessSkillDirectory(skillPath string) (string, error) {
	directory, _, err := parseHarnessSkillPath(skillPath)
	return directory, err
}

func parseHarnessSkillPath(skillPath string) (string, string, error) {
	trimmed, ok := strings.CutPrefix(skillPath, harnessSkillMountPrefix)
	if !ok {
		return "", "", errors.New("invalid session skill path")
	}
	directory, ok := strings.CutSuffix(trimmed, harnessSkillFileSuffix)
	if !ok || directory == "" || directory == "." || directory == ".." || strings.Contains(directory, "/") {
		return "", "", errors.New("invalid session skill path")
	}
	return directory, path.Dir(skillPath), nil
}

func splitHarnessSkillFrontmatter(text string) (string, string, bool, error) {
	if !strings.HasPrefix(text, "---\n") {
		return "", text, false, nil
	}
	rest := text[4:]
	lines := strings.SplitAfter(rest, "\n")
	offset := 0
	for index, line := range lines {
		if strings.TrimSuffix(line, "\n") == "---" {
			if index == 0 {
				return "", "", false, errors.New("unterminated skill frontmatter")
			}
			yamlContent := strings.TrimSuffix(rest[:offset], "\n")
			body := rest[offset+len(line):]
			return yamlContent, body, true, nil
		}
		offset += len(line)
	}
	return "", "", false, errors.New("unterminated skill frontmatter")
}

type harnessSkillFrontmatterFields struct {
	hasName                   bool
	name                      string
	hasDescription            bool
	description               string
	hasDisableModelInvocation bool
	disableModelInvocation    bool
	hasUserInvocable          bool
	userInvocable             bool
}

func parseHarnessSkillFrontmatter(raw string) (harnessSkillFrontmatterFields, error) {
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &root); err != nil {
		return harnessSkillFrontmatterFields{}, errors.New("invalid skill YAML frontmatter")
	}
	if root.Kind != yaml.DocumentNode || len(root.Content) != 1 || root.Content[0].Kind != yaml.MappingNode {
		return harnessSkillFrontmatterFields{}, errors.New("invalid skill frontmatter")
	}
	mapping := root.Content[0]
	seen := make(map[string]struct{}, len(mapping.Content)/2)
	var fields harnessSkillFrontmatterFields
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		keyNode, valNode := mapping.Content[i], mapping.Content[i+1]
		if keyNode.Kind != yaml.ScalarNode {
			return harnessSkillFrontmatterFields{}, errors.New("invalid skill YAML frontmatter")
		}
		key := keyNode.Value
		if _, duplicate := seen[key]; duplicate {
			return harnessSkillFrontmatterFields{}, errors.New("invalid skill YAML frontmatter")
		}
		seen[key] = struct{}{}
		if err := applyHarnessSkillFrontmatterField(&fields, key, valNode); err != nil {
			return harnessSkillFrontmatterFields{}, err
		}
	}
	return fields, nil
}

func applyHarnessSkillFrontmatterField(fields *harnessSkillFrontmatterFields, key string, valNode *yaml.Node) error {
	switch key {
	case "disableModelInvocation", "modelInvocable", "userInvocable":
		return fmt.Errorf("unsupported skill invocation field: %s", key)
	case "name":
		value, err := yamlStrictString(valNode, key)
		if err != nil {
			return err
		}
		fields.hasName, fields.name = true, strings.TrimSpace(value)
	case "description":
		value, err := yamlStrictString(valNode, key)
		if err != nil {
			return err
		}
		fields.hasDescription, fields.description = true, strings.TrimSpace(value)
	case "disable-model-invocation":
		value, err := yamlStrictBool(valNode, key)
		if err != nil {
			return err
		}
		fields.hasDisableModelInvocation, fields.disableModelInvocation = true, value
	case "user-invocable":
		value, err := yamlStrictBool(valNode, key)
		if err != nil {
			return err
		}
		fields.hasUserInvocable, fields.userInvocable = true, value
	}
	return nil
}

func yamlStrictString(node *yaml.Node, key string) (string, error) {
	if node.Kind != yaml.ScalarNode || node.Tag != "!!str" {
		return "", fmt.Errorf("skill %s must be a string", key)
	}
	return node.Value, nil
}

func yamlStrictBool(node *yaml.Node, key string) (bool, error) {
	if node.Kind != yaml.ScalarNode || node.Tag != "!!bool" {
		return false, fmt.Errorf("skill %s must be a boolean", key)
	}
	var value bool
	if err := node.Decode(&value); err != nil {
		return false, fmt.Errorf("skill %s must be a boolean", key)
	}
	return value, nil
}
