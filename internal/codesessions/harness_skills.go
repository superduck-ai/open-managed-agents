package codesessions

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/sandboxtools"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"go.yaml.in/yaml/v3"
)

const (
	harnessSkillMountPrefix          = "/root/.claude/skills/"
	harnessSkillFileSuffix           = "/SKILL.md"
	harnessSkillCatalogDescMaxLength = 500
	harnessSkillIncompleteNoticeText = "Some skills could not be checked. Only confirmed skills are listed; a lower-priority definition of the same name may be selected when a preferred source is unavailable. Discovery will be retried on the next request."
)

var harnessSkillNamePattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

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

type HarnessSkillDefinition struct {
	Name           string
	Description    string
	Path           string
	Directory      string
	ResourceDir    string
	ModelInvocable bool
	UserInvocable  bool
	Content        string
}

func IsHarnessSkillName(name string) bool {
	return harnessSkillNamePattern.MatchString(name)
}

func HarnessSkillToolDefinition() sandboxtools.Definition {
	return sandboxtools.Definition{
		Name:        sessioncontract.HarnessSkillTool,
		Description: "Load the full instructions for a skill. Call it before acting on a task that names or clearly matches a skill in the session skill catalog.",
		InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["name"],"properties":{"name":{"type":"string","description":"The exact skill name from the available skills list."}}}`),
	}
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

func ParseHarnessSkillCatalog(documents []HarnessSkillDocument) ([]HarnessSkillDefinition, error) {
	seen := make(map[string]struct{}, len(documents))
	result := make([]HarnessSkillDefinition, 0, len(documents))
	for _, entry := range documents {
		definition, err := parseHarnessSkillDocument(entry)
		if err != nil {
			return nil, err
		}
		if _, duplicate := seen[definition.Name]; duplicate {
			return nil, fmt.Errorf("duplicate session skill name: %s", definition.Name)
		}
		seen[definition.Name] = struct{}{}
		result = append(result, definition)
	}
	slices.SortFunc(result, func(a, b HarnessSkillDefinition) int {
		return strings.Compare(a.Name, b.Name)
	})
	return result, nil
}

func parseHarnessSkillDocument(entry HarnessSkillDocument) (HarnessSkillDefinition, error) {
	directory, resourceDir, err := parseHarnessSkillPath(entry.Path)
	if err != nil {
		return HarnessSkillDefinition{}, err
	}
	text := strings.ReplaceAll(entry.Document, "\r\n", "\n")
	frontmatter, body, hasFrontmatter, err := splitHarnessSkillFrontmatter(text)
	if err != nil {
		return HarnessSkillDefinition{}, err
	}
	name := strings.TrimSpace(entry.Name)
	description := strings.TrimSpace(entry.Description)
	modelInvocable := true
	userInvocable := true
	if hasFrontmatter {
		fields, err := parseHarnessSkillFrontmatter(frontmatter)
		if err != nil {
			return HarnessSkillDefinition{}, err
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
	if !IsHarnessSkillName(name) || description == "" {
		return HarnessSkillDefinition{}, errors.New("skill requires a valid name and description")
	}
	return HarnessSkillDefinition{
		Name:           name,
		Description:    description,
		Path:           entry.Path,
		Directory:      directory,
		ResourceDir:    resourceDir,
		ModelInvocable: modelInvocable,
		UserInvocable:  userInvocable,
		Content:        strings.TrimSpace(body),
	}, nil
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

func RenderHarnessSkillContent(skill HarnessSkillDefinition) string {
	return strings.Join([]string{
		`<skill_content name="` + escapeSkillAttr(skill.Name) + `">`,
		`<skill_resources>`,
		`Base directory for this skill: ` + escapeSkillText(skill.ResourceDir),
		`Resolve relative paths mentioned by this skill against the base directory before using them. Load referenced resources only as needed.`,
		`</skill_resources>`,
		``,
		`<skill_instructions>`,
		skill.Content,
		`</skill_instructions>`,
		`</skill_content>`,
	}, "\n")
}

func HarnessSkillCatalogEntries(skills []HarnessSkillDefinition) []harness.SkillCatalogEntry {
	entries := make([]harness.SkillCatalogEntry, 0, len(skills))
	for _, skill := range skills {
		if !skill.ModelInvocable {
			continue
		}
		entries = append(entries, harness.SkillCatalogEntry{
			Name:        skill.Name,
			Description: normalizeSkillCatalogDescription(skill.Description, harnessSkillCatalogDescMaxLength),
		})
	}
	return entries
}

func DigestHarnessSkillCatalog(entries []harness.SkillCatalogEntry, incomplete bool) string {
	hasher := sha256.New()
	if incomplete {
		_, _ = hasher.Write([]byte("incomplete\n"))
	}
	var line bytes.Buffer
	encoder := json.NewEncoder(&line)
	encoder.SetEscapeHTML(false)
	for index, entry := range entries {
		if index > 0 {
			_, _ = hasher.Write([]byte("\n"))
		}
		line.Reset()
		_ = encoder.Encode([2]string{entry.Name, entry.Description})
		_, _ = hasher.Write(bytes.TrimSuffix(line.Bytes(), []byte("\n")))
	}
	return hex.EncodeToString(hasher.Sum(nil))
}

func RenderHarnessSkillCatalogMessage(entries []harness.SkillCatalogEntry, incomplete bool, update bool) harness.UserMessage {
	if update {
		return renderHarnessSkillCatalogUpdate(entries, incomplete)
	}
	return renderHarnessSkillCatalogInitial(entries, incomplete)
}

func renderHarnessSkillCatalogInitial(entries []harness.SkillCatalogEntry, incomplete bool) harness.UserMessage {
	header := "A skill is a reusable set of task-specific instructions. The following skills are available in this session:"
	guidance := "If the user names a skill, or the task clearly matches a skill's description, call the `skill` tool with the exact skill name before taking task actions. Load all applicable skills, then follow their full instructions. This catalog contains summaries only; do not infer or follow a skill's instructions until it has been loaded."
	if len(entries) == 0 {
		header = "No skills could be confirmed in this discovery attempt."
		guidance = "Wait for an updated catalog before calling the `skill` tool. Do not infer skill instructions from an empty catalog."
	}
	lines := []string{
		"<system-reminder>",
		header,
		"",
		"<available_skills>",
	}
	lines = append(lines, renderSkillCatalogLines(entries)...)
	lines = append(lines, "</available_skills>", "")
	if incomplete {
		lines = append(lines, harnessSkillIncompleteNoticeText, "")
	}
	lines = append(
		lines,
		guidance,
		"A user may also invoke a skill directly; its <skill_content> block then appears in this conversation. Follow it, and do not call the `skill` tool again for that skill.",
		"</system-reminder>",
	)
	return harness.UserMessage{
		Text: strings.Join(lines, "\n"),
		Source: &harness.UserMessageSource{
			Kind:       harness.MessageSourceSkillCatalog,
			Incomplete: incomplete,
			Entries:    slices.Clone(entries),
		},
	}
}

func renderHarnessSkillCatalogUpdate(entries []harness.SkillCatalogEntry, incomplete bool) harness.UserMessage {
	header := "The available skill catalog changed. This complete catalog replaces every earlier available-skills list in this session:"
	if incomplete {
		header = "Skill discovery is incomplete. This catalog of currently available skills replaces every earlier available-skills list in this session:"
	}
	lines := []string{
		"<system-reminder>",
		header,
		"",
		"<available_skills>",
	}
	lines = append(lines, renderSkillCatalogLines(entries)...)
	lines = append(lines, "</available_skills>", "")
	if incomplete {
		lines = append(lines, harnessSkillIncompleteNoticeText, "")
	}
	if len(entries) == 0 {
		if incomplete {
			lines = append(lines, "No skills could be confirmed in this discovery attempt. Do not use names from earlier skill catalogs.")
		} else {
			lines = append(lines, "No skills are currently available through the `skill` tool. Do not use names from earlier skill catalogs.")
		}
		lines = append(lines, "A user may still invoke a skill directly; its <skill_content> block then appears in this conversation. Follow it, and do not call the `skill` tool for it.")
	} else {
		lines = append(
			lines,
			"Use only names in this replacement catalog. If the user names a listed skill, or the task clearly matches its description, call the `skill` tool with the exact name before acting.",
			"A user may also invoke a skill directly; its <skill_content> block then appears in this conversation. Follow it, and do not call the `skill` tool again for that skill.",
		)
	}
	lines = append(lines, "</system-reminder>")
	return harness.UserMessage{
		Text: strings.Join(lines, "\n"),
		Source: &harness.UserMessageSource{
			Kind:       harness.MessageSourceSkillCatalog,
			Update:     true,
			Incomplete: incomplete,
			Entries:    slices.Clone(entries),
		},
	}
}

func ExtractHarnessSkillGestures(text string) []string {
	var names []string
	for _, field := range strings.Fields(text) {
		name, ok := strings.CutPrefix(field, "/")
		if !ok || !IsHarnessSkillName(name) || slices.Contains(names, name) {
			continue
		}
		names = append(names, name)
	}
	return names
}

func renderSkillCatalogLines(entries []harness.SkillCatalogEntry) []string {
	lines := make([]string, 0, len(entries))
	for _, entry := range entries {
		lines = append(lines, "- `"+entry.Name+"`: "+escapeSkillText(entry.Description))
	}
	return lines
}

func normalizeSkillCatalogDescription(value string, maxLength int) string {
	normalized := strings.Join(strings.Fields(value), " ")
	if utf8.RuneCountInString(normalized) <= maxLength {
		return normalized
	}
	runes := []rune(normalized)
	return string(runes[:maxLength-3]) + "..."
}

func escapeSkillAttr(value string) string {
	replacer := strings.NewReplacer("&", "&amp;", `"`, "&quot;", "<", "&lt;")
	return replacer.Replace(value)
}

func escapeSkillText(value string) string {
	replacer := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return replacer.Replace(value)
}
