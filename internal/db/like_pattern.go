package db

import "strings"

var likePatternReplacer = strings.NewReplacer(
	`\`, `\\`,
	`%`, `\%`,
	`_`, `\_`,
)

func likeContainsPattern(search string) string {
	if search == "" {
		return ""
	}
	return "%" + likePatternReplacer.Replace(search) + "%"
}
