package harnessworker

import (
	"fmt"
	"reflect"
	"sync"
	"testing"

	"pgregory.net/rapid"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

func TestThreadPrefixSharedAcrossDeliveries(t *testing.T) {
	w := New(nil, nil, nil)
	writer, reader := *w, *w
	tools := []cloudharness.ToolSchema{{Name: "echo", InputSchema: []byte(`{"type":"object"}`)}}
	writer.recordThreadPrefix("thread", "system", tools)
	tools[0].InputSchema[0] = '!'
	got := reader.threadPrefix("thread")
	if got.system != "system" || len(got.tools) != 1 || string(got.tools[0].InputSchema) != `{"type":"object"}` {
		t.Fatalf("missing or aliased prefix: %+v", got)
	}
	got.tools[0].InputSchema[0] = '!'
	if string(w.threadPrefix("thread").tools[0].InputSchema) != `{"type":"object"}` {
		t.Fatal("read mutated shared schema")
	}
	if other := New(nil, nil, nil); other.threadPrefix("thread").system != "" {
		t.Fatal("cache leaked to another worker")
	}
}

func TestThreadPrefixConcurrentDeliveries(t *testing.T) {
	w := New(nil, nil, nil)
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			delivery := *w
			id := cloudharness.ThreadID(fmt.Sprintf("thread-%d", i))
			for n := range 32 {
				system := fmt.Sprintf("system-%d", n)
				delivery.recordThreadPrefix(id, system, nil)
				if got := w.threadPrefix(id); got.system != system {
					t.Errorf("thread %s: got %q, want %q", id, got.system, system)
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestWorkerThreadPrefixCacheSnapshotEvictionAndDelete(t *testing.T) {
	w := &Worker{threadPrefixes: newThreadPrefixCache(2)}
	toolsA := []cloudharness.ToolSchema{{Name: "bash", Description: "run shell"}}

	w.recordThreadPrefix("t-1", "sys-1", toolsA)
	got := w.threadPrefix("t-1")
	if got.system != "sys-1" || !reflect.DeepEqual(got.tools, toolsA) {
		t.Fatalf("unexpected initial prefix: %+v", got)
	}
	got.tools[0].Name = "mutated"
	if w.threadPrefix("t-1").tools[0].Name != "bash" {
		t.Fatalf("threadPrefix did not defensively clone tools")
	}

	w.recordThreadPrefix("t-1", "sys-2", nil)
	got = w.threadPrefix("t-1")
	if got.system != "sys-2" || len(got.tools) != 0 {
		t.Fatalf("expected full snapshot overwrite clearing tools, got %+v", got)
	}

	w.recordThreadPrefix("t-2", "sys-t2", toolsA)
	_ = w.threadPrefix("t-1")
	w.recordThreadPrefix("t-3", "sys-t3", toolsA)

	if w.threadPrefixes.Len() != 2 {
		t.Fatalf("expected cache bounded to 2 entries, got %d", w.threadPrefixes.Len())
	}
	if got := w.threadPrefix("t-2"); got.system != "" || len(got.tools) != 0 {
		t.Fatalf("expected LRU thread t-2 evicted, got %+v", got)
	}
	if w.threadPrefix("t-1").system != "sys-2" || w.threadPrefix("t-3").system != "sys-t3" {
		t.Fatalf("expected hot threads t-1 and t-3 retained")
	}

	w.threadPrefixes.Remove("t-1")
	if got := w.threadPrefix("t-1"); got.system != "" || len(got.tools) != 0 {
		t.Fatalf("expected deleted thread t-1 empty, got %+v", got)
	}
}

type prefixCacheMachine struct {
	worker   *Worker
	limit    int
	threads  []cloudharness.ThreadID
	expected map[cloudharness.ThreadID]cachedModelPrefix
}

func (m *prefixCacheMachine) init(t *rapid.T) {
	m.limit = rapid.IntRange(1, 5).Draw(t, "limit")
	m.worker = &Worker{threadPrefixes: newThreadPrefixCache(m.limit)}
	m.threads = []cloudharness.ThreadID{"t-0", "t-1", "t-2", "t-3", "t-4", "t-5", "t-6"}
	m.expected = make(map[cloudharness.ThreadID]cachedModelPrefix)
}

func (m *prefixCacheMachine) Record(t *rapid.T) {
	tid := rapid.SampledFrom(m.threads).Draw(t, "tid")
	sys := rapid.SampledFrom([]string{"", "sys-a", "sys-b"}).Draw(t, "sys")
	nTools := rapid.IntRange(0, 3).Draw(t, "n_tools")
	var tools []cloudharness.ToolSchema
	if nTools > 0 {
		tools = make([]cloudharness.ToolSchema, nTools)
		for i := range nTools {
			tools[i] = cloudharness.ToolSchema{Name: fmt.Sprintf("tool-%d", i)}
		}
	}
	m.worker.recordThreadPrefix(tid, sys, tools)
	m.expected[tid] = cachedModelPrefix{system: sys, tools: tools}

	got := m.worker.threadPrefix(tid)
	if got.system != sys || !reflect.DeepEqual(got.tools, tools) {
		t.Fatalf("immediate read mismatch for %s: got %+v, want sys=%q tools=%+v", tid, got, sys, tools)
	}
}

func (m *prefixCacheMachine) Read(t *rapid.T) {
	tid := rapid.SampledFrom(m.threads).Draw(t, "tid")
	got := m.worker.threadPrefix(tid)
	if got.system == "" && len(got.tools) == 0 {
		return
	}
	want, ok := m.expected[tid]
	if !ok || got.system != want.system || !reflect.DeepEqual(got.tools, want.tools) {
		t.Fatalf("stale or mismatched prefix for %s: got %+v, want %+v", tid, got, want)
	}
}

func (m *prefixCacheMachine) Delete(t *rapid.T) {
	tid := rapid.SampledFrom(m.threads).Draw(t, "tid")
	m.worker.threadPrefixes.Remove(tid)
	delete(m.expected, tid)
	got := m.worker.threadPrefix(tid)
	if got.system != "" || len(got.tools) != 0 {
		t.Fatalf("deleted thread %s still returned %+v", tid, got)
	}
}

func (m *prefixCacheMachine) Check(t *rapid.T) {
	cache := m.worker.threadPrefixes
	if cache.Len() > m.limit {
		t.Fatalf("threadPrefixes len %d exceeded limit %d", cache.Len(), m.limit)
	}
	for _, id := range cache.Keys() {
		got, ok := cache.Peek(id)
		want, expected := m.expected[id]
		if !ok || !expected || !reflect.DeepEqual(got, want) {
			t.Fatalf("unexpected prefix for %s: %+v", id, got)
		}
	}
}

func TestPropWorkerThreadPrefixCache(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		m := &prefixCacheMachine{}
		m.init(t)
		t.Repeat(rapid.StateMachineActions(m))
	})
}
