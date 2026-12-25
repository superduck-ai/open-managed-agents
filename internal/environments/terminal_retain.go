package environments

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
)

const (
	terminalMinRetainRemaining = 15 * time.Second
	terminalDetachTimeoutPad   = 30 * time.Second
	terminalTimeoutCallBudget  = 10 * time.Second
)

type terminalRetainedSandbox struct {
	env            db.Environment
	sandboxID      string
	mode           string
	template       string
	templateSource string
	envs           map[string]string
	configDigest   string
	expiresAt      time.Time
	detachUntil    time.Time
	timer          *time.Timer
}

type terminalPrepared struct {
	sandboxID      string
	template       string
	templateSource string
	envs           map[string]string
	configDigest   string
	expiresAt      time.Time
	pty            e2bruntime.PTY
}

type terminalSessionStatusResponse struct {
	Active          bool       `json:"active"`
	Attached        bool       `json:"attached"`
	Mode            string     `json:"mode,omitempty"`
	SandboxID       string     `json:"sandbox_id,omitempty"`
	Template        string     `json:"template,omitempty"`
	TemplateSource  string     `json:"template_source,omitempty"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
	DetachExpiresAt *time.Time `json:"detach_expires_at,omitempty"`
	ConfigChanged   bool       `json:"config_changed,omitempty"`
}

func terminalConfigDigest(raw json.RawMessage) string {
	var parsed any
	normalized := raw
	if err := json.Unmarshal(raw, &parsed); err == nil {
		if encoded, err := json.Marshal(parsed); err == nil {
			normalized = encoded
		}
	}
	sum := sha256.Sum256(normalized)
	return hex.EncodeToString(sum[:])
}

func (t *Terminals) SessionStatus(owner, workspaceUUID, environmentID string, savedConfig json.RawMessage) terminalSessionStatusResponse {
	key := terminalSlotKey{owner: owner, workspaceUUID: workspaceUUID, environmentID: environmentID}
	savedDigest := terminalConfigDigest(savedConfig)
	t.mu.Lock()
	defer t.mu.Unlock()
	if session := t.sessions[key]; session != nil {
		expiresAt := session.expiresAt
		return terminalSessionStatusResponse{
			Active:         true,
			Attached:       true,
			Mode:           session.mode,
			SandboxID:      session.sandboxID,
			Template:       session.template,
			TemplateSource: session.templateSource,
			ExpiresAt:      &expiresAt,
			ConfigChanged:  session.configDigest != "" && session.configDigest != savedDigest,
		}
	}
	if entry := t.retained[key]; entry != nil {
		expiresAt := entry.expiresAt
		detachAt := entry.detachUntil
		return terminalSessionStatusResponse{
			Active:          true,
			Attached:        false,
			Mode:            entry.mode,
			SandboxID:       entry.sandboxID,
			Template:        entry.template,
			TemplateSource:  entry.templateSource,
			ExpiresAt:       &expiresAt,
			DetachExpiresAt: &detachAt,
			ConfigChanged:   entry.configDigest != "" && entry.configDigest != savedDigest,
		}
	}
	return terminalSessionStatusResponse{}
}

func (t *Terminals) StopSession(owner, workspaceUUID, environmentID string) {
	key := terminalSlotKey{owner: owner, workspaceUUID: workspaceUUID, environmentID: environmentID}
	for {
		t.mu.Lock()
		if prev := t.sessions[key]; prev != nil {
			prev.cancel(errTerminalStopped)
			done := prev.done
			t.mu.Unlock()
			<-done
			continue
		}
		entry := t.popRetainedLocked(key)
		t.mu.Unlock()
		if entry != nil {
			t.kill(entry.env, entry.sandboxID)
			t.logger.Info("environment terminal stopped", "environment_id", entry.env.ExternalID, "workspace_id", entry.env.WorkspaceUUID, "sandbox_id", entry.sandboxID, "mode", entry.mode)
		}
		return
	}
}

func (t *Terminals) Shutdown() {
	t.mu.Lock()
	entries := make([]*terminalRetainedSandbox, 0, len(t.retained))
	for key, entry := range t.retained {
		if entry.timer != nil {
			entry.timer.Stop()
		}
		delete(t.retained, key)
		t.decrementActiveLocked(key.owner)
		entries = append(entries, entry)
	}
	t.mu.Unlock()
	var wg sync.WaitGroup
	for _, entry := range entries {
		wg.Add(1)
		go func(item *terminalRetainedSandbox) {
			defer wg.Done()
			t.kill(item.env, item.sandboxID)
			t.logger.Info("environment terminal reaped", "environment_id", item.env.ExternalID, "workspace_id", item.env.WorkspaceUUID, "sandbox_id", item.sandboxID, "mode", item.mode, "reason", "shutdown")
		}(entry)
	}
	wg.Wait()
}

func (t *Terminals) popRetainedLocked(key terminalSlotKey) *terminalRetainedSandbox {
	entry := t.retained[key]
	if entry == nil {
		return nil
	}
	if entry.timer != nil {
		entry.timer.Stop()
	}
	delete(t.retained, key)
	t.decrementActiveLocked(key.owner)
	return entry
}

func (t *Terminals) decrementActiveLocked(owner string) {
	if t.active[owner]--; t.active[owner] <= 0 {
		delete(t.active, owner)
	}
}

func (t *Terminals) updateSessionMeta(key terminalSlotKey, session *terminalSession, prepared terminalPrepared) {
	if key.owner == "" || session == nil {
		return
	}
	t.mu.Lock()
	if t.sessions[key] == session {
		session.sandboxID = prepared.sandboxID
		session.template = prepared.template
		session.templateSource = prepared.templateSource
		session.configDigest = prepared.configDigest
		session.expiresAt = prepared.expiresAt
	}
	t.mu.Unlock()
}

func (t *Terminals) canRetain(key terminalSlotKey, prepared terminalPrepared, reason string) (time.Duration, bool) {
	if key.owner == "" || t.cfg.DetachTimeout <= 0 || prepared.sandboxID == "" {
		return 0, false
	}
	if reason != "disconnected" && reason != "connection_lost" {
		return 0, false
	}
	remaining := time.Until(prepared.expiresAt)
	if remaining <= terminalMinRetainRemaining {
		return 0, false
	}
	return min(t.cfg.DetachTimeout, remaining), true
}

func (t *Terminals) retainOnDisconnect(key terminalSlotKey, session *terminalSession, env db.Environment, mode string, prepared terminalPrepared, reason string) bool {
	ttl, ok := t.canRetain(key, prepared, reason)
	if !ok {
		return false
	}
	entry := &terminalRetainedSandbox{
		env:            env,
		sandboxID:      prepared.sandboxID,
		mode:           mode,
		template:       prepared.template,
		templateSource: prepared.templateSource,
		envs:           maps.Clone(prepared.envs),
		configDigest:   prepared.configDigest,
		expiresAt:      prepared.expiresAt,
		detachUntil:    time.Now().Add(ttl),
	}
	t.mu.Lock()
	if t.sessions[key] != session {
		t.mu.Unlock()
		return false
	}
	delete(t.sessions, key)
	entry.timer = time.AfterFunc(ttl, func() { t.reapRetained(key, entry) })
	t.retained[key] = entry
	t.mu.Unlock()
	session.handoff()
	t.setSandboxTimeout(env, prepared.sandboxID, ttl+terminalDetachTimeoutPad)
	t.logger.Info("environment terminal detached", "environment_id", env.ExternalID, "workspace_id", env.WorkspaceUUID, "sandbox_id", prepared.sandboxID, "mode", mode, "reason", reason, "detach_ttl_ms", ttl.Milliseconds())
	return true
}

func (t *Terminals) reapRetained(key terminalSlotKey, entry *terminalRetainedSandbox) {
	t.mu.Lock()
	if t.retained[key] != entry {
		t.mu.Unlock()
		return
	}
	delete(t.retained, key)
	t.decrementActiveLocked(key.owner)
	t.mu.Unlock()
	t.kill(entry.env, entry.sandboxID)
	t.logger.Info("environment terminal reaped", "environment_id", entry.env.ExternalID, "workspace_id", entry.env.WorkspaceUUID, "sandbox_id", entry.sandboxID, "mode", entry.mode, "reason", "detach_timeout")
}

func (t *Terminals) setSandboxTimeout(env db.Environment, sandboxID string, timeout time.Duration) error {
	if sandboxID == "" || timeout <= 0 || t.runner == nil || t.runner.provider == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), terminalTimeoutCallBudget)
	defer cancel()
	err := t.runner.provider.SetTimeout(ctx, sandboxID, timeout)
	if err != nil {
		t.logger.Warn("environment terminal sandbox timeout update failed", "environment_id", env.ExternalID, "workspace_id", env.WorkspaceUUID, "sandbox_id", sandboxID, "error", err)
	}
	return err
}

func (t *Terminals) reattach(ctx context.Context, spec terminalSessionSpec, entry *terminalRetainedSandbox, out *terminalConnection, end context.CancelCauseFunc) (terminalPrepared, error) {
	remaining := time.Until(entry.expiresAt)
	if remaining <= terminalMinRetainRemaining {
		return terminalPrepared{}, errors.New("retained sandbox expired")
	}
	out.statusDetail(terminalControl{
		Type:           "status",
		Mode:           spec.mode,
		Phase:          "opening",
		Template:       entry.template,
		TemplateSource: entry.templateSource,
		SandboxID:      entry.sandboxID,
		Reattached:     true,
		ConfigChanged:  entry.configDigest != terminalConfigDigest(spec.env.Config),
	})
	_ = t.setSandboxTimeout(spec.env, entry.sandboxID, remaining)
	size := out.currentSize()
	pty, err := t.pty.OpenPTY(ctx, entry.sandboxID, e2bruntime.PTYRequest{
		Cols:    size.Cols,
		Rows:    size.Rows,
		Timeout: remaining,
		Envs:    entry.envs,
		OnData:  terminalOutput(out, end),
	})
	if err != nil {
		return terminalPrepared{}, fmt.Errorf("reattach shell: %w", err)
	}
	out.setAttached()
	if latest := out.currentSize(); latest != size {
		_ = pty.Resize(ctx, latest.Cols, latest.Rows)
	}
	shortID := entry.sandboxID
	if len(shortID) > 12 {
		shortID = shortID[:12]
	}
	out.print("\x1b[2mReconnected to running sandbox %s.\x1b[0m", shortID)
	out.statusDetail(terminalControl{
		Type:           "status",
		Mode:           spec.mode,
		Phase:          "ready",
		Template:       entry.template,
		TemplateSource: entry.templateSource,
		SandboxID:      entry.sandboxID,
		Reattached:     true,
		ConfigChanged:  entry.configDigest != terminalConfigDigest(spec.env.Config),
	})
	return terminalPrepared{
		sandboxID:      entry.sandboxID,
		template:       entry.template,
		templateSource: entry.templateSource,
		envs:           entry.envs,
		configDigest:   entry.configDigest,
		expiresAt:      entry.expiresAt,
		pty:            pty,
	}, nil
}
