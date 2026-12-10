package systemprompt

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

const (
	SnapshotForm          = "snapshot"
	SnapshotHeader        = "Current runtime context. This snapshot supersedes earlier runtime-context snapshots."
	SnapshotClearedNotice = "Current runtime context. No runtime context is currently active; this supersedes earlier runtime-context snapshots."
)

func FormatContextSnapshot(contexts []harness.AssembledContext) (string, []harness.ContextSection) {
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
	return SnapshotHeader + "\n\n" + strings.Join(parts, "\n\n"), sections
}

func latestRuntimeContextSections(history []harness.Message) ([]harness.ContextSection, bool) {
	for i := len(history) - 1; i >= 0; i-- {
		user, ok := history[i].(harness.UserMessage)
		if !ok || user.Source == nil {
			continue
		}
		if user.Source.Kind == harness.MessageSourceCompactionCheckpoint {
			return nil, false
		}
		if user.Source.Kind == harness.MessageSourceRuntimeContext && user.Source.Form == SnapshotForm {
			return user.Source.Sections, true
		}
	}
	return nil, false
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
