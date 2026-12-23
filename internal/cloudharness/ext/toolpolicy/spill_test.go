package toolpolicy_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/toolpolicy"
)

func TestSpillNoticeFormatAndRecognition(t *testing.T) {
	ref := toolpolicy.SpillRef{
		Locator:       "/spill/output.txt",
		RetrievalHint: "Read the file.",
	}
	historical := "(Omitted 50000 bytes. Full formatted result stored at: /spill/output.txt. Read the file.)"
	if got := toolpolicy.FormatSpillNotice(toolpolicy.SpillOmission{Kind: toolpolicy.SpillOmissionExact, Count: 50000}, ref); got != historical {
		t.Fatalf("FormatSpillNotice = %q, want %q", got, historical)
	}
	if !toolpolicy.HasSpillNotice(historical) {
		t.Fatal("expected historical notice to be recognized")
	}
	if !toolpolicy.HasSpillNotice("failed\n[exit code: 7]\n\n" + historical) {
		t.Fatal("expected trailing notice after preview to be recognized")
	}

	for _, omitted := range []toolpolicy.SpillOmission{
		{Kind: toolpolicy.SpillOmissionNone},
		{Kind: toolpolicy.SpillOmissionUnknown},
		{Kind: toolpolicy.SpillOmissionExact, Count: 0},
	} {
		notice := toolpolicy.FormatSpillNotice(omitted, ref)
		if !toolpolicy.HasSpillNotice(notice) || !toolpolicy.HasSpillNotice("preview\n\n"+notice) {
			t.Fatalf("notice %q was not recognized", notice)
		}
	}

	opaqueNotice := toolpolicy.FormatSpillNotice(toolpolicy.SpillOmission{Kind: toolpolicy.SpillOmissionExact, Count: 42}, toolpolicy.SpillRef{
		Locator:       "/spill/报告 (1).txt",
		RetrievalHint: "Read it.\n\n(additional guidance)",
	})
	if !toolpolicy.HasSpillNotice(opaqueNotice) || !toolpolicy.HasSpillNotice("preview\n\n"+opaqueNotice) {
		t.Fatalf("opaque notice %q was not recognized", opaqueNotice)
	}

	prefix := strings.Repeat("\n\n(ordinary output", 2000)
	if toolpolicy.HasSpillNotice(prefix + ")") {
		t.Fatal("expected repeated non-notice prefix to be rejected")
	}
	validNotice := toolpolicy.FormatSpillNotice(toolpolicy.SpillOmission{Kind: toolpolicy.SpillOmissionExact, Count: 42}, ref)
	if !toolpolicy.HasSpillNotice(prefix + "\n\n" + validNotice) {
		t.Fatal("expected trailing notice after repeated non-notice prefix to be recognized")
	}

	for _, bad := range []string{
		"",
		"ordinary output)",
		"(ordinary output)",
		"(Omitted bytes. Full formatted result stored at: /tmp/a. Read it.)",
		"\n\n(ordinary output)",
		"prefix" + validNotice,
		validNotice[:len(validNotice)-1],
		validNotice + "\nother output",
		strings.Replace(validNotice, "42", "-1", 1),
		strings.Replace(validNotice, "42", "1.5", 1),
		strings.Replace(validNotice, "42", "0042", 1),
		strings.Replace(validNotice, "Omitted", "Ignored", 1),
		strings.Replace(validNotice, ". Read the file.", "", 1),
	} {
		if toolpolicy.HasSpillNotice(bad) {
			t.Fatalf("expected invalid notice %q to be rejected", bad)
		}
	}
}

func TestRetainTextPreservesHeadTailAndUTF8Boundaries(t *testing.T) {
	full := "AA" + "B1B2B3B4B5" + "CC"
	retained := toolpolicy.RetainText(full, 8)
	if retained.Head != "AAB1" || retained.Tail != "B5CC" || retained.OmittedBytes != len(full)-8 {
		t.Fatalf("retained = %+v", retained)
	}

	unchanged := toolpolicy.RetainText("ABCD", 100)
	if unchanged.Head != "ABCD" || unchanged.Tail != "" || unchanged.OmittedBytes != 0 {
		t.Fatalf("unchanged = %+v", unchanged)
	}

	zero := toolpolicy.RetainText("雪", 0)
	if zero.Head != "" || zero.Tail != "" || zero.OmittedBytes != 3 {
		t.Fatalf("zero = %+v", zero)
	}

	emoji := "A😀middle😀Z"
	emojiRetained := toolpolicy.RetainText(emoji, 6)
	if !utf8.ValidString(emojiRetained.Head) || !utf8.ValidString(emojiRetained.Tail) {
		t.Fatalf("invalid utf8 in retained = %+v", emojiRetained)
	}
	if emojiRetained.Head != "A" || emojiRetained.Tail != "Z" {
		t.Fatalf("emoji retained = %+v, want head=A tail=Z", emojiRetained)
	}
	if emojiRetained.OmittedBytes != len(emoji)-len(emojiRetained.Head)-len(emojiRetained.Tail) {
		t.Fatalf("omitted bytes mismatch: %+v", emojiRetained)
	}
}

func TestFormatSpilledTextRespectsPreviewMaxBytesAndMaxRunes(t *testing.T) {
	ref := toolpolicy.SpillRef{
		Locator:       "/mnt/user-data/tool_results/Bash.txt",
		RetrievalHint: "Use Read with start_line/end_line, or Grep this path to search within it.",
	}
	body := strings.Repeat("HEAD", 120) + "MIDDLE_SECRET" + strings.Repeat("TAIL", 120)
	preview, ok := toolpolicy.FormatSpilledText(body, 320, ref)
	if !ok || len(preview) > 320 || !strings.HasPrefix(preview, "HEAD") ||
		!strings.Contains(preview, "\n\n[...]\n\n") ||
		strings.Contains(preview, "MIDDLE_SECRET") ||
		!strings.Contains(preview, "TAIL") ||
		!toolpolicy.HasSpillNotice(preview) {
		t.Fatalf("unexpected spilled preview: ok=%t len=%d text=%q", ok, len(preview), preview)
	}

	cjkBody := strings.Repeat("你", 200) + "MIDDLE" + strings.Repeat("好", 200)
	byteLimited, ok := toolpolicy.FormatSpilledTextWithLimits(cjkBody, 512, 0, ref)
	if !ok || len(byteLimited) > 512 || !utf8.ValidString(byteLimited) || !toolpolicy.HasSpillNotice(byteLimited) {
		t.Fatalf("byte-limited preview exceeded 512: ok=%t len=%d text=%q", ok, len(byteLimited), byteLimited)
	}

	runeLimited, ok := toolpolicy.FormatSpilledTextWithLimits(cjkBody, 0, 220, ref)
	if !ok || utf8.RuneCountInString(runeLimited) > 220 || !toolpolicy.HasSpillNotice(runeLimited) {
		t.Fatalf("rune-limited preview exceeded 220: ok=%t runes=%d text=%q", ok, utf8.RuneCountInString(runeLimited), runeLimited)
	}
}
