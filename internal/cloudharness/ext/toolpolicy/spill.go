package toolpolicy

import (
	"context"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	spillNoticeOpen      = "("
	spillNoticeClose     = ")"
	spillNoticeLocation  = " Full formatted result stored at: "
	spillNoticeGuidance  = ". "
	spillNoticeSeparator = "\n\n"
	spillPreviewGap      = "\n\n[...]\n\n"
	defaultSpillHint     = "Use Read with start_line/end_line, or Grep this path to search within it."
)

type SpillOwner struct {
	SessionID string
}

type SpillSource struct {
	Kind     string
	ToolName string
	CallID   string
	Label    string
}

type SaveTextSpill struct {
	Owner         SpillOwner
	Source        SpillSource
	SuggestedName string
	Content       string
}

type SpillRef struct {
	Locator       string
	Bytes         int
	RetrievalHint string
}

type SpillStore interface {
	SaveText(ctx context.Context, input SaveTextSpill) (SpillRef, error)
}

type SpillOmissionKind uint8

const (
	SpillOmissionExact SpillOmissionKind = iota
	SpillOmissionNone
	SpillOmissionUnknown
)

type SpillOmission struct {
	Kind  SpillOmissionKind
	Count int
}

type RetainedText struct {
	Head         string
	Tail         string
	OmittedBytes int
}

func describeSpillOmission(omitted SpillOmission) string {
	switch omitted.Kind {
	case SpillOmissionNone:
		return "No bytes omitted."
	case SpillOmissionUnknown:
		return "Omitted unknown bytes."
	default:
		count := omitted.Count
		if count < 0 {
			count = 0
		}
		return "Omitted " + strconv.Itoa(count) + " bytes."
	}
}

func FormatSpillNotice(omitted SpillOmission, ref SpillRef) string {
	hint := ref.RetrievalHint
	if hint == "" {
		hint = defaultSpillHint
	}
	return spillNoticeOpen + describeSpillOmission(omitted) + spillNoticeLocation + ref.Locator + spillNoticeGuidance + hint + spillNoticeClose
}

func isSpillOmissionClause(text string) bool {
	if text == "No bytes omitted." || text == "Omitted unknown bytes." {
		return true
	}
	rest, ok := strings.CutPrefix(text, "Omitted ")
	if !ok {
		return false
	}
	digits, ok := strings.CutSuffix(rest, " bytes.")
	if !ok || digits == "" {
		return false
	}
	if len(digits) > 1 && digits[0] == '0' {
		return false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	_, err := strconv.Atoi(digits)
	return err == nil
}

func HasSpillNotice(text string) bool {
	if !strings.HasSuffix(text, spillNoticeClose) {
		return false
	}
	start := 0
	for {
		next := strings.Index(text[start:], spillNoticeSeparator+spillNoticeOpen)
		var candidate string
		if next < 0 {
			candidate = text[start : len(text)-len(spillNoticeClose)]
		} else {
			candidate = text[start : start+next]
		}
		location := strings.Index(candidate, spillNoticeLocation)
		if strings.HasPrefix(candidate, spillNoticeOpen) && location >= len(spillNoticeOpen) &&
			isSpillOmissionClause(candidate[len(spillNoticeOpen):location]) {
			afterLocation := start + location + len(spillNoticeLocation)
			if strings.Contains(text[afterLocation:len(text)-len(spillNoticeClose)], spillNoticeGuidance) {
				return true
			}
		}
		if next < 0 {
			return false
		}
		start += next + len(spillNoticeSeparator)
	}
}

func sliceHeadUTF8(text string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(text) <= maxBytes {
		return text
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}

func sliceTailUTF8(text string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(text) <= maxBytes {
		return text
	}
	start := len(text) - maxBytes
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	return text[start:]
}

func RetainText(text string, budgetBytes int) RetainedText {
	if budgetBytes <= 0 {
		return RetainedText{OmittedBytes: len(text)}
	}
	if len(text) <= budgetBytes {
		return RetainedText{Head: text}
	}
	headBudget := (budgetBytes + 1) / 2
	tailBudget := budgetBytes / 2
	head := sliceHeadUTF8(text, headBudget)
	remaining := text[len(head):]
	tail := sliceTailUTF8(remaining, tailBudget)
	return RetainedText{
		Head:         head,
		Tail:         tail,
		OmittedBytes: len(text) - len(head) - len(tail),
	}
}

func sliceHeadRunes(text string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := 0
	for index := range text {
		if runes == maxRunes {
			return text[:index]
		}
		runes++
	}
	return text
}

func sliceTailRunes(text string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	total := utf8.RuneCountInString(text)
	if total <= maxRunes {
		return text
	}
	skip := total - maxRunes
	runes := 0
	for index := range text {
		if runes == skip {
			return text[index:]
		}
		runes++
	}
	return ""
}

func retainTextWithLimits(text string, maxBytes, maxRunes int) RetainedText {
	if maxRunes <= 0 {
		return RetainText(text, maxBytes)
	}
	head := text
	tail := ""
	if maxBytes > 0 {
		head = sliceHeadUTF8(text, (maxBytes+1)/2)
	}
	head = sliceHeadRunes(head, (maxRunes+1)/2)
	remaining := text[len(head):]
	if remaining != "" {
		tail = remaining
		if maxBytes > 0 {
			tail = sliceTailUTF8(tail, maxBytes/2)
		}
		tail = sliceTailRunes(tail, maxRunes/2)
	}
	return RetainedText{
		Head:         head,
		Tail:         tail,
		OmittedBytes: len(text) - len(head) - len(tail),
	}
}

func FormatSpilledText(text string, maxPreviewBytes int, ref SpillRef) (string, bool) {
	return FormatSpilledTextWithLimits(text, maxPreviewBytes, 0, ref)
}

func FormatSpilledTextWithLimits(text string, maxPreviewBytes, maxPreviewRunes int, ref SpillRef) (string, bool) {
	if maxPreviewBytes <= 0 && maxPreviewRunes <= 0 {
		return "", false
	}
	worstNotice := FormatSpillNotice(SpillOmission{Kind: SpillOmissionExact, Count: len(text)}, ref)
	if exceedsToolOutputLimit(worstNotice, maxPreviewBytes, maxPreviewRunes) {
		return "", false
	}
	byteBudget := 0
	if maxPreviewBytes > 0 {
		byteBudget = maxPreviewBytes - len(spillPreviewGap) - len(spillNoticeSeparator) - len(worstNotice)
		if byteBudget <= 0 {
			return worstNotice, true
		}
	}
	runeBudget := 0
	if maxPreviewRunes > 0 {
		runeBudget = maxPreviewRunes - utf8.RuneCountInString(spillPreviewGap) - utf8.RuneCountInString(spillNoticeSeparator) - utf8.RuneCountInString(worstNotice)
		if runeBudget <= 0 {
			return worstNotice, true
		}
	}
	retained := retainTextWithLimits(text, byteBudget, runeBudget)
	notice := FormatSpillNotice(SpillOmission{Kind: SpillOmissionExact, Count: retained.OmittedBytes}, ref)
	if retained.Head == "" && retained.Tail == "" {
		if exceedsToolOutputLimit(notice, maxPreviewBytes, maxPreviewRunes) {
			return "", false
		}
		return notice, true
	}
	formatted := retained.Head + spillPreviewGap + retained.Tail + spillNoticeSeparator + notice
	if exceedsToolOutputLimit(formatted, maxPreviewBytes, maxPreviewRunes) {
		return "", false
	}
	return formatted, true
}
