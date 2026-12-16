package tiered_test

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"slices"
	"testing"

	"pgregory.net/rapid"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence/jsonl"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence/tiered"
)

type crashModelThread struct {
	exists   bool
	messages []persistence.SequencedMessage
	summary  *harness.CompactionSummary
}

type crashModelRemote struct {
	threads        map[harness.ThreadID]*crashModelThread
	codec          persistence.JSONMessageCodec
	watermarkCalls int
	summaryCalls   int
	rangeCalls     int
	hasIDCalls     int
}

func newCrashModelRemote() *crashModelRemote {
	return &crashModelRemote{
		threads: make(map[harness.ThreadID]*crashModelThread),
	}
}

func (r *crashModelRemote) totalCalls() int {
	return r.watermarkCalls + r.summaryCalls + r.rangeCalls + r.hasIDCalls
}

func (r *crashModelRemote) thread(id harness.ThreadID) *crashModelThread {
	th, ok := r.threads[id]
	if !ok {
		th = &crashModelThread{}
		r.threads[id] = th
	}
	return th
}

func (r *crashModelRemote) appendMessage(id harness.ThreadID, msgID, text string) {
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

func (r *crashModelRemote) watermark(id harness.ThreadID) persistence.Watermark {
	th := r.thread(id)
	wm := persistence.Watermark{
		Exists:       th.exists,
		MessageCount: int64(len(th.messages)),
	}
	if th.summary != nil && th.summary.UpToOrder > 0 {
		wm.LatestSummaryAt = th.summary.UpToOrder
		wm.LatestSummaryDigest = persistence.SummaryDigest(th.summary.Summary)
	}
	return wm
}

func (r *crashModelRemote) LoadWatermark(_ context.Context, threadID harness.ThreadID) (persistence.Watermark, error) {
	r.watermarkCalls++
	return r.watermark(threadID), nil
}

func (r *crashModelRemote) LoadLatestCompactionSummaryUpTo(_ context.Context, threadID harness.ThreadID, _ *int64) (*harness.CompactionSummary, error) {
	r.summaryCalls++
	th := r.thread(threadID)
	if th.summary == nil {
		return nil, nil
	}
	cp := *th.summary
	return &cp, nil
}

func (r *crashModelRemote) LoadSequencedHistoryRange(_ context.Context, threadID harness.ThreadID, startFrom, upTo *int64) ([]persistence.SequencedMessage, error) {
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

func (r *crashModelRemote) HasMessageID(_ context.Context, threadID harness.ThreadID, id string) (bool, error) {
	r.hasIDCalls++
	th := r.thread(threadID)
	for _, msg := range th.messages {
		if msg.ID == id {
			return true, nil
		}
	}
	return false, nil
}

func (r *crashModelRemote) expectedSeqs(id harness.ThreadID) ([]int64, int64) {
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

type tieredJSONLCrashMachine struct {
	root        string
	compression jsonl.Compression
	memMaxBytes int64
	disk        *jsonl.Store
	cache       *tiered.Cache
	remote      *crashModelRemote
	codec       persistence.JSONMessageCodec
	threads     []harness.ThreadID
	nextID      int
}

func (m *tieredJSONLCrashMachine) init(t *rapid.T, root string) {
	m.root = root
	m.compression = rapid.SampledFrom([]jsonl.Compression{
		jsonl.CompressionZstd,
		jsonl.CompressionNone,
	}).Draw(t, "compression")
	m.memMaxBytes = rapid.Int64Range(600, 4096).Draw(t, "mem_max_bytes")
	m.remote = newCrashModelRemote()
	m.threads = []harness.ThreadID{"t-0", "t-1"}
	m.nextID = 1
	m.openStores(t)
}

func (m *tieredJSONLCrashMachine) openStores(t *rapid.T) {
	if m.cache != nil {
		_ = m.cache.Close()
	}
	disk, err := jsonl.New(jsonl.Options{
		Root:        m.root,
		Compression: m.compression,
	})
	if err != nil {
		t.Fatalf("jsonl.New failed: %v", err)
	}
	m.disk = disk
	m.cache = tiered.New(tiered.Options{
		MemoryMaxBytes: m.memMaxBytes,
		Local:          disk,
	})
}

func (m *tieredJSONLCrashMachine) close() {
	if m.cache != nil {
		_ = m.cache.Close()
		m.cache = nil
	}
}

func (m *tieredJSONLCrashMachine) drawThread(t *rapid.T) harness.ThreadID {
	return rapid.SampledFrom(m.threads).Draw(t, "thread")
}

func (m *tieredJSONLCrashMachine) verifyLoadedMatchesModel(t *rapid.T, tid harness.ThreadID, loaded tiered.LoadedHistory) {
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
		wantSummary := m.codec.SummaryMessage(th.summary.Summary)
		if !reflect.DeepEqual(loaded.Messages[0], wantSummary) {
			t.Fatalf("Load(%s) summary mismatch: got %#v, want %#v", tid, loaded.Messages[0], wantSummary)
		}
		msgIdx = 1
	} else if loaded.SummaryUpTo != nil {
		t.Fatalf("Load(%s) unexpected SummaryUpTo=%d", tid, *loaded.SummaryUpTo)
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
		missing, err := loaded.HasMessageID(context.Background(), m.remote, tid, "missing-id")
		if err != nil || missing {
			t.Fatalf("HasMessageID(missing-id) = (%v, %v), want (false, nil)", missing, err)
		}
	}
}

func (m *tieredJSONLCrashMachine) AppendRemote(t *rapid.T) {
	tid := m.drawThread(t)
	msgID := fmt.Sprintf("m-%d", m.nextID)
	m.nextID++
	payload := rapid.StringN(1, 160, 160).Draw(t, "payload")
	m.remote.appendMessage(tid, msgID, payload)
}

func (m *tieredJSONLCrashMachine) CompactRemote(t *rapid.T) {
	tid := m.drawThread(t)
	th := m.remote.thread(tid)
	if len(th.messages) == 0 {
		t.Skip("no messages to compact")
	}
	minUpTo := 1
	if th.summary != nil && th.summary.UpToOrder > 0 {
		minUpTo = int(th.summary.UpToOrder)
	}
	upTo := int64(rapid.IntRange(minUpTo, len(th.messages)).Draw(t, "up_to"))
	summaryText := fmt.Sprintf("sum-%d-%d", upTo, m.nextID)
	m.nextID++
	th.summary = &harness.CompactionSummary{
		UpToOrder: upTo,
		Summary:   summaryText,
	}
}

func (m *tieredJSONLCrashMachine) LoadAndVerify(t *rapid.T) {
	tid := m.drawThread(t)
	wm := m.remote.watermark(tid)
	loaded, err := m.cache.Load(context.Background(), m.remote, "s1", tid, wm)
	if err != nil {
		t.Fatalf("Load(%s) failed: %v", tid, err)
	}
	m.verifyLoadedMatchesModel(t, tid, loaded)

	if wm.Exists {
		beforeCalls := m.remote.totalCalls()
		again, err := m.cache.Load(context.Background(), m.remote, "s1", tid, wm)
		if err != nil {
			t.Fatalf("second Load(%s) failed: %v", tid, err)
		}
		if m.remote.totalCalls() != beforeCalls {
			t.Fatalf("second Load(%s) expected exact_hit with 0 remote calls, got %d -> %d", tid, beforeCalls, m.remote.totalCalls())
		}
		m.verifyLoadedMatchesModel(t, tid, again)
	}
}

func (m *tieredJSONLCrashMachine) SyncCommitted(t *rapid.T) {
	tid := m.drawThread(t)
	th := m.remote.thread(tid)
	if len(th.messages) == 0 {
		t.Skip("no messages to sync")
	}
	baseSeq := int64(rapid.IntRange(0, len(th.messages)).Draw(t, "base_seq"))
	m.cache.SyncCommitted(context.Background(), m.remote, "s1", tid, baseSeq)
}

func (m *tieredJSONLCrashMachine) RestartWorkerHydrateL2(t *rapid.T) {
	tid := m.drawThread(t)
	wm := m.remote.watermark(tid)
	if !wm.Exists {
		t.Skip("thread does not exist yet")
	}
	if _, err := m.cache.Load(context.Background(), m.remote, "s1", tid, wm); err != nil {
		t.Fatalf("pre-restart Load(%s) failed: %v", tid, err)
	}
	m.openStores(t)

	beforeCalls := m.remote.totalCalls()
	loaded, err := m.cache.Load(context.Background(), m.remote, "s1", tid, wm)
	if err != nil {
		t.Fatalf("post-restart L2 hydrate Load(%s) failed: %v", tid, err)
	}
	if m.remote.totalCalls() != beforeCalls {
		t.Fatalf("post-restart L2 hydrate(%s) made remote calls (%d -> %d)", tid, beforeCalls, m.remote.totalCalls())
	}
	m.verifyLoadedMatchesModel(t, tid, loaded)
}

func (m *tieredJSONLCrashMachine) SimulateSIGKILLTornTail(t *rapid.T) {
	tid := m.drawThread(t)
	path := m.disk.FilePath(string(tid))
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		t.Skip("no disk file to tear")
	}
	maxMode := 1
	if m.compression == jsonl.CompressionZstd {
		maxMode = 2
	}
	mode := rapid.IntRange(0, maxMode).Draw(t, "tear_mode")
	switch mode {
	case 0:
		cut := rapid.IntRange(1, len(data)).Draw(t, "cut_bytes")
		if err := os.WriteFile(path, data[:len(data)-cut], 0o600); err != nil {
			t.Fatalf("write truncated tail failed: %v", err)
		}
	case 1:
		garbageLen := rapid.IntRange(1, 48).Draw(t, "garbage_len")
		garbage := make([]byte, garbageLen)
		for i := range garbage {
			garbage[i] = byte(rapid.IntRange(0, 255).Draw(t, "g"))
		}
		if err := os.WriteFile(path, append(data, garbage...), 0o600); err != nil {
			t.Fatalf("append torn tail failed: %v", err)
		}
	default:
		flipIdx := rapid.IntRange(0, len(data)-1).Draw(t, "flip_idx")
		corrupted := append([]byte(nil), data...)
		corrupted[flipIdx] ^= 0xff
		if err := os.WriteFile(path, corrupted, 0o600); err != nil {
			t.Fatalf("write corrupted byte failed: %v", err)
		}
	}

	m.openStores(t)
	wm := m.remote.watermark(tid)
	loaded, err := m.cache.Load(context.Background(), m.remote, "s1", tid, wm)
	if err != nil {
		t.Fatalf("Load(%s) after SIGKILL tear/corrupt mode=%d failed: %v", tid, mode, err)
	}
	m.verifyLoadedMatchesModel(t, tid, loaded)

	m.openStores(t)
	beforeCalls := m.remote.totalCalls()
	rehydrated, err := m.cache.Load(context.Background(), m.remote, "s1", tid, wm)
	if err != nil {
		t.Fatalf("post-heal L2 Load(%s) failed: %v", tid, err)
	}
	if wm.Exists && m.remote.totalCalls() != beforeCalls {
		t.Fatalf("post-heal L2 Load(%s) did not heal disk cleanly: remote calls %d -> %d", tid, beforeCalls, m.remote.totalCalls())
	}
	m.verifyLoadedMatchesModel(t, tid, rehydrated)
}

func (m *tieredJSONLCrashMachine) Check(_ *rapid.T) {}

func TestPropTieredWithRealJSONLAndSIGKILLTornTail(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		root, err := os.MkdirTemp("", "tiered-jsonl-prop-*")
		if err != nil {
			t.Fatalf("MkdirTemp failed: %v", err)
		}
		defer func() { _ = os.RemoveAll(root) }()

		m := &tieredJSONLCrashMachine{}
		m.init(t, root)
		defer m.close()

		t.Repeat(rapid.StateMachineActions(m))
	})
}
