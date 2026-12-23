package harnessworker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/pruner"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type memoryCompactionStateStore struct {
	mu            sync.Mutex
	imageOffloads map[cloudharness.ThreadID][]cloudharness.ImageOffloadTarget
	toolPrunes    map[cloudharness.ThreadID][]cloudharness.ToolPruneTarget
	tokenAnchors  map[cloudharness.ThreadID]*db.HarnessTokenAnchor
	recordCalls   int
}

func newMemoryCompactionStateStore() *memoryCompactionStateStore {
	return &memoryCompactionStateStore{
		imageOffloads: make(map[cloudharness.ThreadID][]cloudharness.ImageOffloadTarget),
		toolPrunes:    make(map[cloudharness.ThreadID][]cloudharness.ToolPruneTarget),
		tokenAnchors:  make(map[cloudharness.ThreadID]*db.HarnessTokenAnchor),
	}
}

func (s *memoryCompactionStateStore) GetStepState(_ context.Context, threadID cloudharness.ThreadID) (db.HarnessStepState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := db.HarnessStepState{}
	if anchor := s.tokenAnchors[threadID]; anchor != nil {
		copied := *anchor
		out.TokenAnchor = &copied
	}
	return out, nil
}

func (s *memoryCompactionStateStore) RecordImageOffloads(_ context.Context, threadID cloudharness.ThreadID, targets []cloudharness.ImageOffloadTarget) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.imageOffloads[threadID] = append(s.imageOffloads[threadID], targets...)
	return nil
}

func (s *memoryCompactionStateStore) RecordToolPrunes(_ context.Context, threadID cloudharness.ThreadID, targets []cloudharness.ToolPruneTarget) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCalls++
	existing := s.toolPrunes[threadID]
	bySeq := make(map[int64]cloudharness.ToolPruneTarget, len(existing)+len(targets))
	for _, t := range existing {
		bySeq[t.EntrySeq] = t
	}
	for _, t := range targets {
		if _, ok := bySeq[t.EntrySeq]; !ok {
			bySeq[t.EntrySeq] = t
		}
	}
	seqs := make([]int64, 0, len(bySeq))
	for seq := range bySeq {
		seqs = append(seqs, seq)
	}
	slices.Sort(seqs)
	merged := make([]cloudharness.ToolPruneTarget, 0, len(seqs))
	for _, seq := range seqs {
		merged = append(merged, bySeq[seq])
	}
	s.toolPrunes[threadID] = merged
	return nil
}

func (s *memoryCompactionStateStore) setAnchor(threadID cloudharness.ThreadID, anchor *db.HarnessTokenAnchor) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if anchor == nil {
		delete(s.tokenAnchors, threadID)
		return
	}
	copied := *anchor
	s.tokenAnchors[threadID] = &copied
}

func (s *memoryCompactionStateStore) prunesFor(threadID cloudharness.ThreadID) []cloudharness.ToolPruneTarget {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.toolPrunes[threadID])
}

func TestToolPrunePersistsRestoresAcrossWorkerRestartAndPreservesNewLargeToolResult(t *testing.T) {
	var capturedBodies []string
	var mu sync.Mutex
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		var raw json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			t.Errorf("decode request: %v", err)
		}
		mu.Lock()
		capturedBodies = append(capturedBodies, string(raw))
		mu.Unlock()
		writeTestMessagesSSE(w, "ok")
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	stateStore := newMemoryCompactionStateStore()
	threadID := cloudharness.ThreadID("sess-prune-persist")
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-1", SessionUUID: string(threadID)}},
		CodeSession: db.CodeSession{ExternalID: "cs_prune_persist", Model: "test"},
	}
	cfg := modelConfig{
		id:              "test",
		prompt:          "Work.",
		maxOutputTokens: 8192,
		contextWindow:   128_000,
	}

	oldHugeText := "OLD_HEAD_" + strings.Repeat("A", 260_000) + "_OLD_TAIL"
	step1History := []cloudharness.Message{
		cloudharness.NewUserMessage("read huge log", nil), cloudharness.NewAssistantMessage([]cloudharness.
			AssistantBlock{cloudharness.ToolCallAssistantBlock(cloudharness.ToolCall{ID: "call_old", Name: "Bash", Arguments: `{"command":"cat huge.log"}`})}),

		cloudharness.ToolResult{CallID: "call_old", Text: oldHugeText}, cloudharness.TextAssistantMessage("seen"), cloudharness.NewUserMessage("what failed?", nil),
	}
	step1Seqs := []int64{1, 2, 3, 4, 5}

	worker1, starter1Base := newDirectTestWorker(server.URL)
	starter1 := &recordingCompactionStarter{recordingTurnStarter: starter1Base}
	worker1.turnStarter = starter1

	step1, err := worker1.newStepExecution(t.Context(), stepParams{
		claim:          claim,
		model:          cfg,
		offloadStore:   stateStore,
		toolPruneStore: stateStore,
		loadedSeqs:     step1Seqs, loadedIDs: []string{"user", "assistant", "old-result", "reply", "followup"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, committed, err := worker1.runModelStep(t.Context(), modelStepRequest{
		step:    step1,
		claim:   claim,
		config:  cfg,
		history: step1History,
		inputs:  []cloudharness.StepInput{{DedupID: "evt_1", Message: cloudharness.InputMessage{GroupID: threadID, Content: cloudharness.NewUserMessage("what failed?", nil)}}},
	})
	if err != nil || !committed {
		t.Fatalf("step 1 runModelStep = (committed=%t, err=%v)", committed, err)
	}
	if step1History[2].(cloudharness.ToolResult).Text != oldHugeText {
		t.Fatal("step 1 mutated original in-memory history")
	}

	persisted := stateStore.prunesFor(threadID)
	if len(persisted) != 1 || persisted[0].EntrySeq != 3 || persisted[0].CallID != "call_old" ||
		persisted[0].HeadChars != pruner.DefaultHeadChars || persisted[0].TailChars != pruner.DefaultTailChars {
		t.Fatalf("persisted tool prunes = %+v", persisted)
	}
	compEvents := starter1.compactedEvents()
	if len(compEvents) != 1 || compEvents[0].compactionID != "prune:sess-prune-persist:3" || compEvents[0].preCompactionTokens <= 0 {
		t.Fatalf("step 1 compacted events = %+v", compEvents)
	}
	stateStore.setAnchor(threadID, step1.currentTokenAnchor(threadID))

	worker2, starter2Base := newDirectTestWorker(server.URL)
	starter2 := &recordingCompactionStarter{recordingTurnStarter: starter2Base}
	worker2.turnStarter = starter2

	newLargeText := "NEW_HEAD_" + strings.Repeat("B", 12_000) + "_NEW_MIDDLE_MARKER_" + strings.Repeat("C", 4_000) + "_NEW_TAIL"
	meter, replacement, pairErr := cloudharness.ToolPrunePair(persisted[0], cloudharness.ToolResult{CallID: "call_old", Text: oldHugeText}, 65000)
	if pairErr != nil {
		t.Fatal(pairErr)
	}
	meter.Seq, replacement.Seq = 4, 5
	rawStep2Entries := []cloudharness.SequencedEntry{
		{Seq: 1, Kind: cloudharness.EntryKindMessage, Message: cloudharness.NewUserMessage("read huge log", nil)},
		{Seq: 2, Kind: cloudharness.EntryKindMessage, Message: cloudharness.NewAssistantMessage([]cloudharness.
			AssistantBlock{cloudharness.ToolCallAssistantBlock(cloudharness.ToolCall{ID: "call_old", Name: "Bash", Arguments: `{"command":"cat huge.log"}`})}),
		},
		{Seq: 3, ID: "old-result", Kind: cloudharness.EntryKindMessage, Message: cloudharness.ToolResult{CallID: "call_old", Text: oldHugeText}},
		meter, replacement,
		{Seq: 6, Kind: cloudharness.EntryKindMessage, Message: cloudharness.TextAssistantMessage("seen")},
		{Seq: 7, Kind: cloudharness.EntryKindMessage, Message: cloudharness.NewUserMessage("what failed?", nil)},
		{Seq: 8, Kind: cloudharness.EntryKindMessage, Message: cloudharness.NewAssistantMessage([]cloudharness.
			AssistantBlock{cloudharness.ToolCallAssistantBlock(cloudharness.ToolCall{ID: "call_new", Name: "Bash", Arguments: `{"command":"cat detail.log"}`})}),
		},
		{Seq: 9, Kind: cloudharness.EntryKindMessage, Message: cloudharness.ToolResult{CallID: "call_new", Text: newLargeText}},
	}
	foldedStep2, err := cloudharness.FoldSurface(rawStep2Entries)
	if err != nil {
		t.Fatal(err)
	}
	step2History := foldedStep2.Messages
	step2Seqs := foldedStep2.EntrySeqs
	step2, err := worker2.newStepExecution(t.Context(), stepParams{
		claim:          claim,
		model:          cfg,
		offloadStore:   stateStore,
		toolPruneStore: stateStore,
		loadedSeqs:     step2Seqs,
		stepStateStore: stateStore,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, committed, err = worker2.runModelStep(t.Context(), modelStepRequest{
		step:    step2,
		claim:   claim,
		config:  cfg,
		history: step2History,
		inputs:  []cloudharness.StepInput{{DedupID: "evt_2", Message: cloudharness.InputMessage{GroupID: threadID, Content: cloudharness.NewUserMessage("continue", nil)}}},
	})
	if err != nil || !committed {
		t.Fatalf("step 2 runModelStep = (committed=%t, err=%v)", committed, err)
	}

	mu.Lock()
	body2 := capturedBodies[1]
	mu.Unlock()
	if !strings.Contains(body2, "tool result middle pruned") {
		t.Fatal("step 2 did not replay persisted prune for call_old")
	}
	if !strings.Contains(body2, "_NEW_MIDDLE_MARKER_") {
		t.Fatal("step 2 prematurely pruned newly produced large tool result call_new")
	}
	if stateStore.recordCalls != 1 {
		t.Fatalf("step 2 should not re-persist tool prunes: recordCalls = %d, want 1", stateStore.recordCalls)
	}
	if len(starter2.compactedEvents()) != 0 {
		t.Fatalf("step 2 should not emit duplicate compacted event: %+v", starter2.compactedEvents())
	}
}

func TestToolPruneAndSummaryCoalesceNotificationAndRetainTailPrunes(t *testing.T) {
	var summaryCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Messages []json.RawMessage `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		rawMsgs, _ := json.Marshal(payload.Messages)
		if strings.Contains(string(rawMsgs), "CONTEXT CHECKPOINT COMPACTION") {
			summaryCalls.Add(1)
			writeTestMessagesSSE(w, "Summary covering early turns.")
			return
		}
		writeTestMessagesSSE(w, "final answer")
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	worker, baseStarter := newDirectTestWorker(server.URL)
	compStarter := &recordingCompactionStarter{recordingTurnStarter: baseStarter}
	worker.turnStarter = compStarter

	stateStore := newMemoryCompactionStateStore()

	threadID := cloudharness.ThreadID("sess-coalesce")
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-coalesce", SessionUUID: string(threadID)}},
		CodeSession: db.CodeSession{ExternalID: "cs_coalesce", Model: "test"},
	}
	cfg := modelConfig{
		id:              "test",
		prompt:          "System.",
		maxOutputTokens: 8192,
		contextWindow:   128_000,
	}

	history := []cloudharness.Message{
		cloudharness.NewUserMessage(strings.Repeat("history block one ", 7000), nil), cloudharness.NewAssistantMessage([]cloudharness.
			AssistantBlock{cloudharness.ToolCallAssistantBlock(cloudharness.ToolCall{ID: "call_early", Name: "Bash", Arguments: "{}"})}),

		cloudharness.ToolResult{CallID: "call_early", Text: strings.Repeat("E", 20_000)}, cloudharness.TextAssistantMessage(strings.Repeat("analysis block ", 7000)), cloudharness.NewUserMessage(strings.Repeat("history block two ", 7000), nil), cloudharness.TextAssistantMessage(strings.Repeat("analysis two ", 7000)), cloudharness.NewAssistantMessage([]cloudharness.
			AssistantBlock{cloudharness.ToolCallAssistantBlock(cloudharness.ToolCall{ID: "call_tail", Name: "Bash", Arguments: "{}"})}),

		cloudharness.ToolResult{CallID: "call_tail", Text: strings.Repeat("T", 20_000)},
		cloudharness.NewUserMessage("final question", nil),
	}
	loadedSeqs := []int64{1, 2, 3, 4, 5, 6, 7, 8, 9}

	step, err := worker.newStepExecution(t.Context(), stepParams{
		claim:          claim,
		model:          cfg,
		offloadStore:   stateStore,
		toolPruneStore: stateStore,
		loadedSeqs:     loadedSeqs,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, committed, err := worker.runModelStep(t.Context(), modelStepRequest{
		step:    step,
		claim:   claim,
		config:  cfg,
		history: history,
		inputs:  []cloudharness.StepInput{{DedupID: "evt_c", Message: cloudharness.InputMessage{GroupID: threadID, Content: cloudharness.NewUserMessage("final question", nil)}}},
	})
	if err != nil || !committed {
		t.Fatalf("coalesced runModelStep = (committed=%t, err=%v)", committed, err)
	}
	if summaryCalls.Load() == 0 {
		t.Fatal("expected summarization after pruning failed to clear pressure")
	}
	savedSummaries := compStarter.summaries
	if len(savedSummaries) != 1 {
		t.Fatalf("saved summaries = %+v, want 1", savedSummaries)
	}
	upToSeq := savedSummaries[0].UpToSeq

	compEvents := compStarter.compactedEvents()
	if len(compEvents) != 1 || strings.HasPrefix(compEvents[0].compactionID, "prune:") || compEvents[0].preCompactionTokens <= 0 {
		t.Fatalf("expected single coalesced summary compacted event, got %+v", compEvents)
	}
	retainedPrunes := savedSummaries[0].RetainedToolPrunes
	for _, item := range retainedPrunes {
		if item.EntrySeq <= upToSeq {
			t.Fatalf("stale prune seq %d <= summary upToSeq %d was included", item.EntrySeq, upToSeq)
		}
	}
	if upToSeq < 8 {
		if len(retainedPrunes) != 1 || retainedPrunes[0].EntrySeq != 8 || retainedPrunes[0].CallID != "call_tail" {
			t.Fatalf("expected retained tail prune seq=8, got %+v (upToSeq=%d)", retainedPrunes, upToSeq)
		}
	}
}

func TestToolPruneKeepsRootAndChildThreadsIndependent(t *testing.T) {
	rootMeter, rootResult, pairErr := cloudharness.ToolPrunePair(cloudharness.ToolPruneTarget{EntrySeq: 2, MessageID: "root-result", Marker: pruner.Marker, PrunerVersion: cloudharness.CurrentToolPruneVersion, CallID: "call_root", HeadChars: 4, TailChars: 3}, cloudharness.ToolResult{CallID: "call_root", Text: strings.Repeat("R", 120)}, 30)
	if pairErr != nil {
		t.Fatal(pairErr)
	}
	rootMeter.Seq, rootResult.Seq = 3, 4
	rootFolded, err := cloudharness.FoldSurface([]cloudharness.SequencedEntry{
		{Seq: 1, Kind: cloudharness.EntryKindMessage, Message: cloudharness.NewUserMessage("root", nil)},
		{Seq: 2, ID: "root-result", Kind: cloudharness.EntryKindMessage, Message: cloudharness.ToolResult{CallID: "call_root", Text: strings.Repeat("R", 120)}},
		rootMeter, rootResult,
	})
	if err != nil {
		t.Fatal(err)
	}
	childMeter, childResult, pairErr := cloudharness.ToolPrunePair(cloudharness.ToolPruneTarget{EntrySeq: 2, MessageID: "child-result", Marker: pruner.Marker, PrunerVersion: cloudharness.CurrentToolPruneVersion, CallID: "call_child", HeadChars: 6, TailChars: 2}, cloudharness.ToolResult{CallID: "call_child", Text: strings.Repeat("C", 120)}, 30)
	if pairErr != nil {
		t.Fatal(pairErr)
	}
	childMeter.Seq, childResult.Seq = 3, 4
	childFolded, err := cloudharness.FoldSurface([]cloudharness.SequencedEntry{
		{Seq: 1, Kind: cloudharness.EntryKindMessage, Message: cloudharness.NewUserMessage("child", nil)},
		{Seq: 2, ID: "child-result", Kind: cloudharness.EntryKindMessage, Message: cloudharness.ToolResult{CallID: "call_child", Text: strings.Repeat("C", 120)}},
		childMeter, childResult,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := rootFolded.Messages[1].(cloudharness.ToolResult).Text; got != "RRRR"+pruner.Marker+"RRR" {
		t.Fatalf("root projected = %q", got)
	}
	if got := childFolded.Messages[1].(cloudharness.ToolResult).Text; got != "CCCCCC"+pruner.Marker+"CC" {
		t.Fatalf("child projected = %q", got)
	}
}
