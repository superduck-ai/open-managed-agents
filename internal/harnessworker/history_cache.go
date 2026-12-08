package harnessworker

import (
	"container/list"
	"context"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const (
	defaultMemoryCacheMaxBytes = 128 << 20
	historyLockStripes         = 64
	perMessageBaseOverhead     = 128
)

type HistoryCacheOptions struct {
	MemoryMaxBytes int64
	DiskDir        string
	DiskMaxBytes   int64
	DiskMaxAge     time.Duration
	Logger         *slog.Logger
}

type HistoryLoadObservation struct {
	SessionUUID   string    `json:"session_uuid,omitempty"`
	ThreadUUID    string    `json:"thread_uuid,omitempty"`
	Source        string    `json:"source"`
	SyncMode      string    `json:"sync_mode"`
	ReusedMsgs    int       `json:"reused_msgs"`
	PGRowsFetched int       `json:"pg_rows_fetched"`
	SummarySeq    int64     `json:"summary_seq,omitempty"`
	MaxSeq        int64     `json:"max_seq"`
	ElapsedUs     int64     `json:"elapsed_us"`
	ObservedAt    time.Time `json:"observed_at"`
}

type HistoryCacheStats struct {
	L1Hits          uint64                  `json:"l1_hits"`
	L2Hydrations    uint64                  `json:"l2_hydrations"`
	ExactHits       uint64                  `json:"exact_hits"`
	DeltaSyncs      uint64                  `json:"delta_syncs"`
	CompactionSyncs uint64                  `json:"compaction_syncs"`
	ColdLoads       uint64                  `json:"cold_loads"`
	ReusedMessages  uint64                  `json:"reused_messages"`
	PGRowsFetched   uint64                  `json:"pg_rows_fetched"`
	MemoryEntries   int                     `json:"memory_entries"`
	MemoryBytes     int64                   `json:"memory_bytes"`
	DiskEntries     int                     `json:"disk_entries"`
	DiskBytes       int64                   `json:"disk_bytes"`
	LastLoad        *HistoryLoadObservation `json:"last_load,omitempty"`
}

type HistoryStore interface {
	LoadWatermark(ctx context.Context, threadID cloudharness.ThreadID) (db.HarnessThreadWatermark, error)
	LoadLatestCompactionSummaryUpTo(ctx context.Context, threadID cloudharness.ThreadID, upToOrder *int64) (*cloudharness.CompactionSummary, error)
	LoadSequencedHistoryRange(ctx context.Context, threadID cloudharness.ThreadID, startFrom, upTo *int64) ([]db.HarnessSequencedMessage, error)
	LoadAncestorPrefix(ctx context.Context, threadID cloudharness.ThreadID) ([]cloudharness.Message, error)
	HasMessageID(ctx context.Context, threadID cloudharness.ThreadID, messageID string) (bool, error)
}

type LoadedThreadHistory struct {
	Messages         []cloudharness.Message
	SummaryUpTo      *int64
	summarySeq       int64
	knownIDs         map[string]struct{}
	completeFromZero bool
}

func (l LoadedThreadHistory) HasMessageID(ctx context.Context, store HistoryStore, threadID cloudharness.ThreadID, id string) (bool, error) {
	if id == "" {
		return false, nil
	}
	if _, ok := l.knownIDs[id]; ok {
		return true, nil
	}
	if l.completeFromZero {
		return false, nil
	}
	return store.HasMessageID(ctx, threadID, id)
}

type cachedThreadEntry struct {
	sessionUUID    string
	threadUUID     string
	summarySeq     int64
	summaryText    string
	summaryDigest  string
	ancestorLoaded bool
	ancestorPrefix []cloudharness.Message
	ancestorRaw    []string
	messages       []db.HarnessSequencedMessage
	messageIDs     map[string]struct{}
	maxSeq         int64
	approxBytes    int64
	accountedBytes int64
	lruElem        *list.Element
}

func (e *cachedThreadEntry) recomputeBytes() {
	total := int64(len(e.summaryText)) + 256
	for _, raw := range e.ancestorRaw {
		total += int64(len(raw)) + perMessageBaseOverhead
	}
	for _, msg := range e.messages {
		total += int64(len(msg.RawData)+len(msg.ID)) + perMessageBaseOverhead
	}
	e.approxBytes = total
}

func (e *cachedThreadEntry) cloneSnapshot() LoadedThreadHistory {
	ids := make(map[string]struct{}, len(e.messageIDs))
	for id := range e.messageIDs {
		ids[id] = struct{}{}
	}
	if e.summarySeq > 0 {
		msgs := make([]cloudharness.Message, 0, 1+len(e.messages))
		msgs = append(msgs, db.HarnessSummaryMessage(e.summaryText))
		for _, item := range e.messages {
			msgs = append(msgs, item.Message)
		}
		upTo := e.summarySeq
		return LoadedThreadHistory{
			Messages:         msgs,
			SummaryUpTo:      &upTo,
			summarySeq:       e.summarySeq,
			knownIDs:         ids,
			completeFromZero: false,
		}
	}
	msgs := make([]cloudharness.Message, 0, len(e.ancestorPrefix)+len(e.messages))
	msgs = append(msgs, e.ancestorPrefix...)
	for _, item := range e.messages {
		msgs = append(msgs, item.Message)
	}
	return LoadedThreadHistory{
		Messages:         msgs,
		SummaryUpTo:      nil,
		summarySeq:       0,
		knownIDs:         ids,
		completeFromZero: true,
	}
}

type ConversationCache struct {
	maxBytes int64
	disk     *diskHistoryStore
	logger   *slog.Logger

	stripes [historyLockStripes]sync.Mutex

	mu         sync.Mutex
	totalBytes int64
	lru        *list.List
	items      map[string]*cachedThreadEntry
	lastLoad   *HistoryLoadObservation
	observerMu sync.RWMutex
	observer   func(HistoryCacheStats)

	l1Hits          atomic.Uint64
	exactHits       atomic.Uint64
	deltaSyncs      atomic.Uint64
	compactionSyncs atomic.Uint64
	l2Hydrations    atomic.Uint64
	coldLoads       atomic.Uint64
	reusedMessages  atomic.Uint64
	pgRowsFetched   atomic.Uint64
}

func NewConversationCache(opts HistoryCacheOptions) *ConversationCache {
	memMax := opts.MemoryMaxBytes
	if memMax <= 0 {
		memMax = defaultMemoryCacheMaxBytes
	}
	disk, err := newDiskHistoryStore(opts.DiskDir, opts.DiskMaxBytes, opts.DiskMaxAge)
	if err != nil && opts.Logger != nil {
		opts.Logger.Warn("harness disk cache disabled due to init failure", "cache_dir", opts.DiskDir, "error", err)
	}
	return &ConversationCache{
		maxBytes: memMax,
		disk:     disk,
		logger:   opts.Logger,
		lru:      list.New(),
		items:    make(map[string]*cachedThreadEntry),
	}
}

func (c *ConversationCache) SetObserver(fn func(HistoryCacheStats)) {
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

func (c *ConversationCache) notifyObserver() {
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

func (c *ConversationCache) Stats() HistoryCacheStats {
	if c == nil {
		return HistoryCacheStats{}
	}
	c.mu.Lock()
	memEntries := len(c.items)
	memBytes := c.totalBytes
	var lastLoad *HistoryLoadObservation
	if c.lastLoad != nil {
		copied := *c.lastLoad
		lastLoad = &copied
	}
	c.mu.Unlock()
	diskEntries, diskBytes := c.disk.usage()
	return HistoryCacheStats{
		L1Hits:          c.l1Hits.Load(),
		L2Hydrations:    c.l2Hydrations.Load(),
		ExactHits:       c.exactHits.Load(),
		DeltaSyncs:      c.deltaSyncs.Load(),
		CompactionSyncs: c.compactionSyncs.Load(),
		ColdLoads:       c.coldLoads.Load(),
		ReusedMessages:  c.reusedMessages.Load(),
		PGRowsFetched:   c.pgRowsFetched.Load(),
		MemoryEntries:   memEntries,
		MemoryBytes:     memBytes,
		DiskEntries:     diskEntries,
		DiskBytes:       diskBytes,
		LastLoad:        lastLoad,
	}
}

func (c *ConversationCache) EvictThread(threadUUID string) {
	if c == nil || threadUUID == "" {
		return
	}
	stripe := &c.stripes[xxhash.Sum64String(threadUUID)%historyLockStripes]
	stripe.Lock()
	c.removeMemoryEntry(threadUUID)
	c.disk.Delete(threadUUID)
	stripe.Unlock()
	c.notifyObserver()
}

type reconcileOutcome struct {
	entry    *cachedThreadEntry
	rebuilt  bool
	source   string
	syncMode string
	reused   int
	pgRows   int
}

func (c *ConversationCache) Load(
	ctx context.Context,
	store HistoryStore,
	sessionUUID string,
	threadID cloudharness.ThreadID,
	hint db.HarnessThreadWatermark,
) (LoadedThreadHistory, error) {
	started := time.Now()
	threadUUID := string(threadID)
	wm := hint
	if !wm.Exists {
		loadedWM, err := store.LoadWatermark(ctx, threadID)
		if err != nil {
			return LoadedThreadHistory{}, err
		}
		wm = loadedWM
	}
	if !wm.Exists {
		return LoadedThreadHistory{completeFromZero: true}, nil
	}

	stripe := &c.stripes[xxhash.Sum64String(threadUUID)%historyLockStripes]
	stripe.Lock()
	defer stripe.Unlock()

	entry := c.lookupMemory(sessionUUID, threadUUID)
	source := ""
	if entry != nil {
		source = "l1_memory"
	} else if c.disk != nil {
		if diskEntry, ok := c.disk.Load(sessionUUID, threadUUID); ok {
			entry = diskEntry
			source = "l2_jsonl"
		}
	}

	if entry != nil && !isEntryValidAgainstWatermark(entry, wm) {
		c.removeMemoryEntry(threadUUID)
		c.disk.Delete(threadUUID)
		entry = nil
		source = ""
	}

	if entry == nil {
		built, pgRows, err := c.coldBuild(ctx, store, sessionUUID, threadID, wm)
		if err != nil {
			return LoadedThreadHistory{}, err
		}
		c.storeMemory(built, built.approxBytes)
		_ = c.disk.Rewrite(built)
		if built.maxSeq > 0 || len(built.ancestorPrefix) > 0 || pgRows > 0 {
			c.coldLoads.Add(1)
			c.recordObservation(sessionUUID, threadUUID, "postgres", "cold_load", 0, pgRows, built, started)
		} else {
			c.notifyObserver()
		}
		return built.cloneSnapshot(), nil
	}

	outcome, err := c.reconcileEntry(ctx, store, entry, sessionUUID, threadID, wm, source)
	if err != nil {
		return LoadedThreadHistory{}, err
	}
	c.storeMemory(outcome.entry, outcome.entry.approxBytes)
	if outcome.rebuilt {
		_ = c.disk.Rewrite(outcome.entry)
	}
	c.applyOutcomeCounters(sessionUUID, threadUUID, outcome, started)
	return outcome.entry.cloneSnapshot(), nil
}

func (c *ConversationCache) applyOutcomeCounters(sessionUUID, threadUUID string, outcome reconcileOutcome, started time.Time) {
	hasHistory := outcome.entry.maxSeq > 0 || len(outcome.entry.ancestorPrefix) > 0 || outcome.reused > 0 || outcome.pgRows > 0
	if !hasHistory {
		c.notifyObserver()
		return
	}
	switch outcome.source {
	case "l1_memory":
		c.l1Hits.Add(1)
	case "l2_jsonl":
		c.l2Hydrations.Add(1)
	case "postgres":
		c.coldLoads.Add(1)
	}
	c.recordObservation(sessionUUID, threadUUID, outcome.source, outcome.syncMode, outcome.reused, outcome.pgRows, outcome.entry, started)
}

func (c *ConversationCache) recordObservation(
	sessionUUID, threadUUID, source, syncMode string,
	reused, pgRows int,
	entry *cachedThreadEntry,
	started time.Time,
) {
	if reused > 0 {
		c.reusedMessages.Add(uint64(reused))
	}
	if pgRows > 0 {
		c.pgRowsFetched.Add(uint64(pgRows))
	}
	obs := &HistoryLoadObservation{
		SessionUUID:   sessionUUID,
		ThreadUUID:    threadUUID,
		Source:        source,
		SyncMode:      syncMode,
		ReusedMsgs:    reused,
		PGRowsFetched: pgRows,
		SummarySeq:    entry.summarySeq,
		MaxSeq:        entry.maxSeq,
		ElapsedUs:     time.Since(started).Microseconds(),
		ObservedAt:    time.Now().UTC(),
	}
	c.mu.Lock()
	c.lastLoad = obs
	c.mu.Unlock()
	c.notifyObserver()
}

func (c *ConversationCache) SyncCommitted(
	ctx context.Context,
	store HistoryStore,
	sessionUUID string,
	threadID cloudharness.ThreadID,
	expectedBaseSeq int64,
) {
	if c == nil || store == nil || threadID == "" {
		return
	}
	rows, err := store.LoadSequencedHistoryRange(ctx, threadID, &expectedBaseSeq, nil)
	if err != nil || len(rows) == 0 {
		return
	}
	if !isContiguousRange(rows, expectedBaseSeq+1, rows[len(rows)-1].Seq) {
		return
	}
	c.appendSequencedRows(sessionUUID, string(threadID), expectedBaseSeq, rows)
}

func (c *ConversationCache) AppendCommitted(
	sessionUUID, threadUUID string,
	expectedBaseSeq int64,
	committed []cloudharness.MessageWithID,
) {
	if c == nil || threadUUID == "" || len(committed) == 0 {
		return
	}
	stripe := &c.stripes[xxhash.Sum64String(threadUUID)%historyLockStripes]
	stripe.Lock()
	entry := c.lookupMemory(sessionUUID, threadUUID)
	if entry == nil || entry.maxSeq != expectedBaseSeq {
		stripe.Unlock()
		return
	}
	delta := make([]db.HarnessSequencedMessage, 0, len(committed))
	for _, item := range committed {
		if item.ID == "" {
			continue
		}
		if _, exists := entry.messageIDs[item.ID]; exists {
			continue
		}
		nextSeq := entry.maxSeq + 1
		seqMsg := ensureRawEncoded(db.HarnessSequencedMessage{
			Seq:     nextSeq,
			ID:      item.ID,
			Message: item.Message,
		})
		entry.messages = append(entry.messages, seqMsg)
		entry.messageIDs[item.ID] = struct{}{}
		entry.maxSeq = nextSeq
		delta = append(delta, seqMsg)
	}
	if len(delta) == 0 {
		stripe.Unlock()
		return
	}
	entry.recomputeBytes()
	c.storeMemory(entry, entry.approxBytes)
	_ = c.disk.Append(entry, delta)
	stripe.Unlock()
	c.notifyObserver()
}

func (c *ConversationCache) appendSequencedRows(
	sessionUUID, threadUUID string,
	expectedBaseSeq int64,
	rows []db.HarnessSequencedMessage,
) {
	stripe := &c.stripes[xxhash.Sum64String(threadUUID)%historyLockStripes]
	stripe.Lock()
	entry := c.lookupMemory(sessionUUID, threadUUID)
	if entry == nil || entry.maxSeq != expectedBaseSeq {
		stripe.Unlock()
		return
	}
	delta := make([]db.HarnessSequencedMessage, 0, len(rows))
	for _, row := range rows {
		if row.ID == "" || row.Seq != entry.maxSeq+1 {
			stripe.Unlock()
			return
		}
		seqMsg := ensureRawEncoded(row)
		entry.messages = append(entry.messages, seqMsg)
		entry.messageIDs[seqMsg.ID] = struct{}{}
		entry.maxSeq = seqMsg.Seq
		delta = append(delta, seqMsg)
	}
	if len(delta) == 0 {
		stripe.Unlock()
		return
	}
	entry.recomputeBytes()
	c.storeMemory(entry, entry.approxBytes)
	_ = c.disk.Append(entry, delta)
	stripe.Unlock()
	c.notifyObserver()
}

func isEntryValidAgainstWatermark(entry *cachedThreadEntry, wm db.HarnessThreadWatermark) bool {
	if entry.maxSeq < entry.summarySeq {
		return false
	}
	if wm.MessageCount < entry.maxSeq || wm.LatestSummaryAt < entry.summarySeq {
		return false
	}
	expectedStart := entry.summarySeq + 1
	if len(entry.messages) > 0 && entry.messages[0].Seq != expectedStart {
		return false
	}
	if int64(len(entry.messages)) != entry.maxSeq-entry.summarySeq {
		return false
	}
	return true
}

func entryCachedMessageCount(entry *cachedThreadEntry) int {
	count := len(entry.messages) + len(entry.ancestorPrefix)
	if entry.summarySeq > 0 {
		count++
	}
	return count
}

func (c *ConversationCache) reconcileEntry(
	ctx context.Context,
	store HistoryStore,
	entry *cachedThreadEntry,
	sessionUUID string,
	threadID cloudharness.ThreadID,
	wm db.HarnessThreadWatermark,
	source string,
) (reconcileOutcome, error) {
	summaryChanged := wm.LatestSummaryAt > entry.summarySeq ||
		(wm.LatestSummaryAt > 0 && wm.LatestSummaryAt == entry.summarySeq && wm.LatestSummaryDigest != "" && wm.LatestSummaryDigest != entry.summaryDigest)
	if summaryChanged {
		return c.syncCompaction(ctx, store, entry, sessionUUID, threadID, wm, source)
	}

	reused := entryCachedMessageCount(entry)
	extraRows := 0
	needRewrite := false
	if !entry.ancestorLoaded && entry.summarySeq == 0 {
		if err := populateAncestorPrefix(ctx, store, sessionUUID, threadID, wm, entry); err != nil {
			return reconcileOutcome{}, err
		}
		extraRows += len(entry.ancestorPrefix)
		needRewrite = true
	}

	if wm.MessageCount == entry.maxSeq {
		if entry.maxSeq > 0 || len(entry.ancestorPrefix) > 0 {
			c.exactHits.Add(1)
		}
		if source != "l2_jsonl" {
			c.disk.Touch(entry.threadUUID)
		}
		return reconcileOutcome{
			entry:    entry,
			rebuilt:  needRewrite,
			source:   source,
			syncMode: "exact_hit",
			reused:   reused,
			pgRows:   extraRows,
		}, nil
	}

	startFrom := entry.maxSeq
	upTo := wm.MessageCount
	delta, err := store.LoadSequencedHistoryRange(ctx, threadID, &startFrom, &upTo)
	if err != nil {
		return reconcileOutcome{}, err
	}
	if !isContiguousRange(delta, startFrom+1, upTo) {
		built, pgRows, buildErr := c.coldBuild(ctx, store, sessionUUID, threadID, wm)
		if buildErr != nil {
			return reconcileOutcome{}, buildErr
		}
		return reconcileOutcome{
			entry:    built,
			rebuilt:  true,
			source:   "postgres",
			syncMode: "cold_load",
			reused:   0,
			pgRows:   pgRows,
		}, nil
	}
	for _, msg := range delta {
		msg = ensureRawEncoded(msg)
		entry.messages = append(entry.messages, msg)
		entry.messageIDs[msg.ID] = struct{}{}
		entry.maxSeq = msg.Seq
	}
	entry.recomputeBytes()
	if reused == 0 {
		return reconcileOutcome{
			entry:    entry,
			rebuilt:  true,
			source:   "postgres",
			syncMode: "cold_load",
			reused:   0,
			pgRows:   extraRows + len(delta),
		}, nil
	}
	c.deltaSyncs.Add(1)
	if !needRewrite {
		_ = c.disk.Append(entry, delta)
	}
	return reconcileOutcome{
		entry:    entry,
		rebuilt:  needRewrite,
		source:   source,
		syncMode: "delta_sync",
		reused:   reused,
		pgRows:   extraRows + len(delta),
	}, nil
}

func (c *ConversationCache) syncCompaction(
	ctx context.Context,
	store HistoryStore,
	entry *cachedThreadEntry,
	sessionUUID string,
	threadID cloudharness.ThreadID,
	wm db.HarnessThreadWatermark,
	source string,
) (reconcileOutcome, error) {
	summary, err := store.LoadLatestCompactionSummaryUpTo(ctx, threadID, nil)
	if err != nil {
		return reconcileOutcome{}, err
	}
	if summary == nil || summary.UpToOrder <= 0 {
		built, pgRows, buildErr := c.coldBuild(ctx, store, sessionUUID, threadID, wm)
		if buildErr != nil {
			return reconcileOutcome{}, buildErr
		}
		return reconcileOutcome{
			entry:    built,
			rebuilt:  true,
			source:   "postgres",
			syncMode: "cold_load",
			reused:   0,
			pgRows:   pgRows,
		}, nil
	}

	var retained []db.HarnessSequencedMessage
	newIDs := make(map[string]struct{})
	for _, msg := range entry.messages {
		if msg.Seq > summary.UpToOrder {
			retained = append(retained, msg)
			newIDs[msg.ID] = struct{}{}
		}
	}
	retainedMax := summary.UpToOrder
	if len(retained) > 0 {
		if retained[0].Seq != summary.UpToOrder+1 {
			retained = nil
			clear(newIDs)
		} else {
			retainedMax = retained[len(retained)-1].Seq
		}
	}
	reusedCount := len(retained)
	fetchedRows := 1

	if wm.MessageCount > retainedMax {
		upTo := wm.MessageCount
		delta, loadErr := store.LoadSequencedHistoryRange(ctx, threadID, &retainedMax, &upTo)
		if loadErr != nil {
			return reconcileOutcome{}, loadErr
		}
		if !isContiguousRange(delta, retainedMax+1, upTo) {
			built, pgRows, buildErr := c.coldBuild(ctx, store, sessionUUID, threadID, wm)
			if buildErr != nil {
				return reconcileOutcome{}, buildErr
			}
			return reconcileOutcome{
				entry:    built,
				rebuilt:  true,
				source:   "postgres",
				syncMode: "cold_load",
				reused:   0,
				pgRows:   pgRows,
			}, nil
		}
		fetchedRows += len(delta)
		for _, msg := range delta {
			msg = ensureRawEncoded(msg)
			retained = append(retained, msg)
			newIDs[msg.ID] = struct{}{}
		}
	}

	entry.summarySeq = summary.UpToOrder
	entry.summaryText = summary.Summary
	entry.summaryDigest = db.HarnessSummaryDigest(summary.Summary)
	entry.ancestorLoaded = true
	entry.ancestorPrefix = nil
	entry.ancestorRaw = nil
	entry.messages = retained
	entry.messageIDs = newIDs
	entry.maxSeq = summary.UpToOrder + int64(len(retained))
	entry.recomputeBytes()
	c.compactionSyncs.Add(1)
	effectiveSource := source
	if reusedCount == 0 {
		effectiveSource = "postgres"
	}
	return reconcileOutcome{
		entry:    entry,
		rebuilt:  true,
		source:   effectiveSource,
		syncMode: "compaction_sync",
		reused:   reusedCount,
		pgRows:   fetchedRows,
	}, nil
}

func (c *ConversationCache) coldBuild(
	ctx context.Context,
	store HistoryStore,
	sessionUUID string,
	threadID cloudharness.ThreadID,
	wm db.HarnessThreadWatermark,
) (*cachedThreadEntry, int, error) {
	entry := &cachedThreadEntry{
		sessionUUID: sessionUUID,
		threadUUID:  string(threadID),
		messageIDs:  make(map[string]struct{}),
	}
	pgRows := 0

	if wm.LatestSummaryAt > 0 {
		summary, err := store.LoadLatestCompactionSummaryUpTo(ctx, threadID, nil)
		if err != nil {
			return nil, 0, err
		}
		if summary != nil && summary.UpToOrder > 0 {
			entry.summarySeq = summary.UpToOrder
			entry.summaryText = summary.Summary
			entry.summaryDigest = db.HarnessSummaryDigest(summary.Summary)
			entry.ancestorLoaded = true
			entry.maxSeq = summary.UpToOrder
			pgRows++
		}
	}

	if entry.summarySeq == 0 {
		if err := populateAncestorPrefix(ctx, store, sessionUUID, threadID, wm, entry); err != nil {
			return nil, 0, err
		}
		pgRows += len(entry.ancestorPrefix)
	}

	if wm.MessageCount > entry.summarySeq {
		var startPtr *int64
		if entry.summarySeq > 0 {
			start := entry.summarySeq
			startPtr = &start
		}
		upTo := wm.MessageCount
		rows, err := store.LoadSequencedHistoryRange(ctx, threadID, startPtr, &upTo)
		if err != nil {
			return nil, 0, err
		}
		pgRows += len(rows)
		for _, row := range rows {
			row = ensureRawEncoded(row)
			entry.messages = append(entry.messages, row)
			entry.messageIDs[row.ID] = struct{}{}
			entry.maxSeq = row.Seq
		}
	}

	entry.recomputeBytes()
	return entry, pgRows, nil
}

func populateAncestorPrefix(
	ctx context.Context,
	store HistoryStore,
	sessionUUID string,
	threadID cloudharness.ThreadID,
	wm db.HarnessThreadWatermark,
	entry *cachedThreadEntry,
) error {
	if string(threadID) == sessionUUID || wm.FreshContext {
		entry.ancestorLoaded = true
		entry.ancestorPrefix = nil
		entry.ancestorRaw = nil
		return nil
	}
	ancestors, err := store.LoadAncestorPrefix(ctx, threadID)
	if err != nil {
		return err
	}
	raw := make([]string, 0, len(ancestors))
	for _, msg := range ancestors {
		encoded, encErr := db.EncodeHarnessConversationMessage(msg)
		if encErr != nil {
			return encErr
		}
		raw = append(raw, encoded)
	}
	entry.ancestorLoaded = true
	entry.ancestorPrefix = slices.Clone(ancestors)
	entry.ancestorRaw = raw
	return nil
}

func ensureRawEncoded(msg db.HarnessSequencedMessage) db.HarnessSequencedMessage {
	if msg.RawData != "" {
		return msg
	}
	if encoded, err := db.EncodeHarnessConversationMessage(msg.Message); err == nil {
		msg.RawData = encoded
	}
	return msg
}

func isContiguousRange(rows []db.HarnessSequencedMessage, wantFirst, wantLast int64) bool {
	if wantLast < wantFirst {
		return len(rows) == 0
	}
	if int64(len(rows)) != wantLast-wantFirst+1 {
		return false
	}
	expected := wantFirst
	for _, row := range rows {
		if row.Seq != expected {
			return false
		}
		expected++
	}
	return true
}

func (c *ConversationCache) lookupMemory(sessionUUID, threadUUID string) *cachedThreadEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.items[threadUUID]
	if !ok {
		return nil
	}
	if entry.sessionUUID != sessionUUID {
		c.deleteLocked(entry)
		return nil
	}
	c.lru.MoveToFront(entry.lruElem)
	return entry
}

func (c *ConversationCache) storeMemory(entry *cachedThreadEntry, newBytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.items[entry.threadUUID]; ok && existing != entry {
		c.deleteLocked(existing)
	}
	if newBytes > c.maxBytes {
		if existing, ok := c.items[entry.threadUUID]; ok && existing == entry {
			c.deleteLocked(entry)
		}
		return
	}
	if existing, ok := c.items[entry.threadUUID]; ok && existing == entry {
		c.totalBytes += newBytes - entry.accountedBytes
		entry.accountedBytes = newBytes
		if c.totalBytes < 0 {
			c.totalBytes = 0
		}
		c.lru.MoveToFront(entry.lruElem)
	} else {
		entry.lruElem = c.lru.PushFront(entry)
		entry.accountedBytes = newBytes
		c.items[entry.threadUUID] = entry
		c.totalBytes += newBytes
	}
	for c.totalBytes > c.maxBytes && c.lru.Len() > 1 {
		back := c.lru.Back()
		if back == nil {
			break
		}
		victim, _ := back.Value.(*cachedThreadEntry)
		if victim == nil || victim.threadUUID == entry.threadUUID {
			break
		}
		c.deleteLocked(victim)
	}
}

func (c *ConversationCache) removeMemoryEntry(threadUUID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.items[threadUUID]; ok {
		c.deleteLocked(existing)
	}
}

func (c *ConversationCache) deleteLocked(entry *cachedThreadEntry) {
	if entry.lruElem != nil {
		c.lru.Remove(entry.lruElem)
		entry.lruElem = nil
	}
	delete(c.items, entry.threadUUID)
	c.totalBytes -= entry.accountedBytes
	entry.accountedBytes = 0
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
}
