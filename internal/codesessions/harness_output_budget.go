package codesessions

import (
	"context"
	"encoding/base64"
	"fmt"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/toolpolicy"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sandboxmount"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

const localBashFallbackNotice = "Note: Filestore upload failed; full output fell back to a temporary sandbox-local path and will become unavailable if the sandbox is replaced."

func safeBashOutputFilename(base string) bool {
	if !strings.HasPrefix(base, "bash_") {
		return false
	}
	for _, c := range base {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func localBashFile(name string) bool {
	return path.Dir(name) == "/tmp/tool-outputs" && path.Clean(name) == name && safeBashOutputFilename(path.Base(name))
}

func persistedBashFile(name string) bool {
	return path.Dir(name) == sandboxmount.SandboxToolResultsMount && path.Clean(name) == name && safeBashOutputFilename(path.Base(name))
}

func (s sandboxBashSummary) fullText() (string, bool) {
	const limit = 1 << 20
	if (s.Status != "completed" && s.Status != "timed_out" && s.Status != "cancelled") || s.Error != "" || s.CombinedBase64 == "" || len(s.CombinedBase64) > base64.StdEncoding.EncodedLen(limit) || s.StdoutBytes < 0 || s.StderrBytes < 0 || s.StdoutBytes > limit || s.StderrBytes > limit-s.StdoutBytes {
		return "", false
	}
	data, err := base64.StdEncoding.DecodeString(s.CombinedBase64)
	if err != nil || len(data) != s.StdoutBytes+s.StderrBytes || !utf8.Valid(data) || strings.IndexByte(string(data), 0) >= 0 {
		return "", false
	}
	return string(data), true
}

func bashOutputReference(ctx context.Context, s sandboxBashSummary, store toolpolicy.SpillStore, session, callID string) (string, string, bool) {
	if s.Status == "running" {
		return "", "", false
	}
	if persistedBashFile(s.OutputFile) {
		return s.OutputFile, "", false
	}
	if !localBashFile(s.OutputFile) {
		return "", "", false
	}
	if store != nil && session != "" && callID != "" {
		if full, ok := s.fullText(); ok {
			ref, err := store.SaveText(ctx, toolpolicy.SaveTextSpill{Owner: toolpolicy.SpillOwner{SessionID: session}, Source: toolpolicy.SpillSource{Kind: "tool", ToolName: "bash", CallID: callID, Label: "combined"}, Content: full})
			if err == nil && ref.Locator != "" {
				return ref.Locator, ref.RetrievalHint, false
			}
		}
	}
	if s.StdoutFile == s.OutputFile+".stdout" && s.Stdout != nil && len(*s.Stdout) > 4096 && !strings.Contains((*s.Stdout)[:4096], "\n") {
		return s.OutputFile, "For long lines or JSON, inspect raw stdout with Bash and a script: " + s.StdoutFile, true
	}
	return s.OutputFile, "", true
}

func limitBashBody(ctx context.Context, call db.SandboxToolCall, s sandboxBashSummary, body string, store toolpolicy.SpillStore, session string, budget int) string {
	locator, hint, temporary := bashOutputReference(ctx, s, store, session, call.UUID)
	if locator == "" {
		return limitBatchText(ctx, call.ToolName, call.UUID, body, store, session, budget)
	}
	if locator != s.OutputFile {
		body = strings.Replace(body, "full output in "+s.OutputFile+"]", "full output saved to "+locator+"]", 1)
	}
	var notices []string
	if temporary {
		notices = append(notices, localBashFallbackNotice)
	}
	if hint != "" {
		notices = append(notices, hint)
	}
	suffix := strings.Join(notices, "\n")
	capBytes := sessioncontract.HarnessToolResultMaxBytes
	if budget > 0 {
		capBytes = min(capBytes, budget)
	}
	markerLabel := "Full output saved to: "
	if temporary {
		markerLabel = "Full output: "
	}
	if len(body) > capBytes {
		marker := "\n[" + markerLabel + locator + "]\n"
		retainBudget := max(0, capBytes-len(marker)-len(suffix)-1)
		kept := toolpolicy.RetainText(body, retainBudget)
		body = kept.Head + marker + kept.Tail
	} else if !strings.Contains(body, locator) {
		body = appendSandboxFooterLine(body, "["+markerLabel+locator+"]")
	}
	for _, notice := range notices {
		body = appendSandboxFooterLine(body, notice)
	}
	return body
}

func pagedRead(text string, budget int) string {
	if budget < 256 || len(text) <= budget {
		return text
	}
	cut := strings.LastIndexByte(text[:budget-128], '\n')
	if cut <= 0 {
		return text
	}
	nextLine, _, ok := strings.Cut(text[cut+1:], "\t")
	number, err := strconv.Atoi(nextLine)
	if !ok || err != nil || number < 2 {
		return text
	}
	return text[:cut] + fmt.Sprintf("\n[Batch preview limited. Continue with Read start_line=%d.]", number-1)
}

func limitBatchText(ctx context.Context, name, id, text string, store toolpolicy.SpillStore, session string, budget int) string {
	if budget > 0 && len(text) > budget {
		if strings.EqualFold(name, "read") {
			text = pagedRead(text, budget)
		} else if !toolpolicy.HasSpillNotice(text) && store != nil && session != "" {
			if preview, ok := SpillHarnessToolPreview(ctx, name, id, text, store, session, budget); ok {
				return preview
			}
		}
	}
	return applyHarnessToolOutputLimit(ctx, name, id, text, store, session)
}

func ToolBatchShare(ctx context.Context, database *db.DB, ref db.HarnessTurnRef, id string, size int) int {
	if size <= toolpolicy.BatchTextBytes/db.HarnessMaxParallelToolCalls || database == nil || id == "" {
		return 0
	}
	count, err := database.CountHarnessBatchTools(ctx, ref, id)
	if err != nil {
		return 0
	}
	return toolpolicy.BatchShare(count)
}
