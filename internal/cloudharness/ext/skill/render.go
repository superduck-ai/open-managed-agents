package skill

import "strings"

func EscapeAttr(value string) string {
	return strings.NewReplacer("&", "&amp;", `"`, "&quot;", "<", "&lt;").Replace(value)
}

func EscapeText(value string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(value)
}

func RenderContent(def Definition) string {
	lines := []string{
		`<skill_content name="` + EscapeAttr(def.Name) + `">`,
		`<skill_resources>`,
	}
	lines = append(lines, renderResourceHint(def)...)
	lines = append(lines,
		`</skill_resources>`,
		``,
		`<skill_instructions>`,
		def.Content,
		`</skill_instructions>`,
		`</skill_content>`,
	)
	return strings.Join(lines, "\n")
}

func renderResourceHint(def Definition) []string {
	base := def.ResourceBase
	if base == nil {
		return []string{
			`Resources for this skill are managed by provider "` + EscapeText(def.Provider) + `".`,
			`Load referenced resources only as needed.`,
		}
	}
	switch base.Kind {
	case ResourceBaseDirectory:
		return []string{
			`Base directory for this skill: ` + EscapeText(base.Path),
			`Resolve relative paths mentioned by this skill against the base directory before using them. Load referenced resources only as needed.`,
		}
	case ResourceBaseURL:
		return []string{
			`Base URL for this skill: ` + EscapeText(base.URL),
			`Resolve relative URLs mentioned by this skill against the base URL before using them. Load referenced resources only as needed.`,
		}
	case ResourceBaseOpaque:
		return []string{
			`Resources for this skill: ` + EscapeText(base.Description),
			`Load referenced resources only as needed.`,
		}
	default:
		return []string{
			`Resources for this skill are managed by provider "` + EscapeText(def.Provider) + `".`,
			`Load referenced resources only as needed.`,
		}
	}
}
