package pricing

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

func TestOpenRouterRecommendationsSharePriceSnapshot(t *testing.T) {
	s := testStore(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	s.refreshRecommendations(t.Context(), server.Client(), source.url, initial)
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
		if ids := slices.Collect(view.IDs()); !slices.Equal(ids, []string{"vendor/model-1", "vendor/model-2"}) {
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
	s.refreshRecommendations(t.Context(), server.Client(), server.URL+"/missing", s.current.Load().file.Sources[source.name])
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

func TestOpenRouterRecommendationsResumeAfterBatchTimeout(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start int
		want  bool
	}{
		{"resumes at saved position", 4, true},
		{"stops at timeout from head", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			s.config.RefreshInterval = 40 * time.Millisecond
			s.recommendationStart = tc.start
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/models":
					_, _ = io.WriteString(w, `{"data":[
						{"id":"vendor/m0","pricing":{"prompt":"0.000001"}},
						{"id":"vendor/m1","pricing":{"prompt":"0.000002"}},
						{"id":"vendor/m2","pricing":{"prompt":"0.000003"}},
						{"id":"vendor/m3","pricing":{"prompt":"0.000004"}},
						{"id":"vendor/m4","pricing":{"prompt":"0.000005"}}
					]}`)
				case "/models/vendor/m4/endpoints":
					_, _ = io.WriteString(w, `{"data":{"id":"vendor/m4","endpoints":[{"tag":"vendor","context_length":200000,"max_completion_tokens":8192}]}}`)
				default:
					<-r.Context().Done()
				}
			}))
			defer server.Close()
			source := priceSource{"openrouter", server.URL + "/models", Parse}
			if err := s.refresh(t.Context(), server.Client(), source); err != nil {
				t.Fatal(err)
			}
			s.refreshRecommendations(t.Context(), server.Client(), source.url, s.current.Load().file.Sources[source.name])
			if _, ok := s.Recommendations().Lookup("vendor/m4"); ok != tc.want {
				t.Fatalf("vendor/m4 recommendation found = %v, want %v", ok, tc.want)
			}
		})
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
