package toolpolicy

import "unicode/utf8"

func exceedsToolOutputLimit(value string, maxBytes, maxRunes int) bool {
	if maxBytes > 0 && len(value) > maxBytes {
		return true
	}
	return maxRunes > 0 && utf8.RuneCountInString(value) > maxRunes
}

func TruncateToolOutput(value string, maxBytes, maxRunes int, suffix string) string {
	if !exceedsToolOutputLimit(value, maxBytes, maxRunes) {
		return value
	}
	if maxBytes > 0 {
		limit := maxBytes - len(suffix)
		if limit < 0 {
			limit = 0
		}
		if len(value) > limit {
			end := limit
			for end > 0 && !utf8.RuneStart(value[end]) {
				end--
			}
			value = value[:end]
		}
	}
	if maxRunes > 0 {
		suffixRunes := utf8.RuneCountInString(suffix)
		limit := maxRunes - suffixRunes
		if limit < 0 {
			limit = 0
		}
		if utf8.RuneCountInString(value) > limit {
			runes := 0
			cut := 0
			for index := range value {
				if runes == limit {
					cut = index
					break
				}
				runes++
			}
			value = value[:cut]
		}
	}
	return value + suffix
}
