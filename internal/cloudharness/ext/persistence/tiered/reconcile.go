package tiered

import (
	"context"
	"errors"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
)

type reconcileOutcome struct {
	entry      *cachedEntry
	rebuilt    bool
	source     string
	syncMode   string
	reused     int
	remoteRows int
}

func (c *Cache) Load(
	ctx context.Context,
	source persistence.RemoteHistorySource,
	sessionUUID string,
	threadID harness.ThreadID,
	hint persistence.Watermark,
) (LoadedHistory, error) {
	started := time.Now()
	threadUUID := string(threadID)
	wm := hint
	if !wm.Exists {
		loadedWM, err := source.LoadWatermark(ctx, threadID)
		if err != nil {
			return LoadedHistory{}, err
		}
		wm = loadedWM
	}
	if !wm.Exists {
		return LoadedHistory{completeFromZero: true}, nil
	}

	stripe := c.stripeFor(threadUUID)
	stripe.Lock()
	defer stripe.Unlock()

	entry := c.lookupMemory(sessionUUID, threadUUID)
	origin := ""
	preserveUnsupportedDisk := false
	if entry != nil {
		origin = "l1_memory"
	} else if c.local != nil {
		diskEntry, loadErr := c.local.Load(sessionUUID, threadUUID)
		if loadErr == nil && diskEntry != nil {
			entry = newCachedEntryFromThread(diskEntry)
			origin = c.localLabel
		} else {
			var fmtErr *persistence.FormatUnsupportedError
			if errors.As(loadErr, &fmtErr) && fmtErr.Version > fmtErr.SupportedVersion {
				preserveUnsupportedDisk = true
			}
		}
	}

	if entry != nil && !isEntryValidAgainstWatermark(entry, wm) {
		c.removeMemoryEntry(threadUUID)
		if c.local != nil {
			c.local.Delete(threadUUID)
		}
		entry = nil
		origin = ""
	}

	if entry == nil {
		built, remoteRows, err := c.coldBuild(ctx, source, sessionUUID, threadID, wm)
		if err != nil {
			return LoadedHistory{}, err
		}
		if c.local != nil && !preserveUnsupportedDisk {
			_ = c.local.Rewrite(&built.ThreadEntry)
		}
		built.stripRawData()
		c.storeMemory(built, built.approxBytes)
		if built.MaxSeq > 0 || remoteRows > 0 {
			c.coldLoads.Add(1)
			c.recordObservation(sessionUUID, threadUUID, c.remoteLabel, "cold_load", 0, remoteRows, built, started)
		} else {
			c.notifyObserver()
		}
		return built.cloneSnapshot(c.codec), nil
	}

	outcome, err := c.reconcileEntry(ctx, source, entry, sessionUUID, threadID, wm, origin)
	if err != nil {
		return LoadedHistory{}, err
	}
	if outcome.rebuilt {
		if c.local != nil {
			_ = c.local.Rewrite(&outcome.entry.ThreadEntry)
		}
		outcome.entry.stripRawData()
	}
	c.storeMemory(outcome.entry, outcome.entry.approxBytes)
	c.applyOutcomeCounters(sessionUUID, threadUUID, outcome, started)
	return outcome.entry.cloneSnapshot(c.codec), nil
}

func (c *Cache) applyOutcomeCounters(sessionUUID, threadUUID string, outcome reconcileOutcome, started time.Time) {
	hasHistory := outcome.entry.MaxSeq > 0 || outcome.reused > 0 || outcome.remoteRows > 0
	if !hasHistory {
		c.notifyObserver()
		return
	}
	switch outcome.source {
	case "l1_memory":
		c.l1Hits.Add(1)
	case c.localLabel:
		c.l2Hydrations.Add(1)
	case c.remoteLabel:
		c.coldLoads.Add(1)
	}
	c.recordObservation(sessionUUID, threadUUID, outcome.source, outcome.syncMode, outcome.reused, outcome.remoteRows, outcome.entry, started)
}

func (c *Cache) recordObservation(
	sessionUUID, threadUUID, source, syncMode string,
	reused, remoteRows int,
	entry *cachedEntry,
	started time.Time,
) {
	if reused > 0 {
		c.reusedMessages.Add(uint64(reused))
	}
	if remoteRows > 0 {
		c.remoteRowsFetched.Add(uint64(remoteRows))
	}
	obs := &persistence.LoadObservation{
		SessionUUID:       sessionUUID,
		ThreadUUID:        threadUUID,
		Source:            source,
		SyncMode:          syncMode,
		ReusedMsgs:        reused,
		RemoteRowsFetched: remoteRows,
		SummarySeq:        entry.SummarySeq,
		MaxSeq:            entry.MaxSeq,
		ElapsedUs:         time.Since(started).Microseconds(),
		ObservedAt:        time.Now().UTC(),
	}
	c.mu.Lock()
	c.lastLoad = obs
	c.mu.Unlock()
	c.notifyObserver()
}

func (c *Cache) SyncCommitted(
	ctx context.Context,
	source persistence.RemoteHistorySource,
	sessionUUID string,
	threadID harness.ThreadID,
	expectedBaseSeq int64,
) {
	if c == nil || source == nil || threadID == "" {
		return
	}
	base := c.lookupMemory(sessionUUID, string(threadID))
	if base == nil {
		return
	}
	rows, err := source.LoadSequencedHistoryRange(ctx, threadID, &expectedBaseSeq, nil)
	if err != nil || len(rows) == 0 {
		return
	}
	if !persistence.IsContiguousRange(rows, expectedBaseSeq+1, rows[len(rows)-1].Seq) {
		return
	}
	c.appendSequencedRows(base, expectedBaseSeq, rows)
}

func (c *Cache) AppendCommitted(
	sessionUUID, threadUUID string,
	expectedBaseSeq int64,
	committed []harness.MessageWithID,
) {
	if c == nil || threadUUID == "" || len(committed) == 0 {
		return
	}
	stripe := c.stripeFor(threadUUID)
	stripe.Lock()
	entry := c.lookupMemory(sessionUUID, threadUUID)
	if entry == nil || entry.HistoryEpoch != 0 || entry.MaxSeq != expectedBaseSeq {
		stripe.Unlock()
		return
	}
	var delta []persistence.SequencedMessage
	if c.local != nil {
		delta = make([]persistence.SequencedMessage, 0, len(committed))
	}
	added := 0
	for _, item := range committed {
		if item.ID == "" {
			continue
		}
		if _, exists := entry.messageIDs[item.ID]; exists {
			continue
		}
		nextSeq := entry.MaxSeq + 1
		seqMsg := persistence.SequencedMessage{
			Seq:     nextSeq,
			ID:      item.ID,
			TimeMs:  time.Now().UnixMilli(),
			Message: item.Message,
		}
		if c.local != nil {
			delta = append(delta, persistence.EnsureRawEncoded(c.codec, seqMsg))
		}
		entry.Messages = append(entry.Messages, seqMsg)
		entry.messageIDs[item.ID] = struct{}{}
		entry.MaxSeq = nextSeq
		added++
	}
	if added == 0 {
		stripe.Unlock()
		return
	}
	entry.recomputeBytes()
	c.storeMemory(entry, entry.approxBytes)
	if c.local != nil {
		_ = c.local.Append(&entry.ThreadEntry, delta)
	}
	stripe.Unlock()
	c.notifyObserver()
}

func (c *Cache) appendSequencedRows(
	base *cachedEntry,
	expectedBaseSeq int64,
	rows []persistence.SequencedMessage,
) {
	stripe := c.stripeFor(base.ThreadUUID)
	stripe.Lock()
	entry := c.lookupMemory(base.SessionUUID, base.ThreadUUID)
	if entry != base || entry.MaxSeq != expectedBaseSeq {
		stripe.Unlock()
		return
	}
	nextSeq := entry.MaxSeq + 1
	for _, row := range rows {
		if row.ID == "" || row.Seq != nextSeq {
			stripe.Unlock()
			return
		}
		nextSeq++
	}
	var delta []persistence.SequencedMessage
	if c.local != nil {
		delta = make([]persistence.SequencedMessage, 0, len(rows))
	}
	for _, row := range rows {
		if c.local != nil {
			delta = append(delta, persistence.EnsureRawEncoded(c.codec, row))
		}
		row.RawData = ""
		entry.Messages = append(entry.Messages, row)
		entry.messageIDs[row.ID] = struct{}{}
		entry.MaxSeq = row.Seq
	}
	if len(rows) == 0 {
		stripe.Unlock()
		return
	}
	entry.recomputeBytes()
	c.storeMemory(entry, entry.approxBytes)
	if c.local != nil {
		_ = c.local.Append(&entry.ThreadEntry, delta)
	}
	stripe.Unlock()
	c.notifyObserver()
}

func isEntryValidAgainstWatermark(entry *cachedEntry, wm persistence.Watermark) bool {
	if entry.MaxSeq < entry.SummarySeq {
		return false
	}
	if wm.MessageCount < entry.MaxSeq || wm.LatestSummaryAt < entry.SummarySeq {
		return false
	}
	if wm.HistoryEpoch != 0 && entry.HistoryEpoch != wm.HistoryEpoch {
		return false
	}
	if wm.LatestMessageID != "" && wm.MessageCount == entry.MaxSeq && len(entry.Messages) > 0 && entry.Messages[len(entry.Messages)-1].ID != wm.LatestMessageID {
		return false
	}
	expectedStart := entry.SummarySeq + 1
	if len(entry.Messages) > 0 && entry.Messages[0].Seq != expectedStart {
		return false
	}
	return int64(len(entry.Messages)) == entry.MaxSeq-entry.SummarySeq
}

func entryCachedMessageCount(entry *cachedEntry) int {
	count := len(entry.Messages)
	if entry.SummarySeq > 0 {
		count++
	}
	return count
}

func (c *Cache) reconcileEntry(
	ctx context.Context,
	source persistence.RemoteHistorySource,
	entry *cachedEntry,
	sessionUUID string,
	threadID harness.ThreadID,
	wm persistence.Watermark,
	origin string,
) (reconcileOutcome, error) {
	summaryChanged := wm.LatestSummaryAt > entry.SummarySeq ||
		(wm.LatestSummaryAt > 0 && wm.LatestSummaryAt == entry.SummarySeq && wm.LatestSummaryDigest != "" && wm.LatestSummaryDigest != entry.SummaryDigest)
	if summaryChanged {
		return c.syncCompaction(ctx, source, entry, sessionUUID, threadID, wm, origin)
	}

	reused := entryCachedMessageCount(entry)
	if wm.MessageCount == entry.MaxSeq {
		if entry.MaxSeq > 0 {
			c.exactHits.Add(1)
		}
		if origin != c.localLabel && c.local != nil {
			c.local.Touch(entry.ThreadUUID)
		}
		return reconcileOutcome{
			entry:    entry,
			source:   origin,
			syncMode: "exact_hit",
			reused:   reused,
		}, nil
	}

	startFrom := entry.MaxSeq
	upTo := wm.MessageCount
	delta, err := source.LoadSequencedHistoryRange(ctx, threadID, &startFrom, &upTo)
	if err != nil {
		return reconcileOutcome{}, err
	}
	if !persistence.IsContiguousRange(delta, startFrom+1, upTo) {
		return c.coldOutcome(ctx, source, sessionUUID, threadID, wm)
	}
	if reused == 0 {
		for _, msg := range delta {
			if c.local != nil {
				msg = persistence.EnsureRawEncoded(c.codec, msg)
			} else {
				msg.RawData = ""
			}
			entry.Messages = append(entry.Messages, msg)
			entry.messageIDs[msg.ID] = struct{}{}
			entry.MaxSeq = msg.Seq
		}
		entry.recomputeBytes()
		return reconcileOutcome{
			entry:      entry,
			rebuilt:    true,
			source:     c.remoteLabel,
			syncMode:   "cold_load",
			reused:     0,
			remoteRows: len(delta),
		}, nil
	}
	var diskDelta []persistence.SequencedMessage
	if c.local != nil {
		diskDelta = make([]persistence.SequencedMessage, 0, len(delta))
	}
	for _, msg := range delta {
		if c.local != nil {
			diskDelta = append(diskDelta, persistence.EnsureRawEncoded(c.codec, msg))
		}
		msg.RawData = ""
		entry.Messages = append(entry.Messages, msg)
		entry.messageIDs[msg.ID] = struct{}{}
		entry.MaxSeq = msg.Seq
	}
	entry.recomputeBytes()
	c.deltaSyncs.Add(1)
	if c.local != nil {
		_ = c.local.Append(&entry.ThreadEntry, diskDelta)
	}
	return reconcileOutcome{
		entry:      entry,
		source:     origin,
		syncMode:   "delta_sync",
		reused:     reused,
		remoteRows: len(delta),
	}, nil
}

func (c *Cache) syncCompaction(
	ctx context.Context,
	source persistence.RemoteHistorySource,
	entry *cachedEntry,
	sessionUUID string,
	threadID harness.ThreadID,
	wm persistence.Watermark,
	origin string,
) (reconcileOutcome, error) {
	summary, err := source.LoadLatestCompactionSummaryUpTo(ctx, threadID, nil)
	if err != nil {
		return reconcileOutcome{}, err
	}
	if summary == nil || summary.UpToOrder <= 0 {
		return c.coldOutcome(ctx, source, sessionUUID, threadID, wm)
	}

	var retained []persistence.SequencedMessage
	newIDs := make(map[string]struct{})
	for _, msg := range entry.Messages {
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
		delta, loadErr := source.LoadSequencedHistoryRange(ctx, threadID, &retainedMax, &upTo)
		if loadErr != nil {
			return reconcileOutcome{}, loadErr
		}
		if !persistence.IsContiguousRange(delta, retainedMax+1, upTo) {
			return c.coldOutcome(ctx, source, sessionUUID, threadID, wm)
		}
		fetchedRows += len(delta)
		for _, msg := range delta {
			if c.local != nil {
				msg = persistence.EnsureRawEncoded(c.codec, msg)
			} else {
				msg.RawData = ""
			}
			retained = append(retained, msg)
			newIDs[msg.ID] = struct{}{}
		}
	}

	entry.SummarySeq = summary.UpToOrder
	entry.SummaryText = summary.Summary
	entry.SummaryDigest = c.codec.SummaryDigest(summary.Summary)
	entry.Messages = retained
	entry.messageIDs = newIDs
	entry.MaxSeq = summary.UpToOrder + int64(len(retained))
	entry.recomputeBytes()
	c.compactionSyncs.Add(1)
	effectiveSource := origin
	if reusedCount == 0 {
		effectiveSource = c.remoteLabel
	}
	return reconcileOutcome{
		entry:      entry,
		rebuilt:    true,
		source:     effectiveSource,
		syncMode:   "compaction_sync",
		reused:     reusedCount,
		remoteRows: fetchedRows,
	}, nil
}

func (c *Cache) coldOutcome(
	ctx context.Context,
	source persistence.RemoteHistorySource,
	sessionUUID string,
	threadID harness.ThreadID,
	wm persistence.Watermark,
) (reconcileOutcome, error) {
	built, remoteRows, err := c.coldBuild(ctx, source, sessionUUID, threadID, wm)
	if err != nil {
		return reconcileOutcome{}, err
	}
	return reconcileOutcome{
		entry:      built,
		rebuilt:    true,
		source:     c.remoteLabel,
		syncMode:   "cold_load",
		reused:     0,
		remoteRows: remoteRows,
	}, nil
}

func (c *Cache) coldBuild(
	ctx context.Context,
	source persistence.RemoteHistorySource,
	sessionUUID string,
	threadID harness.ThreadID,
	wm persistence.Watermark,
) (*cachedEntry, int, error) {
	entry := &cachedEntry{
		ThreadEntry: persistence.ThreadEntry{
			SessionUUID:  sessionUUID,
			ThreadUUID:   string(threadID),
			HistoryEpoch: wm.HistoryEpoch,
		},
		messageIDs: make(map[string]struct{}),
	}
	remoteRows := 0

	if wm.LatestSummaryAt > 0 {
		summary, err := source.LoadLatestCompactionSummaryUpTo(ctx, threadID, nil)
		if err != nil {
			return nil, 0, err
		}
		if summary != nil && summary.UpToOrder > 0 {
			entry.SummarySeq = summary.UpToOrder
			entry.SummaryText = summary.Summary
			entry.SummaryDigest = c.codec.SummaryDigest(summary.Summary)
			entry.MaxSeq = summary.UpToOrder
			remoteRows++
		}
	}

	if wm.MessageCount > entry.SummarySeq {
		var startPtr *int64
		if entry.SummarySeq > 0 {
			start := entry.SummarySeq
			startPtr = &start
		}
		upTo := wm.MessageCount
		rows, err := source.LoadSequencedHistoryRange(ctx, threadID, startPtr, &upTo)
		if err != nil {
			return nil, 0, err
		}
		remoteRows += len(rows)
		for _, row := range rows {
			if c.local != nil {
				row = persistence.EnsureRawEncoded(c.codec, row)
			} else {
				row.RawData = ""
			}
			entry.Messages = append(entry.Messages, row)
			entry.messageIDs[row.ID] = struct{}{}
			entry.MaxSeq = row.Seq
		}
	}

	entry.recomputeBytes()
	return entry, remoteRows, nil
}
