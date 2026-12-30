package skills

import (
	"context"
	"sync"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const (
	builtinSkillsCacheTTL       = 60 * time.Second
	builtinSkillsCachePageLimit = 1000
)

type listedSystemSkillsLoader func(ctx context.Context) ([]db.SystemSkill, error)

type builtinSkillsCache struct {
	mu        sync.RWMutex
	ttl       time.Duration
	now       func() time.Time
	load      listedSystemSkillsLoader
	items     []db.SystemSkill
	expiresAt time.Time
	loaded    bool
	gen       uint64
}

func newBuiltinSkillsCache(load listedSystemSkillsLoader) *builtinSkillsCache {
	return &builtinSkillsCache{
		ttl:  builtinSkillsCacheTTL,
		now:  time.Now,
		load: load,
	}
}

func (c *builtinSkillsCache) list(ctx context.Context) ([]db.SystemSkill, error) {
	start := c.now()
	c.mu.RLock()
	if c.loaded && start.Before(c.expiresAt) {
		items := c.items
		c.mu.RUnlock()
		return items, nil
	}
	startGen := c.gen
	c.mu.RUnlock()

	loaded, err := c.load(ctx)
	if err != nil {
		return nil, err
	}
	snapshot := make([]db.SystemSkill, len(loaded))
	copy(snapshot, loaded)

	expiresAt := start.Add(c.ttl)
	c.mu.Lock()
	if c.gen == startGen && expiresAt.After(c.now()) {
		c.gen++
		c.items = snapshot
		c.expiresAt = expiresAt
		c.loaded = true
	}
	c.mu.Unlock()
	return snapshot, nil
}

func (c *builtinSkillsCache) invalidate() {
	c.mu.Lock()
	c.gen++
	c.items = nil
	c.expiresAt = time.Time{}
	c.loaded = false
	c.mu.Unlock()
}

func loadAllListedSystemSkills(ctx context.Context, database *db.DB) ([]db.SystemSkill, error) {
	var all []db.SystemSkill
	for offset := 0; ; {
		page, hasMore, err := database.ListListedSystemSkillsPage(ctx, db.ListSystemSkillsPageParams{
			Limit:  builtinSkillsCachePageLimit,
			Offset: offset,
		})
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if !hasMore || len(page) == 0 {
			return all, nil
		}
		offset += len(page)
	}
}

func sliceSystemSkillsPage(all []db.SystemSkill, offset, limit int) ([]db.SystemSkill, bool) {
	if offset < 0 {
		offset = 0
	}
	if offset >= len(all) || limit <= 0 {
		return nil, false
	}
	end := min(offset+limit, len(all))
	return all[offset:end], end < len(all)
}
