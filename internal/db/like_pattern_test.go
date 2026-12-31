package db

import "testing"

func TestLikeContainsPattern(t *testing.T) {
	tests := []struct {
		name   string
		search string
		want   string
	}{
		{name: "empty", search: "", want: ""},
		{name: "plain text", search: "prod", want: "%prod%"},
		{name: "percent wildcard", search: "100%", want: `%100\%%`},
		{name: "underscore wildcard", search: "my_vault", want: `%my\_vault%`},
		{name: "backslash escape", search: `a\b`, want: `%a\\b%`},
		{name: "combined wildcards", search: `100%_a\b`, want: `%100\%\_a\\b%`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := likeContainsPattern(tt.search); got != tt.want {
				t.Fatalf("likeContainsPattern(%q) = %q, want %q", tt.search, got, tt.want)
			}
		})
	}
}
