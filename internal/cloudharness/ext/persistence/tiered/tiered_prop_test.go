package tiered

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"pgregory.net/rapid"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
)

type propRemoteThread struct {
	exists              bool
	entries             []persistence.SequencedEntry
	checkpointSeq       int64
	compactedThroughSeq int64
}

type propRemoteSource struct {
	threads        map[harness.ThreadID]*propRemoteThread
	codec          persistence.JSONMessageCodec
	watermarkCalls int
	rangeCalls     int
	hasIDCalls     int
}

func newPropRemoteSource() *propRemoteSource {
	return &propRemoteSource{
		threads: make(map[harness.ThreadID]*propRemoteThread),
	}
}

func (r *propRemoteSource) thread(id harness.ThreadID) *propRemoteThread {
	th, ok := r.threads[id]
	if !ok {
		th = &propRemoteThread{}
		r.threads[id] = th
	}
	return th
}

func (r *propRemoteSource) appendMessage(id harness.ThreadID, msgID, text, turnUUID string) {
	th := r.thread(id)
	th.exists = true
	seq := int64(len(th.entries) + 1)
	var msg harness.Message
	if seq%2 == 1 {
		msg = harness.NewUserMessage(text, nil)
	} else {
		a := harness.TextAssistantMessage(text)
		a.Source = harness.ModelSource("test/model")
		msg = a
	}
	raw, _ := r.codec.EncodeMessage(msg)
	timeMs := 1734000000000 + seq*1000
	th.entries = append(th.entries, persistence.SequencedEntry{
		Seq:      seq,
		ID:       msgID,
		Kind:     harness.EntryKindMessage,
		TurnUUID: turnUUID,
		TimeMs:   timeMs,
		RawData:  raw,
		Entry: harness.SequencedEntry{
			Seq:      seq,
			ID:       msgID,
			Kind:     harness.EntryKindMessage,
			TurnUUID: turnUUID,
			TimeMs:   timeMs,
			Message:  msg,
		},
	})
}

func (r *propRemoteSource) appendCheckpoint(id harness.ThreadID, throughSeq int64, summary string) {
	th := r.thread(id)
	th.exists = true
	seq := int64(len(th.entries) + 1)
	seq += 2
	event := harness.SummaryEvent{CompactionID: fmt.Sprintf("cmp-%d", seq), SummaryModel: harness.SummaryModel{Provider: "test", Model: "test/model"}, Summary: []harness.SummaryBlock{{Type: "text", Text: summary}}, ShadowPrice: harness.ShadowPrice{Range: harness.ShadowRange{Start: throughSeq, End: throughSeq}, Seqs: []int64{throughSeq}, Tokens: 10}}
	for _, entry := range harness.NewCompactionGroup(seq-2, throughSeq, nil, event, summary, nil) {
		entry.TimeMs = 1734000000000 + entry.Seq*1000
		raw, err := persistence.EncodeEntryPayload(nil, entry)
		if err != nil {
			panic(err)
		}
		th.entries = append(th.entries, persistence.SequencedEntry{Seq: entry.Seq, ID: entry.ID, Kind: entry.Kind, TimeMs: entry.TimeMs, RawData: raw, Entry: entry})
	}
	th.checkpointSeq = seq
	th.compactedThroughSeq = throughSeq
}

func (r *propRemoteSource) appendTurnDiscarded(id harness.ThreadID, turnUUID string) {
	th := r.thread(id)
	th.exists = true
	seq := int64(len(th.entries) + 1)
	timeMs := 1734000000000 + seq*1000
	entry := harness.SequencedEntry{
		Seq:           seq,
		ID:            fmt.Sprintf("discard-%d", seq),
		Kind:          harness.EntryKindTurnDiscarded,
		TurnUUID:      turnUUID,
		TimeMs:        timeMs,
		TurnDiscarded: &harness.TurnDiscardedPayload{TurnUUID: turnUUID},
	}
	raw, _ := persistence.EncodeEntryPayload(r.codec, entry)
	th.entries = append(th.entries, persistence.SequencedEntry{
		Seq:      seq,
		ID:       entry.ID,
		Kind:     harness.EntryKindTurnDiscarded,
		TurnUUID: turnUUID,
		TimeMs:   timeMs,
		RawData:  raw,
		Entry:    entry,
	})
}

func (r *propRemoteSource) watermark(id harness.ThreadID) persistence.Watermark {
	th := r.thread(id)
	return persistence.Watermark{
		Exists:              th.exists,
		TailSeq:             int64(len(th.entries)),
		CheckpointSeq:       th.checkpointSeq,
		CompactedThroughSeq: th.compactedThroughSeq,
	}
}

func (r *propRemoteSource) LoadWatermark(_ context.Context, threadID harness.ThreadID) (persistence.Watermark, error) {
	r.watermarkCalls++
	return r.watermark(threadID), nil
}

func (r *propRemoteSource) LoadSequencedEntriesRange(_ context.Context, threadID harness.ThreadID, afterSeq, upToSeq *int64) ([]persistence.SequencedEntry, error) {
	r.rangeCalls++
	th := r.thread(threadID)
	var out []persistence.SequencedEntry
	for _, item := range th.entries {
		if afterSeq != nil && item.Seq <= *afterSeq {
			continue
		}
		if upToSeq != nil && item.Seq > *upToSeq {
			continue
		}
		out = append(out, item)
	}
	return out, nil
}

func (r *propRemoteSource) HasMessageID(_ context.Context, threadID harness.ThreadID, id string) (bool, error) {
	r.hasIDCalls++
	th := r.thread(threadID)
	raw := make([]harness.SequencedEntry, len(th.entries))
	for i, item := range th.entries {
		raw[i] = item.Entry
	}
	surface, err := harness.FoldSurfaceWithSummaryFormatter(raw, r.codec.SummaryMessage)
	if err != nil {
		return false, err
	}
	for _, item := range th.entries {
		if item.Kind != harness.EntryKindMessage || item.ID != id {
			continue
		}
		if item.TurnUUID != "" {
			if _, discarded := surface.DiscardedTurns[item.TurnUUID]; discarded {
				continue
			}
		}
		return true, nil
	}
	return false, nil
}

func assertCacheInvariants(t *rapid.T, cache *Cache) {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	if cache.totalBytes < 0 {
		t.Fatalf("negative totalBytes: %d", cache.totalBytes)
	}
	if len(cache.items) != cache.lru.Len() {
		t.Fatalf("items len %d != lru len %d", len(cache.items), cache.lru.Len())
	}
	var sum int64
	for key, entry := range cache.items {
		if entry.lruElem == nil {
			t.Fatalf("entry %s has nil lruElem", key)
		}
		if entry.accountedBytes != entry.approxBytes {
			t.Fatalf("entry %s accountedBytes=%d != approxBytes=%d", key, entry.accountedBytes, entry.approxBytes)
		}
		for i, item := range entry.Entries {
			if item.RawData != "" {
				t.Fatalf("entry %s entry[%d] retained non-empty RawData (%d bytes)", key, i, len(item.RawData))
			}
		}
		sum += entry.accountedBytes
	}
	if sum != cache.totalBytes {
		t.Fatalf("sum(accountedBytes)=%d != totalBytes=%d", sum, cache.totalBytes)
	}
	if len(cache.items) > 1 && cache.totalBytes > cache.maxBytes {
		t.Fatalf("LRU budget exceeded with %d items: totalBytes=%d > maxBytes=%d", len(cache.items), cache.totalBytes, cache.maxBytes)
	}
	if cache.maxEntries > 0 && len(cache.items) > cache.maxEntries {
		t.Fatalf("LRU entry cap exceeded: items=%d > maxEntries=%d", len(cache.items), cache.maxEntries)
	}
}

func (r *propRemoteSource) expectedSurface(id harness.ThreadID) harness.Surface {
	th := r.thread(id)
	raw := make([]harness.SequencedEntry, len(th.entries))
	for i, item := range th.entries {
		raw[i] = item.Entry
	}
	surface, _ := harness.FoldSurfaceWithSummaryFormatter(raw, r.codec.SummaryMessage)
	return surface
}

func TestTieredCacheImmutableReconciliationProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		ctx := t.Context()
		remote := newPropRemoteSource()
		cache := New(Options{MemoryMaxBytes: 1 << 20})
		defer func() { _ = cache.Close() }()

		threadID := harness.ThreadID("thread-prop")
		msgSeq := 0
		var turns []string

		steps := rapid.IntRange(10, 45).Draw(rt, "steps")
		for step := range steps {
			action := rapid.IntRange(0, 6).Draw(rt, fmt.Sprintf("action-%d", step))
			switch action {
			case 0, 1:
				msgSeq++
				turnID := fmt.Sprintf("turn-%d", msgSeq)
				turns = append(turns, turnID)
				remote.appendMessage(threadID, fmt.Sprintf("m-%d", msgSeq), fmt.Sprintf("text-%d", msgSeq), turnID)
			case 2:
				th := remote.thread(threadID)
				if len(th.entries) > 0 {
					through := DrawCompactionCut(rt, step, th.entries, th.compactedThroughSeq)
					remote.appendCheckpoint(threadID, through, fmt.Sprintf("sum-%d-%d", step, through))
				}
			case 3:
				if len(turns) > 0 {
					turnID := turns[rapid.IntRange(0, len(turns)-1).Draw(rt, fmt.Sprintf("discard-%d", step))]
					remote.appendTurnDiscarded(threadID, turnID)
				}
			case 4:
				cache.EvictThread(string(threadID))
			case 5:
				loaded, err := cache.Load(ctx, remote, "s1", threadID, remote.watermark(threadID))
				if err != nil {
					rt.Fatalf("load with hint failed: %v", err)
				}
				want := remote.expectedSurface(threadID)
				if !reflect.DeepEqual(loaded.Messages, want.Messages) || !reflect.DeepEqual(loaded.MessageSeqs, want.EntrySeqs) {
					rt.Fatalf("step %d mismatch:\ngot  msgs=%#v seqs=%v\nwant msgs=%#v seqs=%v", step, loaded.Messages, loaded.MessageSeqs, want.Messages, want.EntrySeqs)
				}
			case 6:
				loaded, err := cache.Load(ctx, remote, "s1", threadID, persistence.Watermark{})
				if err != nil {
					rt.Fatalf("load without hint failed: %v", err)
				}
				want := remote.expectedSurface(threadID)
				if !reflect.DeepEqual(loaded.Messages, want.Messages) || !reflect.DeepEqual(loaded.MessageSeqs, want.EntrySeqs) {
					rt.Fatalf("step %d no-hint mismatch:\ngot  msgs=%#v seqs=%v\nwant msgs=%#v seqs=%v", step, loaded.Messages, loaded.MessageSeqs, want.Messages, want.EntrySeqs)
				}
			}
			assertCacheInvariants(rt, cache)
		}

		finalLoaded, err := cache.Load(ctx, remote, "s1", threadID, remote.watermark(threadID))
		if err != nil {
			rt.Fatalf("final load failed: %v", err)
		}
		assertCacheInvariants(rt, cache)
		want := remote.expectedSurface(threadID)
		if !reflect.DeepEqual(finalLoaded.Messages, want.Messages) || !reflect.DeepEqual(finalLoaded.MessageSeqs, want.EntrySeqs) {
			rt.Fatalf("final mismatch:\ngot  msgs=%#v seqs=%v\nwant msgs=%#v seqs=%v", finalLoaded.Messages, finalLoaded.MessageSeqs, want.Messages, want.EntrySeqs)
		}
	})
}

func DrawCompactionCut(rt *rapid.T, step int, entries []persistence.SequencedEntry, cut int64) int64 {
	var choices []int64
	if cut > 0 {
		choices = append(choices, cut)
	}
	for _, e := range entries {
		if e.Seq > cut && (e.Kind == harness.EntryKindMessage || e.Kind == harness.EntryKindTurnDiscarded || e.Kind == harness.EntryKindCompactionEnd) {
			choices = append(choices, e.Seq)
		}
	}
	return rapid.SampledFrom(choices).Draw(rt, fmt.Sprintf("cut-%d", step))
}
