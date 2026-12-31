package pricing

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
)

func TestOpenRouterRecommendationsSharePriceSnapshot(t *testing.T) {
	s := testStore(t)
	var endpointCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			endpointCalls.Add(1)
		}
		switch r.URL.Path {
		case "/models":
			_, _ = io.WriteString(w, `{"data":[
                {"id":"vendor/model-1","pricing":{"prompt":"0.000001"},"architecture":{"input_modalities":["audio","image","text","image"]}},
                {"id":"other/model-1","pricing":{"prompt":"0.000002"},"architecture":{"input_modalities":"text"}},
                {"id":"vendor/model-2","pricing":{"prompt":"0.000003"},"architecture":{"input_modalities":["text"]}},
                {"id":"vendor/model-3","pricing":{"prompt":"0.000004"}}
            ]}`)
		case "/models/vendor/model-1/endpoints":
			_, _ = io.WriteString(w, `{"data":{"id":"vendor/model-1","endpoints":[
                {"tag":"other","uptime_last_30m":100,"supported_parameters":["tools"],"context_length":800000,"max_completion_tokens":300000},
                {"tag":"vendor/fp8","context_length":100000,"max_completion_tokens":100000}
            ]}}`)
		case "/models/vendor/model-2/endpoints":
			_, _ = io.WriteString(w, `{"data":{"id":"vendor/model-2","endpoints":[
                {"tag":"vendor","status":-1,"context_length":700000,"max_completion_tokens":100000},
                {"tag":"other","uptime_last_30m":90,"supported_parameters":["tools"],"context_length":200000,"max_completion_tokens":250000}
            ]}}`)
		case "/models/vendor/model-3/endpoints":
			_, _ = io.WriteString(w, `{"data":{"id":"vendor/model-2","endpoints":[{"tag":"vendor","context_length":100000,"max_completion_tokens":4096}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	source := priceSource{"openrouter", server.URL + "/models", Parse}
	if err := s.refresh(t.Context(), server.Client(), source); err != nil {
		t.Fatal(err)
	}
	initial := s.current.Load().file.Sources[source.name]
	before := s.Recommendations()
	s.refreshRecommendations(t.Context(), server.Client(), source.url)
	if endpointCalls.Load() != 0 || len(initial.Recommendations) != 0 {
		t.Fatal("price refresh queried endpoints without demand")
	}
	for _, id := range []string{"model-1", "private", "model-2", "vendor/model-2", "vendor/model-1", "model-3"} {
		s.RequestCapacity(id)
	}
	if !slices.Equal(s.demand.pending, []string{"vendor/model-2", "vendor/model-1", "vendor/model-3"}) {
		t.Fatalf("wrong demand: %v", s.demand.pending)
	}
	s.refreshRecommendations(t.Context(), server.Client(), source.url)
	s.RequestCapacity("model-2")
	s.refreshRecommendations(t.Context(), server.Client(), source.url)
	if endpointCalls.Load() != 3 {
		t.Fatalf("duplicate endpoint requests: %d", endpointCalls.Load())
	}
	if old, _ := before.Lookup("model-2"); !old.Text || old.ContextWindow != 0 {
		t.Fatalf("changed initial snapshot: %+v", old)
	}
	if current := s.current.Load().file.Sources[source.name]; current.Revision != initial.Revision || current.FetchedAt != initial.FetchedAt {
		t.Fatal("recommendations changed price revision or timestamp")
	}
	reader := testStore(t)
	reader.config.SnapshotFile = s.config.SnapshotFile
	reader.config.ReadOnly = true
	if err := reader.Reload(); err != nil {
		t.Fatal(err)
	}
	for _, store := range []*Store{s, reader} {
		view := store.Recommendations()
		if ids := slices.Sorted(view.IDs()); !slices.Equal(ids, []string{"vendor/model-1", "vendor/model-2"}) {
			t.Errorf("IDs = %v", ids)
		}
		for _, id := range []string{"model-1", "model-3", "model", "other/model-1"} {
			if _, ok := view.Lookup(id); ok {
				t.Errorf("unexpected match %s", id)
			}
		}
		if m, ok := view.Lookup("vendor/model-1"); !ok || m != (ModelRecommendation{ContextWindow: 100000, MaxOutputTokens: 100000, Text: true, Image: true}) {
			t.Errorf("official = %+v", m)
		}
		if m, ok := view.Lookup("model-2"); !ok || m != (ModelRecommendation{ContextWindow: 200000, MaxOutputTokens: 250000, Text: true}) {
			t.Errorf("third party = %+v", m)
		}
		if store.Lookup("openrouter", "other/model-1") == nil {
			t.Error("invalid capabilities lost price")
		}
	}
	if err := s.refresh(t.Context(), server.Client(), source); err != nil {
		t.Fatal(err)
	}
	reader.RequestCapacity("model-2")
	if len(reader.demand.pending) != 0 {
		t.Fatal("read-only instance scheduled endpoint request")
	}
	s.refreshRecommendations(t.Context(), server.Client(), source.url)
	if endpointCalls.Load() != 3 {
		t.Fatal("price update repeated previous demand")
	}
	s.RequestCapacity("model-2")
	s.refreshRecommendations(t.Context(), server.Client(), server.URL+"/missing")
	if endpointCalls.Load() != 4 {
		t.Fatal("new demand did not trigger refresh")
	}
	if m, _ := s.Recommendations().Lookup("model-2"); m.ContextWindow != 200000 {
		t.Fatal("failed endpoint lookup discarded cached pair")
	}
	if err := s.Replace("openrouter", testPrices(t, "0.000001")); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Recommendations().Lookup("model-2"); ok {
		t.Fatal("removed model still matched")
	}
}

func TestOpenRouterEndpointSelection(t *testing.T) {
	eligible := openRouterEndpoint{Tag: "third", ContextLength: 200000, MaxCompletionTokens: 8192, Uptime: 98, SupportedParameters: []string{"tools"}}
	for _, change := range []func(*openRouterEndpoint){
		func(e *openRouterEndpoint) { e.Uptime = 89 },
		func(e *openRouterEndpoint) { e.SupportedParameters = nil },
		func(e *openRouterEndpoint) { e.MaxCompletionTokens = 0 },
		func(e *openRouterEndpoint) { e.ContextLength = 9007199254740992 },
		func(e *openRouterEndpoint) { e.Status = -1 },
	} {
		invalid := eligible
		change(&invalid)
		if got := selectCapacityEndpoint("vendor", []openRouterEndpoint{invalid}); got.Tag != "" {
			t.Fatalf("accepted %+v", got)
		}
	}
	for _, change := range []func(*openRouterEndpoint){
		func(e *openRouterEndpoint) { e.ContextLength++ },
		func(e *openRouterEndpoint) { e.Uptime++ },
		func(e *openRouterEndpoint) { e.MaxCompletionTokens-- },
		func(e *openRouterEndpoint) { e.Tag = "vendor/default"; e.ContextLength = 512 },
	} {
		best := eligible
		best.Tag = "other"
		change(&best)
		for _, pair := range [][]openRouterEndpoint{{eligible, best}, {best, eligible}} {
			if got := selectCapacityEndpoint("vendor", pair); got.Tag != best.Tag {
				t.Fatalf("selected %+v over %+v", got, best)
			}
		}
	}
}
