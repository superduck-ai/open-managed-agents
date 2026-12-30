package skills

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestBuiltinSkillsCacheHitExpireInvalidateAndConcurrency(t *testing.T) {
	now := time.Date(2026, time.December, 30, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	currentTime := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	var loads atomic.Int32
	cache := newBuiltinSkillsCache(func(context.Context) ([]db.SystemSkill, error) {
		n := loads.Add(1)
		return []db.SystemSkill{
			{ExternalID: "skill_1", DisplayTitle: "Skill 1"},
			{ExternalID: "skill_2", DisplayTitle: "Skill 2"},
			{ExternalID: "skill_3", DisplayTitle: "Skill 3", IconKey: string(rune('a' + n))},
		}, nil
	})
	cache.now = currentTime

	first, err := cache.list(t.Context())
	if err != nil || len(first) != 3 || loads.Load() != 1 {
		t.Fatalf("first load = (%d items, %v), loads = %d", len(first), err, loads.Load())
	}

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			items, listErr := cache.list(t.Context())
			if listErr != nil || len(items) != 3 {
				t.Errorf("concurrent cache hit = (%d, %v)", len(items), listErr)
			}
		})
	}
	wg.Wait()
	if loads.Load() != 1 {
		t.Fatalf("expected 1 load after concurrent hits, got %d", loads.Load())
	}

	advance(builtinSkillsCacheTTL + time.Second)
	if _, err := cache.list(t.Context()); err != nil {
		t.Fatalf("reload after ttl: %v", err)
	}
	if loads.Load() != 2 {
		t.Fatalf("expected 2 loads after ttl expiry, got %d", loads.Load())
	}

	cache.invalidate()
	if _, err := cache.list(t.Context()); err != nil {
		t.Fatalf("reload after invalidate: %v", err)
	}
	if loads.Load() != 3 {
		t.Fatalf("expected 3 loads after invalidate, got %d", loads.Load())
	}

	failing := newBuiltinSkillsCache(func(context.Context) ([]db.SystemSkill, error) {
		return nil, errors.New("db down")
	})
	if _, err := failing.list(t.Context()); err == nil {
		t.Fatal("expected error from failing loader")
	}

	page, hasMore := sliceSystemSkillsPage(first, 0, 2)
	if len(page) != 2 || !hasMore || page[0].ExternalID != "skill_1" || page[1].ExternalID != "skill_2" {
		t.Fatalf("slice(0,2) = (%+v, %v)", page, hasMore)
	}
	page, hasMore = sliceSystemSkillsPage(first, 2, 2)
	if len(page) != 1 || hasMore || page[0].ExternalID != "skill_3" {
		t.Fatalf("slice(2,2) = (%+v, %v)", page, hasMore)
	}
	page, hasMore = sliceSystemSkillsPage(first, 5, 2)
	if len(page) != 0 || hasMore {
		t.Fatalf("slice(5,2) = (%+v, %v)", page, hasMore)
	}
}

func TestBuiltinSkillsCacheInvalidationDuringInflightLoad(t *testing.T) {
	loadStarted := make(chan struct{})
	releaseStaleLoad := make(chan struct{})
	var loads atomic.Int32

	cache := newBuiltinSkillsCache(func(context.Context) ([]db.SystemSkill, error) {
		call := loads.Add(1)
		if call == 1 {
			close(loadStarted)
			<-releaseStaleLoad
			return []db.SystemSkill{
				{ExternalID: "skill_kept", DisplayTitle: "Kept"},
				{ExternalID: "skill_unlisted", DisplayTitle: "Unlisted"},
			}, nil
		}
		return []db.SystemSkill{
			{ExternalID: "skill_kept", DisplayTitle: "Kept"},
		}, nil
	})

	staleDone := make(chan error, 1)
	go func() {
		_, err := cache.list(t.Context())
		staleDone <- err
	}()

	<-loadStarted
	cache.invalidate()
	close(releaseStaleLoad)
	if err := <-staleDone; err != nil {
		t.Fatalf("in-flight load error: %v", err)
	}

	fresh, err := cache.list(t.Context())
	if err != nil {
		t.Fatalf("post-invalidation load error: %v", err)
	}
	if loads.Load() != 2 {
		t.Fatalf("expected 2 loads after in-flight invalidation, got %d", loads.Load())
	}
	if len(fresh) != 1 || fresh[0].ExternalID != "skill_kept" {
		t.Fatalf("unexpected post-invalidation items: %+v", fresh)
	}
}
