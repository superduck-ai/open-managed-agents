package harnessworker

import (
	"context"
	"log/slog"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence/jsonl"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence/tiered"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type HistoryCacheOptions struct {
	MemoryMaxBytes   int64
	MemoryMaxEntries int
	DiskDir          string
	DiskMaxBytes     int64
	DiskMaxAge       time.Duration
	DiskCompression  jsonl.Compression
	Logger           *slog.Logger
}

type HistoryLoadObservation struct {
	SessionUUID         string    `json:"session_uuid,omitempty"`
	ThreadUUID          string    `json:"thread_uuid,omitempty"`
	Source              string    `json:"source"`
	SyncMode            string    `json:"sync_mode"`
	ReusedMsgs          int       `json:"reused_msgs"`
	PGRowsFetched       int       `json:"pg_rows_fetched"`
	CheckpointSeq       int64     `json:"checkpoint_seq,omitempty"`
	CompactedThroughSeq int64     `json:"compacted_through_seq,omitempty"`
	TailSeq             int64     `json:"tail_seq"`
	ElapsedUs           int64     `json:"elapsed_us"`
	ObservedAt          time.Time `json:"observed_at"`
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
	LoadSequencedEntriesRange(ctx context.Context, threadID cloudharness.ThreadID, afterSeq, upToSeq *int64) ([]db.HarnessSequencedEntry, error)
	HasMessageID(ctx context.Context, threadID cloudharness.ThreadID, messageID string) (bool, error)
}

type LoadedThreadHistory struct {
	Messages            []cloudharness.Message
	MessageSeqs         []int64
	MessageTimesMs      []int64
	SummaryUpTo         *int64
	CheckpointSeq       int64
	CompactedThroughSeq int64
	TailSeq             int64
	ImageOffloads       []cloudharness.ImageOffloadTarget
	ToolPrunes          []cloudharness.ToolPruneTarget
	inner               tiered.LoadedHistory
}

func (l LoadedThreadHistory) HasMessageID(ctx context.Context, store HistoryStore, threadID cloudharness.ThreadID, id string) (bool, error) {
	return l.inner.HasMessageID(ctx, pgHistorySource{store: store}, threadID, id)
}

type pgHistorySource struct {
	store HistoryStore
}

func (s pgHistorySource) LoadWatermark(ctx context.Context, threadID cloudharness.ThreadID) (persistence.Watermark, error) {
	wm, err := s.store.LoadWatermark(ctx, threadID)
	if err != nil {
		return persistence.Watermark{}, err
	}
	return toPersistenceWatermark(wm), nil
}

func (s pgHistorySource) LoadSequencedEntriesRange(ctx context.Context, threadID cloudharness.ThreadID, afterSeq, upToSeq *int64) ([]persistence.SequencedEntry, error) {
	rows, err := s.store.LoadSequencedEntriesRange(ctx, threadID, afterSeq, upToSeq)
	if err != nil {
		return nil, err
	}
	out := make([]persistence.SequencedEntry, len(rows))
	for i, row := range rows {
		out[i] = persistence.SequencedEntry{
			Seq:      row.Seq,
			ID:       row.ID,
			Kind:     row.Kind,
			TurnUUID: row.TurnUUID,
			TimeMs:   row.TimeMs,
			RawData:  row.RawData,
			Entry:    row.Entry,
		}
	}
	return out, nil
}

func (s pgHistorySource) HasMessageID(ctx context.Context, threadID cloudharness.ThreadID, messageID string) (bool, error) {
	return s.store.HasMessageID(ctx, threadID, messageID)
}

type dbMessageCodec struct{}

func (dbMessageCodec) EncodeMessage(msg cloudharness.Message) (string, error) {
	return db.EncodeHarnessConversationMessage(msg)
}

func (dbMessageCodec) DecodeMessage(raw []byte) (cloudharness.Message, error) {
	return db.DecodeHarnessConversationMessageBytes(raw)
}

func (dbMessageCodec) SummaryMessage(summary string) cloudharness.UserMessage {
	return db.HarnessSummaryMessage(summary)
}

type ConversationCache struct {
	cache *tiered.Cache
	disk  *jsonl.Store
}

func NewConversationCache(opts HistoryCacheOptions) *ConversationCache {
	codec := dbMessageCodec{}
	disk, err := jsonl.New(jsonl.Options{
		Root:        opts.DiskDir,
		MaxBytes:    opts.DiskMaxBytes,
		MaxAge:      opts.DiskMaxAge,
		Compression: opts.DiskCompression,
		Codec:       codec,
	})
	if err != nil && opts.Logger != nil {
		opts.Logger.Warn("harness disk cache disabled due to init failure", "cache_dir", opts.DiskDir, "error", err)
	}
	var local persistence.LocalLogStore
	if disk != nil {
		local = disk
	}
	return &ConversationCache{
		cache: tiered.New(tiered.Options{
			MemoryMaxBytes:   opts.MemoryMaxBytes,
			MemoryMaxEntries: opts.MemoryMaxEntries,
			Local:            local,
			Codec:            codec,
			RemoteLabel:      "postgres",
			LocalLabel:       "l2_jsonl",
		}),
		disk: disk,
	}
}

func (c *ConversationCache) SetObserver(fn func(HistoryCacheStats)) {
	if c == nil || c.cache == nil {
		return
	}
	if fn == nil {
		c.cache.SetObserver(nil)
		return
	}
	c.cache.SetObserver(func(stats persistence.CacheStats) {
		fn(fromPersistenceStats(stats))
	})
}

func (c *ConversationCache) Stats() HistoryCacheStats {
	if c == nil || c.cache == nil {
		return HistoryCacheStats{}
	}
	return fromPersistenceStats(c.cache.Stats())
}

func (c *ConversationCache) EvictThread(threadUUID string) {
	if c == nil || c.cache == nil {
		return
	}
	c.cache.EvictThread(threadUUID)
}

func (c *ConversationCache) Load(
	ctx context.Context,
	store HistoryStore,
	sessionUUID string,
	threadID cloudharness.ThreadID,
	hint db.HarnessThreadWatermark,
) (LoadedThreadHistory, error) {
	loaded, err := c.cache.Load(ctx, pgHistorySource{store: store}, sessionUUID, threadID, toPersistenceWatermark(hint))
	if err != nil {
		return LoadedThreadHistory{}, err
	}
	return LoadedThreadHistory{
		Messages:            loaded.Messages,
		MessageSeqs:         loaded.MessageSeqs,
		MessageTimesMs:      loaded.MessageTimesMs,
		SummaryUpTo:         loaded.SummaryUpTo,
		CheckpointSeq:       loaded.CheckpointSeq,
		CompactedThroughSeq: loaded.CompactedThroughSeq,
		TailSeq:             loaded.TailSeq,
		ImageOffloads:       loaded.ImageOffloads,
		ToolPrunes:          loaded.ToolPrunes,
		inner:               loaded,
	}, nil
}

func (c *ConversationCache) warmCommitted(ctx context.Context, store HistoryStore, sessionUUID string, threadID cloudharness.ThreadID, base int64, available int32) {
	if available > 1 {
		c.SyncCommitted(ctx, store, sessionUUID, threadID, base)
	}
}

func (c *ConversationCache) SyncCommitted(
	ctx context.Context,
	store HistoryStore,
	sessionUUID string,
	threadID cloudharness.ThreadID,
	expectedBaseSeq int64,
) {
	if c == nil || c.cache == nil || store == nil {
		return
	}
	c.cache.SyncCommitted(ctx, pgHistorySource{store: store}, sessionUUID, threadID, expectedBaseSeq)
}

func (c *ConversationCache) AppendCommitted(
	sessionUUID, threadUUID string,
	expectedBaseSeq int64,
	committed []cloudharness.MessageWithID,
) {
	if c == nil || c.cache == nil {
		return
	}
	c.cache.AppendCommitted(sessionUUID, threadUUID, expectedBaseSeq, committed)
}

func toPersistenceWatermark(wm db.HarnessThreadWatermark) persistence.Watermark {
	return persistence.Watermark{
		Exists:              wm.Exists,
		TailSeq:             wm.TailSeq,
		CheckpointSeq:       wm.CheckpointSeq,
		CompactedThroughSeq: wm.CompactedThroughSeq,
	}
}

func fromPersistenceStats(stats persistence.CacheStats) HistoryCacheStats {
	out := HistoryCacheStats{
		L1Hits:          stats.L1Hits,
		L2Hydrations:    stats.L2Hydrations,
		ExactHits:       stats.ExactHits,
		DeltaSyncs:      stats.DeltaSyncs,
		CompactionSyncs: stats.CompactionSyncs,
		ColdLoads:       stats.ColdLoads,
		ReusedMessages:  stats.ReusedMessages,
		PGRowsFetched:   stats.RemoteRowsFetched,
		MemoryEntries:   stats.MemoryEntries,
		MemoryBytes:     stats.MemoryBytes,
		DiskEntries:     stats.DiskEntries,
		DiskBytes:       stats.DiskBytes,
	}
	if stats.LastLoad != nil {
		out.LastLoad = &HistoryLoadObservation{
			SessionUUID:         stats.LastLoad.SessionUUID,
			ThreadUUID:          stats.LastLoad.ThreadUUID,
			Source:              stats.LastLoad.Source,
			SyncMode:            stats.LastLoad.SyncMode,
			ReusedMsgs:          stats.LastLoad.ReusedMsgs,
			PGRowsFetched:       stats.LastLoad.RemoteRowsFetched,
			CheckpointSeq:       stats.LastLoad.CheckpointSeq,
			CompactedThroughSeq: stats.LastLoad.CompactedThroughSeq,
			TailSeq:             stats.LastLoad.TailSeq,
			ElapsedUs:           stats.LastLoad.ElapsedUs,
			ObservedAt:          stats.LastLoad.ObservedAt,
		}
	}
	return out
}
