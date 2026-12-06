package e2bruntime

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"sync"
	"time"

	e2b "github.com/superduck-ai/e2b-go-sdk"
)

type cachedSandboxHandle struct {
	sandbox   *e2b.Sandbox
	expiresAt time.Time
}

type sandboxHandleCache struct {
	mu      sync.Mutex
	entries map[string]cachedSandboxHandle
	gen     map[string]uint64
}

func (c *sandboxHandleCache) generation(sandboxID string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gen[sandboxID]
}

func (c *sandboxHandleCache) get(sandboxID string, now time.Time) (*e2b.Sandbox, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[sandboxID]
	if !ok || !entry.expiresAt.After(now) {
		delete(c.entries, sandboxID)
		return nil, false
	}
	return entry.sandbox, true
}

func (c *sandboxHandleCache) putIfGen(sandboxID string, sandbox *e2b.Sandbox, ttl time.Duration, now time.Time, expected uint64) {
	if sandboxID == "" || sandbox == nil || ttl <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen[sandboxID] != expected {
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]cachedSandboxHandle)
	}
	for id, item := range c.entries {
		if !item.expiresAt.After(now) {
			delete(c.entries, id)
		}
	}
	c.entries[sandboxID] = cachedSandboxHandle{sandbox: sandbox, expiresAt: now.Add(ttl)}
}

func (c *sandboxHandleCache) evict(sandboxID string) {
	c.mu.Lock()
	delete(c.entries, sandboxID)
	if c.gen == nil {
		c.gen = make(map[string]uint64)
	}
	if len(c.gen) > 2048 {
		clear(c.gen)
	}
	c.gen[sandboxID]++
	c.mu.Unlock()
}

func NetworkPolicyHash(resolved Resolution) string {
	policy := struct {
		AllowInternetAccess bool     `json:"allow_internet_access"`
		AllowOut            []string `json:"allow_out,omitempty"`
		DenyOut             []string `json:"deny_out,omitempty"`
	}{AllowInternetAccess: resolved.AllowInternetAccess}
	if resolved.Network != nil {
		policy.AllowOut = canonicalNetworkSelector(resolved.Network.AllowOut)
		policy.DenyOut = canonicalNetworkSelector(resolved.Network.DenyOut)
	}
	raw, _ := json.Marshal(policy)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func canonicalNetworkSelector(selector any) []string {
	switch value := selector.(type) {
	case []string:
		if len(value) == 0 {
			return nil
		}
		out := slices.Clone(value)
		slices.Sort(out)
		return slices.Compact(out)
	case string:
		if value != "" {
			return []string{value}
		}
	case nil:
	default:
		if raw, err := json.Marshal(value); err == nil {
			return []string{string(raw)}
		}
	}
	return nil
}
