package main

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestKVCacheTrackerHitsAndMisses(t *testing.T) {
	var tracker kvCacheTracker

	req1 := `{
		"system": [{"type": "text", "text": "sys", "cache_control": {"type": "ephemeral"}}],
		"tools": [{"name": "lookup", "cache_control": {"type": "ephemeral"}}],
		"tool_choice": {"type": "auto"},
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "turn1", "cache_control": {"type": "ephemeral"}}]}
		]
	}`
	req2 := `{
		"system": [{"type": "text", "text": "sys", "cache_control": {"type": "ephemeral"}}],
		"tools": [{"name": "lookup", "cache_control": {"type": "ephemeral"}}],
		"tool_choice": {"type": "auto"},
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "turn1"}]},
			{"role": "assistant", "content": [{"type": "text", "text": "reply1"}]},
			{"role": "user", "content": [{"type": "text", "text": "turn2", "cache_control": {"type": "ephemeral"}}]}
		]
	}`
	req3Retry := req2
	req4SystemDrift := `{
		"system": [{"type": "text", "text": "sys-v2", "cache_control": {"type": "ephemeral"}}],
		"tools": [{"name": "lookup", "cache_control": {"type": "ephemeral"}}],
		"tool_choice": {"type": "auto"},
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "turn1"}]},
			{"role": "assistant", "content": [{"type": "text", "text": "reply1"}]},
			{"role": "user", "content": [{"type": "text", "text": "turn2", "cache_control": {"type": "ephemeral"}}]}
		]
	}`
	req5TooManyBreakpoints := `{
		"system": [
			{"type": "text", "text": "sys-v2", "cache_control": {"type": "ephemeral"}},
			{"type": "text", "text": "sys-b", "cache_control": {"type": "ephemeral"}}
		],
		"tools": [{"name": "lookup", "cache_control": {"type": "ephemeral"}}],
		"tool_choice": {"type": "auto"},
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "turn1", "cache_control": {"type": "ephemeral"}}]},
			{"role": "assistant", "content": [{"type": "text", "text": "reply1", "cache_control": {"type": "ephemeral"}}]}
		]
	}`

	tracker.record("trial-1", []byte(req1))
	tracker.record("trial-1", []byte(req2))
	tracker.record("trial-1", []byte(req3Retry))
	tracker.record("trial-1", []byte(req4SystemDrift))
	tracker.record("trial-2", []byte(req5TooManyBreakpoints))

	got := tracker.snapshot()
	if got == nil {
		t.Fatal("expected non-nil summary")
	}
	if got.TotalRequests != 5 || got.ColdRequests != 2 || got.WarmRequests != 3 {
		t.Fatalf("unexpected request counts: %+v", got)
	}
	if got.PrefixHits != 2 || got.PrefixMisses != 1 {
		t.Fatalf("unexpected hit/miss counts: %+v", got)
	}
	if math.Abs(got.WarmPrefixHitRate-(2.0/3.0)) > 1e-6 {
		t.Fatalf("WarmPrefixHitRate = %v, want %v", got.WarmPrefixHitRate, 2.0/3.0)
	}
	if got.MaxBreakpoints != 5 || got.BreakpointLimitViolations != 1 {
		t.Fatalf("unexpected breakpoint stats: %+v", got)
	}
	if got.MissReasons["system_changed"] != 1 {
		t.Fatalf("unexpected miss reasons: %+v", got.MissReasons)
	}
}

func TestKVCacheTrackerMissReasons(t *testing.T) {
	base := kvCacheSnapshot{
		system:   `[{"text":"s"}]`,
		tools:    `[{"name":"a"}]`,
		config:   `{"thinking":null,"tool_choice":{"type":"auto"}}`,
		messages: []string{`{"role":"user","content":"u1"}`, `{"role":"assistant","content":"a1"}`},
	}
	cases := []struct {
		name string
		curr kvCacheSnapshot
		want string
	}{
		{
			name: "tools_changed",
			curr: kvCacheSnapshot{system: base.system, tools: `[{"name":"b"}]`, config: base.config, messages: base.messages},
			want: "tools_changed",
		},
		{
			name: "config_changed",
			curr: kvCacheSnapshot{system: base.system, tools: base.tools, config: `{"thinking":{"type":"enabled"},"tool_choice":{"type":"auto"}}`, messages: base.messages},
			want: "config_changed",
		},
		{
			name: "history_shrunk",
			curr: kvCacheSnapshot{system: base.system, tools: base.tools, config: base.config, messages: base.messages[:1]},
			want: "history_shrunk",
		},
		{
			name: "history_changed",
			curr: kvCacheSnapshot{system: base.system, tools: base.tools, config: base.config, messages: []string{`{"role":"user","content":"mutated"}`, base.messages[1]}},
			want: "history_changed",
		},
	}
	for _, tc := range cases {
		if got := compareKVCachePrefix(base, tc.curr); got != tc.want {
			t.Fatalf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestReportIncludesKVCacheSummary(t *testing.T) {
	dir := t.TempDir()
	s := &suite{
		Profile: "smoke",
		KVCache: &kvCacheSummary{
			TotalRequests:     4,
			ColdRequests:      1,
			WarmRequests:      3,
			PrefixHits:        2,
			PrefixMisses:      1,
			WarmPrefixHitRate: 2.0 / 3.0,
			MaxBreakpoints:    3,
			MissReasons:       map[string]int{"tools_changed": 1},
		},
	}
	if err := report(dir, s, time.Second, nil, nil); err != nil {
		t.Fatal(err)
	}
	mdBytes, err := os.ReadFile(filepath.Join(dir, "report.md"))
	if err != nil {
		t.Fatal(err)
	}
	md := string(mdBytes)
	if !strings.Contains(md, "KV cache prefix summary: 4 requests (1 cold, 3 warm), warm prefix hit rate 66.7% (2/3), max breakpoints 3/4, violations 0.") {
		t.Fatalf("unexpected report.md:\n%s", md)
	}
	if !strings.Contains(md, "KV cache miss reasons: tools_changed=1.") {
		t.Fatalf("missing miss reasons in report.md:\n%s", md)
	}
	jsonBytes, err := os.ReadFile(filepath.Join(dir, "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		KVCache *kvCacheSummary `json:"kv_cache"`
	}
	if err := json.Unmarshal(jsonBytes, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.KVCache == nil || parsed.KVCache.PrefixHits != 2 || parsed.KVCache.MaxBreakpoints != 3 {
		t.Fatalf("unexpected report.json kv_cache: %+v", parsed.KVCache)
	}
}
