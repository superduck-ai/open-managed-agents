package messages

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry/telemetrytest"
)

func TestPromptSnapshotLimits(t *testing.T) {
	h := newPromptHistory()
	for body, want := range map[string]string{
		`{}`: "unavailable", `{"messages":{}}`: "unavailable", `{"messages":[1]}`: "unavailable",
		strings.Repeat(" ", maxPromptBytes+1):                               "oversize",
		`{"messages":[` + strings.Repeat("{},", maxPromptMessages) + `{}]}`: "oversize",
	} {
		if s, got := h.snapshot([]byte(body), "messages", "m"); s != nil || got != want {
			t.Fatalf("skip = %q, want %q", got, want)
		}
	}
}

func TestPromptChanges(t *testing.T) {
	h := newPromptHistory()
	snapshot := func(body string) *promptSnapshot {
		t.Helper()
		raw := []byte(body)
		s, err := h.snapshot(raw, "messages", "p/m")
		if err != "" || string(raw) != body {
			t.Fatalf("snapshot failure %s", err)
		}
		return s
	}
	const base = `{"model":"m","system":"sys","tools":[],"messages":[{"role":"user","content":[{"type":"text","text":"secret"}]}]}`
	prev := snapshot(base)
	moved := strings.Replace(base, `"text":"secret"`, `"text":"secret","cache_control":{"type":"ephemeral"}`, 1)
	appended := strings.TrimSuffix(base, "]}") + `,{"role":"assistant","content":"ok"}]}`
	for change, body := range map[string]string{
		"model":     strings.Replace(base, `"m"`, `"other"`, 1),
		"cache_key": `{"prompt_cache_key":"abc",` + base[1:],
		"system":    strings.Replace(base, `"sys"`, `"other"`, 1),
		"tools":     strings.Replace(base, "[]", "[{}]", 1),
		"message":   strings.Replace(base, "secret", "other", 1),
		"truncate":  `{"model":"m","system":"sys","tools":[],"messages":[]}`,
		"metadata":  moved, "same": base, "append": appended,
	} {
		if d := comparePrompts(prev, snapshot(body)); d.change != change {
			t.Errorf("want %s got %+v", change, d)
		}
	}
	if d := comparePrompts(snapshot(moved), snapshot(appended)); d.change != "append" || d.common != 1 || d.wireCommon != 0 {
		t.Fatalf("moving marker %+v", d)
	}
	nested := `{"messages":[{"role":"private","content":[{"type":"tool_use","input":{"cache_control":1}}]}]}`
	a := snapshot(nested)
	if a.messages[0].role != "other" || comparePrompts(a, snapshot(strings.Replace(nested, "1", "2", 1))).change != "message" {
		t.Fatal("nested tool input lost or role leaked")
	}
}

func TestPromptHistoryIsolation(t *testing.T) {
	h := newPromptHistory()
	key := promptScope{thread: "a", phase: "main"}
	snap := func(i int64) *promptSnapshot { return &promptSnapshot{started: time.Unix(i, 0)} }
	first := snap(2)
	if h.exchange(key, first, true) != nil || h.exchange(key, snap(1), true) != nil || h.exchange(key, snap(3), false) != first || h.exchange(key, snap(4), false) != first {
		t.Fatal("failed or late request overwrote baseline")
	}
	for _, other := range []promptScope{{thread: "b", phase: "main"}, {thread: "a", phase: "compaction"}, {organization: "b", thread: "a", phase: "main"}} {
		if h.exchange(other, snap(5), true) != nil {
			t.Fatal("shared across scopes")
		}
	}
}

func TestPromptCacheUsage(t *testing.T) {
	var zero, one, negative, maxValue int64 = 0, 1, -1, math.MaxInt64
	for _, u := range []tokenUsage{{Input: &one}, {Input: &zero, CacheRead: &zero}, {Input: &negative, CacheRead: &one}, {Input: &maxValue, CacheRead: &one}, {Input: &maxValue, CacheRead: &zero, CacheCreation: &one}} {
		if _, ok := u.cacheTotal(); ok {
			t.Fatal("invalid usage counted")
		}
	}
	if total, ok := (tokenUsage{Input: &one, CacheRead: &zero, CacheCreation: &one}).cacheTotal(); !ok || total != 2 {
		t.Fatal("explicit miss or cache creation lost")
	}
}

func TestDirectPromptCache(t *testing.T) {
	for _, backend := range []string{llmproviders.ChatCompletions, llmproviders.Messages} {
		t.Run(backend, func(t *testing.T) { testDirectPromptCache(t, backend) })
	}
}

func testDirectPromptCache(t *testing.T, backend string) {
	path := "/v1/messages"
	if backend == llmproviders.ChatCompletions {
		path = "/v1/chat/completions"
	}
	reader := telemetrytest.MetricReader(t)
	recorder := telemetrytest.SpanRecorder(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if backend == llmproviders.ChatCompletions {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"id":"chat_1","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cached_tokens":80},"completion_tokens":4}}

data: [DONE]

`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":20,"cache_read_input_tokens":80,"cache_creation_input_tokens":0,"output_tokens":4}}`)
	}))
	defer server.Close()
	e := NewDirectExecutor(nil, nil, nil).WithUpstreamResolver(func(_ context.Context, _ DirectScope, id string) (llmproviders.Upstream, error) {
		return llmproviders.Upstream{APIBackend: backend, BaseURL: server.URL, APIKey: "sk-test", ModelID: "m", QualifiedModelID: id}, nil
	})
	for i, meta := range []PromptContext{{}, {Compaction: true}, {Checkpoint: true, TranscriptHint: true, VisibleReferences: true}} {
		client, _ := e.NewClient(DirectScope{PublicSessionUUID: "session", Lease: db.HarnessTurnLease{Ref: db.HarnessTurnRef{SessionUUID: "session", UUID: "turn"}}})
		body := `{"model":"p/m","messages":[{"role":"user","content":"private"},{"role":"assistant","content":"old"}]}`
		if backend == llmproviders.ChatCompletions {
			body = `{"stream":true,` + body[1:]
		}
		if i == 2 {
			body = strings.Replace(body, "old", "new", 1)
		}
		req, err := http.NewRequestWithContext(WithPromptContext(t.Context(), meta), http.MethodPost, "http://local"+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(io.Discard, resp.Body)
		if closeErr := resp.Body.Close(); err != nil || closeErr != nil {
			t.Fatalf("read %v close %v", err, closeErr)
		}
		spans := recorder.Ended()
		if len(spans) == 0 {
			t.Fatal("missing model span")
		}
		attrs := map[string]string{}
		for _, a := range spans[len(spans)-1].Attributes() {
			if strings.Contains(a.Value.Emit(), "private") {
				t.Fatal("content leaked")
			}
			attrs[strings.TrimPrefix(string(a.Key), "oma.prompt_cache.")] = a.Value.Emit()
		}
		want := map[string]string{"read": "hit", "hit_ratio": "0.8", "total_input_tokens": "100", "phase": "main", "change": "no_baseline"}
		switch i {
		case 1:
			want["phase"] = "compaction"
		case 2:
			want["change"] = "message"
			want["first_changed_index"] = "1"
			want["visible_references"] = "true"
			want["transcript_hint"] = "true"
			want["checkpoint"] = "true"
		}
		for k, v := range want {
			if attrs[k] != v {
				t.Errorf("request %d: %s got %q want %q", i, k, attrs[k], v)
			}
		}
	}
	data := telemetrytest.Collect(t, reader)
	for name, want := range map[string]float64{"oma.prompt_cache.requests": 3, "oma.prompt_cache.input_tokens": 300} {
		var sum float64
		for _, point := range telemetrytest.Points(t, data, name) {
			sum += point.Value
		}
		if sum != want {
			t.Errorf("%s %v want %v", name, sum, want)
		}
	}
}

func BenchmarkPromptSnapshot(b *testing.B) {
	h := newPromptHistory()
	body := []byte(`{"messages":[` + strings.Repeat(`{"role":"user","content":[{"type":"text","text":"`+strings.Repeat("node-000192 ", 100)+`"}]},`, 100) + `{"role":"user","content":"last"}]}`)
	b.SetBytes(int64(len(body)))
	b.ResetTimer()
	for b.Loop() {
		if _, skip := h.snapshot(body, "messages", "m"); skip != "" {
			b.Fatal(skip)
		}
	}
}
