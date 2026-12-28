package toolpolicy

import (
	"strings"
	"testing"
)

func TestTextFormats(t *testing.T) {
	for _, v := range []struct{ data, ext, contains string }{
		{"{broken\n{}", ".txt", ""},
		{"hello\nthere", ".txt", ""},
		{strings.Repeat("x", 4200), ".txt", "range"},
		{"[1,2]", ".json", "jq"},
		{"{\"i\":1}\n{\"i\":2}\n", ".jsonl", "Python"},
	} {
		ext, hint := TextFormat(v.data)
		if ext != v.ext || !strings.Contains(hint, v.contains) {
			t.Fatal(ext, hint)
		}
	}
}
