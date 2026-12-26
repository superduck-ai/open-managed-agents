package harnesstranscript

import (
	"regexp"
	"slices"
	"strings"
)

var (
	currentWork = regexp.MustCompile(`(?m)^#{0,6}\s*8\.\s+Current Work`)
	nextSection = regexp.MustCompile(`(?m)^#{0,6}\s*\d+\.\s+[A-Z]`)
	identifier  = regexp.MustCompile(`[A-Z][A-Za-z0-9_]{3,}|[a-z][a-z0-9_]{5,}`)
	stopWords   = strings.Fields("section summary current work errors analysis primary request intent technical concepts pending problem solving include outline describe specific messages feedback snippet snippets session explicit thorough language important convention")
)

func summaryKeywords(text string) string {
	if loc := currentWork.FindStringIndex(text); loc != nil {
		text = text[loc[1]:]
		if next := nextSection.FindStringIndex(text); next != nil {
			text = text[:next[0]]
		}
	}
	var keywords []string
	for len(keywords) < 8 {
		match := identifier.FindStringIndex(text)
		if match == nil {
			break
		}
		word := text[match[0]:match[1]]
		text = text[match[1]:]
		if !slices.Contains(stopWords, strings.ToLower(word)) && !slices.Contains(keywords, word) {
			keywords = append(keywords, word)
		}
	}
	return strings.Join(keywords, ", ")
}
