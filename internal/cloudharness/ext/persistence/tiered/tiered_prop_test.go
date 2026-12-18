package tiered

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"pgregory.net/rapid"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
)

type propRemoteThread struct {
	exists       bool
	historyEpoch uint64
	messages     []persistence.SequencedMessage
	summary      *harness.CompactionSummary
}

type propRemoteSource struct {
	threads                map[harness.ThreadID]*propRemoteThread
	codec                  persistence.JSONMessageCodec
	includeEpoch           bool
	includeLatestMessageID bool
	watermarkCalls         int
	summaryCalls           int
	rangeCalls             int
	hasIDCalls             int
}

func newPropRemoteSource(includeEpoch, includeLatestMessageID bool) *propRemoteSource {
	return &propRemoteSource{
		threads:                make(map[harness.ThreadID]*propRemoteThread),
		includeEpoch:           includeEpoch,
		includeLatestMessageID: includeLatestMessageID,
	}
}

func (r *propRemoteSource) totalRemoteCalls() int {
	return r.watermarkCalls + r.summaryCalls + r.rangeCalls + r.hasIDCalls
}

func (r *propRemoteSource) thread(id harness.ThreadID) *propRemoteThread {
	th, ok := r.threads[id]
	if !ok {
		th = &propRemoteThread{historyEpoch: 1}
		r.threads[id] = th
	}
	return th
}

func (r *propRemoteSource) appendMessage(id harness.ThreadID, msgID, text string) {
	th := r.thread(id)
	th.exists = true
	seq := int64(len(th.messages) + 1)
	var msg harness.Message
	if seq%2 == 1 {
		msg = harness.UserMessage{Text: text}
	} else {
		msg = harness.AssistantMessage{Text: text}
	}
	raw, _ := r.codec.EncodeMessage(msg)
	th.messages = append(th.messages, persistence.SequencedMessage{
		Seq:     seq,
		ID:      msgID,
		TimeMs:  1734000000000 + seq*1000,
		RawData: raw,
		Message: msg,
	})
}

func (r *propRemoteSource) watermark(id harness.ThreadID) persistence.Watermark {
	th := r.thread(id)
	wm := persistence.Watermark{
		Exists:       th.exists,
		MessageCount: int64(len(th.messages)),
	}
	if r.includeEpoch {
		wm.HistoryEpoch = th.historyEpoch
	}
	if r.includeLatestMessageID && len(th.messages) > 0 {
		wm.LatestMessageID = th.messages[len(th.messages)-1].ID
	}
	if th.summary != nil && th.summary.UpToOrder > 0 {
		wm.LatestSummaryAt = th.summary.UpToOrder
		wm.LatestSummaryDigest = persistence.SummaryDigest(th.summary.Summary)
	}
	return wm
}

func (r *propRemoteSource) LoadWatermark(_ context.Context, threadID harness.ThreadID) (persistence.Watermark, error) {
	r.watermarkCalls++
	return r.watermark(threadID), nil
}

func (r *propRemoteSource) LoadLatestCompactionSummaryUpTo(_ context.Context, threadID harness.ThreadID, _ *int64) (*harness.CompactionSummary, error) {
	r.summaryCalls++
	th := r.thread(threadID)
	if th.summary == nil {
		return nil, nil
	}
	cp := *th.summary
	return &cp, nil
}

func (r *propRemoteSource) LoadSequencedHistoryRange(_ context.Context, threadID harness.ThreadID, startFrom, upTo *int64) ([]persistence.SequencedMessage, error) {
	r.rangeCalls++
	th := r.thread(threadID)
	var out []persistence.SequencedMessage
	for _, msg := range th.messages {
		if startFrom != nil && msg.Seq <= *startFrom {
			continue
		}
		if upTo != nil && msg.Seq > *upTo {
			continue
		}
		out = append(out, msg)
	}
	return out, nil
}

func (r *propRemoteSource) HasMessageID(_ context.Context, threadID harness.ThreadID, id string) (bool, error) {
	r.hasIDCalls++
	th := r.thread(threadID)
	for _, msg := range th.messages {
		if msg.ID == id {
			return true, nil
		}
	}
	return false, nil
}

func (r *propRemoteSource) expectedSeqs(id harness.ThreadID) ([]int64, int64) {
	th := r.thread(id)
	if !th.exists {
		return nil, 0
	}
	summarySeq := int64(0)
	if th.summary != nil && th.summary.UpToOrder > 0 {
		summarySeq = th.summary.UpToOrder
	}
	var seqs []int64
	if summarySeq > 0 {
		seqs = append(seqs, summarySeq)
	}
	for _, m := range th.messages {
		if m.Seq > summarySeq {
			seqs = append(seqs, m.Seq)
		}
	}
	return seqs, summarySeq
}

type propLocalStore struct {
	entries map[string]*persistence.ThreadEntry
}

func newPropLocalStore() *propLocalStore {
	return &propLocalStore{entries: make(map[string]*persistence.ThreadEntry)}
}

func cloneThreadEntry(src *persistence.ThreadEntry) *persistence.ThreadEntry {
	if src == nil {
		return nil
	}
	cp := *src
	cp.Messages = append([]persistence.SequencedMessage(nil), src.Messages...)
	return &cp
}

func (s *propLocalStore) Load(sessionUUID, threadUUID string) (*persistence.ThreadEntry, error) {
	entry, ok := s.entries[threadUUID]
	if !ok || entry.SessionUUID != sessionUUID {
		return nil, nil
	}
	return cloneThreadEntry(entry), nil
}

func (s *propLocalStore) Rewrite(entry *persistence.ThreadEntry) error {
	s.entries[entry.ThreadUUID] = cloneThreadEntry(entry)
	return nil
}

func (s *propLocalStore) Append(entry *persistence.ThreadEntry, added []persistence.SequencedMessage) error {
	cur, ok := s.entries[entry.ThreadUUID]
	if !ok {
		return s.Rewrite(entry)
	}
	cur.Messages = append(cur.Messages, added...)
	cur.MaxSeq = entry.MaxSeq
	s.entries[entry.ThreadUUID] = cloneThreadEntry(cur)
	return nil
}

func (s *propLocalStore) Touch(string) {}

func (s *propLocalStore) Delete(threadUUID string) {
	delete(s.entries, threadUUID)
}

func (s *propLocalStore) Usage() (int, int64) {
	return len(s.entries), 0
}

func (s *propLocalStore) Stat(threadUUID string) (persistence.Snapshot, error) {
	entry, ok := s.entries[threadUUID]
	if !ok {
		return persistence.Snapshot{}, nil
	}
	return persistence.Snapshot{
		SessionUUID: entry.SessionUUID,
		ThreadUUID:  entry.ThreadUUID,
		SummarySeq:  entry.SummarySeq,
	}, nil
}

func (s *propLocalStore) List() ([]persistence.Snapshot, error) {
	out := make([]persistence.Snapshot, 0, len(s.entries))
	for _, entry := range s.entries {
		out = append(out, persistence.Snapshot{
			SessionUUID: entry.SessionUUID,
			ThreadUUID:  entry.ThreadUUID,
			SummarySeq:  entry.SummarySeq,
		})
	}
	return out, nil
}

func (s *propLocalStore) Close() error {
	return nil
}

type tieredMachineBase struct {
	cache   *Cache
	remote  *propRemoteSource
	local   *propLocalStore
	threads []harness.ThreadID
	nextID  int
}

func (m *tieredMachineBase) init(t *rapid.T, includeEpoch, includeLatestMessageID bool) {
	m.remote = newPropRemoteSource(includeEpoch, includeLatestMessageID)
	m.local = newPropLocalStore()
	maxBytes := rapid.Int64Range(600, 4096).Draw(t, "max_bytes")
	m.cache = New(Options{
		MemoryMaxBytes: maxBytes,
		Local:          m.local,
	})
	m.threads = []harness.ThreadID{"t-0", "t-1", "t-2"}
	m.nextID = 1
}

func (m *tieredMachineBase) drawThread(t *rapid.T) harness.ThreadID {
	return rapid.SampledFrom(m.threads).Draw(t, "thread")
}

func (m *tieredMachineBase) AppendRemote(t *rapid.T) {
	tid := m.drawThread(t)
	msgID := fmt.Sprintf("msg-%d", m.nextID)
	m.nextID++
	payload := rapid.StringN(1, 200, 200).Draw(t, "payload")
	m.remote.appendMessage(tid, msgID, payload)
}

func (m *tieredMachineBase) CompactRemote(t *rapid.T) {
	tid := m.drawThread(t)
	th := m.remote.thread(tid)
	if len(th.messages) == 0 {
		t.Skip("no messages to compact")
	}
	minUpTo := 1
	if !m.remote.includeEpoch && th.summary != nil && th.summary.UpToOrder > 0 {
		minUpTo = int(th.summary.UpToOrder)
	}
	upTo := int64(rapid.IntRange(minUpTo, len(th.messages)).Draw(t, "up_to"))
	summaryText := fmt.Sprintf("summary-%d-%d", upTo, m.nextID)
	m.nextID++
	th.summary = &harness.CompactionSummary{
		UpToOrder: upTo,
		Summary:   summaryText,
	}
}

func (m *tieredMachineBase) SyncCommitted(t *rapid.T) {
	tid := m.drawThread(t)
	th := m.remote.thread(tid)
	if len(th.messages) == 0 {
		t.Skip("no messages to sync")
	}
	wm := m.remote.watermark(tid)
	entry := m.cache.lookupMemory("s1", string(tid))
	exactSyncEligible := entry != nil &&
		entry.MaxSeq < wm.MessageCount &&
		entry.HistoryEpoch == wm.HistoryEpoch &&
		entry.SummarySeq == wm.LatestSummaryAt &&
		entry.SummaryDigest == wm.LatestSummaryDigest

	var baseSeq int64
	if exactSyncEligible {
		baseSeq = entry.MaxSeq
	} else {
		baseSeq = int64(rapid.IntRange(0, len(th.messages)).Draw(t, "base_seq"))
	}
	m.cache.SyncCommitted(context.Background(), m.remote, "s1", tid, baseSeq)
	if exactSyncEligible {
		beforeCalls := m.remote.totalRemoteCalls()
		loaded, err := m.cache.Load(context.Background(), m.remote, "s1", tid, wm)
		if err != nil {
			t.Fatalf("Load(%s) after SyncCommitted failed: %v", tid, err)
		}
		if m.remote.totalRemoteCalls() != beforeCalls {
			t.Fatalf("SyncCommitted(%s, base=%d) did not warm L1: subsequent Load made remote calls (%d -> %d)", tid, baseSeq, beforeCalls, m.remote.totalRemoteCalls())
		}
		wantSeqs, _ := m.remote.expectedSeqs(tid)
		if !slices.Equal(loaded.MessageSeqs, wantSeqs) {
			t.Fatalf("Load(%s) after SyncCommitted seqs=%v, want %v", tid, loaded.MessageSeqs, wantSeqs)
		}
	}
}

func (m *tieredMachineBase) LoadAndVerify(t *rapid.T) {
	tid := m.drawThread(t)
	wm := m.remote.watermark(tid)
	useHint := rapid.Bool().Draw(t, "use_hint")
	hint := persistence.Watermark{}
	if useHint {
		hint = wm
	}
	loaded, err := m.cache.Load(context.Background(), m.remote, "s1", tid, hint)
	if err != nil {
		t.Fatalf("Load(%s) unexpected error: %v", tid, err)
	}
	wantSeqs, wantSummarySeq := m.remote.expectedSeqs(tid)
	if loaded.SummarySeq != wantSummarySeq {
		t.Fatalf("Load(%s) SummarySeq=%d, want %d", tid, loaded.SummarySeq, wantSummarySeq)
	}
	if !slices.Equal(loaded.MessageSeqs, wantSeqs) {
		t.Fatalf("Load(%s) MessageSeqs=%v, want %v", tid, loaded.MessageSeqs, wantSeqs)
	}
	if len(loaded.Messages) != len(wantSeqs) {
		t.Fatalf("Load(%s) len(Messages)=%d, want %d", tid, len(loaded.Messages), len(wantSeqs))
	}
	th := m.remote.thread(tid)
	msgIdx := 0
	if wantSummarySeq > 0 {
		if loaded.SummaryUpTo == nil || *loaded.SummaryUpTo != wantSummarySeq {
			t.Fatalf("Load(%s) SummaryUpTo=%v, want %d", tid, loaded.SummaryUpTo, wantSummarySeq)
		}
		if loaded.completeFromZero {
			t.Fatalf("Load(%s) with summary must have completeFromZero=false", tid)
		}
		wantSummaryMsg := m.cache.codec.SummaryMessage(th.summary.Summary)
		if !reflect.DeepEqual(loaded.Messages[0], wantSummaryMsg) {
			t.Fatalf("Load(%s) summary message mismatch: got %#v, want %#v", tid, loaded.Messages[0], wantSummaryMsg)
		}
		msgIdx = 1
	} else {
		if loaded.SummaryUpTo != nil {
			t.Fatalf("Load(%s) without summary has non-nil SummaryUpTo=%d", tid, *loaded.SummaryUpTo)
		}
		if !loaded.completeFromZero {
			t.Fatalf("Load(%s) without summary must have completeFromZero=true", tid)
		}
	}
	for _, wantMsg := range th.messages {
		if wantMsg.Seq <= wantSummarySeq {
			continue
		}
		gotMsg := loaded.Messages[msgIdx]
		msgIdx++
		switch wantTyped := wantMsg.Message.(type) {
		case harness.UserMessage:
			gotTyped, ok := gotMsg.(harness.UserMessage)
			if !ok || gotTyped.Text != wantTyped.Text {
				t.Fatalf("Load(%s) seq %d UserMessage mismatch: got %#v, want %#v", tid, wantMsg.Seq, gotMsg, wantTyped)
			}
		case harness.AssistantMessage:
			gotTyped, ok := gotMsg.(harness.AssistantMessage)
			if !ok || gotTyped.Text != wantTyped.Text {
				t.Fatalf("Load(%s) seq %d AssistantMessage mismatch: got %#v, want %#v", tid, wantMsg.Seq, gotMsg, wantTyped)
			}
		}
	}
	if len(th.messages) > 0 {
		sample := th.messages[rapid.IntRange(0, len(th.messages)-1).Draw(t, "id_idx")]
		has, err := loaded.HasMessageID(context.Background(), m.remote, tid, sample.ID)
		if err != nil || !has {
			t.Fatalf("HasMessageID(%s) = (%v, %v), want (true, nil)", sample.ID, has, err)
		}
		missing, err := loaded.HasMessageID(context.Background(), m.remote, tid, "non-existent-id")
		if err != nil || missing {
			t.Fatalf("HasMessageID(non-existent-id) = (%v, %v), want (false, nil)", missing, err)
		}
	}
	if wm.Exists {
		beforeCalls := m.remote.totalRemoteCalls()
		if _, err := m.cache.Load(context.Background(), m.remote, "s1", tid, wm); err != nil {
			t.Fatalf("second consecutive Load(%s) failed: %v", tid, err)
		}
		if m.remote.totalRemoteCalls() != beforeCalls {
			t.Fatalf("second consecutive Load(%s) made remote calls (%d -> %d) instead of exact_hit", tid, beforeCalls, m.remote.totalRemoteCalls())
		}
	}
}

func (m *tieredMachineBase) InvalidateMemory(t *rapid.T) {
	tid := m.drawThread(t)
	m.cache.removeMemoryEntry(string(tid))
}

func (m *tieredMachineBase) Check(t *rapid.T) {
	m.cache.mu.Lock()
	defer m.cache.mu.Unlock()

	if m.cache.totalBytes < 0 {
		t.Fatalf("negative totalBytes: %d", m.cache.totalBytes)
	}
	if len(m.cache.items) != m.cache.lru.Len() {
		t.Fatalf("items len %d != lru len %d", len(m.cache.items), m.cache.lru.Len())
	}
	var sum int64
	for key, entry := range m.cache.items {
		if entry.lruElem == nil {
			t.Fatalf("entry %s has nil lruElem", key)
		}
		if entry.accountedBytes != entry.approxBytes {
			t.Fatalf("entry %s accountedBytes=%d != approxBytes=%d", key, entry.accountedBytes, entry.approxBytes)
		}
		for i, msg := range entry.Messages {
			if msg.RawData != "" {
				t.Fatalf("entry %s message[%d] retained non-empty RawData (%d bytes)", key, i, len(msg.RawData))
			}
		}
		sum += entry.accountedBytes
	}
	if sum != m.cache.totalBytes {
		t.Fatalf("sum(accountedBytes)=%d != totalBytes=%d", sum, m.cache.totalBytes)
	}
	if len(m.cache.items) > 1 && m.cache.totalBytes > m.cache.maxBytes {
		t.Fatalf("LRU budget exceeded with %d items: totalBytes=%d > maxBytes=%d", len(m.cache.items), m.cache.totalBytes, m.cache.maxBytes)
	}
	if m.cache.maxEntries > 0 && len(m.cache.items) > m.cache.maxEntries {
		t.Fatalf("LRU entry cap exceeded: items=%d > maxEntries=%d", len(m.cache.items), m.cache.maxEntries)
	}
}

type tieredAppendOnlyMachine struct {
	tieredMachineBase
}

type tieredMessageIDOnlyMachine struct {
	tieredMachineBase
}

func (m *tieredMessageIDOnlyMachine) RewriteTailSameLength(t *rapid.T) {
	tid := m.drawThread(t)
	th := m.remote.thread(tid)
	if len(th.messages) == 0 {
		t.Skip("no messages to rewrite")
	}
	if th.summary != nil && th.summary.UpToOrder >= int64(len(th.messages)) {
		t.Skip("tail already summarized")
	}
	th.messages = th.messages[:len(th.messages)-1]
	msgID := fmt.Sprintf("rewrite-%d", m.nextID)
	m.nextID++
	payload := rapid.StringN(1, 200, 200).Draw(t, "rewrite_payload")
	m.remote.appendMessage(tid, msgID, payload)
	loaded, err := m.cache.Load(context.Background(), m.remote, "s1", tid, m.remote.watermark(tid))
	if err != nil {
		t.Fatalf("Load(%s) after same-length rewrite failed: %v", tid, err)
	}
	has, err := loaded.HasMessageID(context.Background(), m.remote, tid, msgID)
	if err != nil || !has {
		t.Fatalf("Load(%s) after same-length rewrite missed new tail %q: got (%v, %v)", tid, msgID, has, err)
	}
}

type tieredEpochRollbackMachine struct {
	tieredMachineBase
}

func (m *tieredEpochRollbackMachine) RollbackRemote(t *rapid.T) {
	tid := m.drawThread(t)
	th := m.remote.thread(tid)
	if len(th.messages) == 0 {
		t.Skip("no messages to rollback")
	}
	keep := rapid.IntRange(0, len(th.messages)-1).Draw(t, "keep")
	th.historyEpoch++
	th.messages = th.messages[:keep]
	if th.summary != nil && th.summary.UpToOrder > int64(keep) {
		if keep == 0 {
			th.summary = nil
		} else {
			th.summary = &harness.CompactionSummary{
				UpToOrder: int64(keep),
				Summary:   fmt.Sprintf("rollback-summary-%d", m.nextID),
			}
			m.nextID++
		}
	}
}

func TestPropTieredCacheAppendOnlyProdContract(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		m := &tieredAppendOnlyMachine{}
		m.init(t, false, false)
		t.Repeat(rapid.StateMachineActions(m))
	})
}

func TestPropTieredCacheMessageIDOnlyRollback(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		m := &tieredMessageIDOnlyMachine{}
		m.init(t, false, true)
		t.Repeat(rapid.StateMachineActions(m))
	})
}

func TestPropTieredCacheEpochOnlyRollback(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		m := &tieredEpochRollbackMachine{}
		m.init(t, true, false)
		t.Repeat(rapid.StateMachineActions(m))
	})
}

func TestPropTieredCacheFullEpochAndMessageID(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		m := &tieredEpochRollbackMachine{}
		m.init(t, true, true)
		t.Repeat(rapid.StateMachineActions(m))
	})
}
