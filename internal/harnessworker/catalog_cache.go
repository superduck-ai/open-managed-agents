package harnessworker

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
)

const defaultProviderCatalogCacheTTL = 15 * time.Second

type cachedCatalogEntry struct {
	catalog   llmproviders.Catalog
	expiresAt time.Time
}

type providerCatalogCache struct {
	mu      sync.RWMutex
	ttl     time.Duration
	entries map[string]cachedCatalogEntry
}

func newProviderCatalogCache(ttl time.Duration) *providerCatalogCache {
	return &providerCatalogCache{
		ttl:     ttl,
		entries: make(map[string]cachedCatalogEntry),
	}
}

func (c *providerCatalogCache) get(orgUUID string, now time.Time) (llmproviders.Catalog, bool) {
	if c == nil || c.ttl <= 0 {
		return llmproviders.Catalog{}, false
	}
	c.mu.RLock()
	entry, ok := c.entries[orgUUID]
	c.mu.RUnlock()
	if !ok || !now.Before(entry.expiresAt) {
		return llmproviders.Catalog{}, false
	}
	return entry.catalog, true
}

func (c *providerCatalogCache) set(orgUUID string, catalog llmproviders.Catalog, now time.Time) {
	if c == nil || c.ttl <= 0 {
		return
	}
	c.mu.Lock()
	c.entries[orgUUID] = cachedCatalogEntry{catalog: catalog, expiresAt: now.Add(c.ttl)}
	c.mu.Unlock()
}

func (c *providerCatalogCache) delete(orgUUID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.entries, orgUUID)
	c.mu.Unlock()
}

func (w *Worker) loadModelCatalogAndConfig(ctx context.Context, claim db.HarnessTurnClaim, snapshot json.RawMessage) (llmproviders.Catalog, modelConfig, error) {
	orgUUID := claim.Lease.Ref.OrganizationUUID
	now := w.now()
	if catalog, ok := w.providerCatalog.get(orgUUID, now); ok {
		model, err := resolveModelConfigWithCapabilities(claim, snapshot, catalog, w.modelCapabilities)
		if err == nil {
			return catalog, model, nil
		}
		if !errors.Is(err, llmproviders.ErrModelNotConfigured) {
			return llmproviders.Catalog{}, modelConfig{}, err
		}
		w.providerCatalog.delete(orgUUID)
	}
	catalog, err := llmproviders.LoadCatalog(ctx, w.database, orgUUID)
	if err != nil {
		return llmproviders.Catalog{}, modelConfig{}, err
	}
	w.providerCatalog.set(orgUUID, catalog, now)
	model, err := resolveModelConfigWithCapabilities(claim, snapshot, catalog, w.modelCapabilities)
	if err != nil {
		return llmproviders.Catalog{}, modelConfig{}, err
	}
	return catalog, model, nil
}
