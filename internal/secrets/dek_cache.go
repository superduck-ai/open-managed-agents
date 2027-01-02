package secrets

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	DefaultDEKCacheMaxEntries = 1024
	DefaultDEKCacheTTL        = 5 * time.Minute
	dekUnwrapDetachedTimeout  = 15 * time.Second
)

type DEKCacheConfig struct {
	MaxEntries int
	TTL        time.Duration
	Now        func() time.Time
}

type dekCacheKey [32]byte

type dekCacheEntry struct {
	key       dekCacheKey
	dek       [32]byte
	expiresAt time.Time
}

type dekCache struct {
	maxEntries      int
	ttl             time.Duration
	now             func() time.Time
	mu              sync.Mutex
	invalidationGen uint64
	entries         map[dekCacheKey]*list.Element
	order           *list.List
	flight          singleflight.Group
}

func newDEKCache(cfg DEKCacheConfig) *dekCache {
	maxEntries := cfg.MaxEntries
	if maxEntries <= 0 {
		maxEntries = DefaultDEKCacheMaxEntries
	}
	ttl := cfg.TTL
	if ttl <= 0 {
		ttl = DefaultDEKCacheTTL
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &dekCache{
		maxEntries: maxEntries,
		ttl:        ttl,
		now:        now,
		entries:    make(map[dekCacheKey]*list.Element, min(maxEntries, 64)),
		order:      list.New(),
	}
}

func computeDEKCacheKey(providerName, fingerprint string, keyVersion int64, wrappedDEK []byte) dekCacheKey {
	hasher := sha256.New()
	var buf [8]byte
	writeHashString(hasher, &buf, providerName)
	writeHashString(hasher, &buf, fingerprint)
	binary.BigEndian.PutUint64(buf[:], uint64(keyVersion))
	hasher.Write(buf[:])
	binary.BigEndian.PutUint32(buf[:4], uint32(len(wrappedDEK)))
	hasher.Write(buf[:4])
	hasher.Write(wrappedDEK)
	var key dekCacheKey
	hasher.Sum(key[:0])
	return key
}

func writeHashString(hasher hash.Hash, buf *[8]byte, value string) {
	binary.BigEndian.PutUint32(buf[:4], uint32(len(value)))
	hasher.Write(buf[:4])
	hasher.Write([]byte(value))
}

func providerFingerprint(provider KeyProvider) string {
	if fingerprinter, ok := provider.(KeyFingerprinter); ok {
		return fingerprinter.KeyFingerprint()
	}
	return ""
}

func (c *dekCache) unwrap(ctx context.Context, provider KeyProvider, wrapped WrappedKey) ([]byte, error) {
	if len(wrapped.Ciphertext) == 0 {
		return provider.UnwrapDEK(ctx, wrapped)
	}
	key := computeDEKCacheKey(provider.Name(), providerFingerprint(provider), wrapped.KeyVersion, wrapped.Ciphertext)
	if dek, ok := c.get(key); ok {
		return dek, nil
	}
	flightKey := hex.EncodeToString(key[:])
	ch := c.flight.DoChan(flightKey, func() (any, error) {
		if raw, gen, ok := c.getOrGen(key); ok {
			return raw, nil
		} else {
			unwrapCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dekUnwrapDetachedTimeout)
			defer cancel()
			dek, err := provider.UnwrapDEK(unwrapCtx, wrapped)
			defer clear(dek)
			if err != nil {
				return nil, err
			}
			if len(dek) != 32 {
				return nil, errors.New("secrets: unwrapped DEK must be 32 bytes")
			}
			var copy32 [32]byte
			copy(copy32[:], dek)
			c.putIfGen(key, copy32, gen)
			return copy32, nil
		}
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-ch:
		if result.Err != nil {
			return nil, result.Err
		}
		raw, ok := result.Val.([32]byte)
		if !ok {
			return nil, errors.New("secrets: unwrapped DEK must be 32 bytes")
		}
		dek := make([]byte, 32)
		copy(dek, raw[:])
		clear(raw[:])
		return dek, nil
	}
}

func (c *dekCache) get(key dekCacheKey) ([]byte, bool) {
	raw, _, ok := c.getOrGen(key)
	if !ok {
		return nil, false
	}
	dek := make([]byte, 32)
	copy(dek, raw[:])
	clear(raw[:])
	return dek, true
}

func (c *dekCache) getOrGen(key dekCacheKey) ([32]byte, uint64, bool) {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[key]
	if !ok {
		return [32]byte{}, c.invalidationGen, false
	}
	entry := elem.Value.(*dekCacheEntry)
	if !now.Before(entry.expiresAt) {
		c.removeElementLocked(elem)
		return [32]byte{}, c.invalidationGen, false
	}
	c.order.MoveToFront(elem)
	return entry.dek, c.invalidationGen, true
}

func (c *dekCache) putIfGen(key dekCacheKey, dek [32]byte, gen uint64) {
	expiresAt := c.now().Add(c.ttl)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.invalidationGen != gen {
		return
	}
	if elem, ok := c.entries[key]; ok {
		entry := elem.Value.(*dekCacheEntry)
		clear(entry.dek[:])
		entry.dek = dek
		entry.expiresAt = expiresAt
		c.order.MoveToFront(elem)
		return
	}
	for c.order.Len() >= c.maxEntries {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.removeElementLocked(oldest)
	}
	c.entries[key] = c.order.PushFront(&dekCacheEntry{key: key, dek: dek, expiresAt: expiresAt})
}

func (c *dekCache) invalidate(provider KeyProvider, wrapped WrappedKey) {
	if provider == nil || len(wrapped.Ciphertext) == 0 {
		return
	}
	key := computeDEKCacheKey(provider.Name(), providerFingerprint(provider), wrapped.KeyVersion, wrapped.Ciphertext)
	c.mu.Lock()
	c.invalidationGen++
	if elem, ok := c.entries[key]; ok {
		c.removeElementLocked(elem)
	}
	c.mu.Unlock()
	c.flight.Forget(hex.EncodeToString(key[:]))
}

func (c *dekCache) removeElementLocked(elem *list.Element) {
	entry := elem.Value.(*dekCacheEntry)
	clear(entry.dek[:])
	delete(c.entries, entry.key)
	c.order.Remove(elem)
}
