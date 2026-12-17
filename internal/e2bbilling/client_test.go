package e2bbilling

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/sandboxcost"
)

const testAPIKey = "e2b_secret_test_key"

func newTestClient(t *testing.T, handler http.HandlerFunc) (*client, *bytes.Buffer) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	logs := &bytes.Buffer{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	c, err := newClient(server.URL+"/", testAPIKey, server.Client(), logger)
	if err != nil {
		t.Fatal(err)
	}
	return c, logs
}

func TestNewRejectsRelativeURL(t *testing.T) {
	if _, err := newClient("router.example.test", testAPIKey, nil, nil); err == nil {
		t.Fatal("accepted relative api url")
	}
}

func TestClientErrors(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		header     map[string]string
		body       string
		wantReason string
		wantRetry  time.Duration
		rateLimit  bool
	}{
		{name: "401", status: http.StatusUnauthorized, body: `{"code":401,"message":"bad key","source":"scp","reason":"unauthenticated","retryable":false}`, wantReason: "unauthenticated"},
		{name: "404", status: http.StatusNotFound, body: `{"code":404,"message":"no","source":"scp","reason":"not_found","retryable":false}`, wantReason: "not_found"},
		{name: "429", status: http.StatusTooManyRequests, header: map[string]string{"Retry-After": "3"}, body: `{"code":429,"message":"slow","source":"scp","reason":"rate_limited","retryable":true}`, wantReason: ReasonRateLimited, wantRetry: 3 * time.Second, rateLimit: true},
		{name: "503", status: http.StatusServiceUnavailable, body: `{"code":503,"message":"busy","source":"scp","reason":"billing_unavailable","retryable":true}`, wantReason: ReasonBillingUnavailable},
		{name: "非 JSON 错误体", status: http.StatusBadGateway, body: `upstream`, wantReason: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, logs := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				for key, value := range tc.header {
					w.Header().Set(key, value)
				}
				w.Header().Set("X-SCP-Request-Id", "req_1")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			_, err := client.queryCost(context.Background(), costQuery{})
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Status != tc.status || apiErr.Reason != tc.wantReason || apiErr.RequestID != "req_1" {
				t.Fatalf("error = %#v", err)
			}
			var limited *sandboxcost.RateLimitedError
			isLimited := errors.As(err, &limited)
			if isLimited != tc.rateLimit || (isLimited && limited.RetryAfter != tc.wantRetry) || apiErr.RetryAfter != tc.wantRetry {
				t.Fatalf("rate limited = %v %#v", isLimited, err)
			}
			if strings.Contains(logs.String(), testAPIKey) || strings.Contains(err.Error(), testAPIKey) {
				t.Fatal("api key leaked")
			}
		})
	}
	t.Run("响应不是合法 JSON", func(t *testing.T) {
		client, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{`)) })
		if _, err := client.queryCost(context.Background(), costQuery{}); !errors.Is(err, ErrInvalidResponse) {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("超时", func(t *testing.T) {
		release := make(chan struct{})
		client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		})
		defer close(release)
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		started := time.Now()
		if _, err := client.batchGetSandboxCosts(ctx, []string{"sbx_1"}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v", err)
		}
		if time.Since(started) > time.Second {
			t.Fatal("timeout not honoured")
		}
	})
}

func TestBatchGetSandboxCosts(t *testing.T) {
	var mu sync.Mutex
	var batches [][]string
	client, logs := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/billing/v1/sandboxes/cost:batchGet" || r.Header.Get("X-API-Key") != testAPIKey {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		var body struct {
			SandboxIDs []string `json:"sandbox_ids"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		batches = append(batches, body.SandboxIDs)
		asOf := time.Date(2026, 12, 9, 8, len(batches), 0, 0, time.UTC)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []map[string]any{{
				"sandbox_id": body.SandboxIDs[0], "state": "running", "as_of": asOf, "final": false,
				"cost": map[string]any{"total": map[string]string{"amount": "1.250000", "currency": "CNY"}},
			}},
			"not_found": []string{body.SandboxIDs[len(body.SandboxIDs)-1]},
			"as_of":     asOf,
		})
	})
	ids := make([]string, 150)
	for index := range ids {
		ids[index] = fmt.Sprintf("sbx_%03d", index)
	}
	result, err := client.batchGetSandboxCosts(context.Background(), ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(batches) != 2 || len(batches[0]) != 100 || len(batches[1]) != 50 {
		t.Fatalf("batches = %d", len(batches))
	}
	if len(result.Items) != 2 || len(result.NotFound) != 2 || result.Items[0].Cost.Total.Currency != "CNY" || !result.AsOf.Equal(time.Date(2026, 12, 9, 8, 2, 0, 0, time.UTC)) {
		t.Fatalf("result = %+v", result)
	}
	if strings.Contains(logs.String(), testAPIKey) || !strings.Contains(logs.String(), "x_scp_request_id") {
		t.Fatalf("logs = %s", logs.String())
	}
}

func TestQueryCost(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.URL.Path != "/billing/v1/cost:query" || body["granularity"] != "DAILY" || body["time_zone"] != "UTC" || body["page_token"] != "next" {
			http.Error(w, "unexpected", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"rows":[{"period":{"start":"2026-12-08T00:00:00Z","end":"2026-12-09T00:00:00Z"},"group":{"tag:session_uuid":null},"metrics":{"cost":{"amount":"0.500000","currency":"CNY"}},"provisional":true}],"as_of":"2026-12-09T08:00:00Z","next_page_token":""}`))
	})
	result, err := client.queryCost(context.Background(), costQuery{Granularity: "DAILY", TimeZone: "UTC", PageToken: "next"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Rows) != 1 || result.Rows[0].Group["tag:session_uuid"] != nil || result.Rows[0].Metrics.Cost.Amount != "0.500000" || !result.Rows[0].Provisional {
		t.Fatalf("result = %+v", result)
	}
}
