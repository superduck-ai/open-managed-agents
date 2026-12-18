package tiered

import (
	"container/list"
	"context"
	"slices"
	"sync"
	"sync/atomic"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
)

const (
	DefaultMemoryMaxBytes   = 64 << 20
	DefaultMemoryMaxEntries = 2048
	lockStripes             = 64
	entryBaseOverhead       = 256
	perMessageBaseOverhead  = 160
	heapOverheadMultiplier  = 2
	fnvOffset64             = 14695981039346656037
	fnvPrime64              = 1099511628211
)

type Options struct {
	MemoryMaxBytes   int64
	MemoryMaxEntries int
	Local            persistence.LocalLogStore
	Codec            persistence.MessageCodec
	RemoteLabel      string
	LocalLabel       string
}

type LoadedHistory struct {
	Messages         []harness.Message
	MessageSeqs      []int64
	MessageTimesMs   []int64
	SummaryUpTo      *int64
	SummarySeq       int64
	knownIDs         map[string]struct{}
	completeFromZero bool
}

func (l LoadedHistory) HasMessageID(ctx context.Context, source persistence.RemoteHistorySource, threadID harness.ThreadID, id string) (bool, error) {
	if id == "" {
		return false, nil
	}
	if _, ok := l.knownIDs[id]; ok {
		return true, nil
	}
	if l.completeFromZero {
		return false, nil
	}
	return source.HasMessageID(ctx, threadID, id)
}

type cachedEntry struct {
	persistence.ThreadEntry
	messageIDs     map[string]struct{}
	approxBytes    int64
	accountedBytes int64
	lruElem        *list.Element
}

func newCachedEntryFromThread(src *persistence.ThreadEntry) *cachedEntry {
	entry := &cachedEntry{
		ThreadEntry: *src,
		messageIDs:  make(map[string]struct{}, len(src.Messages)),
	}
	entry.Messages = slices.Clone(src.Messages)
	for i := range entry.Messages {
		entry.Messages[i].RawData = ""
		if entry.Messages[i].ID != "" {
			entry.messageIDs[entry.Messages[i].ID] = struct{}{}
		}
	}
	entry.recomputeBytes()
	return entry
}

func (e *cachedEntry) stripRawData() {
	for i := range e.Messages {
		e.Messages[i].RawData = ""
	}
}

func (e *cachedEntry) recomputeBytes() {
	total := int64(len(e.SessionUUID)+len(e.ThreadUUID)+len(e.SummaryText)+len(e.SummaryDigest)) + entryBaseOverhead
	for _, msg := range e.Messages {
		total += int64(len(msg.ID)) + estimateMessageBytes(msg.Message) + perMessageBaseOverhead
	}
	e.approxBytes = total * heapOverheadMultiplier
}

func (e *cachedEntry) cloneSnapshot(codec persistence.MessageCodec) LoadedHistory {
	ids := make(map[string]struct{}, len(e.messageIDs))
	for id := range e.messageIDs {
		ids[id] = struct{}{}
	}
	if e.SummarySeq > 0 {
		msgs := make([]harness.Message, 0, 1+len(e.Messages))
		seqs := make([]int64, 0, 1+len(e.Messages))
		times := make([]int64, 0, 1+len(e.Messages))
		msgs = append(msgs, codec.SummaryMessage(e.SummaryText))
		seqs = append(seqs, e.SummarySeq)
		times = append(times, 0)
		for _, item := range e.Messages {
			msgs = append(msgs, item.Message)
			seqs = append(seqs, item.Seq)
			times = append(times, item.TimeMs)
		}
		upTo := e.SummarySeq
		return LoadedHistory{
			Messages:         msgs,
			MessageSeqs:      seqs,
			MessageTimesMs:   times,
			SummaryUpTo:      &upTo,
			SummarySeq:       e.SummarySeq,
			knownIDs:         ids,
			completeFromZero: false,
		}
	}
	msgs := make([]harness.Message, 0, len(e.Messages))
	seqs := make([]int64, 0, len(e.Messages))
	times := make([]int64, 0, len(e.Messages))
	for _, item := range e.Messages {
		msgs = append(msgs, item.Message)
		seqs = append(seqs, item.Seq)
		times = append(times, item.TimeMs)
	}
	return LoadedHistory{
		Messages:         msgs,
		MessageSeqs:      seqs,
		MessageTimesMs:   times,
		SummaryUpTo:      nil,
		SummarySeq:       0,
		knownIDs:         ids,
		completeFromZero: true,
	}
}

type Cache struct {
	maxBytes    int64
	maxEntries  int
	local       persistence.LocalLogStore
	codec       persistence.MessageCodec
	remoteLabel string
	localLabel  string

	stripes [lockStripes]sync.Mutex

	mu         sync.Mutex
	totalBytes int64
	lru        *list.List
	items      map[string]*cachedEntry
	lastLoad   *persistence.LoadObservation
	observerMu sync.RWMutex
	observer   func(persistence.CacheStats)

	l1Hits            atomic.Uint64
	exactHits         atomic.Uint64
	deltaSyncs        atomic.Uint64
	compactionSyncs   atomic.Uint64
	l2Hydrations      atomic.Uint64
	coldLoads         atomic.Uint64
	reusedMessages    atomic.Uint64
	remoteRowsFetched atomic.Uint64
}

func New(opts Options) *Cache {
	memMax := opts.MemoryMaxBytes
	if memMax <= 0 {
		memMax = DefaultMemoryMaxBytes
	}
	maxEntries := opts.MemoryMaxEntries
	if maxEntries <= 0 {
		maxEntries = DefaultMemoryMaxEntries
	}
	codec := opts.Codec
	if codec == nil {
		codec = persistence.JSONMessageCodec{}
	}
	remoteLabel := opts.RemoteLabel
	if remoteLabel == "" {
		remoteLabel = "postgres"
	}
	localLabel := opts.LocalLabel
	if localLabel == "" {
		localLabel = "l2_jsonl"
	}
	return &Cache{
		maxBytes:    memMax,
		maxEntries:  maxEntries,
		local:       opts.Local,
		codec:       codec,
		remoteLabel: remoteLabel,
		localLabel:  localLabel,
		lru:         list.New(),
		items:       make(map[string]*cachedEntry),
	}
}

func (c *Cache) SetObserver(fn func(persistence.CacheStats)) {
	if c == nil {
		return
	}
	c.observerMu.Lock()
	c.observer = fn
	c.observerMu.Unlock()
	if fn != nil {
		fn(c.Stats())
	}
}

func (c *Cache) notifyObserver() {
	if c == nil {
		return
	}
	c.observerMu.RLock()
	fn := c.observer
	c.observerMu.RUnlock()
	if fn != nil {
		fn(c.Stats())
	}
}

func (c *Cache) Stats() persistence.CacheStats {
	if c == nil {
		return persistence.CacheStats{}
	}
	c.mu.Lock()
	memEntries := len(c.items)
	memBytes := c.totalBytes
	var lastLoad *persistence.LoadObservation
	if c.lastLoad != nil {
		copied := *c.lastLoad
		lastLoad = &copied
	}
	c.mu.Unlock()
	var diskEntries int
	var diskBytes int64
	if c.local != nil {
		diskEntries, diskBytes = c.local.Usage()
	}
	return persistence.CacheStats{
		L1Hits:            c.l1Hits.Load(),
		L2Hydrations:      c.l2Hydrations.Load(),
		ExactHits:         c.exactHits.Load(),
		DeltaSyncs:        c.deltaSyncs.Load(),
		CompactionSyncs:   c.compactionSyncs.Load(),
		ColdLoads:         c.coldLoads.Load(),
		ReusedMessages:    c.reusedMessages.Load(),
		RemoteRowsFetched: c.remoteRowsFetched.Load(),
		MemoryEntries:     memEntries,
		MemoryBytes:       memBytes,
		DiskEntries:       diskEntries,
		DiskBytes:         diskBytes,
		LastLoad:          lastLoad,
	}
}

func (c *Cache) EvictThread(threadUUID string) {
	if c == nil || threadUUID == "" {
		return
	}
	stripe := c.stripeFor(threadUUID)
	stripe.Lock()
	c.removeMemoryEntry(threadUUID)
	if c.local != nil {
		c.local.Delete(threadUUID)
	}
	stripe.Unlock()
	c.notifyObserver()
}

func (c *Cache) Close() error {
	if c == nil || c.local == nil {
		return nil
	}
	return c.local.Close()
}

func (c *Cache) stripeFor(key string) *sync.Mutex {
	var h uint64 = fnvOffset64
	for i := range len(key) {
		h ^= uint64(key[i])
		h *= fnvPrime64
	}
	return &c.stripes[h%lockStripes]
}

func (c *Cache) lookupMemory(sessionUUID, threadUUID string) *cachedEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.items[threadUUID]
	if !ok {
		return nil
	}
	if entry.SessionUUID != sessionUUID {
		c.deleteLocked(entry)
		return nil
	}
	c.lru.MoveToFront(entry.lruElem)
	return entry
}

func (c *Cache) storeMemory(entry *cachedEntry, newBytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.items[entry.ThreadUUID]; ok && existing != entry {
		c.deleteLocked(existing)
	}
	if newBytes > c.maxBytes {
		if existing, ok := c.items[entry.ThreadUUID]; ok && existing == entry {
			c.deleteLocked(entry)
		}
		return
	}
	if existing, ok := c.items[entry.ThreadUUID]; ok && existing == entry {
		c.totalBytes += newBytes - entry.accountedBytes
		entry.accountedBytes = newBytes
		if c.totalBytes < 0 {
			c.totalBytes = 0
		}
		c.lru.MoveToFront(entry.lruElem)
	} else {
		entry.lruElem = c.lru.PushFront(entry)
		entry.accountedBytes = newBytes
		c.items[entry.ThreadUUID] = entry
		c.totalBytes += newBytes
	}
	for (c.totalBytes > c.maxBytes || (c.maxEntries > 0 && c.lru.Len() > c.maxEntries)) && c.lru.Len() > 1 {
		back := c.lru.Back()
		if back == nil {
			break
		}
		victim, _ := back.Value.(*cachedEntry)
		if victim == nil || victim.ThreadUUID == entry.ThreadUUID {
			break
		}
		c.deleteLocked(victim)
	}
}

func (c *Cache) removeMemoryEntry(threadUUID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.items[threadUUID]; ok {
		c.deleteLocked(existing)
	}
}

func (c *Cache) deleteLocked(entry *cachedEntry) {
	if entry.lruElem != nil {
		c.lru.Remove(entry.lruElem)
		entry.lruElem = nil
	}
	delete(c.items, entry.ThreadUUID)
	c.totalBytes -= entry.accountedBytes
	entry.accountedBytes = 0
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
}
