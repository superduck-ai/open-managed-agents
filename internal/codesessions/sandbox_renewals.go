package codesessions

import (
	"context"
	"sync"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/sandboxruntime"
)

type sandboxRenewals struct {
	mu        sync.Mutex
	renewedAt map[string]time.Time
}

func (r *sandboxRenewals) fresh(sandboxID string, now time.Time, window time.Duration) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	renewedAt, ok := r.renewedAt[sandboxID]
	return ok && now.Sub(renewedAt) < window
}

func (r *sandboxRenewals) record(sandboxID string, now time.Time, window time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.renewedAt == nil {
		r.renewedAt = make(map[string]time.Time)
	}
	for id, renewedAt := range r.renewedAt {
		if now.Sub(renewedAt) >= window {
			delete(r.renewedAt, id)
		}
	}
	if renewedAt, ok := r.renewedAt[sandboxID]; ok && renewedAt.After(now) {
		return
	}
	r.renewedAt[sandboxID] = now
}

func sandboxRenewalWindow(timeout time.Duration) time.Duration {
	return timeout / 3
}

func (r *sandboxRenewals) renew(ctx context.Context, store sandboxruntime.LeaseStore, provider SandboxTimeoutExtender, sandbox db.EnvironmentSandbox, ttl time.Duration, phase string) error {
	renewedAt, err := sandboxruntime.RenewLease(ctx, store, provider, sandbox, ttl, phase)
	if err != nil {
		return err
	}
	r.record(*sandbox.ProviderSandboxID, renewedAt, sandboxRenewalWindow(ttl))
	return nil
}

func (r *sandboxRenewals) renewRunning(ctx context.Context, store sandboxruntime.LeaseStore, provider SandboxTimeoutExtender, sandbox db.EnvironmentSandbox, ttl time.Duration, phase string) error {
	renewedAt, err := sandboxruntime.RenewRunningLease(ctx, store, provider, sandbox, ttl, phase)
	if err != nil {
		return err
	}
	r.record(*sandbox.ProviderSandboxID, renewedAt, sandboxRenewalWindow(ttl))
	return nil
}
