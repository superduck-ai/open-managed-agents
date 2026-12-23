package toolpolicy_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/toolpolicy"
)

func TestTruncateToolOutput(t *testing.T) {
	if got := toolpolicy.TruncateToolOutput("hello", 10, 10, "..."); got != "hello" {
		t.Fatalf("within limit = %q, want hello", got)
	}
	if got := toolpolicy.TruncateToolOutput("hello", 0, 0, "..."); got != "hello" {
		t.Fatalf("zero limits = %q, want hello", got)
	}

	text := strings.Repeat("你", 10)
	byteTruncated := toolpolicy.TruncateToolOutput(text, 20, 0, "...")
	if len(byteTruncated) > 20 || !strings.HasSuffix(byteTruncated, "...") || !utf8.ValidString(byteTruncated) {
		t.Fatalf("byte-truncated = %q (len=%d)", byteTruncated, len(byteTruncated))
	}

	runeTruncated := toolpolicy.TruncateToolOutput(text, 0, 6, "...")
	if runeTruncated != "你你你..." {
		t.Fatalf("rune-truncated = %q, want 你你你...", runeTruncated)
	}

	if got := toolpolicy.TruncateToolOutput(text, 2, 0, "..."); got != "..." {
		t.Fatalf("tiny byte limit = %q, want ...", got)
	}
	if got := toolpolicy.TruncateToolOutput(text, 0, 2, "..."); got != "..." {
		t.Fatalf("tiny rune limit = %q, want ...", got)
	}
}
