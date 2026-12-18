package codesessions

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/sandboxruntime"
)

type countingSandboxTimeoutExtender struct {
	calls   atomic.Int32
	lastID  string
	lastTTL time.Duration
	err     error
}

func (e *countingSandboxTimeoutExtender) SetTimeout(_ context.Context, sandboxID string, timeout time.Duration) error {
	e.calls.Add(1)
	e.lastID = sandboxID
	e.lastTTL = timeout
	return e.err
}

func TestShouldRenewToolCallSandbox(t *testing.T) {
	cases := []struct {
		event string
		state string
		want  bool
	}{
		{"started", "running", true},
		{"heartbeat", "running", true},
		{"heartbeat", "cancel_requested", true},
		{"reject", "pending", false},
		{"started", "succeeded", false},
		{"heartbeat", "failed", false},
		{"heartbeat", "cancelled", false},
		{"heartbeat", "expired", false},
		{"heartbeat", "lost", false},
	}
	for _, tc := range cases {
		if got := shouldRenewToolCallSandbox(tc.event, tc.state); got != tc.want {
			t.Fatalf("shouldRenewToolCallSandbox(%q, %q) = %t, want %t", tc.event, tc.state, got, tc.want)
		}
	}
}

func TestRenewStaleSandboxTimeoutThrottlesWithinWindow(t *testing.T) {
	extender := &countingSandboxTimeoutExtender{}
	cfg := config.Config{}
	cfg.E2B.SandboxTimeout = 30 * time.Second
	handler := &Handler{cfg: cfg, sandboxTimeoutExtender: extender}
	providerID := "sbx_active"
	sandbox := db.EnvironmentSandbox{UUID: "sandbox-uuid", ProviderSandboxID: &providerID}
	if err := handler.renewStaleSandboxTimeout(t.Context(), sandbox); err != nil {
		t.Fatal(err)
	}
	if err := handler.renewStaleSandboxTimeout(t.Context(), sandbox); err != nil {
		t.Fatal(err)
	}
	if extender.calls.Load() != 1 || extender.lastID != providerID || extender.lastTTL != 30*time.Second {
		t.Fatalf("calls=%d id=%q ttl=%s", extender.calls.Load(), extender.lastID, extender.lastTTL)
	}
}

func TestSandboxRenewalsRequireRenewalOutsideWindow(t *testing.T) {
	var renewals sandboxRenewals
	now := time.Unix(1_700_000_000, 0)
	window := sandboxRenewalWindow(30 * time.Second)
	if renewals.fresh("sbx_a", now, window) {
		t.Fatal("unrenewed sandbox reported fresh")
	}
	renewals.record("sbx_a", now, window)
	if renewals.fresh("sbx_a", now.Add(window), window) {
		t.Fatal("renewal at the window boundary reported fresh")
	}
	if renewals.fresh("sbx_b", now, window) {
		t.Fatal("renewal leaked to another sandbox")
	}
}

func TestSandboxRenewalsPruneExpiredEntries(t *testing.T) {
	var renewals sandboxRenewals
	now := time.Unix(1_700_000_000, 0)
	window := 10 * time.Second
	renewals.record("sbx_old", now, window)
	renewals.record("sbx_new", now.Add(window), window)
	if _, ok := renewals.renewedAt["sbx_old"]; ok {
		t.Fatal("expired renewal was not pruned")
	}
}

func TestSandboxRenewalsSkipRecentRenewal(t *testing.T) {
	var renewals sandboxRenewals
	now := time.Unix(1_700_000_000, 0)
	window := sandboxRenewalWindow(30 * time.Second)
	if window != 10*time.Second {
		t.Fatalf("window=%s", window)
	}
	renewals.record("sbx_a", now, window)
	if !renewals.fresh("sbx_a", now.Add(window-time.Millisecond), window) {
		t.Fatal("recent renewal was not reused")
	}
}

func TestSandboxRenewalsKeepNewerLowerBound(t *testing.T) {
	var renewals sandboxRenewals
	now := time.Unix(1_700_000_000, 0)
	window := 10 * time.Second
	renewals.record("sbx_a", now, window)
	renewals.record("sbx_a", now.Add(-time.Second), window)
	if got := renewals.renewedAt["sbx_a"]; !got.Equal(now) {
		t.Fatalf("renewedAt = %s, want %s", got, now)
	}
}

func TestSandboxRenewalsForgetClearsFreshEntry(t *testing.T) {
	var renewals sandboxRenewals
	now := time.Unix(1_700_000_000, 0)
	window := 10 * time.Second
	renewals.record("sbx_a", now, window)
	renewals.forget("sbx_a")
	if renewals.fresh("sbx_a", now.Add(time.Second), window) {
		t.Fatal("forgotten sandbox still reported fresh")
	}
}

func TestRenewSandboxTimeoutBypassesFreshCacheAndSurfacesNotFound(t *testing.T) {
	extender := &countingSandboxTimeoutExtender{}
	cfg := config.Config{}
	cfg.E2B.SandboxTimeout = 30 * time.Second
	handler := &Handler{cfg: cfg, sandboxTimeoutExtender: extender}
	providerID := "sbx_vanished"
	sandbox := db.EnvironmentSandbox{UUID: "sandbox-uuid", ProviderSandboxID: &providerID}
	handler.sandboxRenewals.record(providerID, time.Now(), sandboxRenewalWindow(cfg.E2B.SandboxTimeout))
	extender.err = sandboxruntime.ErrSandboxNotFound

	err := handler.renewSandboxTimeout(t.Context(), sandbox)
	if !errors.Is(err, sandboxruntime.ErrSandboxNotFound) {
		t.Fatalf("err = %v, want ErrSandboxNotFound", err)
	}
	if extender.calls.Load() != 1 || extender.lastID != providerID {
		t.Fatalf("calls=%d id=%q, want 1/%q", extender.calls.Load(), extender.lastID, providerID)
	}
}
