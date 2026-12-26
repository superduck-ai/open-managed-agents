package db

import (
	"encoding/json"
	"testing"
	"time"
)

func TestSessionRowProjectsScalarActivityWithoutMutatingStoredUsage(t *testing.T) {
	asOf := time.Date(2026, 12, 23, 10, 0, 10, 0, time.UTC)
	lastAt := asOf.Add(-4 * time.Second)
	row := sessionRow{
		Usage:                 []byte(`{"input_tokens":19,"session_active_milliseconds":10000}`),
		Stats:                 []byte(`{}`),
		ActivityActiveThreads: 2,
		ActivityUnionMicros:   6_000_000,
		ActivitySumMicros:     14_000_000,
		ActivityLastAt:        &lastAt,
		ActivityAsOf:          &asOf,
	}
	value := row.session()
	var usage struct {
		InputTokens        int     `json:"input_tokens"`
		ActiveSeconds      float64 `json:"active_seconds"`
		ActiveMilliseconds int64   `json:"session_active_milliseconds"`
	}
	if err := json.Unmarshal(value.Usage, &usage); err != nil || usage.InputTokens != 19 || usage.ActiveSeconds != 10 || usage.ActiveMilliseconds != 10000 {
		t.Fatal("projected usage", usage, err)
	}
	var stats struct {
		ActiveSeconds float64 `json:"active_seconds"`
	}
	if err := json.Unmarshal(value.Stats, &stats); err != nil || stats.ActiveSeconds != 22 {
		t.Fatal("projected stats", stats, err)
	}
	value.Usage[0] = '['
	if string(row.Usage)[0] != '{' {
		t.Fatal("public result aliases row")
	}
}
