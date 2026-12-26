package harnessworker

import (
	"regexp"
	"slices"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

var transcriptIdentifier = regexp.MustCompile(`\b[A-Za-z][A-Za-z0-9_-]{1,31}[-_][A-Za-z0-9_-]{0,24}[0-9][A-Za-z0-9_-]{0,16}\b`)

func withVisibleReferences(history []cloudharness.Message, checkpoint int) []cloudharness.Message {
	for i := len(history) - 1; i > checkpoint; i-- {
		query, ok := history[i].(cloudharness.UserMessage)
		if !ok || !query.IsHuman() {
			continue
		}
		if len(query.Text) > 4096 {
			return history
		}
		visible := visibleReferences(history[checkpoint+1:i], query.Text)
		if len(visible) == 0 {
			return history
		}
		reminder := cloudharness.UserMessage{
			Source: &cloudharness.UserMessageSource{Kind: cloudharness.MessageSourceRuntimeContext},
			Text:   "These identifiers occur in earlier user records still visible below the checkpoint: " + strings.Join(visible, ", ") + ". Consult those records first. Search the archive only for information still missing.",
		}
		return slices.Insert(history, i, cloudharness.Message(reminder))
	}
	return history
}

func visibleReferences(messages []cloudharness.Message, query string) []string {
	var visible []string
	ids := transcriptIdentifier.FindAllString(query, 12)
	if len(ids) == 0 {
		return nil
	}
	remaining := 512 << 10
	for i := len(messages) - 1; i >= 0 && remaining > 0; i-- {
		m, ok := messages[i].(cloudharness.UserMessage)
		if !ok || !m.IsHuman() {
			continue
		}
		if len(m.Text) > remaining {
			break
		}
		remaining -= len(m.Text)
		for _, id := range ids {
			if !slices.Contains(visible, id) && containsReference(m.Text, id) {
				visible = append(visible, id)
			}
		}
	}
	return visible
}

func containsReference(text, id string) bool {
	for start := 0; start < len(text); {
		i := strings.Index(text[start:], id)
		if i < 0 {
			return false
		}
		i += start
		end := i + len(id)
		if (i == 0 || !referenceByte(text[i-1])) && (end == len(text) || !referenceByte(text[end])) {
			return true
		}
		start = i + 1
	}
	return false
}

func referenceByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '-' || b == '_'
}
