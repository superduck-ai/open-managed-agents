package harnessworker

import (
	"cmp"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

const maxTrackedRecentSessions = 64

type RuntimeState struct {
	PID               int                `json:"pid"`
	Instance          int                `json:"instance,omitempty"`
	WorkerID          string             `json:"worker_id,omitempty"`
	MCPWorkerUUID     string             `json:"mcp_worker_uuid,omitempty"`
	Ready             bool               `json:"ready"`
	ActiveLoops       int                `json:"active_loops"`
	ActiveMCPCalls    int                `json:"active_mcp_calls,omitempty"`
	ActiveSessions    []string           `json:"active_sessions,omitempty"`
	RecentSessions    []string           `json:"recent_sessions,omitempty"`
	SessionTimestamps map[string]int64   `json:"session_timestamps,omitempty"`
	OwnedShards       []int              `json:"owned_shards,omitempty"`
	HistoryCache      *HistoryCacheStats `json:"history_cache,omitempty"`
	ActiveTurns       []string           `json:"active_turns,omitempty"`
	UpdatedAt         time.Time          `json:"updated_at"`
}

type loopClaim struct {
	sessionID string
	turnID    string
}

type StatusTracker struct {
	path          string
	pid           int
	instance      int
	mu            sync.Mutex
	workerID      string
	mcpWorkerUUID string
	ready         bool
	loops         map[int]loopClaim
	mcpCalls      map[string]loopClaim
	recentClaimAt map[string]int64
	ownedShards   []int
	historyCache  *HistoryCacheStats
}

func NewStatusTracker(path string, pid, instance int) *StatusTracker {
	if path == "" {
		return nil
	}
	return &StatusTracker{
		path:          path,
		pid:           pid,
		instance:      instance,
		loops:         make(map[int]loopClaim),
		mcpCalls:      make(map[string]loopClaim),
		recentClaimAt: make(map[string]int64),
	}
}

func (t *StatusTracker) MarkStarting() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.writeLocked()
}

func (t *StatusTracker) MarkReady(workerID, mcpWorkerUUID string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.workerID = workerID
	t.mcpWorkerUUID = mcpWorkerUUID
	t.ready = true
	t.writeLocked()
}

func (t *StatusTracker) SetOwnedShards(shards []int) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	copied := slices.Clone(shards)
	slices.Sort(copied)
	if slices.Equal(t.ownedShards, copied) {
		return
	}
	t.ownedShards = copied
	t.writeLocked()
}

func (t *StatusTracker) SetHistoryCacheStats(stats HistoryCacheStats) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	copied := stats
	if stats.LastLoad != nil {
		obs := *stats.LastLoad
		copied.LastLoad = &obs
	}
	t.historyCache = &copied
	t.writeLocked()
}

func (t *StatusTracker) RecordClaim(loopID int, sessionID, turnID string) {
	if t == nil || loopID <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.loops[loopID] = loopClaim{sessionID: sessionID, turnID: turnID}
	t.touchRecentSessionLocked(sessionID)
	t.writeLocked()
}

func (t *StatusTracker) RecordFinish(loopID int) {
	if t == nil || loopID <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.loops, loopID)
	t.writeLocked()
}

func (t *StatusTracker) RecordMCPStart(callUUID, sessionID, turnID string) {
	if t == nil || callUUID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.mcpCalls[callUUID] = loopClaim{sessionID: sessionID, turnID: turnID}
	t.touchRecentSessionLocked(sessionID)
	t.writeLocked()
}

func (t *StatusTracker) RecordMCPFinish(callUUID string) {
	if t == nil || callUUID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.mcpCalls, callUUID)
	t.writeLocked()
}

func (t *StatusTracker) Close() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	_ = os.Remove(t.path)
}

func (t *StatusTracker) touchRecentSessionLocked(sessionID string) {
	if sessionID == "" {
		return
	}
	t.recentClaimAt[sessionID] = time.Now().UnixNano()
	if len(t.recentClaimAt) <= maxTrackedRecentSessions {
		return
	}
	var oldestKey string
	var oldestTS int64
	for sid, ts := range t.recentClaimAt {
		if oldestKey == "" || ts < oldestTS {
			oldestKey = sid
			oldestTS = ts
		}
	}
	if oldestKey != "" {
		delete(t.recentClaimAt, oldestKey)
	}
}

func (t *StatusTracker) writeLocked() {
	dir := filepath.Dir(t.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	sessions := make([]string, 0, len(t.loops)+len(t.mcpCalls))
	turns := make([]string, 0, len(t.loops)+len(t.mcpCalls))
	collect := func(claim loopClaim) {
		if claim.sessionID != "" && !slices.Contains(sessions, claim.sessionID) {
			sessions = append(sessions, claim.sessionID)
		}
		if claim.turnID != "" && !slices.Contains(turns, claim.turnID) {
			turns = append(turns, claim.turnID)
		}
	}
	for _, claim := range t.loops {
		collect(claim)
	}
	for _, claim := range t.mcpCalls {
		collect(claim)
	}
	slices.Sort(sessions)
	slices.Sort(turns)

	recent := make([]string, 0, len(t.recentClaimAt))
	for sid := range t.recentClaimAt {
		recent = append(recent, sid)
	}
	slices.SortFunc(recent, func(a, b string) int {
		if c := cmp.Compare(t.recentClaimAt[b], t.recentClaimAt[a]); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	var timestamps map[string]int64
	if len(t.recentClaimAt) > 0 {
		timestamps = maps.Clone(t.recentClaimAt)
	}

	snapshot := RuntimeState{
		PID:               t.pid,
		Instance:          t.instance,
		WorkerID:          t.workerID,
		MCPWorkerUUID:     t.mcpWorkerUUID,
		Ready:             t.ready,
		ActiveLoops:       len(t.loops),
		ActiveMCPCalls:    len(t.mcpCalls),
		ActiveSessions:    sessions,
		RecentSessions:    recent,
		SessionTimestamps: timestamps,
		OwnedShards:       slices.Clone(t.ownedShards),
		HistoryCache:      cloneHistoryCacheStats(t.historyCache),
		ActiveTurns:       turns,
		UpdatedAt:         time.Now().UTC(),
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(t.path)+".tmp.*")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(append(encoded, '\n')); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, t.path); err != nil {
		_ = os.Remove(tmpPath)
	}
}

func cloneHistoryCacheStats(src *HistoryCacheStats) *HistoryCacheStats {
	if src == nil {
		return nil
	}
	copied := *src
	if src.LastLoad != nil {
		obs := *src.LastLoad
		copied.LastLoad = &obs
	}
	return &copied
}
