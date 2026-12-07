package harnessworker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

type RuntimeState struct {
	PID            int       `json:"pid"`
	Instance       int       `json:"instance,omitempty"`
	WorkerID       string    `json:"worker_id,omitempty"`
	MCPWorkerUUID  string    `json:"mcp_worker_uuid,omitempty"`
	Ready          bool      `json:"ready"`
	ActiveLoops    int       `json:"active_loops"`
	ActiveMCPCalls int       `json:"active_mcp_calls,omitempty"`
	ActiveSessions []string  `json:"active_sessions,omitempty"`
	ActiveTurns    []string  `json:"active_turns,omitempty"`
	UpdatedAt      time.Time `json:"updated_at"`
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
}

func NewStatusTracker(path string, pid, instance int) *StatusTracker {
	if path == "" {
		return nil
	}
	return &StatusTracker{
		path:     path,
		pid:      pid,
		instance: instance,
		loops:    make(map[int]loopClaim),
		mcpCalls: make(map[string]loopClaim),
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

func (t *StatusTracker) RecordClaim(loopID int, sessionID, turnID string) {
	if t == nil || loopID <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.loops[loopID] = loopClaim{sessionID: sessionID, turnID: turnID}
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
	snapshot := RuntimeState{
		PID:            t.pid,
		Instance:       t.instance,
		WorkerID:       t.workerID,
		MCPWorkerUUID:  t.mcpWorkerUUID,
		Ready:          t.ready,
		ActiveLoops:    len(t.loops),
		ActiveMCPCalls: len(t.mcpCalls),
		ActiveSessions: sessions,
		ActiveTurns:    turns,
		UpdatedAt:      time.Now().UTC(),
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
