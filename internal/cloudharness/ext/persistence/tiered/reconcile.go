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
	fromHint := hint.Exists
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

	if entry != nil && fromHint && isCacheAheadOfWatermark(entry, wm) {
		freshWM, err := source.LoadWatermark(ctx, threadID)
		if err != nil {
			return LoadedHistory{}, err
		}
		if !freshWM.Exists {
			c.removeMemoryEntry(threadUUID)
			if c.local != nil {
				c.local.Delete(threadUUID)
			}
			return LoadedHistory{completeFromZero: true}, nil
		}
		wm = freshWM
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
		return c.loadCold(ctx, source, sessionUUID, threadID, wm, preserveUnsupportedDisk, started)
	}

	outcome, err := c.reconcileEntry(ctx, source, entry, sessionUUID, threadID, wm, origin)
	if err != nil {
		return LoadedHistory{}, err
	}
	hadSurface := outcome.entry.surface != nil
	snapshot, err := outcome.entry.cloneSnapshot(c.codec)
	if err != nil || !snapshotMatchesWatermark(snapshot, wm) {
		c.removeMemoryEntry(threadUUID)
		if c.local != nil {
			c.local.Delete(threadUUID)
		}
		return c.loadCold(ctx, source, sessionUUID, threadID, wm, preserveUnsupportedDisk, started)
	}
	if outcome.rebuilt && c.local != nil && !preserveUnsupportedDisk {
		_ = c.local.Rewrite(&outcome.entry.ThreadEntry)
	}
	if needsMemoryRefresh(outcome, hadSurface) {
		outcome.entry.stripRawData()
		outcome.entry.recomputeBytes()
		c.storeMemory(outcome.entry, outcome.entry.approxBytes)
	}
	c.applyOutcomeCounters(sessionUUID, threadUUID, outcome, started)
	return snapshot, nil
}

func needsMemoryRefresh(outcome reconcileOutcome, hadSurface bool) bool {
	return !hadSurface || outcome.source != "l1_memory" || outcome.syncMode != "exact_hit" || outcome.rebuilt
}

func (c *Cache) loadCold(
	ctx context.Context,
	source persistence.RemoteHistorySource,
	sessionUUID string,
	threadID harness.ThreadID,
	wm persistence.Watermark,
	preserveUnsupportedDisk bool,
	started time.Time,
) (LoadedHistory, error) {
	built, remoteRows, err := c.coldBuild(ctx, source, sessionUUID, threadID, wm)
	if err != nil {
		return LoadedHistory{}, err
	}
	snapshot, err := built.cloneSnapshot(c.codec)
	if err != nil {
		return LoadedHistory{}, err
	}
	if !snapshotMatchesWatermark(snapshot, wm) {
		return LoadedHistory{}, persistence.ErrIncompleteHistory
	}
	if c.local != nil && !preserveUnsupportedDisk {
		_ = c.local.Rewrite(&built.ThreadEntry)
	}
	built.stripRawData()
	built.recomputeBytes()
	c.storeMemory(built, built.approxBytes)
	if built.TailSeq > 0 || remoteRows > 0 {
		c.coldLoads.Add(1)
		c.recordObservation(sessionUUID, string(threadID), c.remoteLabel, "cold_load", 0, remoteRows, built, started)
	} else {
		c.notifyObserver()
	}
	return snapshot, nil
}

func snapshotMatchesWatermark(snapshot LoadedHistory, wm persistence.Watermark) bool {
	if wm.TailSeq == 0 {
		return snapshot.TailSeq == 0 && snapshot.CheckpointSeq == 0 && snapshot.CompactedThroughSeq == 0
	}
	return snapshot.TailSeq == wm.TailSeq &&
		snapshot.CheckpointSeq == wm.CheckpointSeq &&
		snapshot.CompactedThroughSeq == wm.CompactedThroughSeq
}

func (c *Cache) applyOutcomeCounters(sessionUUID, threadUUID string, outcome reconcileOutcome, started time.Time) {
	hasHistory := outcome.entry.TailSeq > 0 || outcome.reused > 0 || outcome.remoteRows > 0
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
		SessionUUID:         sessionUUID,
		ThreadUUID:          threadUUID,
		Source:              source,
		SyncMode:            syncMode,
		ReusedMsgs:          reused,
		RemoteRowsFetched:   remoteRows,
		CheckpointSeq:       entry.CheckpointSeq,
		CompactedThroughSeq: entry.CompactedThroughSeq,
		TailSeq:             entry.TailSeq,
		ElapsedUs:           time.Since(started).Microseconds(),
		ObservedAt:          time.Now().UTC(),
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
	rows, err := source.LoadSequencedEntriesRange(ctx, threadID, &expectedBaseSeq, nil)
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
	if entry == nil || entry.TailSeq != expectedBaseSeq {
		stripe.Unlock()
		return
	}
	var delta []persistence.SequencedEntry
	if c.local != nil {
		delta = make([]persistence.SequencedEntry, 0, len(committed))
	}
	added := 0
	nowMs := time.Now().UnixMilli()
	for _, item := range committed {
		if item.ID == "" {
			continue
		}
		if _, exists := entry.entryIDs[item.ID]; exists {
			continue
		}
		nextSeq := entry.TailSeq + 1
		seqEntry := persistence.SequencedEntry{
			Seq:    nextSeq,
			ID:     item.ID,
			Kind:   harness.EntryKindMessage,
			TimeMs: nowMs,
			Entry: harness.SequencedEntry{
				Seq:     nextSeq,
				ID:      item.ID,
				Kind:    harness.EntryKindMessage,
				TimeMs:  nowMs,
				Message: item.Message, Facts: item.Facts,
			},
		}
		if c.local != nil {
			delta = append(delta, persistence.EnsureRawEncoded(c.codec, seqEntry))
		}
		entry.Entries = append(entry.Entries, seqEntry)
		entry.entryIDs[item.ID] = struct{}{}
		entry.TailSeq = nextSeq
		added++
	}
	if added == 0 {
		stripe.Unlock()
		return
	}
	if c.local != nil {
		_ = c.local.Append(&entry.ThreadEntry, delta)
	}
	entry.invalidateSurface()
	entry.stripRawData()
	entry.recomputeBytes()
	c.storeMemory(entry, entry.approxBytes)
	stripe.Unlock()
	c.notifyObserver()
}

func (c *Cache) appendSequencedRows(
	base *cachedEntry,
	expectedBaseSeq int64,
	rows []persistence.SequencedEntry,
) {
	stripe := c.stripeFor(base.ThreadUUID)
	stripe.Lock()
	entry := c.lookupMemory(base.SessionUUID, base.ThreadUUID)
	if entry != base || entry.TailSeq != expectedBaseSeq {
		stripe.Unlock()
		return
	}
	nextSeq := entry.TailSeq + 1
	for _, row := range rows {
		if row.ID == "" || row.Seq != nextSeq {
			stripe.Unlock()
			return
		}
		nextSeq++
	}
	var delta []persistence.SequencedEntry
	if c.local != nil {
		delta = make([]persistence.SequencedEntry, 0, len(rows))
	}
	hasCompaction := false
	for _, row := range rows {
		if row.Kind == harness.EntryKindCompactionCheckpoint {
			hasCompaction = true
		}
		if c.local != nil {
			delta = append(delta, persistence.EnsureRawEncoded(c.codec, row))
		}
		row.RawData = ""
		entry.Entries = append(entry.Entries, row)
		entry.entryIDs[row.ID] = struct{}{}
		entry.TailSeq = row.Seq
		if row.Kind == harness.EntryKindCompactionCheckpoint && row.Entry.Checkpoint != nil {
			entry.CheckpointSeq = row.Seq
			entry.CompactedThroughSeq = row.Entry.Checkpoint.CompactedThroughSeq
		}
	}
	if len(rows) == 0 {
		stripe.Unlock()
		return
	}
	if hasCompaction {
		entry.Entries = trimEntriesAfterCut(entry.Entries, entry.CompactedThroughSeq)
		entry.entryIDs = rebuildEntryIDs(entry.Entries)
	}
	if c.local != nil {
		if hasCompaction {
			_ = c.local.Rewrite(&entry.ThreadEntry)
		} else {
			_ = c.local.Append(&entry.ThreadEntry, delta)
		}
	}
	entry.invalidateSurface()
	entry.stripRawData()
	entry.recomputeBytes()
	c.storeMemory(entry, entry.approxBytes)
	stripe.Unlock()
	c.notifyObserver()
}

func isCacheAheadOfWatermark(entry *cachedEntry, wm persistence.Watermark) bool {
	return entry.TailSeq > wm.TailSeq ||
		entry.CheckpointSeq > wm.CheckpointSeq ||
		entry.CompactedThroughSeq > wm.CompactedThroughSeq
}

func isEntryValidAgainstWatermark(entry *cachedEntry, wm persistence.Watermark) bool {
	if entry.CompactedThroughSeq < 0 || entry.CheckpointSeq < entry.CompactedThroughSeq || entry.TailSeq < entry.CheckpointSeq {
		return false
	}
	if wm.TailSeq < entry.TailSeq || wm.CheckpointSeq < entry.CheckpointSeq || wm.CompactedThroughSeq < entry.CompactedThroughSeq {
		return false
	}
	expectedStart := entry.CompactedThroughSeq + 1
	if len(entry.Entries) > 0 && entry.Entries[0].Seq != expectedStart {
		return false
	}
	return int64(len(entry.Entries)) == entry.TailSeq-entry.CompactedThroughSeq
}

func trimEntriesAfterCut(entries []persistence.SequencedEntry, cut int64) []persistence.SequencedEntry {
	out := make([]persistence.SequencedEntry, 0, len(entries))
	for _, item := range entries {
		if item.Seq > cut {
			out = append(out, item)
		}
	}
	return out
}

func rebuildEntryIDs(entries []persistence.SequencedEntry) map[string]struct{} {
	ids := make(map[string]struct{}, len(entries))
	for _, item := range entries {
		if item.ID != "" {
			ids[item.ID] = struct{}{}
		}
	}
	return ids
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
	if wm.CheckpointSeq > entry.CheckpointSeq || wm.CompactedThroughSeq > entry.CompactedThroughSeq {
		return c.syncCompaction(ctx, source, entry, sessionUUID, threadID, wm, origin)
	}

	reused := len(entry.Entries)
	if wm.TailSeq == entry.TailSeq {
		if entry.TailSeq > 0 {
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

	startFrom := entry.TailSeq
	upTo := wm.TailSeq
	delta, err := source.LoadSequencedEntriesRange(ctx, threadID, &startFrom, &upTo)
	if err != nil {
		return reconcileOutcome{}, err
	}
	if !persistence.IsContiguousRange(delta, startFrom+1, upTo) {
		return c.coldOutcome(ctx, source, sessionUUID, threadID, wm)
	}
	if reused == 0 {
		for _, item := range delta {
			if c.local != nil {
				item = persistence.EnsureRawEncoded(c.codec, item)
			} else {
				item.RawData = ""
			}
			entry.Entries = append(entry.Entries, item)
			entry.entryIDs[item.ID] = struct{}{}
			entry.TailSeq = item.Seq
		}
		entry.invalidateSurface()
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
	var diskDelta []persistence.SequencedEntry
	if c.local != nil {
		diskDelta = make([]persistence.SequencedEntry, 0, len(delta))
	}
	for _, item := range delta {
		if c.local != nil {
			diskDelta = append(diskDelta, persistence.EnsureRawEncoded(c.codec, item))
		}
		item.RawData = ""
		entry.Entries = append(entry.Entries, item)
		entry.entryIDs[item.ID] = struct{}{}
		entry.TailSeq = item.Seq
	}
	entry.invalidateSurface()
	c.deltaSyncs.Add(1)
	if c.local != nil {
		_ = c.local.Append(&entry.ThreadEntry, diskDelta)
	}
	entry.recomputeBytes()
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
	retained := trimEntriesAfterCut(entry.Entries, wm.CompactedThroughSeq)
	retainedMax := wm.CompactedThroughSeq
	if len(retained) > 0 {
		if retained[0].Seq != wm.CompactedThroughSeq+1 {
			retained = nil
		} else {
			retainedMax = retained[len(retained)-1].Seq
		}
	}
	newIDs := rebuildEntryIDs(retained)
	reusedCount := len(retained)
	fetchedRows := 0

	if wm.TailSeq > retainedMax {
		upTo := wm.TailSeq
		delta, loadErr := source.LoadSequencedEntriesRange(ctx, threadID, &retainedMax, &upTo)
		if loadErr != nil {
			return reconcileOutcome{}, loadErr
		}
		if !persistence.IsContiguousRange(delta, retainedMax+1, upTo) {
			return c.coldOutcome(ctx, source, sessionUUID, threadID, wm)
		}
		fetchedRows += len(delta)
		for _, item := range delta {
			if c.local != nil {
				item = persistence.EnsureRawEncoded(c.codec, item)
			} else {
				item.RawData = ""
			}
			retained = append(retained, item)
			newIDs[item.ID] = struct{}{}
		}
	}

	entry.CheckpointSeq = wm.CheckpointSeq
	entry.CompactedThroughSeq = wm.CompactedThroughSeq
	entry.Entries = retained
	entry.entryIDs = newIDs
	entry.TailSeq = wm.CompactedThroughSeq + int64(len(retained))
	entry.invalidateSurface()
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
			SessionUUID:         sessionUUID,
			ThreadUUID:          string(threadID),
			CheckpointSeq:       wm.CheckpointSeq,
			CompactedThroughSeq: wm.CompactedThroughSeq,
			TailSeq:             wm.CompactedThroughSeq,
		},
		entryIDs: make(map[string]struct{}),
	}
	remoteRows := 0

	if wm.TailSeq > wm.CompactedThroughSeq {
		var startPtr *int64
		if wm.CompactedThroughSeq > 0 {
			start := wm.CompactedThroughSeq
			startPtr = &start
		}
		upTo := wm.TailSeq
		rows, err := source.LoadSequencedEntriesRange(ctx, threadID, startPtr, &upTo)
		if err != nil {
			return nil, 0, err
		}
		if !persistence.IsContiguousRange(rows, wm.CompactedThroughSeq+1, wm.TailSeq) {
			return nil, 0, persistence.ErrIncompleteHistory
		}
		remoteRows += len(rows)
		for _, row := range rows {
			if c.local != nil {
				row = persistence.EnsureRawEncoded(c.codec, row)
			} else {
				row.RawData = ""
			}
			entry.Entries = append(entry.Entries, row)
			entry.entryIDs[row.ID] = struct{}{}
			entry.TailSeq = row.Seq
		}
	}

	entry.recomputeBytes()
	return entry, remoteRows, nil
}
