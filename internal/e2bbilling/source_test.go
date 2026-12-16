package e2bbilling

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/sandboxcost"
)

var sourceNow = time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)

func newTestSource(t *testing.T, lateDays int, handler http.HandlerFunc) *Source {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	source, err := NewSource(SourceConfig{APIURL: server.URL, APIKey: testAPIKey, LateDays: lateDays, PageTimeout: time.Second}, server.Client(), nil)
	if err != nil {
		t.Fatal(err)
	}
	source.now = func() time.Time { return sourceNow }
	return source
}

func TestNewSourceRejectsRelativeURL(t *testing.T) {
	if _, err := NewSource(SourceConfig{APIURL: "router.example.test", APIKey: testAPIKey}, nil, nil); err == nil {
		t.Fatal("accepted relative api url")
	}
}

func TestSourceCorrectionWindow(t *testing.T) {
	source := newTestSource(t, 7, func(http.ResponseWriter, *http.Request) {})
	if source.CorrectionWindow() != 8*24*time.Hour {
		t.Fatalf("correction = %v", source.CorrectionWindow())
	}
}

func TestSourceCurrentCostsFailures(t *testing.T) {
	t.Run("限流映射为 RateLimitedError", func(t *testing.T) {
		source := newTestSource(t, 7, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"reason":"rate_limited","retryable":true}`))
		})
		_, err := source.CurrentCosts(context.Background(), []string{"sbx_a"})
		var limited *sandboxcost.RateLimitedError
		if !errors.As(err, &limited) || limited.RetryAfter != 2*time.Second {
			t.Fatalf("error = %v", err)
		}
	})
}

func TestSourceCurrentCosts(t *testing.T) {
	source := newTestSource(t, 7, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"items":[
			{"sandbox_id":"sbx_open","state":"running","as_of":"2026-12-09T07:59:00Z","final":false,"cost":{"total":{"amount":"1.000000","currency":"CNY"}}},
			{"sandbox_id":"sbx_done","state":"deleted","as_of":"2026-12-09T07:00:00Z","final":true,"cost":{"total":{"amount":"2.000000","currency":"CNY"}}}
		],"not_found":["sbx_gone"],"as_of":"2026-12-09T08:00:00Z"}`))
	})
	got, err := source.CurrentCosts(context.Background(), []string{"sbx_open", "sbx_done", "sbx_gone"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Missing) != 1 || got.Missing[0] != "sbx_gone" || len(got.Observations) != 2 {
		t.Fatalf("costs = %+v", got)
	}
	open, done := got.Observations[0], got.Observations[1]
	if !open.Provisional || !open.StableAfter.IsZero() || !open.AsOf.Equal(sourceNow) || open.Amount != "1.000000" {
		t.Fatalf("open = %+v", open)
	}
	if done.Provisional || !done.StableAfter.Equal(sourceNow.Add(8*24*time.Hour)) || done.Currency != "CNY" {
		t.Fatalf("done = %+v", done)
	}
}

func TestSourceDailyCosts(t *testing.T) {
	sessionA := "11111111-1111-4111-8111-111111111111"
	var mu sync.Mutex
	var queries []map[string]any
	pages := []string{
		`{"rows":[
			{"period":{"start":"2026-12-08T00:00:00Z","end":"2026-12-09T00:00:00Z"},"group":{"tag:session_uuid":"` + sessionA + `"},"metrics":{"cost":{"amount":"1.000000","currency":"CNY"}},"provisional":false},
			{"period":{"start":"2026-12-08T00:00:00Z","end":"2026-12-09T00:00:00Z"},"group":{"tag:session_uuid":null},"metrics":{"cost":{"amount":"9.000000","currency":"CNY"}},"provisional":false},
			{"period":{"start":"2026-12-08T00:00:00Z","end":"2026-12-09T00:00:00Z"},"group":{"tag:session_uuid":"not-a-uuid"},"metrics":{"cost":{"amount":"9.000000","currency":"CNY"}},"provisional":false},
			{"period":{"start":"2026-12-08T00:00:00Z","end":"2026-12-09T00:00:00Z"},"group":{"tag:session_uuid":"` + sessionA + `"},"metrics":{},"provisional":false}
		],"as_of":"2026-12-09T07:59:00Z","next_page_token":"p2"}`,
		`{"rows":[
			{"period":{"start":"2026-12-09T00:00:00Z","end":"2026-12-10T00:00:00Z"},"group":{"tag:session_uuid":"` + sessionA + `"},"metrics":{"cost":{"amount":"0.500000","currency":"CNY"}},"provisional":true}
		],"as_of":"2026-12-09T08:00:00Z","next_page_token":""}`,
	}
	source := newTestSource(t, 7, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		queries = append(queries, body)
		page := pages[len(queries)-1]
		mu.Unlock()
		_, _ = w.Write([]byte(page))
	})
	window := sandboxcost.TimeWindow{Start: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), End: sourceNow}
	got, err := source.DailyCosts(context.Background(), window)
	if err != nil {
		t.Fatal(err)
	}
	first := queries[0]
	groups, _ := first["group_by"].([]any)
	if first["granularity"] != "DAILY" || first["time_zone"] != "UTC" || len(groups) != 1 || first["page_size"] != float64(1000) || queries[1]["page_token"] != "p2" {
		t.Fatalf("queries = %+v", queries)
	}
	if group, _ := groups[0].(map[string]any); group["type"] != "TAG" || group["key"] != "session_uuid" {
		t.Fatalf("group_by = %+v", groups)
	}
	want := []sandboxcost.SessionDayCost{
		{SessionUUID: sessionA, Day: time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC), Amount: "1.000000", Currency: "CNY"},
		{SessionUUID: sessionA, Day: time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC), Amount: "0.500000", Currency: "CNY", Provisional: true},
	}
	if len(got.Days) != len(want) || got.Days[0] != want[0] || got.Days[1] != want[1] || !got.AsOf.Equal(sourceNow) {
		t.Fatalf("daily = %+v", got)
	}
}
