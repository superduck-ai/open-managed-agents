package systemprompt

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

const (
	SnapshotForm          = "snapshot"
	SnapshotInitialHeader = "The following information describes your current session:"
	SnapshotHeader        = "The following information describes your current session. It replaces earlier versions of this context, including any retained in conversation summaries."
	SnapshotClearedNotice = "<system-reminder>\nCurrent runtime context: none. Earlier runtime-context snapshots no longer apply.\n</system-reminder>"
)

var closingSystemReminderPattern = regexp.MustCompile(`(?i)</system-reminder\s*>`)

func FormatContextSnapshot(contexts []harness.AssembledContext, supersedes bool) (string, []harness.ContextSection) {
	sections := make([]harness.ContextSection, 0, len(contexts))
	parts := make([]string, 0, len(contexts))
	for _, item := range contexts {
		trimmed := strings.TrimSpace(item.Text)
		if trimmed == "" {
			continue
		}
		sections = append(sections, harness.ContextSection{
			Name: item.Name,
			Text: trimmed,
		})
		parts = append(parts, trimmed)
	}
	if len(sections) == 0 {
		return "", nil
	}
	intro := SnapshotInitialHeader
	if supersedes {
		intro = SnapshotHeader
	}
	body := closingSystemReminderPattern.ReplaceAllStringFunc(strings.Join(parts, "\n\n"), func(tag string) string {
		return "<\\" + tag[1:]
	})
	return "<system-reminder>\n" + intro + "\n\n" + body + "\n</system-reminder>", sections
}

func latestRuntimeContextState(history []harness.Message) ([]harness.ContextSection, bool, bool) {
	for i := len(history) - 1; i >= 0; i-- {
		user, ok := history[i].(harness.UserMessage)
		if !ok || user.Source == nil {
			continue
		}
		if user.Source.Kind == harness.MessageSourceCompactionCheckpoint {
			return nil, false, true
		}
		if user.Source.Kind == harness.MessageSourceRuntimeContext && user.Source.Form == SnapshotForm {
			return user.Source.Sections, true, true
		}
	}
	return nil, false, false
}

func contextSectionsEqual(left, right []harness.ContextSection) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i].Name != right[i].Name || left[i].Text != right[i].Text {
			return false
		}
	}
	return true
}

func runtimeContextHistoryGeneration(history []harness.Message) (string, int) {
	count := 0
	for i := len(history) - 1; i >= 0; i-- {
		user, ok := history[i].(harness.UserMessage)
		if !ok || user.Source == nil {
			continue
		}
		if user.Source.Kind == harness.MessageSourceCompactionCheckpoint {
			scope := user.Source.CompactionID
			if scope == "" {
				sum := sha256.Sum256([]byte(user.Text))
				scope = "cp-" + hex.EncodeToString(sum[:4])
			}
			return scope, count
		}
		if user.Source.Kind == harness.MessageSourceRuntimeContext && user.Source.Form == SnapshotForm {
			count++
		}
	}
	return "", count
}

func snapshotMessageID(inputs []harness.StepInput, history []harness.Message, body string) string {
	sum := sha256.Sum256([]byte(body))
	digest := hex.EncodeToString(sum[:8])
	if len(inputs) > 0 && inputs[0].DedupID != "" {
		return inputs[0].DedupID + ":runtime-context:" + digest
	}
	compactionScope, count := runtimeContextHistoryGeneration(history)
	if compactionScope != "" {
		return "runtime-context:" + compactionScope + ":" + strconv.Itoa(count) + ":" + digest
	}
	return "runtime-context:" + strconv.Itoa(count) + ":" + digest
}
