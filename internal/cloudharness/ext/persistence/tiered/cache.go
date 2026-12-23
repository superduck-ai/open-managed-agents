package tiered

import (
	"container/list"
	"context"
	"maps"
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
	Messages            []harness.Message
	MessageIDs          []string
	MessageSeqs         []int64
	MessageTimesMs      []int64
	SummaryUpTo         *int64
	CheckpointSeq       int64
	CompactedThroughSeq int64
	TailSeq             int64
	ImageOffloads       []harness.ImageOffloadTarget
	knownIDs            map[string]struct{}
	completeFromZero    bool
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
	entryIDs       map[string]struct{}
	surface        *harness.Surface
	visibleIDs     map[string]struct{}
	approxBytes    int64
	accountedBytes int64
	lruElem        *list.Element
}

func newCachedEntryFromThread(src *persistence.ThreadEntry) *cachedEntry {
	entry := &cachedEntry{
		ThreadEntry: *src,
		entryIDs:    make(map[string]struct{}, len(src.Entries)),
	}
	entry.Entries = slices.Clone(src.Entries)
	for i := range entry.Entries {
		entry.Entries[i].RawData = ""
		if entry.Entries[i].ID != "" {
			entry.entryIDs[entry.Entries[i].ID] = struct{}{}
		}
	}
	entry.recomputeBytes()
	return entry
}

func (e *cachedEntry) invalidateSurface() {
	e.surface = nil
	e.visibleIDs = nil
}

func (e *cachedEntry) stripRawData() {
	for i := range e.Entries {
		e.Entries[i].RawData = ""
	}
}

func (e *cachedEntry) recomputeBytes() {
	total := int64(len(e.SessionUUID)+len(e.ThreadUUID)) + entryBaseOverhead
	for _, item := range e.Entries {
		total += int64(len(item.RawData)+len(item.ID)+len(item.TurnUUID)) + perMessageBaseOverhead
		total += estimateSequencedEntryBytes(item.Entry)
	}
	if e.surface != nil {
		total += int64(len(e.surface.Messages))*64 + int64(len(e.visibleIDs))*48
	}
	e.approxBytes = total * heapOverheadMultiplier
}

func (e *cachedEntry) rebuildSurface(codec persistence.MessageCodec) error {
	rawEntries := make([]harness.SequencedEntry, len(e.Entries))
	for i, item := range e.Entries {
		rawEntries[i] = item.Entry
	}
	var formatSummary func(string) harness.UserMessage
	if codec != nil {
		formatSummary = codec.SummaryMessage
	}
	wm := harness.HistoryWatermark{Exists: true, TailSeq: e.TailSeq, CheckpointSeq: e.CheckpointSeq, CompactedThroughSeq: e.CompactedThroughSeq}
	surface, err := wm.RestoreSurface(rawEntries, formatSummary)
	if err == harness.ErrInvalidHistoryOrder {
		return persistence.ErrIncompleteHistory
	}
	if err != nil {
		return err
	}
	ids := make(map[string]struct{}, len(surface.Messages))
	for _, item := range e.Entries {
		if item.Kind != harness.EntryKindMessage || item.ID == "" || item.Seq <= surface.CompactedThroughSeq {
			continue
		}
		if item.TurnUUID != "" {
			if _, discarded := surface.DiscardedTurns[item.TurnUUID]; discarded {
				continue
			}
		}
		if _, prompt := item.Entry.Message.(harness.PromptChange); !prompt {
			ids[item.ID] = struct{}{}
		}
	}
	e.surface = &surface
	e.visibleIDs = ids
	return nil
}

func (e *cachedEntry) cloneSnapshot(codec persistence.MessageCodec) (LoadedHistory, error) {
	if e.surface == nil {
		if err := e.rebuildSurface(codec); err != nil {
			return LoadedHistory{}, err
		}
	}
	surface := e.surface
	var summaryUpTo *int64
	if surface.CheckpointSeq > 0 {
		cut := surface.CompactedThroughSeq
		summaryUpTo = &cut
	}
	imageOffloads := make([]harness.ImageOffloadTarget, len(surface.ImageOffloads))
	for i, item := range surface.ImageOffloads {
		imageOffloads[i] = harness.ImageOffloadTarget{
			MessageID:    item.MessageID,
			EntrySeq:     item.EntrySeq,
			ImageIndexes: slices.Clone(item.ImageIndexes),
		}
	}
	return LoadedHistory{
		Messages:            slices.Clone(surface.Messages),
		MessageIDs:          slices.Clone(surface.MessageIDs),
		MessageSeqs:         slices.Clone(surface.EntrySeqs),
		MessageTimesMs:      slices.Clone(surface.EntryTimesMs),
		SummaryUpTo:         summaryUpTo,
		CheckpointSeq:       surface.CheckpointSeq,
		CompactedThroughSeq: surface.CompactedThroughSeq,
		TailSeq:             e.TailSeq,
		ImageOffloads:       imageOffloads,
		knownIDs:            maps.Clone(e.visibleIDs),
		completeFromZero:    e.CompactedThroughSeq == 0,
	}, nil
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
