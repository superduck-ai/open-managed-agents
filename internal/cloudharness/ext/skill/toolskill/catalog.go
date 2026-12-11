package toolskill

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/skill"
)

const (
	DefaultToolName                    = "skill"
	ExtensionName                      = "tool-skill"
	CatalogForm                        = "catalog"
	DefaultCatalogDescriptionMaxLength = 500
	MinCatalogDescriptionMaxLength     = 3
	DefaultPreStepPriority             = 100

	incompleteCatalogNoticeText = "Some skills could not be checked. Only confirmed skills are listed; a lower-priority definition of the same name may be selected when a preferred source is unavailable. Discovery will be retried on the next request."
)

func NormalizeDescription(value string, maxLength int) string {
	normalized := strings.Join(strings.Fields(value), " ")
	if utf8.RuneCountInString(normalized) <= maxLength {
		return normalized
	}
	runes := []rune(normalized)
	return string(runes[:maxLength-3]) + "..."
}

func CatalogEntries(skills []skill.Summary, excluded map[string]struct{}, maxLength int) []harness.SkillCatalogEntry {
	if maxLength < MinCatalogDescriptionMaxLength {
		maxLength = DefaultCatalogDescriptionMaxLength
	}
	entries := make([]harness.SkillCatalogEntry, 0, len(skills))
	for _, s := range skills {
		if !s.IsModelInvocable() {
			continue
		}
		if _, skip := excluded[s.Name]; skip {
			continue
		}
		entries = append(entries, harness.SkillCatalogEntry{
			Name:        s.Name,
			Description: NormalizeDescription(s.Description, maxLength),
		})
	}
	return entries
}

func DigestCatalog(entries []harness.SkillCatalogEntry, incomplete bool) string {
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

func RenderCatalogMessage(entries []harness.SkillCatalogEntry, incomplete bool, update bool) harness.UserMessage {
	if update {
		return renderCatalogUpdate(entries, incomplete)
	}
	return renderCatalogInitial(entries, incomplete)
}

func renderCatalogInitial(entries []harness.SkillCatalogEntry, incomplete bool) harness.UserMessage {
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
	lines = append(lines, renderCatalogLines(entries)...)
	lines = append(lines, "</available_skills>", "")
	if incomplete {
		lines = append(lines, incompleteCatalogNoticeText, "")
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
			Form:       CatalogForm,
			Incomplete: incomplete,
			Entries:    slices.Clone(entries),
		},
	}
}

func renderCatalogUpdate(entries []harness.SkillCatalogEntry, incomplete bool) harness.UserMessage {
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
	lines = append(lines, renderCatalogLines(entries)...)
	lines = append(lines, "</available_skills>", "")
	if incomplete {
		lines = append(lines, incompleteCatalogNoticeText, "")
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
			Form:       CatalogForm,
			Update:     true,
			Incomplete: incomplete,
			Entries:    slices.Clone(entries),
		},
	}
}

func renderCatalogLines(entries []harness.SkillCatalogEntry) []string {
	lines := make([]string, 0, len(entries))
	for _, entry := range entries {
		lines = append(lines, "- `"+entry.Name+"`: "+skill.EscapeText(entry.Description))
	}
	return lines
}

func RenderInvocationMessage(def skill.Definition) harness.UserMessage {
	return harness.UserMessage{
		Text: skill.RenderContent(def),
		Source: &harness.UserMessageSource{
			Kind: harness.MessageSourceSkillInvocation,
			Name: def.Name,
			Form: skill.InvocationForm,
		},
	}
}

func ExtractGestures(text string) []string {
	var names []string
	for _, field := range strings.Fields(text) {
		name, ok := strings.CutPrefix(field, "/")
		if !ok || !skill.IsName(name) || slices.Contains(names, name) {
			continue
		}
		names = append(names, name)
	}
	return names
}

func ExtractUserMessageGestures(inputs []harness.StepInput) []string {
	var names []string
	appendFrom := func(text string) {
		for _, name := range ExtractGestures(text) {
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	for _, input := range inputs {
		user, ok := input.Message.Content.(harness.UserMessage)
		if !ok {
			continue
		}
		if user.Source != nil && user.Source.Kind != "" && user.Source.Kind != "user" {
			continue
		}
		if user.Text != "" {
			appendFrom(user.Text)
		}
		for _, block := range user.Blocks {
			if block.Type == "text" && block.Text != "" {
				appendFrom(block.Text)
			}
		}
	}
	return names
}
