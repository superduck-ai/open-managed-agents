package harnessworker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/redis/go-redis/v9"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	compactionbasic "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/basic"
)

const pressureFailureTTL = 5 * time.Minute

type pressureFailureCache struct {
	local  *lru.Cache[string, time.Time]
	shared *redis.Client
}

func newPressureFailureCache() *pressureFailureCache {
	local, _ := lru.New[string, time.Time](1024)
	return &pressureFailureCache{local: local}
}

func (c *pressureFailureCache) check(ctx context.Context, req compactionbasic.CompactRequest) (bool, func()) {
	if req.ThreadID == "" {
		return false, nil
	}
	header := cloudharness.ComputeRequestHeaderDigest(cloudharness.RequestModelConfig{
		Provider: req.Target.Provider, Model: req.Target.Model, APIBackend: req.APIBackend, Effort: req.Effort,
		MaxOutputTokens: int64(req.ReservedCompletionTokens), ContextWindow: int64(req.ContextWindow),
	}, req.Prompt.System, req.Tools)
	if header == "" {
		return false, nil
	}
	digest := sha256.New()
	encoder := json.NewEncoder(digest)
	if err := encoder.Encode([2]string{string(req.ThreadID), header}); err != nil {
		return false, nil
	}
	for _, message := range req.History {
		if err := encoder.Encode(message); err != nil {
			return false, nil
		}
	}
	key := "oma:compaction:failed:" + hex.EncodeToString(digest.Sum(nil))
	if c.shared != nil {
		lookup, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
		found, err := c.shared.Exists(lookup, key).Result()
		cancel()
		if err == nil && found > 0 {
			return true, nil
		}
	}
	if expiry, ok := c.local.Get(key); ok && time.Now().Before(expiry) {
		return true, nil
	}
	return false, func() {
		if c.shared != nil {
			write, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
			defer cancel()
			if c.shared.Set(write, key, "1", pressureFailureTTL).Err() == nil {
				return
			}
		}
		c.local.Add(key, time.Now().Add(pressureFailureTTL))
	}
}
