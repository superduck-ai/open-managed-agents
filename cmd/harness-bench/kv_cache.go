package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
)

const maxAnthropicCacheBreakpoints = 4

type kvCacheSummary struct {
	TotalRequests             int            `json:"total_requests"`
	ColdRequests              int            `json:"cold_requests"`
	WarmRequests              int            `json:"warm_requests"`
	PrefixHits                int            `json:"prefix_hits"`
	PrefixMisses              int            `json:"prefix_misses"`
	WarmPrefixHitRate         float64        `json:"warm_prefix_hit_rate"`
	MaxBreakpoints            int            `json:"max_breakpoints"`
	BreakpointLimitViolations int            `json:"breakpoint_limit_violations"`
	MissReasons               map[string]int `json:"miss_reasons,omitempty"`
}

type kvCacheSnapshot struct {
	system   string
	tools    string
	config   string
	messages []string
}

type kvCacheTracker struct {
	mu      sync.Mutex
	prev    map[string]kvCacheSnapshot
	summary kvCacheSummary
}

func (k *kvCacheTracker) record(trialID string, rawBody []byte) {
	if len(rawBody) == 0 {
		return
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &payload); err != nil {
		return
	}
	snap, breakpoints := parseKVCacheRequest(payload)

	k.mu.Lock()
	defer k.mu.Unlock()

	k.summary.TotalRequests++
	if breakpoints > k.summary.MaxBreakpoints {
		k.summary.MaxBreakpoints = breakpoints
	}
	if breakpoints > maxAnthropicCacheBreakpoints {
		k.summary.BreakpointLimitViolations++
	}
	if trialID == "" {
		return
	}
	if k.prev == nil {
		k.prev = make(map[string]kvCacheSnapshot)
	}
	prev, ok := k.prev[trialID]
	if !ok {
		k.summary.ColdRequests++
		k.prev[trialID] = snap
		return
	}
	k.summary.WarmRequests++
	if reason := compareKVCachePrefix(prev, snap); reason == "" {
		k.summary.PrefixHits++
	} else {
		k.summary.PrefixMisses++
		if k.summary.MissReasons == nil {
			k.summary.MissReasons = make(map[string]int)
		}
		k.summary.MissReasons[reason]++
	}
	k.prev[trialID] = snap
}

func (k *kvCacheTracker) snapshot() *kvCacheSummary {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.summary.TotalRequests == 0 {
		return nil
	}
	out := k.summary
	if len(k.summary.MissReasons) > 0 {
		out.MissReasons = maps.Clone(k.summary.MissReasons)
	}
	if out.WarmRequests > 0 {
		out.WarmPrefixHitRate = float64(out.PrefixHits) / float64(out.WarmRequests)
	}
	return &out
}

func mergeKVCache(items []*kvCacheSummary) *kvCacheSummary {
	var merged kvCacheSummary
	for _, item := range items {
		if item == nil {
			continue
		}
		merged.TotalRequests += item.TotalRequests
		merged.ColdRequests += item.ColdRequests
		merged.WarmRequests += item.WarmRequests
		merged.PrefixHits += item.PrefixHits
		merged.PrefixMisses += item.PrefixMisses
		if item.MaxBreakpoints > merged.MaxBreakpoints {
			merged.MaxBreakpoints = item.MaxBreakpoints
		}
		merged.BreakpointLimitViolations += item.BreakpointLimitViolations
		for reason, count := range item.MissReasons {
			if merged.MissReasons == nil {
				merged.MissReasons = make(map[string]int)
			}
			merged.MissReasons[reason] += count
		}
	}
	if merged.TotalRequests == 0 {
		return nil
	}
	if merged.WarmRequests > 0 {
		merged.WarmPrefixHitRate = float64(merged.PrefixHits) / float64(merged.WarmRequests)
	}
	return &merged
}

func (k *kvCacheSummary) markdown() string {
	if k == nil || k.TotalRequests == 0 {
		return ""
	}
	line := fmt.Sprintf("\nKV cache prefix summary: %d requests (%d cold, %d warm), warm prefix hit rate %.1f%% (%d/%d), max breakpoints %d/%d, violations %d.\n",
		k.TotalRequests, k.ColdRequests, k.WarmRequests, k.WarmPrefixHitRate*100, k.PrefixHits, k.WarmRequests, k.MaxBreakpoints, maxAnthropicCacheBreakpoints, k.BreakpointLimitViolations)
	if len(k.MissReasons) == 0 {
		return line
	}
	keys := slices.Sorted(maps.Keys(k.MissReasons))
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", key, k.MissReasons[key]))
	}
	return line + "KV cache miss reasons: " + strings.Join(parts, ", ") + ".\n"
}

func parseKVCacheRequest(payload map[string]json.RawMessage) (kvCacheSnapshot, int) {
	systemVal := decodeAnyJSON(payload["system"])
	toolsVal := decodeAnyJSON(payload["tools"])
	messagesVal := decodeAnyJSON(payload["messages"])
	breakpoints := countCacheBreakpoints(systemVal) + countCacheBreakpoints(toolsVal) + countCacheBreakpoints(messagesVal)

	configVal := map[string]any{
		"thinking":    decodeAnyJSON(payload["thinking"]),
		"tool_choice": decodeAnyJSON(payload["tool_choice"]),
	}
	var msgSnapshots []string
	if list, ok := messagesVal.([]any); ok {
		msgSnapshots = make([]string, 0, len(list))
		for _, item := range list {
			msgSnapshots = append(msgSnapshots, canonicalJSON(stripCacheControl(item)))
		}
	}
	return kvCacheSnapshot{
		system:   canonicalJSON(systemVal),
		tools:    canonicalJSON(toolsVal),
		config:   canonicalJSON(configVal),
		messages: msgSnapshots,
	}, breakpoints
}

func compareKVCachePrefix(prev, curr kvCacheSnapshot) string {
	if curr.system != prev.system {
		return "system_changed"
	}
	if curr.tools != prev.tools {
		return "tools_changed"
	}
	if curr.config != prev.config {
		return "config_changed"
	}
	if len(curr.messages) < len(prev.messages) {
		return "history_shrunk"
	}
	for i := range prev.messages {
		if curr.messages[i] != prev.messages[i] {
			return "history_changed"
		}
	}
	return ""
}

func decodeAnyJSON(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil
	}
	return v
}

func canonicalJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

func countCacheBreakpoints(v any) int {
	switch x := v.(type) {
	case map[string]any:
		n := 0
		if cc, ok := x["cache_control"]; ok && cc != nil {
			n++
		}
		for k, val := range x {
			if k == "cache_control" {
				continue
			}
			n += countCacheBreakpoints(val)
		}
		return n
	case []any:
		n := 0
		for _, item := range x {
			n += countCacheBreakpoints(item)
		}
		return n
	default:
		return 0
	}
}

func stripCacheControl(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if k == "cache_control" {
				continue
			}
			out[k] = stripCacheControl(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = stripCacheControl(item)
		}
		return out
	default:
		return v
	}
}
