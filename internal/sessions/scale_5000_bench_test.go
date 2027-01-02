package sessions

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func setupStreamHub5000(b testing.TB) (*streamHub, []string, func()) {
	b.Helper()
	hub := newStreamHub()
	sessionIDs := make([]string, 5000)
	subIDs := make([]int64, 5000)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 5000 {
		sid := fmt.Sprintf("sesn_scale_%05d", i)
		sessionIDs[i] = sid
		id, ch := hub.subscribe("ws-scale-1", sid)
		subIDs[i] = id
		wg.Add(1)
		go func(c <-chan streamDelivery) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				case _, ok := <-c:
					if !ok {
						return
					}
				}
			}
		}(ch)
	}
	cleanup := func() {
		close(stop)
		for _, id := range subIDs {
			hub.unsubscribe(id)
		}
		wg.Wait()
	}
	return hub, sessionIDs, cleanup
}

func BenchmarkStreamHubBroadcast5000Sessions(b *testing.B) {
	hub, sessionIDs, cleanup := setupStreamHub5000(b)
	defer cleanup()
	payload := json.RawMessage(`{"type":"agent.message","id":"sevt_bench","content":[{"type":"text","text":"hello world"}]}`)
	b.ReportAllocs()
	b.ResetTimer()
	var counter atomic.Uint64
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			idx := counter.Add(1) % uint64(len(sessionIDs))
			hub.broadcastEvent(sessionStreamEvent{
				ExternalID:        "sevt_bench",
				WorkspaceUUID:     "ws-scale-1",
				SessionExternalID: sessionIDs[idx],
				PrimaryThread:     true,
				EventType:         "agent.message",
				Payload:           payload,
			})
		}
	})
}

func BenchmarkWorkerPreviewConverter5000SessionsDelta(b *testing.B) {
	conv := newWorkerPreviewConverter()
	sessionIDs := make([]string, 5000)
	startPayload := json.RawMessage(`{"type":"stream_event","session_id":"raw","uuid":"","event":{"type":"message_start","message":{"id":"msg_1"}}}`)
	blockPayload := json.RawMessage(`{"type":"stream_event","session_id":"raw","uuid":"","event":{"type":"content_block_start","index":0,"content_block":{"type":"text"}}}`)
	deltaPayload := json.RawMessage(`{"type":"stream_event","session_id":"raw","uuid":"","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"tok"}}}`)
	for i := range 5000 {
		sid := fmt.Sprintf("sesn_prev_%05d", i)
		sessionIDs[i] = sid
		base := codeSessionStreamFanout{
			WorkspaceUUID:     "ws-scale-1",
			SessionExternalID: sid,
			CodeSessionID:     fmt.Sprintf("cses_%05d", i),
			WorkerEpoch:       1,
		}
		base.Payload = startPayload
		conv.convert(base)
		base.Payload = blockPayload
		conv.convert(base)
	}
	b.ReportAllocs()
	b.ResetTimer()
	var counter atomic.Uint64
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			idx := counter.Add(1) % uint64(len(sessionIDs))
			conv.convert(codeSessionStreamFanout{
				WorkspaceUUID:     "ws-scale-1",
				SessionExternalID: sessionIDs[idx],
				CodeSessionID:     fmt.Sprintf("cses_%05d", idx),
				WorkerEpoch:       1,
				Payload:           deltaPayload,
			})
		}
	})
}

func BenchmarkWorkerPreviewResetSession5000(b *testing.B) {
	conv := newWorkerPreviewConverter()
	startPayload := json.RawMessage(`{"type":"stream_event","session_id":"raw","uuid":"u1","event":{"type":"message_start","message":{"id":"msg_1"}}}`)
	for i := range 5000 {
		sid := fmt.Sprintf("sesn_rst_%05d", i)
		conv.convert(codeSessionStreamFanout{
			WorkspaceUUID:     "ws-scale-1",
			SessionExternalID: sid,
			CodeSessionID:     fmt.Sprintf("cses_%05d", i),
			WorkerEpoch:       1,
			Payload:           startPayload,
		})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sid := fmt.Sprintf("sesn_rst_%05d", i%5000)
		conv.resetSession(sid)
	}
}

func BenchmarkWriteSSEAgentMessage(b *testing.B) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	threadID := "sthr_primary_01"
	payload := json.RawMessage(fmt.Sprintf(`{"id":"sevt_01","type":"agent.message","processed_at":%q,"session_thread_id":%q,"content":[{"type":"text","text":"hello world from benchmark"}]}`, formatEventTime(now), threadID))
	event := sessionStreamEvent{
		ExternalID:        "sevt_01",
		WorkspaceUUID:     "ws-1",
		SessionExternalID: "sesn_01",
		ThreadExternalID:  &threadID,
		PrimaryThread:     true,
		EventType:         "agent.message",
		Payload:           payload,
		ProcessedAt:       now,
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := httptest.NewRecorder()
		writeSSE(rec, event, threadID)
	}
}

func BenchmarkWriteSSEPreviewDelta(b *testing.B) {
	payload := json.RawMessage(`{"type":"event_delta","event_id":"sevt_prev_01","delta":{"type":"content_delta","index":0,"content":{"type":"text","text":"hello"}}}`)
	event := sessionStreamEvent{
		ExternalID:        "sevt_prev_01",
		WorkspaceUUID:     "ws-1",
		SessionExternalID: "sesn_01",
		PrimaryThread:     true,
		EventType:         previewEventDelta,
		Payload:           payload,
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := httptest.NewRecorder()
		writeSSE(rec, event, "sthr_primary_01")
	}
}

func TestScale5000InFlightFootprintAndLatency(t *testing.T) {
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	goroutinesBefore := runtime.NumGoroutine()

	hub := newStreamHub()
	conns := make([]*streamConnection, 5000)
	subIDs := make([]int64, 5000)
	channels := make([]<-chan streamDelivery, 5000)
	sessionIDs := make([]string, 5000)
	for i := range 5000 {
		sid := fmt.Sprintf("sesn_mem_%05d", i)
		sessionIDs[i] = sid
		conns[i] = newStreamConnection(fmt.Sprintf("sthr_%05d", i), true, nil)
		subIDs[i], channels[i] = hub.subscribe("ws-mem-1", sid)
	}

	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	heapDelta := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	if heapDelta < 0 {
		heapDelta = 0
	}

	const workers = 16
	const opsPerWorker = 1000
	latencies := make([]time.Duration, workers*opsPerWorker)
	payload := json.RawMessage(`{"type":"agent.message","id":"sevt_lat","content":[{"type":"text","text":"hi"}]}`)
	started := time.Now()
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			base := worker * opsPerWorker
			for i := range opsPerWorker {
				t0 := time.Now()
				hub.broadcastEvent(sessionStreamEvent{
					ExternalID:        "sevt_lat",
					WorkspaceUUID:     "ws-mem-1",
					SessionExternalID: sessionIDs[(base+i)%len(sessionIDs)],
					PrimaryThread:     true,
					EventType:         "agent.message",
					Payload:           payload,
				})
				latencies[base+i] = time.Since(t0)
			}
		}(w)
	}
	wg.Wait()
	elapsed := time.Since(started)
	slices.Sort(latencies)
	p50 := latencies[len(latencies)*50/100]
	p95 := latencies[len(latencies)*95/100]
	p99 := latencies[len(latencies)*99/100]
	opsPerSec := float64(len(latencies)) / elapsed.Seconds()

	for _, id := range subIDs {
		hub.unsubscribe(id)
	}
	runtime.KeepAlive(channels)
	runtime.KeepAlive(conns)

	t.Logf("SCALE_5000_INPROCESS: heap_delta_bytes=%d heap_bytes_per_session=%d goroutines_before=%d broadcast_ops=%d throughput_ops_s=%.1f p50=%s p95=%s p99=%s",
		heapDelta, heapDelta/5000, goroutinesBefore, len(latencies), opsPerSec, p50, p95, p99)
}

func TestShardedHubAndPreviewCleanupAcross50000ShortLivedSessions(t *testing.T) {
	hub := newStreamHub()
	conv := newWorkerPreviewConverter()
	startPayload := json.RawMessage(`{"type":"stream_event","session_id":"raw","uuid":"u-start","event":{"type":"message_start","message":{"id":"msg_1"}}}`)
	blockPayload := json.RawMessage(`{"type":"stream_event","session_id":"raw","uuid":"u-block","event":{"type":"content_block_start","index":0,"content_block":{"type":"text"}}}`)
	deltaPayload := json.RawMessage(`{"type":"stream_event","session_id":"raw","uuid":"u-delta","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}}`)
	for i := range 50000 {
		sid := fmt.Sprintf("sesn_churn_%05d", i)
		id, _ := hub.subscribe("ws-1", sid)
		base := codeSessionStreamFanout{WorkspaceUUID: "ws-1", SessionExternalID: sid, CodeSessionID: fmt.Sprintf("cses_%05d", i), WorkerEpoch: 1}
		base.Payload = startPayload
		conv.convert(base)
		base.Payload = blockPayload
		if ev, ok := conv.convert(base); ok {
			hub.broadcastEvent(ev)
		}
		base.Payload = deltaPayload
		if ev, ok := conv.convert(base); ok {
			hub.broadcastEvent(ev)
		}
		conv.resetSession(sid)
		hub.unsubscribe(id)
	}
	for i := range hub.shards {
		if len(hub.shards[i].byID) != 0 || len(hub.shards[i].bySessionID) != 0 {
			t.Fatalf("streamHub shard %d leaked entries: byID=%d bySessionID=%d", i, len(hub.shards[i].byID), len(hub.shards[i].bySessionID))
		}
	}
	for i := range conv.shards {
		s := &conv.shards[i]
		if len(s.sessionScopes) != 0 || len(s.sessionSeen) != 0 || s.states.Len() != 0 || s.seen.Len() != 0 {
			t.Fatalf("preview shard %d leaked entries: scopes=%d seenIdx=%d states=%d seen=%d", i, len(s.sessionScopes), len(s.sessionSeen), s.states.Len(), s.seen.Len())
		}
	}
}

func TestStreamHubAndPreviewConcurrentRace(t *testing.T) {
	hub := newStreamHub()
	conv := newWorkerPreviewConverter()
	startPayload := json.RawMessage(`{"type":"stream_event","session_id":"raw","event":{"type":"message_start","message":{"id":"msg_1"}}}`)
	blockPayload := json.RawMessage(`{"type":"stream_event","session_id":"raw","event":{"type":"content_block_start","index":0,"content_block":{"type":"text"}}}`)
	deltaPayload := json.RawMessage(`{"type":"stream_event","session_id":"raw","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}}`)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 200 {
				sid := fmt.Sprintf("sesn_race_%02d", (worker+i)%16)
				id, _ := hub.subscribe("ws-1", sid)
				base := codeSessionStreamFanout{WorkspaceUUID: "ws-1", SessionExternalID: sid, CodeSessionID: "cses_race", WorkerEpoch: int64(worker + 1)}
				base.Payload = startPayload
				conv.convert(base)
				base.Payload = blockPayload
				if ev, ok := conv.convert(base); ok {
					hub.broadcastEvent(ev)
				}
				base.Payload = deltaPayload
				if ev, ok := conv.convert(base); ok {
					hub.broadcastEvent(ev)
				}
				if i%5 == 0 {
					hub.resetSession(sid)
					conv.resetSession(sid)
				}
				hub.unsubscribe(id)
			}
		}(g)
	}
	wg.Wait()
}

func TestEventPayloadForResponseFallsBackOnNonStringHeader(t *testing.T) {
	now := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	raw := json.RawMessage(`{"id":"sevt_1","type":"agent.message","created_at":"2027-01-02T00:00:00Z","processed_at":123}`)
	got := eventPayloadForResponse(raw, now, "sthr_1")
	var parsed map[string]any
	if err := json.Unmarshal(got, &parsed); err != nil {
		t.Fatalf("unmarshal response payload: %v", err)
	}
	if _, hasCreatedAt := parsed["created_at"]; hasCreatedAt {
		t.Fatalf("created_at was not stripped: %s", string(got))
	}
	if parsed["processed_at"] != formatEventTime(now) {
		t.Fatalf("processed_at = %#v, want %q", parsed["processed_at"], formatEventTime(now))
	}
	if parsed["session_thread_id"] != "sthr_1" {
		t.Fatalf("session_thread_id = %#v, want sthr_1", parsed["session_thread_id"])
	}
}
