package sandboxcost

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const (
	testAPIKey  = "e2b_secret_test_key"
	testSession = "11111111-1111-4111-8111-111111111111"
)

var testNow = time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)

type routerCall struct {
	path  string
	key   string
	query costQuery
}

func newTestSource(t *testing.T, reply func(call int, w http.ResponseWriter)) (*RouterSource, *[]routerCall) {
	t.Helper()
	calls := &[]routerCall{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := routerCall{path: r.URL.Path, key: r.Header.Get("X-API-Key")}
		_ = json.NewDecoder(r.Body).Decode(&call.query)
		*calls = append(*calls, call)
		reply(len(*calls), w)
	}))
	t.Cleanup(server.Close)
	source, err := NewRouterSource(config.SandboxCostConfig{APIURL: server.URL + "/", APIKey: testAPIKey})
	if err != nil {
		t.Fatal(err)
	}
	return source, calls
}

func write(w http.ResponseWriter, body string) { _, _ = w.Write([]byte(body)) }

func TestRouterFailures(t *testing.T) {
	cases := map[string]struct {
		status int
		body   string
		reason string
	}{
		"401":       {status: http.StatusUnauthorized, body: `{"reason":"unauthenticated"}`, reason: "unauthenticated"},
		"503":       {status: http.StatusServiceUnavailable, body: `{"reason":"billing_unavailable"}`, reason: "billing_unavailable"},
		"非 JSON 错误": {status: http.StatusBadGateway, body: `upstream`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			source, calls := newTestSource(t, func(_ int, w http.ResponseWriter) {
				w.Header().Set("X-SCP-Request-Id", "req_1")
				w.WriteHeader(tc.status)
				write(w, tc.body)
			})
			_, err := source.DailyCosts(context.Background(), testNow.Add(-day), testNow)
			var failure *RouterError
			if !errors.As(err, &failure) || failure.Status != tc.status || failure.Reason != tc.reason || failure.RequestID != "req_1" || len(*calls) != 1 {
				t.Fatalf("error = %v calls = %d", err, len(*calls))
			}
			if strings.Contains(err.Error(), testAPIKey) {
				t.Fatal("api key leaked")
			}
		})
	}
	for name, body := range map[string]string{"非法 JSON": `{`, "缺少 as_of": `{"rows":[]}`} {
		t.Run(name, func(t *testing.T) {
			source, _ := newTestSource(t, func(_ int, w http.ResponseWriter) { write(w, body) })
			if _, err := source.DailyCosts(context.Background(), testNow.Add(-day), testNow); err == nil {
				t.Fatal("accepted invalid response")
			}
		})
	}
	t.Run("持续限流时受 context 约束", func(t *testing.T) {
		source, _ := newTestSource(t, func(_ int, w http.ResponseWriter) { w.WriteHeader(http.StatusTooManyRequests) })
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if _, err := source.DailyCosts(ctx, testNow.Add(-day), testNow); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("翻页不结束时报错", func(t *testing.T) {
		source, calls := newTestSource(t, func(_ int, w http.ResponseWriter) {
			write(w, `{"rows":[],"as_of":"2026-12-09T08:00:00Z","next_page_token":"again"}`)
		})
		if _, err := source.DailyCosts(context.Background(), testNow.Add(-day), testNow); !errors.Is(err, errTooManyPages) || len(*calls) != maxQueryPages {
			t.Fatalf("error = %v calls = %d", err, len(*calls))
		}
	})
	t.Run("不跟随重定向", func(t *testing.T) {
		redirected := false
		target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected = true }))
		t.Cleanup(target.Close)
		source, _ := newTestSource(t, func(_ int, w http.ResponseWriter) {
			w.Header().Set("Location", target.URL)
			w.WriteHeader(http.StatusTemporaryRedirect)
		})
		if _, err := source.DailyCosts(context.Background(), testNow.Add(-day), testNow); err == nil || redirected {
			t.Fatalf("error = %v redirected = %v", err, redirected)
		}
	})
}

func TestRouterDailyCosts(t *testing.T) {
	row := func(date, group, metrics, provisional string) string {
		return `{"period":{"start":"` + date + `T00:00:00Z","end":"` + date + `T00:00:00Z"},"group":{"tag:session_uuid":` + group + `},"metrics":` + metrics + `,"provisional":` + provisional + `}`
	}
	cost := func(amount string) string { return `{"cost":{"amount":"` + amount + `","currency":"CNY"}}` }
	source, calls := newTestSource(t, func(call int, w http.ResponseWriter) {
		switch call {
		case 1:
			write(w, `{"rows":[`+strings.Join([]string{
				row("2026-12-08", `"`+testSession+`"`, cost("1.000000"), "false"),
				row("2026-12-08", "null", cost("9.000000"), "false"),
				row("2026-12-08", `"not-a-uuid"`, cost("9.000000"), "false"),
				row("2026-12-08", `"`+testSession+`"`, "{}", "false"),
			}, ",")+`],"as_of":"2026-12-09T08:00:00Z","next_page_token":"p2"}`)
		case 2:
			w.WriteHeader(http.StatusTooManyRequests)
			write(w, `{"reason":"rate_limited"}`)
		default:
			write(w, `{"rows":[`+row("2026-12-09", `"`+testSession+`"`, cost("0.500000"), "true")+`],"as_of":"2026-12-09T08:00:00Z","next_page_token":""}`)
		}
	})
	got, err := source.DailyCosts(context.Background(), testNow.Add(-day), testNow)
	if err != nil {
		t.Fatal(err)
	}
	want := []db.SandboxCostDay{
		{SessionUUID: testSession, UsageDate: "2026-12-08", Currency: "CNY", Amount: "1.000000"},
		{SessionUUID: testSession, UsageDate: "2026-12-09", Currency: "CNY", Amount: "0.500000", Provisional: true},
	}
	if len(got.Days) != 2 || got.Days[0] != want[0] || got.Days[1] != want[1] || !got.AsOf.Equal(testNow) {
		t.Fatalf("costs = %+v", got)
	}
	first := (*calls)[0]
	if first.path != "/billing/v1/cost:query" || first.key != testAPIKey || first.query.Granularity != "DAILY" || first.query.TimeZone != "UTC" ||
		first.query.PageSize != queryPageSize || first.query.GroupBy[0] != (groupBy{Type: "TAG", Key: "session_uuid"}) {
		t.Fatalf("first call = %+v", first)
	}
	if len(*calls) != 3 || (*calls)[1].query.PageToken != "p2" || (*calls)[2].query.PageToken != "p2" {
		t.Fatalf("rate limited page was not retried in place: %+v", *calls)
	}
}
