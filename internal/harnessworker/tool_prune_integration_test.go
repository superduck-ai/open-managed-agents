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
	imageOffloads map[cloudharness.ThreadID][]db.HarnessImageOffloadTarget
	toolPrunes    map[cloudharness.ThreadID][]db.HarnessToolPruneTarget
	tokenAnchors  map[cloudharness.ThreadID]*db.HarnessTokenAnchor
	recordCalls   int
}

func newMemoryCompactionStateStore() *memoryCompactionStateStore {
	return &memoryCompactionStateStore{
		imageOffloads: make(map[cloudharness.ThreadID][]db.HarnessImageOffloadTarget),
		toolPrunes:    make(map[cloudharness.ThreadID][]db.HarnessToolPruneTarget),
		tokenAnchors:  make(map[cloudharness.ThreadID]*db.HarnessTokenAnchor),
	}
}

func (s *memoryCompactionStateStore) GetStepState(_ context.Context, threadID cloudharness.ThreadID) (db.HarnessStepState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := db.HarnessStepState{
		ImageOffloads: slices.Clone(s.imageOffloads[threadID]),
		ToolPrunes:    slices.Clone(s.toolPrunes[threadID]),
	}
	if anchor := s.tokenAnchors[threadID]; anchor != nil {
		copied := *anchor
		out.TokenAnchor = &copied
	}
	return out, nil
}

func (s *memoryCompactionStateStore) GetImageOffloads(_ context.Context, threadID cloudharness.ThreadID) ([]db.HarnessImageOffloadTarget, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.imageOffloads[threadID]), nil
}

func (s *memoryCompactionStateStore) RecordImageOffloads(_ context.Context, threadID cloudharness.ThreadID, targets []db.HarnessImageOffloadTarget) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.imageOffloads[threadID] = append(s.imageOffloads[threadID], targets...)
	return nil
}

func (s *memoryCompactionStateStore) PruneImageOffloadsUpTo(_ context.Context, threadID cloudharness.ThreadID, upToSeq int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.imageOffloads[threadID] = slices.DeleteFunc(s.imageOffloads[threadID], func(target db.HarnessImageOffloadTarget) bool {
		return target.MessageSeq <= upToSeq
	})
	return nil
}

func (s *memoryCompactionStateStore) RecordToolPrunes(_ context.Context, threadID cloudharness.ThreadID, targets []db.HarnessToolPruneTarget) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordCalls++
	existing := s.toolPrunes[threadID]
	bySeq := make(map[int64]db.HarnessToolPruneTarget, len(existing)+len(targets))
	for _, t := range existing {
		bySeq[t.MessageSeq] = t
	}
	for _, t := range targets {
		if _, ok := bySeq[t.MessageSeq]; !ok {
			bySeq[t.MessageSeq] = t
		}
	}
	seqs := make([]int64, 0, len(bySeq))
	for seq := range bySeq {
		seqs = append(seqs, seq)
	}
	slices.Sort(seqs)
	merged := make([]db.HarnessToolPruneTarget, 0, len(seqs))
	for _, seq := range seqs {
		merged = append(merged, bySeq[seq])
	}
	s.toolPrunes[threadID] = merged
	return nil
}

func (s *memoryCompactionStateStore) ApplyCompactionProjections(_ context.Context, threadID cloudharness.ThreadID, addedToolPrunes []db.HarnessToolPruneTarget, upToSeq int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.imageOffloads[threadID] = slices.DeleteFunc(s.imageOffloads[threadID], func(target db.HarnessImageOffloadTarget) bool {
		return target.MessageSeq <= upToSeq
	})
	bySeq := make(map[int64]db.HarnessToolPruneTarget, len(s.toolPrunes[threadID])+len(addedToolPrunes))
	for _, t := range s.toolPrunes[threadID] {
		if t.MessageSeq > upToSeq {
			bySeq[t.MessageSeq] = t
		}
	}
	for _, t := range addedToolPrunes {
		if t.MessageSeq > upToSeq {
			if _, ok := bySeq[t.MessageSeq]; !ok {
				bySeq[t.MessageSeq] = t
			}
		}
	}
	seqs := make([]int64, 0, len(bySeq))
	for seq := range bySeq {
		seqs = append(seqs, seq)
	}
	slices.Sort(seqs)
	merged := make([]db.HarnessToolPruneTarget, 0, len(seqs))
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

func (s *memoryCompactionStateStore) prunesFor(threadID cloudharness.ThreadID) []db.HarnessToolPruneTarget {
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
		cloudharness.UserMessage{Text: "read huge log"},
		cloudharness.AssistantMessage{Calls: []cloudharness.ToolCall{{ID: "call_old", Name: "Bash", Arguments: `{"command":"cat huge.log"}`}}},
		cloudharness.ToolResult{CallID: "call_old", Text: oldHugeText},
		cloudharness.AssistantMessage{Text: "seen"},
		cloudharness.UserMessage{Text: "what failed?"},
	}
	step1Seqs := []int64{1, 2, 3, 4, 5}

	worker1, starter1Base := newDirectTestWorker(server.URL)
	starter1 := &recordingCompactionStarter{recordingTurnStarter: starter1Base}
	worker1.turnStarter = starter1

	step1Ctx := withStepScope(t.Context(), stepScope{
		claim:          claim,
		model:          cfg,
		offloadStore:   stateStore,
		toolPruneStore: stateStore,
		loadedSeqs:     step1Seqs,
	})
	_, committed, err := worker1.runModelStep(step1Ctx, modelStepRequest{
		claim:   claim,
		config:  cfg,
		history: step1History,
		inputs:  []cloudharness.StepInput{{DedupID: "evt_1", Message: cloudharness.InputMessage{GroupID: threadID, Content: cloudharness.UserMessage{Text: "what failed?"}}}},
	})
	if err != nil || !committed {
		t.Fatalf("step 1 runModelStep = (committed=%t, err=%v)", committed, err)
	}
	if step1History[2].(cloudharness.ToolResult).Text != oldHugeText {
		t.Fatal("step 1 mutated original in-memory history")
	}

	persisted := stateStore.prunesFor(threadID)
	if len(persisted) != 1 || persisted[0].MessageSeq != 3 || persisted[0].CallID != "call_old" ||
		persisted[0].HeadChars != pruner.DefaultHeadChars || persisted[0].TailChars != pruner.DefaultTailChars {
		t.Fatalf("persisted tool prunes = %+v", persisted)
	}
	compEvents := starter1.compactedEvents()
	if len(compEvents) != 1 || compEvents[0].compactionID != "prune:sess-prune-persist:3" || compEvents[0].preCompactionTokens <= 0 {
		t.Fatalf("step 1 compacted events = %+v", compEvents)
	}
	stateStore.setAnchor(threadID, worker1.currentTokenAnchor(threadID))

	worker2, starter2Base := newDirectTestWorker(server.URL)
	starter2 := &recordingCompactionStarter{recordingTurnStarter: starter2Base}
	worker2.turnStarter = starter2

	newLargeText := "NEW_HEAD_" + strings.Repeat("B", 12_000) + "_NEW_MIDDLE_MARKER_" + strings.Repeat("C", 4_000) + "_NEW_TAIL"
	step2History := []cloudharness.Message{
		cloudharness.UserMessage{Text: "read huge log"},
		cloudharness.AssistantMessage{Calls: []cloudharness.ToolCall{{ID: "call_old", Name: "Bash", Arguments: `{"command":"cat huge.log"}`}}},
		cloudharness.ToolResult{CallID: "call_old", Text: oldHugeText},
		cloudharness.AssistantMessage{Text: "seen"},
		cloudharness.UserMessage{Text: "what failed?"},
		cloudharness.AssistantMessage{Calls: []cloudharness.ToolCall{{ID: "call_new", Name: "Bash", Arguments: `{"command":"cat detail.log"}`}}},
		cloudharness.ToolResult{CallID: "call_new", Text: newLargeText},
	}
	step2Seqs := []int64{1, 2, 3, 4, 5, 6, 7}
	worker2.hydrateStepState(t.Context(), stateStore, threadID, nil, step2Seqs)

	step2Ctx := withStepScope(t.Context(), stepScope{
		claim:          claim,
		model:          cfg,
		offloadStore:   stateStore,
		toolPruneStore: stateStore,
		loadedSeqs:     step2Seqs,
	})
	_, committed, err = worker2.runModelStep(step2Ctx, modelStepRequest{
		claim:   claim,
		config:  cfg,
		history: step2History,
		inputs:  []cloudharness.StepInput{{DedupID: "evt_2", Message: cloudharness.InputMessage{GroupID: threadID, Content: cloudharness.UserMessage{Text: "continue"}}}},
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
	summaryStore := &recordingSummaryStore{}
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
		cloudharness.UserMessage{Text: strings.Repeat("history block one ", 7000)},
		cloudharness.AssistantMessage{Calls: []cloudharness.ToolCall{{ID: "call_early", Name: "Bash", Arguments: "{}"}}},
		cloudharness.ToolResult{CallID: "call_early", Text: strings.Repeat("E", 20_000)},
		cloudharness.AssistantMessage{Text: strings.Repeat("analysis block ", 7000)},
		cloudharness.UserMessage{Text: strings.Repeat("history block two ", 7000)},
		cloudharness.AssistantMessage{Text: strings.Repeat("analysis two ", 7000)},
		cloudharness.AssistantMessage{Calls: []cloudharness.ToolCall{{ID: "call_tail", Name: "Bash", Arguments: "{}"}}},
		cloudharness.ToolResult{CallID: "call_tail", Text: strings.Repeat("T", 20_000)},
		cloudharness.UserMessage{Text: "final question"},
	}
	loadedSeqs := []int64{1, 2, 3, 4, 5, 6, 7, 8, 9}

	stepCtx := withStepScope(t.Context(), stepScope{
		claim:          claim,
		model:          cfg,
		summaryStore:   summaryStore,
		offloadStore:   stateStore,
		toolPruneStore: stateStore,
		loadedSeqs:     loadedSeqs,
	})
	_, committed, err := worker.runModelStep(stepCtx, modelStepRequest{
		claim:   claim,
		config:  cfg,
		history: history,
		inputs:  []cloudharness.StepInput{{DedupID: "evt_c", Message: cloudharness.InputMessage{GroupID: threadID, Content: cloudharness.UserMessage{Text: "final question"}}}},
	})
	if err != nil || !committed {
		t.Fatalf("coalesced runModelStep = (committed=%t, err=%v)", committed, err)
	}
	if summaryCalls.Load() == 0 {
		t.Fatal("expected summarization after pruning failed to clear pressure")
	}
	savedSummaries := summaryStore.snapshot()
	if len(savedSummaries) != 1 {
		t.Fatalf("saved summaries = %+v, want 1", savedSummaries)
	}
	upToSeq := savedSummaries[0].upToSeq

	compEvents := compStarter.compactedEvents()
	if len(compEvents) != 1 || strings.HasPrefix(compEvents[0].compactionID, "prune:") || compEvents[0].preCompactionTokens <= 0 {
		t.Fatalf("expected single coalesced summary compacted event, got %+v", compEvents)
	}
	remainingPrunes := stateStore.prunesFor(threadID)
	for _, item := range remainingPrunes {
		if item.MessageSeq <= upToSeq {
			t.Fatalf("stale prune seq %d <= summary upToSeq %d was not cleaned", item.MessageSeq, upToSeq)
		}
	}
	if upToSeq < 8 {
		if len(remainingPrunes) != 1 || remainingPrunes[0].MessageSeq != 8 || remainingPrunes[0].CallID != "call_tail" {
			t.Fatalf("expected retained tail prune seq=8, got %+v (upToSeq=%d)", remainingPrunes, upToSeq)
		}
	}
}

func TestToolPruneKeepsRootAndChildThreadsIndependent(t *testing.T) {
	worker := New(nil, nil, nil)
	pipeline, err := worker.stepPipeline()
	if err != nil {
		t.Fatal(err)
	}
	stateStore := newMemoryCompactionStateStore()
	rootID := cloudharness.ThreadID("root-thread")
	childID := cloudharness.ThreadID("child-thread")

	if err := stateStore.RecordToolPrunes(t.Context(), rootID, []db.HarnessToolPruneTarget{
		{MessageSeq: 2, CallID: "call_root", HeadChars: 4, TailChars: 3},
	}); err != nil {
		t.Fatal(err)
	}
	if err := stateStore.RecordToolPrunes(t.Context(), childID, []db.HarnessToolPruneTarget{
		{MessageSeq: 2, CallID: "call_child", HeadChars: 6, TailChars: 2},
	}); err != nil {
		t.Fatal(err)
	}

	worker.hydrateCompactionProjections(t.Context(), stateStore, rootID, nil, []int64{1, 2})
	worker.hydrateCompactionProjections(t.Context(), stateStore, childID, nil, []int64{1, 2})

	rootProjected, err := pipeline.ProjectHistory(t.Context(), cloudharness.HistoryProjectionInput{ThreadID: rootID, Compaction: true}, []cloudharness.Message{
		cloudharness.UserMessage{Text: "root"},
		cloudharness.ToolResult{CallID: "call_root", Text: strings.Repeat("R", 120)},
	})
	if err != nil {
		t.Fatal(err)
	}
	childProjected, err := pipeline.ProjectHistory(t.Context(), cloudharness.HistoryProjectionInput{ThreadID: childID, Compaction: true}, []cloudharness.Message{
		cloudharness.UserMessage{Text: "child"},
		cloudharness.ToolResult{CallID: "call_child", Text: strings.Repeat("C", 120)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := rootProjected[1].(cloudharness.ToolResult).Text; got != "RRRR"+pruner.Marker+"RRR" {
		t.Fatalf("root projected = %q", got)
	}
	if got := childProjected[1].(cloudharness.ToolResult).Text; got != "CCCCCC"+pruner.Marker+"CC" {
		t.Fatalf("child projected = %q", got)
	}

	worker.resetToolPrune(rootID)
	rootAfterReset, err := pipeline.ProjectHistory(t.Context(), cloudharness.HistoryProjectionInput{ThreadID: rootID, Compaction: true}, []cloudharness.Message{
		cloudharness.UserMessage{Text: "root"},
		cloudharness.ToolResult{CallID: "call_root", Text: strings.Repeat("R", 120)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := rootAfterReset[1].(cloudharness.ToolResult).Text; got != strings.Repeat("R", 120) {
		t.Fatalf("root should be unpruned after reset, got %q", got)
	}
	childStillProjected, err := pipeline.ProjectHistory(t.Context(), cloudharness.HistoryProjectionInput{ThreadID: childID, Compaction: true}, []cloudharness.Message{
		cloudharness.UserMessage{Text: "child"},
		cloudharness.ToolResult{CallID: "call_child", Text: strings.Repeat("C", 120)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := childStillProjected[1].(cloudharness.ToolResult).Text; got != "CCCCCC"+pruner.Marker+"CC" {
		t.Fatalf("resetting root must not affect child projection, got %q", got)
	}
}
