package db

import (
	"math"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/config"
)

func TestResolvePoolMaxConns(t *testing.T) {
	cases := []struct {
		name  string
		input int
		want  int32
	}{
		{name: "zero falls back to default", input: 0, want: int32(config.DefaultDatabaseMaxConns)},
		{name: "negative falls back to default", input: -5, want: int32(config.DefaultDatabaseMaxConns)},
		{name: "explicit positive preserved", input: 42, want: 42},
		{name: "overflow clamped to int32 max", input: math.MaxInt32 + 10, want: math.MaxInt32},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolvePoolMaxConns(tc.input); got != tc.want {
				t.Fatalf("resolvePoolMaxConns(%d) = %d, want %d", tc.input, got, tc.want)
			}
		})
	}
}
