package e2bruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	e2b "github.com/superduck-ai/e2b-go-sdk"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestProviderCachesHandleAcrossRenewalAndEvictsOnPause(t *testing.T) {
	var connects atomic.Int32
	var timeouts atomic.Int32
	var pauses atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/sandboxes":
			_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_cached","templateID":"base","envdVersion":"0.1.0","envdURL":"http://127.0.0.1:1"}`)
		case "/sandboxes/sbx_cached/connect":
			connects.Add(1)
			_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_cached","envdURL":"http://127.0.0.1:1"}`)
		case "/sandboxes/sbx_cached/timeout":
			timeouts.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case "/sandboxes/sbx_cached/pause":
			pauses.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	provider := NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         server.URL,
		SandboxURL:     server.URL,
		RequestTimeout: time.Second,
		SandboxTimeout: 20 * time.Second,
	})
	created, err := provider.Create(context.Background(), db.Environment{}, nil, Resolution{Template: "base", Timeout: 20 * time.Second, AllowInternetAccess: true})
	if err != nil || created.ID != "sbx_cached" {
		t.Fatalf("Create() = (%+v, %v)", created, err)
	}
	if err := provider.SetTimeout(context.Background(), "sbx_cached", 20*time.Second); err != nil {
		t.Fatalf("hot SetTimeout() error = %v", err)
	}
	if connects.Load() != 0 || timeouts.Load() != 1 {
		t.Fatalf("hot renewal used connects=%d timeouts=%d, want 0/1", connects.Load(), timeouts.Load())
	}
	if err := provider.Pause(context.Background(), "sbx_cached"); err != nil {
		t.Fatalf("Pause() error = %v", err)
	}
	if pauses.Load() != 1 {
		t.Fatalf("pauses = %d, want 1", pauses.Load())
	}
	if err := provider.SetTimeout(context.Background(), "sbx_cached", 20*time.Second); err != nil {
		t.Fatalf("wake SetTimeout() error = %v", err)
	}
	if connects.Load() != 1 {
		t.Fatalf("wake after pause connects = %d, want 1", connects.Load())
	}
}

func TestPauseTreatsConflictAsIdempotentSuccess(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sandboxes/sbx_already_paused/pause" {
			http.Error(w, `{"message":"already paused"}`, http.StatusConflict)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	provider := NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         server.URL,
		SandboxURL:     server.URL,
		RequestTimeout: time.Second,
	})
	if err := provider.Pause(context.Background(), "sbx_already_paused"); err != nil {
		t.Fatalf("Pause(409) error = %v, want nil", err)
	}
}

func TestNetworkPolicyHashCanonicalizesOrderAndDistinguishesPolicies(t *testing.T) {
	a := NetworkPolicyHash(Resolution{
		AllowInternetAccess: false,
		Network:             &e2b.SandboxNetworkOpts{AllowOut: []string{"b.example.com", "a.example.com", "a.example.com"}},
	})
	b := NetworkPolicyHash(Resolution{
		AllowInternetAccess: false,
		Network:             &e2b.SandboxNetworkOpts{AllowOut: []string{"a.example.com", "b.example.com"}},
	})
	c := NetworkPolicyHash(Resolution{AllowInternetAccess: true})
	rawA, _ := json.Marshal(a)
	if len(rawA) == 0 || a != b {
		t.Fatalf("canonical hashes differ: %s vs %s", a, b)
	}
	if a == c {
		t.Fatalf("distinct network policies collided: %s", a)
	}
}

func TestHandleTTLStaysNearSandboxLease(t *testing.T) {
	provider := NewProvider(config.E2BConfig{SandboxTimeout: 20 * time.Second})
	cases := []struct {
		timeout time.Duration
		want    time.Duration
	}{
		{timeout: 0, want: 18 * time.Second},
		{timeout: 20 * time.Second, want: 18 * time.Second},
		{timeout: 10 * time.Second, want: 8 * time.Second},
		{timeout: 3 * time.Second, want: 1500 * time.Millisecond},
		{timeout: time.Second, want: time.Second},
		{timeout: 60 * time.Second, want: 28 * time.Second},
	}
	for _, tc := range cases {
		if got := provider.handleTTL(tc.timeout); got != tc.want {
			t.Fatalf("handleTTL(%s) = %s, want %s", tc.timeout, got, tc.want)
		}
	}
}

func TestConnectFreshCoalescesConcurrentConnects(t *testing.T) {
	var connects atomic.Int32
	gate := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sandboxes/sbx_sf/connect" {
			http.NotFound(w, r)
			return
		}
		connects.Add(1)
		<-gate
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_sf","envdURL":"http://127.0.0.1:1"}`)
	}))
	defer server.Close()

	provider := NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         server.URL,
		SandboxURL:     server.URL,
		RequestTimeout: 5 * time.Second,
		SandboxTimeout: 20 * time.Second,
	})

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sbx, err := provider.connect(context.Background(), "sbx_sf")
			if err != nil {
				errs <- err
				return
			}
			if sbx == nil || sbx.SandboxID != "sbx_sf" {
				errs <- fmt.Errorf("unexpected sandbox handle: %+v", sbx)
			}
		}()
	}

	deadline := time.Now().Add(time.Second)
	for connects.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(25 * time.Millisecond)
	close(gate)
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent connect() error = %v", err)
	}
	if got := connects.Load(); got != 1 {
		t.Fatalf("concurrent connect() issued %d HTTP connects, want 1", got)
	}
}

func TestWriteFileRetriesOnStaleHandle(t *testing.T) {
	var connects atomic.Int32
	var writes atomic.Int32
	var serverURL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sandboxes":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_write","templateID":"base","envdVersion":"0.1.0","envdURL":%q}`, serverURL)
		case "/sandboxes/sbx_write/connect":
			connects.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_write","envdURL":%q}`, serverURL)
		case "/files":
			if writes.Add(1) == 1 {
				http.Error(w, `{"message":"stale handle"}`, http.StatusBadGateway)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[{"name":"cfg.json","path":"/tmp/cfg.json","type":"file"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	serverURL = server.URL

	provider := NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         server.URL,
		SandboxURL:     server.URL,
		RequestTimeout: 5 * time.Second,
		SandboxTimeout: 20 * time.Second,
	})
	if _, err := provider.Create(context.Background(), db.Environment{}, nil, Resolution{Template: "base", Timeout: 20 * time.Second, AllowInternetAccess: true}); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if err := provider.WriteFile(context.Background(), "sbx_write", "/tmp/cfg.json", []byte(`{"ok":true}`)); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if writes.Load() != 2 || connects.Load() != 1 {
		t.Fatalf("writes=%d connects=%d, want 2/1", writes.Load(), connects.Load())
	}
}

func TestHandleCacheRejectsStalePutAfterEvict(t *testing.T) {
	var cache sandboxHandleCache
	now := time.Now()
	gen := cache.generation("sbx_race")
	cache.evict("sbx_race")
	cache.putIfGen("sbx_race", &e2b.Sandbox{SandboxID: "sbx_race"}, 10*time.Second, now, gen)
	if _, ok := cache.get("sbx_race", now); ok {
		t.Fatal("stale put succeeded after concurrent evict")
	}
	freshGen := cache.generation("sbx_race")
	cache.putIfGen("sbx_race", &e2b.Sandbox{SandboxID: "sbx_race"}, 10*time.Second, now, freshGen)
	if _, ok := cache.get("sbx_race", now); !ok {
		t.Fatal("fresh put rejected unexpectedly")
	}
}
