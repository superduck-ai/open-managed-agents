package toolpolicy

import (
	"encoding/json"
	"strings"
)

const BatchTextBytes = 48 << 10

func BatchShare(count int) int {
	if count < 2 {
		return 0
	}
	return max(1024, BatchTextBytes/count)
}

func TextFormat(text string) (string, string) {
	const longHint = "Use Bash with a script to select a byte range if available. Line-based retrieval may return oversized results."
	const jsonHint = "Use Bash with jq or Python to select fields if available. Avoid reading an entire long JSON line."
	if json.Valid([]byte(text)) {
		return ".json", jsonHint
	}
	lines := 0
	possible := true
	long := false
	for line := range strings.SplitSeq(text, "\n") {
		long = long || len(line) > 4096
		if possible && len(line) > 0 {
			possible = json.Valid([]byte(line))
			lines++
		}
		if !possible && long {
			break
		}
	}
	if possible && lines > 1 {
		return ".jsonl", jsonHint
	}
	if long {
		return ".txt", longHint
	}
	return ".txt", ""
}
