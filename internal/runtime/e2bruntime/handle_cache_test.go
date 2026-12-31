package e2bruntime

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	e2b "github.com/superduck-ai/e2b-go-sdk"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/sandboxruntime"
)

func (c *sandboxHandleCache) get(sandboxID string, now time.Time) (*e2b.Sandbox, bool) {
	sandbox, _, ok := c.getWithEpoch(sandboxID, now)
	return sandbox, ok
}

func (c *sandboxHandleCache) evict(sandboxID string) uint64 {
	c.mu.Lock()
	epoch, _, cancelFns := c.invalidateLocked(sandboxID)
	c.mu.Unlock()
	for _, cancel := range cancelFns {
		cancel()
	}
	return epoch
}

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
	if err := provider.ResumeSandbox(t.Context(), created.ID, 20*time.Second); err != nil || connects.Load() != 2 || timeouts.Load() != 1 {
		t.Fatalf("wake with cached handle: connects=%d timeouts=%d err=%v", connects.Load(), timeouts.Load(), err)
	}
}

func TestPauseVerifiesConflictStateWithoutWakingSandbox(t *testing.T) {
	t.Run("204 succeeds without calling GetInfo", func(t *testing.T) {
		var infoCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/sandboxes/sbx_ok/pause":
				w.WriteHeader(http.StatusNoContent)
			case "/sandboxes/sbx_ok":
				infoCalls.Add(1)
				w.WriteHeader(http.StatusOK)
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
		})
		if err := provider.Pause(context.Background(), "sbx_ok"); err != nil {
			t.Fatalf("Pause(204) error = %v, want nil", err)
		}
		if infoCalls.Load() != 0 {
			t.Fatalf("GetInfo calls = %d, want 0", infoCalls.Load())
		}
	})

	t.Run("409 succeeds when read-only GetInfo confirms paused state", func(t *testing.T) {
		var connects atomic.Int32
		var infoCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_already_paused/pause":
				http.Error(w, `{"message":"already paused"}`, http.StatusConflict)
			case r.Method == http.MethodGet && r.URL.Path == "/sandboxes/sbx_already_paused":
				infoCalls.Add(1)
				_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_already_paused","state":"paused"}`)
			case r.URL.Path == "/sandboxes/sbx_already_paused/connect":
				connects.Add(1)
				http.Error(w, "unexpected connect", http.StatusInternalServerError)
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
		})
		if err := provider.Pause(context.Background(), "sbx_already_paused"); err != nil {
			t.Fatalf("Pause(409 paused) error = %v, want nil", err)
		}
		if infoCalls.Load() != 1 || connects.Load() != 0 {
			t.Fatalf("infoCalls=%d connects=%d, want 1/0", infoCalls.Load(), connects.Load())
		}
	})

	for _, state := range []string{"running", "resuming"} {
		t.Run("409 fails when GetInfo reports "+state, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_conflict/pause":
					http.Error(w, `{"message":"conflict"}`, http.StatusConflict)
				case r.Method == http.MethodGet && r.URL.Path == "/sandboxes/sbx_conflict":
					_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_conflict","state":%q}`, state)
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
			})
			if err := provider.Pause(context.Background(), "sbx_conflict"); err == nil {
				t.Fatalf("Pause(409 state=%s) error = nil, want conflict error", state)
			}
		})
	}

	t.Run("409 fails when GetInfo reports mismatched sandbox ID", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_conflict/pause":
				http.Error(w, `{"message":"conflict"}`, http.StatusConflict)
			case r.Method == http.MethodGet && r.URL.Path == "/sandboxes/sbx_conflict":
				_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_other","state":"paused"}`)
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
		})
		if err := provider.Pause(context.Background(), "sbx_conflict"); err == nil {
			t.Fatal("Pause(409 mismatched sandboxID) error = nil, want conflict error")
		}
	})

	t.Run("409 classifies GetInfo 404 as ErrSandboxNotFound", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_gone/pause" {
				http.Error(w, `{"message":"conflict"}`, http.StatusConflict)
				return
			}
			http.Error(w, `{"message":"sandbox not found"}`, http.StatusNotFound)
		}))
		defer server.Close()

		provider := NewProvider(config.E2BConfig{
			APIKey:         "e2b_0000000000000000000000000000000000000000",
			APIURL:         server.URL,
			SandboxURL:     server.URL,
			RequestTimeout: time.Second,
		})
		if err := provider.Pause(context.Background(), "sbx_gone"); !errors.Is(err, sandboxruntime.ErrSandboxNotFound) {
			t.Fatalf("Pause(409 -> 404) error = %v, want ErrSandboxNotFound", err)
		}
	})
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
			sbx, _, _, err := provider.connect(context.Background(), "sbx_sf")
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

func TestHandleCachePutGetEvictAndExpiry(t *testing.T) {
	var cache sandboxHandleCache
	now := time.Now()
	sbx := &e2b.Sandbox{SandboxID: "sbx_ttl"}
	cache.put("sbx_ttl", sbx, 10*time.Second, now)
	if got, ok := cache.get("sbx_ttl", now.Add(5*time.Second)); !ok || got != sbx {
		t.Fatalf("get() = (%v, %v), want cached handle", got, ok)
	}
	if _, ok := cache.get("sbx_ttl", now.Add(10*time.Second)); ok {
		t.Fatal("expired entry should not be returned")
	}
	cache.put("sbx_ttl", sbx, 10*time.Second, now)
	cache.evict("sbx_ttl")
	if _, ok := cache.get("sbx_ttl", now); ok {
		t.Fatal("evicted entry should not be returned")
	}
}

func TestRunCommandDoesNotReplayOnUnknownStartStreamEOF(t *testing.T) {
	var connects atomic.Int32
	var starts atomic.Int32
	var serverURL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/sandboxes":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_noreplay","templateID":"base","envdVersion":"0.1.0","envdURL":%q}`, serverURL)
		case r.URL.Path == "/sandboxes/sbx_noreplay/connect":
			connects.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_noreplay","envdURL":%q}`, serverURL)
		case strings.Contains(r.URL.Path, "Start"):
			starts.Add(1)
			w.WriteHeader(http.StatusOK)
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
		RequestTimeout: 2 * time.Second,
		SandboxTimeout: 20 * time.Second,
	})
	if _, err := provider.Create(context.Background(), db.Environment{}, nil, Resolution{Template: "base", Timeout: 20 * time.Second, AllowInternetAccess: true}); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	_, err := provider.RunCommand(context.Background(), "sbx_noreplay", CommandRequest{
		Command: "echo hi",
		Timeout: 2 * time.Second,
	})
	if err == nil {
		t.Fatal("RunCommand() expected error when Start stream returns empty body")
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("RunCommand() issued %d Start requests, want 1", got)
	}
	if got := connects.Load(); got != 0 {
		t.Fatalf("RunCommand() issued %d Connect retries on cached handle EOF, want 0", got)
	}
	if _, cached := provider.handles.get("sbx_noreplay", time.Now()); cached {
		t.Fatal("failed cached handle was not evicted after Start EOF")
	}
}

func TestRunCommandTotalTimeoutBoundsConnectAndPreventsStart(t *testing.T) {
	var starts atomic.Int32
	var serverURL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/sandboxes/sbx_timeout/connect":
			time.Sleep(180 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_timeout","envdURL":%q}`, serverURL)
		case strings.Contains(r.URL.Path, "Start"):
			starts.Add(1)
			w.WriteHeader(http.StatusOK)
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
		RequestTimeout: time.Second,
		SandboxTimeout: 20 * time.Second,
	})
	startedAt := time.Now()
	_, err := provider.RunCommand(context.Background(), "sbx_timeout", CommandRequest{
		Command: "echo hi",
		Timeout: 40 * time.Millisecond,
	})
	elapsed := time.Since(startedAt)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RunCommand() err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 150*time.Millisecond {
		t.Fatalf("RunCommand() elapsed = %v, exceeded command timeout budget", elapsed)
	}
	if got := starts.Load(); got != 0 {
		t.Fatalf("RunCommand() issued %d Start requests after timeout, want 0", got)
	}
}

func TestLateConnectDoesNotRepopulateEvictedHandle(t *testing.T) {
	connectEntered := make(chan struct{})
	releaseConnect := make(chan struct{})
	var connects atomic.Int32
	var serverURL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sandboxes/sbx_gen/connect":
			if connects.Add(1) == 1 {
				close(connectEntered)
				<-releaseConnect
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_gen","envdURL":%q}`, serverURL)
		case "/sandboxes/sbx_gen/pause":
			w.WriteHeader(http.StatusNoContent)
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
	connectDone := make(chan error, 1)
	go func() {
		_, _, _, err := provider.connect(context.Background(), "sbx_gen")
		connectDone <- err
	}()
	<-connectEntered
	pauseDone := make(chan error, 1)
	go func() {
		pauseDone <- provider.Pause(context.Background(), "sbx_gen")
	}()
	if err := <-connectDone; !errors.Is(err, errStaleSandboxConnect) {
		close(releaseConnect)
		t.Fatalf("connect() error = %v, want %v", err, errStaleSandboxConnect)
	}
	close(releaseConnect)
	if err := <-pauseDone; err != nil {
		t.Fatalf("Pause() error = %v", err)
	}
	if _, ok := provider.handles.get("sbx_gen", time.Now()); ok {
		t.Fatal("late Connect repopulated handle cache after Pause eviction")
	}
}

func connectStartFrame(pid uint32) []byte {
	payload := fmt.Appendf(nil, `{"event":{"start":{"pid":%d}}}`, pid)
	var frame bytes.Buffer
	frame.WriteByte(0)
	_ = binary.Write(&frame, binary.BigEndian, uint32(len(payload)))
	frame.Write(payload)
	return frame.Bytes()
}

func TestCommandDoesNotReplayAfterPIDWhenStdinDialFails(t *testing.T) {
	for _, background := range []bool{false, true} {
		name := "run_command"
		if background {
			name = "start_background_command"
		}
		t.Run(name, func(t *testing.T) {
			var starts atomic.Int32
			var connects atomic.Int32
			var envd *httptest.Server
			envd = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "Start") {
					starts.Add(1)
					w.Header().Set("Content-Type", "application/connect+json")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(connectStartFrame(42))
					if flusher, ok := w.(http.Flusher); ok {
						flusher.Flush()
					}
					go envd.Close()
					return
				}
				http.NotFound(w, r)
			}))
			defer envd.Close()

			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/sandboxes":
					_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_pid","templateID":"base","envdVersion":"0.1.0","envdURL":%q}`, envd.URL)
				case "/sandboxes/sbx_pid/connect":
					connects.Add(1)
					_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_pid","envdURL":%q}`, envd.URL)
				default:
					http.NotFound(w, r)
				}
			}))
			defer api.Close()

			provider := NewProvider(config.E2BConfig{
				APIKey:         "e2b_0000000000000000000000000000000000000000",
				APIURL:         api.URL,
				SandboxURL:     api.URL,
				RequestTimeout: 2 * time.Second,
				SandboxTimeout: 20 * time.Second,
			})
			if _, err := provider.Create(context.Background(), db.Environment{}, nil, Resolution{Template: "base", Timeout: 20 * time.Second, AllowInternetAccess: true}); err != nil {
				t.Fatalf("Create() error = %v", err)
			}
			var err error
			if background {
				err = provider.StartBackgroundCommand(context.Background(), "sbx_pid", "cat", []byte("payload"))
			} else {
				_, err = provider.RunCommand(context.Background(), "sbx_pid", CommandRequest{Command: "cat", Stdin: []byte("payload"), Timeout: 2 * time.Second})
			}
			if err == nil {
				t.Fatal("expected stdin dial failure after envd closed")
			}
			if got := starts.Load(); got != 1 {
				t.Fatalf("Start calls = %d, want 1", got)
			}
			if got := connects.Load(); got != 0 {
				t.Fatalf("Connect retries = %d, want 0", got)
			}
		})
	}
}

func TestHandleCacheEvictBoundsMemoryAndPreventsStaleRefresh(t *testing.T) {
	var cache sandboxHandleCache
	now := time.Now()
	for i := range 10000 {
		id := fmt.Sprintf("sbx_%d", i)
		_, epoch, _ := cache.getWithEpoch(id, now)
		flight, _, _, err := cache.acquireConnectFlight(id, epoch, time.Second)
		if err != nil {
			t.Fatalf("acquireConnectFlight(%s) error = %v", id, err)
		}
		cache.evict(id)
		if _, ok := cache.finishConnect(id, flight, &e2b.Sandbox{SandboxID: id}, 10*time.Second, now); ok {
			t.Fatalf("finishConnect succeeded after evict for %s", id)
		}
		flight.cancel()
	}
	if len(cache.entries) != 0 || len(cache.inflight) != 0 || len(cache.flights) != 0 || len(cache.epochs) > defaultMaxCachedHandles {
		t.Fatalf("unbounded cache state: entries=%d inflight=%d flights=%d epochs=%d", len(cache.entries), len(cache.inflight), len(cache.flights), len(cache.epochs))
	}
	sbx := &e2b.Sandbox{SandboxID: "sbx_refresh"}
	cache.put("sbx_refresh", sbx, 10*time.Second, now)
	cache.evict("sbx_refresh")
	if cache.refresh("sbx_refresh", sbx, 20*time.Second, now) {
		t.Fatal("refresh repopulated evicted handle")
	}
}

func TestSameIDReconnectAfterEvictIgnoresLateOldConnect(t *testing.T) {
	t.Run("late success does not overwrite newer connect or hijack command endpoint", func(t *testing.T) {
		var oldStarts atomic.Int32
		var newStarts atomic.Int32
		oldEnvd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "Start") {
				oldStarts.Add(1)
				w.Header().Set("Content-Type", "application/connect+json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(connectStartFrame(11))
				return
			}
			http.NotFound(w, r)
		}))
		defer oldEnvd.Close()

		newEnvd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "Start") {
				newStarts.Add(1)
				w.Header().Set("Content-Type", "application/connect+json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(connectStartFrame(22))
				return
			}
			http.NotFound(w, r)
		}))
		defer newEnvd.Close()

		firstEntered := make(chan struct{})
		releaseFirst := make(chan struct{})
		secondEntered := make(chan struct{})
		releaseSecond := make(chan struct{})
		var connects atomic.Int32
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/sandboxes/sbx_same/connect":
				n := connects.Add(1)
				if n == 1 {
					close(firstEntered)
					<-releaseFirst
					_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_same","envdURL":%q}`, oldEnvd.URL)
					return
				}
				close(secondEntered)
				<-releaseSecond
				_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_same","envdURL":%q}`, newEnvd.URL)
			case "/sandboxes/sbx_same/pause":
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		}))
		defer api.Close()

		provider := NewProvider(config.E2BConfig{
			APIKey:         "e2b_0000000000000000000000000000000000000000",
			APIURL:         api.URL,
			SandboxURL:     api.URL,
			RequestTimeout: 5 * time.Second,
			SandboxTimeout: 20 * time.Second,
		})
		firstDone := make(chan error, 1)
		go func() {
			firstDone <- provider.SetTimeout(context.Background(), "sbx_same", 20*time.Second)
		}()
		<-firstEntered
		pauseDone := make(chan error, 1)
		go func() {
			pauseDone <- provider.Pause(context.Background(), "sbx_same")
		}()
		if err := <-firstDone; !errors.Is(err, errStaleSandboxConnect) {
			close(releaseFirst)
			t.Fatalf("first SetTimeout() error = %v, want %v", err, errStaleSandboxConnect)
		}
		close(releaseFirst)
		if err := <-pauseDone; err != nil {
			t.Fatalf("Pause() error = %v", err)
		}
		secondDone := make(chan error, 1)
		go func() {
			secondDone <- provider.ResumeSandbox(context.Background(), "sbx_same", 20*time.Second)
		}()
		<-secondEntered
		close(releaseSecond)
		if err := <-secondDone; err != nil {
			t.Fatalf("ResumeSandbox() error = %v", err)
		}
		if err := provider.StartBackgroundCommand(context.Background(), "sbx_same", "echo ok", nil); err != nil {
			t.Fatalf("StartBackgroundCommand() error = %v", err)
		}
		if oldStarts.Load() != 0 || newStarts.Load() != 1 || connects.Load() != 2 {
			t.Fatalf("oldStarts=%d newStarts=%d connects=%d, want 0/1/2", oldStarts.Load(), newStarts.Load(), connects.Load())
		}
	})

	t.Run("late failure cancel does not clear newer inflight token", func(t *testing.T) {
		var cache sandboxHandleCache
		now := time.Now()
		_, epochA, _ := cache.getWithEpoch("sbx_same", now)
		flightA, _, _, err := cache.acquireConnectFlight("sbx_same", epochA, time.Second)
		if err != nil {
			t.Fatalf("acquireConnectFlight(A) error = %v", err)
		}
		defer flightA.cancel()
		epochB := cache.evict("sbx_same")
		flightB, _, _, err := cache.acquireConnectFlight("sbx_same", epochB, time.Second)
		if err != nil {
			t.Fatalf("acquireConnectFlight(B) error = %v", err)
		}
		defer flightB.cancel()
		if flightA.token == flightB.token {
			t.Fatalf("reused connect token %d across reconnect", flightA.token)
		}
		cache.abortConnect("sbx_same", flightA)
		sbxB := &e2b.Sandbox{SandboxID: "sbx_same"}
		if _, ok := cache.finishConnect("sbx_same", flightB, sbxB, 10*time.Second, now); !ok {
			t.Fatal("newer connect was rejected after stale connect canceled")
		}
		if got, ok := cache.get("sbx_same", now); !ok || got != sbxB {
			t.Fatalf("cache.get() = (%v, %t), want newer handle", got, ok)
		}
	})
}

func connectEndFrame(exitCode int) []byte {
	payload := fmt.Appendf(nil, `{"event":{"end":{"exitCode":%d}}}`, exitCode)
	var frame bytes.Buffer
	frame.WriteByte(0)
	_ = binary.Write(&frame, binary.BigEndian, uint32(len(payload)))
	frame.Write(payload)
	return frame.Bytes()
}

func TestCommandDoesNotReplayAfterSDKInternalEOFRetryDialError(t *testing.T) {
	for _, background := range []bool{false, true} {
		name := "run_command"
		if background {
			name = "start_background_command"
		}
		t.Run(name, func(t *testing.T) {
			var oldStarts atomic.Int32
			var newStarts atomic.Int32
			var connects atomic.Int32
			oldEnvd := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
			oldEnvd.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/Start") {
					_, _ = io.Copy(io.Discard, r.Body)
					oldStarts.Add(1)
					conn, _, err := w.(http.Hijacker).Hijack()
					_ = oldEnvd.Listener.Close()
					if err == nil {
						_ = conn.Close()
					}
					return
				}
				http.NotFound(w, r)
			})
			oldEnvd.Start()
			defer oldEnvd.Close()

			newEnvd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/Start") {
					newStarts.Add(1)
					w.Header().Set("Content-Type", "application/connect+json")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(connectStartFrame(77))
					_, _ = w.Write(connectEndFrame(0))
					return
				}
				http.NotFound(w, r)
			}))
			defer newEnvd.Close()

			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/sandboxes/sbx_eof_dial/connect" {
					if connects.Add(1) == 1 {
						_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_eof_dial","envdURL":%q}`, oldEnvd.URL)
					} else {
						_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_eof_dial","envdURL":%q}`, newEnvd.URL)
					}
					return
				}
				http.NotFound(w, r)
			}))
			defer api.Close()

			provider := NewProvider(config.E2BConfig{
				APIKey:         "e2b_0000000000000000000000000000000000000000",
				APIURL:         api.URL,
				SandboxURL:     api.URL,
				RequestTimeout: 2 * time.Second,
				SandboxTimeout: 20 * time.Second,
			})
			if err := provider.SetTimeout(t.Context(), "sbx_eof_dial", 20*time.Second); err != nil {
				t.Fatalf("warm SetTimeout() error = %v", err)
			}
			var err error
			if background {
				err = provider.StartBackgroundCommand(t.Context(), "sbx_eof_dial", "echo side-effect", nil)
			} else {
				_, err = provider.RunCommand(t.Context(), "sbx_eof_dial", CommandRequest{Command: "echo side-effect", Timeout: time.Second})
			}
			if err == nil {
				t.Fatal("expected error after old envd dropped Start connection")
			}
			if oldStarts.Load() != 1 || newStarts.Load() != 0 || connects.Load() != 1 {
				t.Fatalf("oldStarts=%d newStarts=%d connects=%d, want 1/0/1 (err=%v)", oldStarts.Load(), newStarts.Load(), connects.Load(), err)
			}
			if _, cached := provider.handles.get("sbx_eof_dial", time.Now()); cached {
				t.Fatal("stale handle was not evicted after failed Start")
			}
		})
	}
}

func TestCommandRetriesOnceOnPureFirstAttemptDialError(t *testing.T) {
	for _, background := range []bool{false, true} {
		name := "run_command"
		if background {
			name = "start_background_command"
		}
		t.Run(name, func(t *testing.T) {
			deadEnvd := httptest.NewServer(http.NotFoundHandler())
			deadEnvd.Close()

			var newStarts atomic.Int32
			newEnvd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/Start") {
					newStarts.Add(1)
					w.Header().Set("Content-Type", "application/connect+json")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(connectStartFrame(99))
					_, _ = w.Write(connectEndFrame(0))
					return
				}
				http.NotFound(w, r)
			}))
			defer newEnvd.Close()

			var connects atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/sandboxes/sbx_dial/connect" {
					if connects.Add(1) == 1 {
						_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_dial","envdURL":%q}`, deadEnvd.URL)
					} else {
						_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_dial","envdURL":%q}`, newEnvd.URL)
					}
					return
				}
				http.NotFound(w, r)
			}))
			defer api.Close()

			provider := NewProvider(config.E2BConfig{
				APIKey:         "e2b_0000000000000000000000000000000000000000",
				APIURL:         api.URL,
				SandboxURL:     api.URL,
				RequestTimeout: 2 * time.Second,
				SandboxTimeout: 20 * time.Second,
			})
			if err := provider.SetTimeout(t.Context(), "sbx_dial", 20*time.Second); err != nil {
				t.Fatalf("warm SetTimeout() error = %v", err)
			}
			var err error
			if background {
				err = provider.StartBackgroundCommand(t.Context(), "sbx_dial", "echo ok", nil)
			} else {
				_, err = provider.RunCommand(t.Context(), "sbx_dial", CommandRequest{Command: "echo ok", Timeout: time.Second})
			}
			if err != nil {
				t.Fatalf("command error = %v, want nil after single dial retry", err)
			}
			if newStarts.Load() != 1 || connects.Load() != 2 {
				t.Fatalf("newStarts=%d connects=%d, want 1/2", newStarts.Load(), connects.Load())
			}
		})
	}
}

func TestLateConnectInvalidatedByPauseDoesNotStartCommand(t *testing.T) {
	var starts atomic.Int32
	envd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		starts.Add(1)
		w.Header().Set("Content-Type", "application/connect+json")
		_, _ = w.Write(connectStartFrame(19))
	}))
	defer envd.Close()

	entered := make(chan struct{})
	release := make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/sandboxes/sbx_stale_start/pause":
			w.WriteHeader(http.StatusNoContent)
		case "/sandboxes/sbx_stale_start/connect":
			close(entered)
			<-release
			_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_stale_start","envdURL":%q}`, envd.URL)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()

	provider := NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         api.URL,
		SandboxURL:     api.URL,
		RequestTimeout: 2 * time.Second,
		SandboxTimeout: 20 * time.Second,
	})
	done := make(chan error, 1)
	go func() {
		done <- provider.StartBackgroundCommand(t.Context(), "sbx_stale_start", "echo side-effect", nil)
	}()
	<-entered
	pauseDone := make(chan error, 1)
	go func() {
		pauseDone <- provider.Pause(t.Context(), "sbx_stale_start")
	}()
	if err := <-done; !errors.Is(err, errStaleSandboxConnect) {
		close(release)
		t.Fatalf("StartBackgroundCommand() error = %v, want %v", err, errStaleSandboxConnect)
	}
	close(release)
	if err := <-pauseDone; err != nil {
		t.Fatalf("Pause() error = %v", err)
	}
	if starts.Load() != 0 {
		t.Fatalf("Start calls on invalidated endpoint = %d, want 0", starts.Load())
	}
}

func TestStaleHandleFailureDoesNotEvictNewerReplacementHandle(t *testing.T) {
	var connects atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	oldEnvd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer oldEnvd.Close()

	freshEnvd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/connect+json")
		_, _ = w.Write(connectStartFrame(21))
	}))
	defer freshEnvd.Close()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/sandboxes/sbx_evict_new/connect" {
			if connects.Add(1) == 1 {
				_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_evict_new","envdURL":%q}`, oldEnvd.URL)
			} else {
				_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_evict_new","envdURL":%q}`, freshEnvd.URL)
			}
			return
		}
		http.NotFound(w, r)
	}))
	defer api.Close()

	provider := NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         api.URL,
		SandboxURL:     api.URL,
		RequestTimeout: 2 * time.Second,
		SandboxTimeout: 20 * time.Second,
	})
	if err := provider.SetTimeout(t.Context(), "sbx_evict_new", 20*time.Second); err != nil {
		t.Fatalf("warm SetTimeout() error = %v", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- provider.StartBackgroundCommand(t.Context(), "sbx_evict_new", "echo old", nil)
	}()
	<-entered
	if err := provider.ResumeSandbox(t.Context(), "sbx_evict_new", 20*time.Second); err != nil {
		t.Fatalf("ResumeSandbox() error = %v", err)
	}
	close(release)
	if err := <-done; err == nil {
		t.Fatal("expected old Start failure")
	}
	if err := provider.StartBackgroundCommand(t.Context(), "sbx_evict_new", "echo new", nil); err != nil {
		t.Fatalf("subsequent StartBackgroundCommand() error = %v", err)
	}
	if connects.Load() != 2 {
		t.Fatalf("connects = %d, want 2 (stale failure evicted newer handle)", connects.Load())
	}
}

func TestCanceledOrTimedOutContextDoesNotTriggerConnect(t *testing.T) {
	t.Run("already canceled SetTimeout does not POST connect", func(t *testing.T) {
		var connects atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			connects.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_cancel","envdURL":"http://127.0.0.1:1"}`)
		}))
		defer server.Close()

		provider := NewProvider(config.E2BConfig{
			APIKey:         "e2b_0000000000000000000000000000000000000000",
			APIURL:         server.URL,
			SandboxURL:     server.URL,
			RequestTimeout: time.Second,
			SandboxTimeout: 20 * time.Second,
		})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := provider.SetTimeout(ctx, "sbx_cancel", 20*time.Second)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("SetTimeout(canceled) error = %v, want context.Canceled", err)
		}
		time.Sleep(50 * time.Millisecond)
		if connects.Load() != 0 {
			t.Fatalf("already canceled SetTimeout issued %d connects, want 0", connects.Load())
		}
		if _, cached := provider.handles.get("sbx_cancel", time.Now()); cached {
			t.Fatal("already canceled SetTimeout populated handle cache")
		}
	})

	t.Run("already canceled ResumeSandbox does not evict or POST connect", func(t *testing.T) {
		var connects atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			connects.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_cancel_resume","envdURL":"http://127.0.0.1:1"}`)
		}))
		defer server.Close()

		provider := NewProvider(config.E2BConfig{
			APIKey:         "e2b_0000000000000000000000000000000000000000",
			APIURL:         server.URL,
			SandboxURL:     server.URL,
			RequestTimeout: time.Second,
			SandboxTimeout: 20 * time.Second,
		})
		provider.handles.put("sbx_cancel_resume", &e2b.Sandbox{SandboxID: "sbx_cancel_resume"}, 10*time.Second, time.Now())
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := provider.ResumeSandbox(ctx, "sbx_cancel_resume", 20*time.Second); !errors.Is(err, context.Canceled) {
			t.Fatalf("ResumeSandbox(canceled) error = %v, want context.Canceled", err)
		}
		if connects.Load() != 0 {
			t.Fatalf("connects = %d, want 0", connects.Load())
		}
		if _, cached := provider.handles.get("sbx_cancel_resume", time.Now()); !cached {
			t.Fatal("canceled ResumeSandbox evicted healthy cached handle")
		}
	})

	t.Run("hot SetTimeout deadline does not evict or fall back to connect", func(t *testing.T) {
		var connects atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/sandboxes":
				_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_hot_deadline","templateID":"base","envdVersion":"0.1.0","envdURL":"http://127.0.0.1:1"}`)
			case "/sandboxes/sbx_hot_deadline/timeout":
				time.Sleep(120 * time.Millisecond)
				w.WriteHeader(http.StatusNoContent)
			case "/sandboxes/sbx_hot_deadline/connect":
				connects.Add(1)
				_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_hot_deadline","envdURL":"http://127.0.0.1:1"}`)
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
		if _, err := provider.Create(t.Context(), db.Environment{}, nil, Resolution{Template: "base", Timeout: 20 * time.Second, AllowInternetAccess: true}); err != nil {
			t.Fatalf("Create() error = %v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
		defer cancel()
		err := provider.SetTimeout(ctx, "sbx_hot_deadline", 20*time.Second)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("hot SetTimeout() error = %v, want context.DeadlineExceeded", err)
		}
		time.Sleep(50 * time.Millisecond)
		if connects.Load() != 0 {
			t.Fatalf("hot SetTimeout deadline triggered %d connects, want 0", connects.Load())
		}
		if _, cached := provider.handles.get("sbx_hot_deadline", time.Now()); !cached {
			t.Fatal("hot SetTimeout deadline evicted healthy handle")
		}
	})

	t.Run("hot SetTimeout non-cancel failure falls back to connect", func(t *testing.T) {
		var timeouts atomic.Int32
		var connects atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/sandboxes":
				_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_hot_fallback","templateID":"base","envdVersion":"0.1.0","envdURL":"http://127.0.0.1:1"}`)
			case "/sandboxes/sbx_hot_fallback/timeout":
				timeouts.Add(1)
				http.Error(w, `{"message":"sandbox is paused"}`, http.StatusConflict)
			case "/sandboxes/sbx_hot_fallback/connect":
				connects.Add(1)
				_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_hot_fallback","envdURL":"http://127.0.0.1:1"}`)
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
		if _, err := provider.Create(t.Context(), db.Environment{}, nil, Resolution{Template: "base", Timeout: 20 * time.Second, AllowInternetAccess: true}); err != nil {
			t.Fatalf("Create() error = %v", err)
		}
		if err := provider.SetTimeout(t.Context(), "sbx_hot_fallback", 20*time.Second); err != nil {
			t.Fatalf("SetTimeout() error = %v, want fallback connect success", err)
		}
		if timeouts.Load() != 1 || connects.Load() != 1 {
			t.Fatalf("timeouts=%d connects=%d, want 1/1", timeouts.Load(), connects.Load())
		}
	})
}

func TestSingleflightConnectIsolatesLeaderCancellation(t *testing.T) {
	var connects atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sandboxes/sbx_leader/connect":
			if connects.Add(1) == 1 {
				close(entered)
				<-release
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_leader","envdURL":"http://127.0.0.1:1"}`)
		case "/sandboxes/sbx_leader/timeout":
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
		RequestTimeout: 2 * time.Second,
		SandboxTimeout: 20 * time.Second,
	})
	leaderCtx, cancelLeader := context.WithCancel(t.Context())
	leaderDone := make(chan error, 1)
	go func() {
		leaderDone <- provider.SetTimeout(leaderCtx, "sbx_leader", 20*time.Second)
	}()
	<-entered
	cancelLeader()
	if err := <-leaderDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader error = %v, want context.Canceled", err)
	}
	go func() {
		time.Sleep(25 * time.Millisecond)
		close(release)
	}()
	if err := provider.SetTimeout(t.Context(), "sbx_leader", 20*time.Second); err != nil {
		t.Fatalf("follower SetTimeout() error = %v", err)
	}
	if connects.Load() != 1 {
		t.Fatalf("connects = %d, want 1", connects.Load())
	}
}

func TestResumeSandboxValidationAndDefaultTimeout(t *testing.T) {
	var connects atomic.Int32
	var timeoutCalls atomic.Int32
	var connectTimeout int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/sandboxes/sbx_zero/connect":
			connects.Add(1)
			var body struct {
				Timeout int `json:"timeout"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			connectTimeout = body.Timeout
			_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_zero","envdURL":"http://127.0.0.1:1"}`)
		case "/sandboxes/sbx_zero/timeout":
			timeoutCalls.Add(1)
			http.Error(w, `{"message":"unexpected timeout call"}`, http.StatusBadRequest)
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
		SandboxTimeout: 25 * time.Second,
	})
	if err := provider.ResumeSandbox(t.Context(), "   ", 20*time.Second); err == nil {
		t.Fatal("ResumeSandbox(empty) expected validation error")
	}
	if connects.Load() != 0 {
		t.Fatalf("empty sandboxID issued %d connects, want 0", connects.Load())
	}
	if err := provider.ResumeSandbox(t.Context(), "sbx_zero", 0); err != nil {
		t.Fatalf("ResumeSandbox(timeout=0) error = %v", err)
	}
	if connects.Load() != 1 || timeoutCalls.Load() != 0 || connectTimeout != 25 {
		t.Fatalf("connects=%d timeoutCalls=%d connectTimeout=%d, want 1/0/25", connects.Load(), timeoutCalls.Load(), connectTimeout)
	}
}

func TestCommandStartTimeoutsRespectConfigWithoutFiveSecondClamp(t *testing.T) {
	cases := []struct {
		name           string
		requestTimeout time.Duration
		commandTimeout time.Duration
		wantTimeoutMs  int
		wantReqMs      int
	}{
		{name: "respects 10s without 5s clamp", requestTimeout: 10 * time.Second, commandTimeout: 10 * time.Second, wantTimeoutMs: 10000, wantReqMs: 10000},
		{name: "caps request timeout at command timeout", requestTimeout: 60 * time.Second, commandTimeout: 10 * time.Second, wantTimeoutMs: 10000, wantReqMs: 10000},
		{name: "caps request timeout at config request timeout", requestTimeout: 10 * time.Second, commandTimeout: 60 * time.Second, wantTimeoutMs: 60000, wantReqMs: 10000},
		{name: "unset config request timeout uses command timeout", requestTimeout: 0, commandTimeout: 12 * time.Second, wantTimeoutMs: 12000, wantReqMs: 12000},
		{name: "sub-millisecond positive timeout clamps up to 1ms", requestTimeout: 10 * time.Second, commandTimeout: 500 * time.Microsecond, wantTimeoutMs: 1, wantReqMs: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotTimeoutMs, gotReqMs := commandStartTimeouts(tc.requestTimeout, tc.commandTimeout)
			if gotTimeoutMs != tc.wantTimeoutMs || gotReqMs != tc.wantReqMs {
				t.Fatalf("commandStartTimeouts(%s, %s) = (%d, %d), want (%d, %d)", tc.requestTimeout, tc.commandTimeout, gotTimeoutMs, gotReqMs, tc.wantTimeoutMs, tc.wantReqMs)
			}
		})
	}
}

func TestWithSandboxHandlePreservesReconnectErrors(t *testing.T) {
	t.Run("stale write 502 followed by connect 404 returns ErrSandboxNotFound", func(t *testing.T) {
		var connects atomic.Int32
		var serverURL string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/sandboxes":
				_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_gone_write","templateID":"base","envdVersion":"0.1.0","envdURL":%q}`, serverURL)
			case "/files":
				http.Error(w, `{"message":"bad gateway"}`, http.StatusBadGateway)
			case "/sandboxes/sbx_gone_write/connect":
				connects.Add(1)
				http.Error(w, `{"message":"sandbox not found"}`, http.StatusNotFound)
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
			RequestTimeout: time.Second,
			SandboxTimeout: 20 * time.Second,
		})
		if _, err := provider.Create(t.Context(), db.Environment{}, nil, Resolution{Template: "base", Timeout: 20 * time.Second, AllowInternetAccess: true}); err != nil {
			t.Fatalf("Create() error = %v", err)
		}
		err := provider.WriteFile(t.Context(), "sbx_gone_write", "/tmp/cfg.json", []byte(`{}`))
		if !errors.Is(err, sandboxruntime.ErrSandboxNotFound) {
			t.Fatalf("WriteFile() error = %v, want ErrSandboxNotFound", err)
		}
		if connects.Load() != 1 {
			t.Fatalf("connects = %d, want 1", connects.Load())
		}
	})

	t.Run("stale dial followed by slow reconnect returns context.DeadlineExceeded", func(t *testing.T) {
		deadEnvd := httptest.NewServer(http.NotFoundHandler())
		deadEnvd.Close()

		var connects atomic.Int32
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if connects.Add(1) > 1 {
				time.Sleep(200 * time.Millisecond)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_retry_deadline","envdURL":%q}`, deadEnvd.URL)
		}))
		defer api.Close()

		provider := NewProvider(config.E2BConfig{
			APIKey:         "e2b_0000000000000000000000000000000000000000",
			APIURL:         api.URL,
			SandboxURL:     api.URL,
			RequestTimeout: time.Second,
			SandboxTimeout: 20 * time.Second,
		})
		if err := provider.SetTimeout(t.Context(), "sbx_retry_deadline", 20*time.Second); err != nil {
			t.Fatalf("warm SetTimeout() error = %v", err)
		}
		_, err := provider.RunCommand(t.Context(), "sbx_retry_deadline", CommandRequest{Command: "echo x", Timeout: 90 * time.Millisecond})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("RunCommand() error = %v, want context.DeadlineExceeded", err)
		}
	})
}

func TestHandleCacheEnforcesCapacityLimitAndSweepsExpiredTail(t *testing.T) {
	t.Run("LRU eviction respects maxEntries", func(t *testing.T) {
		cache := sandboxHandleCache{maxEntries: 3}
		now := time.Now()
		s1 := &e2b.Sandbox{SandboxID: "s1"}
		s2 := &e2b.Sandbox{SandboxID: "s2"}
		s3 := &e2b.Sandbox{SandboxID: "s3"}
		s4 := &e2b.Sandbox{SandboxID: "s4"}
		cache.put("s1", s1, 10*time.Second, now)
		cache.put("s2", s2, 10*time.Second, now)
		cache.put("s3", s3, 10*time.Second, now)
		if got, ok := cache.get("s1", now); !ok || got != s1 {
			t.Fatalf("get(s1) = (%v, %t), want hit", got, ok)
		}
		cache.put("s4", s4, 10*time.Second, now)
		if _, ok := cache.get("s2", now); ok {
			t.Fatal("least recently used s2 should have been evicted")
		}
		if len(cache.entries) != 3 {
			t.Fatalf("len(entries) = %d, want 3", len(cache.entries))
		}
	})

	t.Run("default capacity caps bursts and single get sweeps expired tail", func(t *testing.T) {
		var cache sandboxHandleCache
		now := time.Now()
		for i := range 5000 {
			id := fmt.Sprintf("sbx_%d", i)
			cache.put(id, &e2b.Sandbox{SandboxID: id}, time.Second, now)
		}
		if got := len(cache.entries); got != defaultMaxCachedHandles {
			t.Fatalf("len(entries) = %d, want %d", got, defaultMaxCachedHandles)
		}
		if _, ok := cache.get("sbx_4999", now.Add(2*time.Second)); ok {
			t.Fatal("expired entry returned after TTL")
		}
		if got := len(cache.entries); got != 0 {
			t.Fatalf("retained expired entries after single get = %d, want 0", got)
		}
	})
}

func TestStartBackgroundCommandKillsProcessWhenStdinCanceled(t *testing.T) {
	var kills atomic.Int32
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	envd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/Start"):
			w.Header().Set("Content-Type", "application/connect+json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(connectStartFrame(11))
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			<-r.Context().Done()
		case strings.HasSuffix(r.URL.Path, "/SendInput"):
			cancel()
			time.Sleep(25 * time.Millisecond)
		case strings.HasSuffix(r.URL.Path, "/SendSignal"):
			kills.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("{}"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer envd.Close()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_bg_kill","envdURL":%q}`, envd.URL)
	}))
	defer api.Close()

	provider := NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         api.URL,
		SandboxURL:     api.URL,
		RequestTimeout: 2 * time.Second,
		SandboxTimeout: 20 * time.Second,
	})
	err := provider.StartBackgroundCommand(ctx, "sbx_bg_kill", "cat", []byte("test"))
	if err == nil {
		t.Fatal("expected stdin cancel error")
	}
	if kills.Load() != 1 {
		t.Fatalf("Kill RPC count = %d, want 1 (err=%v)", kills.Load(), err)
	}
}

func TestCachedFallbackDoesNotWakeSandboxAfterPause(t *testing.T) {
	t.Run("cached command dial failure held across Pause does not reconnect or start", func(t *testing.T) {
		deadEnvd := httptest.NewServer(http.NotFoundHandler())
		deadEnvd.Close()

		var newStarts atomic.Int32
		newEnvd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			newStarts.Add(1)
			w.Header().Set("Content-Type", "application/connect+json")
			_, _ = w.Write(connectStartFrame(55))
		}))
		defer newEnvd.Close()

		var connects atomic.Int32
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/sandboxes/sbx_pause_cmd/connect":
				if connects.Add(1) == 1 {
					_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_pause_cmd","envdURL":%q}`, deadEnvd.URL)
				} else {
					_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_pause_cmd","envdURL":%q}`, newEnvd.URL)
				}
			case "/sandboxes/sbx_pause_cmd/pause":
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		}))
		defer api.Close()

		provider := NewProvider(config.E2BConfig{
			APIKey:         "e2b_0000000000000000000000000000000000000000",
			APIURL:         api.URL,
			SandboxURL:     api.URL,
			RequestTimeout: 2 * time.Second,
			SandboxTimeout: 20 * time.Second,
		})
		if err := provider.SetTimeout(t.Context(), "sbx_pause_cmd", 20*time.Second); err != nil {
			t.Fatalf("warm SetTimeout() error = %v", err)
		}

		firstFailed := make(chan struct{})
		releaseRetry := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			_, err := withSandboxHandle(provider, t.Context(), "sbx_pause_cmd", 0, isUnacceptedCommandStartError, func(sandbox *e2b.Sandbox) (struct{}, error) {
				traceCtx, tracker := withStartAttemptTrace(t.Context())
				_, startErr := sandbox.Commands.Run(traceCtx, "echo side-effect", &e2b.CommandStartOpts{Background: true})
				if startErr != nil {
					close(firstFailed)
					<-releaseRetry
					return struct{}{}, wrapUnacceptedStartError(startErr, tracker.unaccepted())
				}
				return struct{}{}, nil
			})
			done <- err
		}()

		<-firstFailed
		if err := provider.Pause(t.Context(), "sbx_pause_cmd"); err != nil {
			t.Fatalf("Pause() error = %v", err)
		}
		close(releaseRetry)

		err := <-done
		if !errors.Is(err, errStaleSandboxConnect) {
			t.Fatalf("command error = %v, want %v", err, errStaleSandboxConnect)
		}
		if connects.Load() != 1 || newStarts.Load() != 0 {
			t.Fatalf("connects=%d newStarts=%d, want 1/0", connects.Load(), newStarts.Load())
		}
	})

	t.Run("cached SetTimeout 409 held across Pause does not reconnect", func(t *testing.T) {
		var connects atomic.Int32
		entered := make(chan struct{})
		release := make(chan struct{})
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/sandboxes/sbx_pause_timeout/connect":
				connects.Add(1)
				_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_pause_timeout","envdURL":"http://127.0.0.1:1"}`)
			case "/sandboxes/sbx_pause_timeout/timeout":
				close(entered)
				<-release
				http.Error(w, `{"message":"conflict"}`, http.StatusConflict)
			case "/sandboxes/sbx_pause_timeout/pause":
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		}))
		defer api.Close()

		provider := NewProvider(config.E2BConfig{
			APIKey:         "e2b_0000000000000000000000000000000000000000",
			APIURL:         api.URL,
			SandboxURL:     api.URL,
			RequestTimeout: 2 * time.Second,
			SandboxTimeout: 20 * time.Second,
		})
		if err := provider.SetTimeout(t.Context(), "sbx_pause_timeout", 20*time.Second); err != nil {
			t.Fatalf("warm SetTimeout() error = %v", err)
		}

		done := make(chan error, 1)
		go func() {
			done <- provider.SetTimeout(t.Context(), "sbx_pause_timeout", 20*time.Second)
		}()

		<-entered
		if err := provider.Pause(t.Context(), "sbx_pause_timeout"); err != nil {
			t.Fatalf("Pause() error = %v", err)
		}
		close(release)

		if err := <-done; !errors.Is(err, errStaleSandboxConnect) {
			t.Fatalf("SetTimeout() error = %v, want %v", err, errStaleSandboxConnect)
		}
		if connects.Load() != 1 {
			t.Fatalf("connects = %d, want 1", connects.Load())
		}
	})

	t.Run("cached LocalPortLookup 404 held across Pause does not reconnect", func(t *testing.T) {
		var connects atomic.Int32
		entered := make(chan struct{})
		release := make(chan struct{})
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/sandboxes/sbx_pause_port/connect":
				connects.Add(1)
				_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_pause_port","envdURL":"http://127.0.0.1:1"}`)
			case "/sandboxes/sbx_pause_port/ports/3001":
				close(entered)
				<-release
				http.NotFound(w, r)
			case "/sandboxes/sbx_pause_port/pause":
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		}))
		defer api.Close()

		provider := NewProvider(config.E2BConfig{
			LocalPortLookup: true,
			APIKey:          "e2b_0000000000000000000000000000000000000000",
			APIURL:          api.URL,
			SandboxURL:      api.URL,
			RequestTimeout:  2 * time.Second,
			SandboxTimeout:  20 * time.Second,
		})
		if err := provider.SetTimeout(t.Context(), "sbx_pause_port", 20*time.Second); err != nil {
			t.Fatalf("warm SetTimeout() error = %v", err)
		}

		done := make(chan error, 1)
		go func() {
			_, err := provider.ServiceEndpoint(t.Context(), "sbx_pause_port", 3001, "/mcp")
			done <- err
		}()

		<-entered
		if err := provider.Pause(t.Context(), "sbx_pause_port"); err != nil {
			t.Fatalf("Pause() error = %v", err)
		}
		close(release)

		if err := <-done; !errors.Is(err, errStaleSandboxConnect) {
			t.Fatalf("ServiceEndpoint() error = %v, want %v", err, errStaleSandboxConnect)
		}
		if connects.Load() != 1 {
			t.Fatalf("connects = %d, want 1", connects.Load())
		}
	})

	t.Run("bounded epoch eviction fails closed via evictedFloor", func(t *testing.T) {
		cache := sandboxHandleCache{maxEntries: 2}
		now := time.Now()
		cache.put("sbx_a", &e2b.Sandbox{SandboxID: "sbx_a"}, 10*time.Second, now)
		_, epochA, ok := cache.getWithEpoch("sbx_a", now)
		if !ok || epochA != 0 {
			t.Fatalf("getWithEpoch(sbx_a) = (%d, %t), want (0, true)", epochA, ok)
		}
		cache.evict("sbx_1")
		cache.evict("sbx_2")
		cache.evict("sbx_3")
		if len(cache.epochs) != 2 {
			t.Fatalf("len(epochs) = %d, want 2", len(cache.epochs))
		}
		if _, _, _, err := cache.acquireConnectFlight("sbx_a", epochA, time.Second); !errors.Is(err, errStaleSandboxConnect) {
			t.Fatalf("acquireConnectFlight(sbx_a) error = %v, want %v", err, errStaleSandboxConnect)
		}
	})
}

func TestLateSetTimeoutCallerRenewsStaleSharedConnect(t *testing.T) {
	t.Run("explicitly renews timeout and refreshes cache when shared connect predates caller", func(t *testing.T) {
		var connects atomic.Int32
		var timeouts atomic.Int32
		connectEntered := make(chan struct{})
		releaseConnect := make(chan struct{})
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/sandboxes/sbx_stale_lease/connect":
				connects.Add(1)
				close(connectEntered)
				<-releaseConnect
				_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_stale_lease","envdURL":"http://127.0.0.1:1"}`)
			case "/sandboxes/sbx_stale_lease/timeout":
				timeouts.Add(1)
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		}))
		defer api.Close()

		provider := NewProvider(config.E2BConfig{
			APIKey:         "e2b_0000000000000000000000000000000000000000",
			APIURL:         api.URL,
			SandboxURL:     api.URL,
			RequestTimeout: 5 * time.Second,
			SandboxTimeout: time.Second,
		})
		firstDone := make(chan error, 1)
		go func() {
			firstDone <- provider.SetTimeout(t.Context(), "sbx_stale_lease", time.Second)
		}()
		<-connectEntered
		time.Sleep(1050 * time.Millisecond)

		secondDone := make(chan error, 1)
		go func() {
			secondDone <- provider.SetTimeout(t.Context(), "sbx_stale_lease", time.Second)
		}()
		time.Sleep(25 * time.Millisecond)
		close(releaseConnect)

		if err := <-firstDone; err != nil {
			t.Fatalf("first SetTimeout() error = %v", err)
		}
		if err := <-secondDone; err != nil {
			t.Fatalf("second SetTimeout() error = %v", err)
		}
		if connects.Load() != 1 || timeouts.Load() < 1 {
			t.Fatalf("connects=%d timeouts=%d, want 1 and >=1 explicit timeout renewal", connects.Load(), timeouts.Load())
		}
		if _, cached := provider.handles.get("sbx_stale_lease", time.Now()); !cached {
			t.Fatal("cache entry remained expired after stale shared connect renewal")
		}
	})

	t.Run("reconnects when stale shared connect lease already paused before explicit renewal", func(t *testing.T) {
		var connects atomic.Int32
		var timeouts atomic.Int32
		connectEntered := make(chan struct{})
		releaseConnect := make(chan struct{})
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/sandboxes/sbx_stale_paused/connect":
				if connects.Add(1) == 1 {
					close(connectEntered)
					<-releaseConnect
				}
				_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_stale_paused","envdURL":"http://127.0.0.1:1"}`)
			case "/sandboxes/sbx_stale_paused/timeout":
				timeouts.Add(1)
				http.Error(w, `{"message":"sandbox is paused"}`, http.StatusConflict)
			default:
				http.NotFound(w, r)
			}
		}))
		defer api.Close()

		provider := NewProvider(config.E2BConfig{
			APIKey:         "e2b_0000000000000000000000000000000000000000",
			APIURL:         api.URL,
			SandboxURL:     api.URL,
			RequestTimeout: 5 * time.Second,
			SandboxTimeout: time.Second,
		})
		firstDone := make(chan error, 1)
		go func() {
			firstDone <- provider.SetTimeout(t.Context(), "sbx_stale_paused", time.Second)
		}()
		<-connectEntered
		time.Sleep(1050 * time.Millisecond)

		secondDone := make(chan error, 1)
		go func() {
			secondDone <- provider.SetTimeout(t.Context(), "sbx_stale_paused", time.Second)
		}()
		time.Sleep(25 * time.Millisecond)
		close(releaseConnect)

		if err := <-firstDone; err != nil {
			t.Fatalf("first SetTimeout() error = %v", err)
		}
		if err := <-secondDone; err != nil {
			t.Fatalf("second SetTimeout() error = %v", err)
		}
		if connects.Load() < 2 || timeouts.Load() < 1 {
			t.Fatalf("connects=%d timeouts=%d, want >=2 connects and >=1 timeout attempt", connects.Load(), timeouts.Load())
		}
		if _, cached := provider.handles.get("sbx_stale_paused", time.Now()); !cached {
			t.Fatal("cache entry missing after reconnect from expired shared lease")
		}
	})

	t.Run("second slow connect after 409 is also explicitly renewed and fails without third connect", func(t *testing.T) {
		var connects atomic.Int32
		var timeouts atomic.Int32
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/sandboxes/sbx_double_slow/connect":
				connects.Add(1)
				time.Sleep(1050 * time.Millisecond)
				_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_double_slow","envdURL":"http://127.0.0.1:1"}`)
			case "/sandboxes/sbx_double_slow/timeout":
				timeouts.Add(1)
				http.Error(w, `{"message":"paused"}`, http.StatusConflict)
			default:
				http.NotFound(w, r)
			}
		}))
		defer api.Close()

		provider := NewProvider(config.E2BConfig{
			APIKey:         "e2b_0000000000000000000000000000000000000000",
			APIURL:         api.URL,
			SandboxURL:     api.URL,
			RequestTimeout: 3 * time.Second,
			SandboxTimeout: time.Second,
		})
		err := provider.SetTimeout(t.Context(), "sbx_double_slow", time.Second)
		if err == nil {
			t.Fatal("SetTimeout() succeeded with expired second connect despite 409")
		}
		if connects.Load() != 2 || timeouts.Load() != 2 {
			t.Fatalf("connects=%d timeouts=%d, want 2/2", connects.Load(), timeouts.Load())
		}
		if _, cached := provider.handles.get("sbx_double_slow", time.Now()); cached {
			t.Fatal("failed expired second connect remained cached")
		}
	})
}

type parkedDoneContext struct {
	context.Context
	once    sync.Once
	parked  chan struct{}
	release chan struct{}
}

func (c *parkedDoneContext) Done() <-chan struct{} {
	c.once.Do(func() {
		close(c.parked)
		<-c.release
	})
	return c.Context.Done()
}

func TestBufferedConnectResultRejectedAfterPauseOrKill(t *testing.T) {
	for _, action := range []string{"pause", "kill"} {
		t.Run(action, func(t *testing.T) {
			var starts atomic.Int32
			var connects atomic.Int32
			envd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				starts.Add(1)
				w.Header().Set("Content-Type", "application/connect+json")
				_, _ = w.Write(connectStartFrame(41))
			}))
			defer envd.Close()

			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/sandboxes/sbx_waiter/connect":
					connects.Add(1)
					_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_waiter","envdURL":%q}`, envd.URL)
				case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_waiter/pause":
					w.WriteHeader(http.StatusNoContent)
				case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/sbx_waiter":
					w.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(w, r)
				}
			}))
			defer api.Close()

			provider := NewProvider(config.E2BConfig{
				APIKey:         "e2b_0000000000000000000000000000000000000000",
				APIURL:         api.URL,
				SandboxURL:     api.URL,
				RequestTimeout: time.Second,
				SandboxTimeout: 20 * time.Second,
			})
			ctx := &parkedDoneContext{
				Context: t.Context(),
				parked:  make(chan struct{}),
				release: make(chan struct{}),
			}
			done := make(chan error, 1)
			go func() {
				done <- provider.StartBackgroundCommand(ctx, "sbx_waiter", "echo one", nil)
			}()
			<-ctx.parked

			deadline := time.Now().Add(time.Second)
			for {
				if _, ok := provider.handles.get("sbx_waiter", time.Now()); ok {
					break
				}
				if time.Now().After(deadline) {
					close(ctx.release)
					t.Fatal("timed out waiting for connect to enter cache")
				}
				time.Sleep(time.Millisecond)
			}

			var err error
			if action == "pause" {
				err = provider.Pause(t.Context(), "sbx_waiter")
			} else {
				err = provider.Kill(t.Context(), "sbx_waiter")
			}
			close(ctx.release)
			if err != nil {
				t.Fatalf("%s() error = %v", action, err)
			}
			if cmdErr := <-done; !errors.Is(cmdErr, errStaleSandboxConnect) {
				t.Fatalf("StartBackgroundCommand() error = %v, want %v", cmdErr, errStaleSandboxConnect)
			}
			if starts.Load() != 0 || connects.Load() != 1 {
				t.Fatalf("starts=%d connects=%d, want 0/1", starts.Load(), connects.Load())
			}
		})
	}
}

func TestLateRenewalDoesNotRestoreEvictedFailedEndpoint(t *testing.T) {
	var connects atomic.Int32
	var staleStarts atomic.Int32
	var freshStarts atomic.Int32
	var timeouts atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	renewEntered := make(chan struct{})
	renewRelease := make(chan struct{})

	stale := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		staleStarts.Add(1)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer stale.Close()

	fresh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		freshStarts.Add(1)
		w.Header().Set("Content-Type", "application/connect+json")
		_, _ = w.Write(connectStartFrame(43))
	}))
	defer fresh.Close()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/sandboxes/sbx_revive/connect":
			dst := fresh.URL
			if connects.Add(1) == 1 {
				dst = stale.URL
				close(entered)
				<-release
			}
			_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_revive","envdURL":%q}`, dst)
		case "/sandboxes/sbx_revive/timeout":
			if timeouts.Add(1) == 1 {
				close(renewEntered)
				<-renewRelease
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()

	provider := NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         api.URL,
		SandboxURL:     api.URL,
		RequestTimeout: 3 * time.Second,
		SandboxTimeout: 30 * time.Second,
	})
	leader := make(chan error, 1)
	follower := make(chan error, 1)
	go func() { leader <- provider.SetTimeout(t.Context(), "sbx_revive", 0) }()
	<-entered
	go func() { follower <- provider.SetTimeout(t.Context(), "sbx_revive", 0) }()
	time.Sleep(50 * time.Millisecond)
	close(release)
	<-renewEntered
	if err := <-leader; err != nil {
		t.Fatalf("leader SetTimeout() error = %v", err)
	}
	if err := provider.StartBackgroundCommand(t.Context(), "sbx_revive", "echo one", nil); err == nil {
		t.Fatal("first StartBackgroundCommand() expected 503 failure")
	}
	if _, before := provider.handles.get("sbx_revive", time.Now()); before {
		t.Fatal("failed handle was not evicted")
	}
	close(renewRelease)
	if err := <-follower; err != nil {
		t.Fatalf("follower SetTimeout() error = %v", err)
	}
	if _, after := provider.handles.get("sbx_revive", time.Now()); after {
		t.Fatal("late 204 renewal restored evicted failed handle")
	}
	if err := provider.StartBackgroundCommand(t.Context(), "sbx_revive", "echo two", nil); err != nil {
		t.Fatalf("second StartBackgroundCommand() error = %v", err)
	}
	if staleStarts.Load() != 1 || freshStarts.Load() != 1 || connects.Load() != 2 {
		t.Fatalf("staleStarts=%d freshStarts=%d connects=%d, want 1/1/2", staleStarts.Load(), freshStarts.Load(), connects.Load())
	}
}

func TestUnrelatedKillAfterHistoryCapacityDoesNotBlockActiveRenewal(t *testing.T) {
	for _, count := range []int{4095, 4096, 4097} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			var connects atomic.Int32
			entered := make(chan struct{})
			release := make(chan struct{})
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/sandboxes/sbx_active/connect":
					connects.Add(1)
					_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_active","envdURL":"http://127.0.0.1:1"}`)
				case "/sandboxes/sbx_active/timeout":
					close(entered)
					<-release
					http.Error(w, `{"message":"paused"}`, http.StatusConflict)
				case "/sandboxes/sbx_unrelated":
					w.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(w, r)
				}
			}))
			defer api.Close()

			provider := NewProvider(config.E2BConfig{
				APIKey:         "e2b_0000000000000000000000000000000000000000",
				APIURL:         api.URL,
				SandboxURL:     api.URL,
				RequestTimeout: time.Second,
				SandboxTimeout: 30 * time.Second,
			})
			for i := range count {
				provider.handles.evict(fmt.Sprintf("historical_%d", i))
			}
			if err := provider.SetTimeout(t.Context(), "sbx_active", 0); err != nil {
				t.Fatalf("warm SetTimeout() error = %v", err)
			}
			done := make(chan error, 1)
			go func() {
				done <- provider.SetTimeout(t.Context(), "sbx_active", 0)
			}()
			<-entered
			if err := provider.Kill(t.Context(), "sbx_unrelated"); err != nil {
				t.Fatalf("unrelated Kill() error = %v", err)
			}
			close(release)
			if err := <-done; err != nil {
				t.Fatalf("active renewal failed after unrelated kill: %v", err)
			}
			if connects.Load() != 2 {
				t.Fatalf("connects = %d, want 2", connects.Load())
			}
		})
	}
}

func TestWriteFileRejectsWhitespaceInputs(t *testing.T) {
	provider := NewProvider(config.E2BConfig{})
	if err := provider.WriteFile(t.Context(), "   ", "/tmp/a.txt", []byte("x")); err == nil || !strings.Contains(err.Error(), "sandbox id is required") {
		t.Fatalf("WriteFile(whitespace id) error = %v, want sandbox id required", err)
	}
	if err := provider.WriteFile(t.Context(), "sbx_ws", "   ", []byte("x")); err == nil || !strings.Contains(err.Error(), "sandbox file path is required") {
		t.Fatalf("WriteFile(whitespace path) error = %v, want sandbox file path required", err)
	}
}

func TestColdConnectAndResumeRejectLifecycleChangeBeforeAcquire(t *testing.T) {
	for _, path := range []string{"connect", "set_timeout", "resume_sandbox"} {
		for _, action := range []string{"pause", "kill"} {
			t.Run(path+"_"+action, func(t *testing.T) {
				var connects atomic.Int32
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch {
					case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_barrier/connect":
						connects.Add(1)
						_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_barrier","envdURL":"http://127.0.0.1:1"}`)
					case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_barrier/pause":
						w.WriteHeader(http.StatusNoContent)
					case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/sbx_barrier":
						w.WriteHeader(http.StatusNoContent)
					default:
						http.NotFound(w, r)
					}
				}))
				defer api.Close()

				provider := NewProvider(config.E2BConfig{
					APIKey:         "e2b_0000000000000000000000000000000000000000",
					APIURL:         api.URL,
					SandboxURL:     api.URL,
					RequestTimeout: time.Second,
					SandboxTimeout: 20 * time.Second,
				})
				entered := make(chan struct{})
				release := make(chan struct{})
				var once sync.Once
				provider.beforeAcquireConnect = func(string) {
					once.Do(func() {
						close(entered)
						<-release
					})
				}

				done := make(chan error, 1)
				go func() {
					switch path {
					case "connect":
						_, _, _, err := provider.connect(t.Context(), "sbx_barrier")
						done <- err
					case "set_timeout":
						done <- provider.SetTimeout(t.Context(), "sbx_barrier", 20*time.Second)
					case "resume_sandbox":
						done <- provider.ResumeSandbox(t.Context(), "sbx_barrier", 20*time.Second)
					}
				}()

				<-entered
				var err error
				if action == "pause" {
					err = provider.Pause(t.Context(), "sbx_barrier")
				} else {
					err = provider.Kill(t.Context(), "sbx_barrier")
				}
				close(release)
				if err != nil {
					t.Fatalf("%s() error = %v", action, err)
				}
				if gotErr := <-done; !errors.Is(gotErr, errStaleSandboxConnect) {
					t.Fatalf("%s error = %v, want %v", path, gotErr, errStaleSandboxConnect)
				}
				if connects.Load() != 0 {
					t.Fatalf("connects = %d, want 0 after %s", connects.Load(), action)
				}
			})
		}
	}
}

func TestStartedFlightCanceledBeforeRemoteConnectDoesNotDial(t *testing.T) {
	var connects atomic.Int32
	var pauses atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_pre_dial/connect":
			connects.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_pre_dial","envdURL":"http://127.0.0.1:1"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_pre_dial/pause":
			pauses.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()

	provider := NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         api.URL,
		SandboxURL:     api.URL,
		RequestTimeout: time.Second,
		SandboxTimeout: 20 * time.Second,
	})
	entered := make(chan struct{})
	release := make(chan struct{})
	provider.beforeRemoteConnect = func(string) {
		close(entered)
		<-release
	}

	connectDone := make(chan error, 1)
	go func() {
		_, _, _, err := provider.connect(t.Context(), "sbx_pre_dial")
		connectDone <- err
	}()
	<-entered

	pauseDone := make(chan error, 1)
	go func() {
		pauseDone <- provider.Pause(t.Context(), "sbx_pre_dial")
	}()

	deadline := time.Now().Add(time.Second)
	for {
		provider.handles.mu.Lock()
		active := provider.handles.lifecycles["sbx_pre_dial"] != nil
		provider.handles.mu.Unlock()
		if active {
			break
		}
		if time.Now().After(deadline) {
			close(release)
			t.Fatal("timed out waiting for Pause to enter lifecycle drain")
		}
		time.Sleep(time.Millisecond)
	}
	if pauses.Load() != 0 {
		close(release)
		t.Fatal("POST /pause issued before in-flight connect drained")
	}
	close(release)

	if err := <-pauseDone; err != nil {
		t.Fatalf("Pause() error = %v", err)
	}
	if err := <-connectDone; !errors.Is(err, errStaleSandboxConnect) {
		t.Fatalf("connect() error = %v, want %v", err, errStaleSandboxConnect)
	}
	if connects.Load() != 0 || pauses.Load() != 1 {
		t.Fatalf("connects=%d pauses=%d, want 0/1", connects.Load(), pauses.Load())
	}
}

func TestDualFlightOutOfOrderCompletionPreservesNewerHandle(t *testing.T) {
	var cache sandboxHandleCache
	now := time.Now()
	_, epoch1, _ := cache.getWithEpoch("sbx_dual", now)
	flight1, leader1, _, err := cache.acquireConnectFlight("sbx_dual", epoch1, time.Second)
	if err != nil || !leader1 {
		t.Fatalf("acquireConnectFlight(1) = (%v, %t, %v)", flight1, leader1, err)
	}
	defer flight1.cancel()

	epoch2 := cache.evict("sbx_dual")
	flight2, leader2, _, err := cache.acquireConnectFlight("sbx_dual", epoch2, time.Second)
	if err != nil || !leader2 {
		t.Fatalf("acquireConnectFlight(2) = (%v, %t, %v)", flight2, leader2, err)
	}
	defer flight2.cancel()

	h1 := &e2b.Sandbox{SandboxID: "sbx_dual"}
	h2 := &e2b.Sandbox{SandboxID: "sbx_dual"}
	if _, ok := cache.finishConnect("sbx_dual", flight2, h2, 10*time.Second, now); !ok {
		t.Fatal("newer flight2 failed to cache H2")
	}
	if _, ok := cache.finishConnect("sbx_dual", flight1, h1, 10*time.Second, now); ok {
		t.Fatal("late stale flight1 overwrote H2")
	}
	got, ok := cache.get("sbx_dual", now)
	if !ok || got != h2 {
		t.Fatalf("cache.get() = (%p, %t), want H2 (%p)", got, ok, h2)
	}
	if len(cache.inflight) != 0 || len(cache.flights) != 0 {
		t.Fatalf("inflight=%d flights=%d, want 0/0", len(cache.inflight), len(cache.flights))
	}

	_, epoch3, _ := cache.getWithEpoch("sbx_gen_guard", now)
	lowFlight, _, _, err := cache.acquireConnectFlight("sbx_gen_guard", epoch3, time.Second)
	if err != nil {
		t.Fatalf("acquireConnectFlight(low) error = %v", err)
	}
	defer lowFlight.cancel()
	highHandle := &e2b.Sandbox{SandboxID: "sbx_gen_guard"}
	cache.put("sbx_gen_guard", highHandle, 10*time.Second, now)
	if _, ok := cache.finishConnect("sbx_gen_guard", lowFlight, &e2b.Sandbox{SandboxID: "sbx_gen_guard"}, 10*time.Second, now); ok {
		t.Fatal("lower-generation flight overwrote higher-generation cached handle")
	}
	if got, ok := cache.get("sbx_gen_guard", now); !ok || got != highHandle {
		t.Fatalf("cache.get(sbx_gen_guard) = (%p, %t), want %p", got, ok, highHandle)
	}
}

func TestPauseDrainHonorsCallerCancellationWithoutRemotePause(t *testing.T) {
	var connects atomic.Int32
	var pauses atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_cancel_drain/connect":
			connects.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_cancel_drain","envdURL":"http://127.0.0.1:1"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_cancel_drain/pause":
			pauses.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()

	provider := NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         api.URL,
		SandboxURL:     api.URL,
		RequestTimeout: time.Second,
		SandboxTimeout: 20 * time.Second,
	})
	entered := make(chan struct{})
	release := make(chan struct{})
	provider.beforeRemoteConnect = func(string) {
		close(entered)
		<-release
	}

	connectDone := make(chan error, 1)
	go func() {
		_, _, _, err := provider.connect(t.Context(), "sbx_cancel_drain")
		connectDone <- err
	}()
	<-entered

	pauseCtx, cancelPause := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancelPause()
	pauseErr := provider.Pause(pauseCtx, "sbx_cancel_drain")
	if !errors.Is(pauseErr, context.DeadlineExceeded) {
		close(release)
		t.Fatalf("Pause() error = %v, want context.DeadlineExceeded", pauseErr)
	}
	if pauses.Load() != 0 {
		close(release)
		t.Fatalf("POST /pause calls = %d, want 0 when drain canceled", pauses.Load())
	}
	close(release)
	if err := <-connectDone; !errors.Is(err, errStaleSandboxConnect) {
		t.Fatalf("connect() error = %v, want %v", err, errStaleSandboxConnect)
	}
	if connects.Load() != 0 {
		t.Fatalf("connects = %d, want 0", connects.Load())
	}
}

func TestConnectRejectedWhilePauseExecutingRemoteCall(t *testing.T) {
	var connects atomic.Int32
	pauseEntered := make(chan struct{})
	releasePause := make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_during_pause/connect":
			connects.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_during_pause","envdURL":"http://127.0.0.1:1"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_during_pause/pause":
			close(pauseEntered)
			<-releasePause
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()

	provider := NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         api.URL,
		SandboxURL:     api.URL,
		RequestTimeout: time.Second,
		SandboxTimeout: 20 * time.Second,
	})
	pauseDone := make(chan error, 1)
	go func() {
		pauseDone <- provider.Pause(t.Context(), "sbx_during_pause")
	}()
	<-pauseEntered

	if _, _, _, err := provider.connect(t.Context(), "sbx_during_pause"); !errors.Is(err, errStaleSandboxConnect) {
		close(releasePause)
		t.Fatalf("connect() during Pause error = %v, want %v", err, errStaleSandboxConnect)
	}
	if err := provider.SetTimeout(t.Context(), "sbx_during_pause", 20*time.Second); !errors.Is(err, errStaleSandboxConnect) {
		close(releasePause)
		t.Fatalf("SetTimeout() during Pause error = %v, want %v", err, errStaleSandboxConnect)
	}
	close(releasePause)
	if err := <-pauseDone; err != nil {
		t.Fatalf("Pause() error = %v", err)
	}
	if connects.Load() != 0 {
		t.Fatalf("connects during Pause = %d, want 0", connects.Load())
	}
}

func TestStaleEpochCallerDoesNotPoisonNewerEpochCaller(t *testing.T) {
	var connects atomic.Int32
	connectEntered := make(chan struct{})
	releaseConnect := make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_no_poison/connect":
			connects.Add(1)
			close(connectEntered)
			<-releaseConnect
			_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_no_poison","envdURL":"http://127.0.0.1:1"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_no_poison/pause":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()

	provider := NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         api.URL,
		SandboxURL:     api.URL,
		RequestTimeout: 2 * time.Second,
		SandboxTimeout: 20 * time.Second,
	})
	staleParked := make(chan struct{})
	releaseStale := make(chan struct{})
	var parkedFirst atomic.Bool
	provider.beforeAcquireConnect = func(string) {
		if parkedFirst.CompareAndSwap(false, true) {
			close(staleParked)
			<-releaseStale
		}
	}

	staleDone := make(chan error, 1)
	go func() {
		_, _, _, err := provider.connect(t.Context(), "sbx_no_poison")
		staleDone <- err
	}()
	<-staleParked

	if err := provider.Pause(t.Context(), "sbx_no_poison"); err != nil {
		close(releaseStale)
		t.Fatalf("Pause() error = %v", err)
	}

	freshDone := make(chan error, 1)
	go func() {
		_, _, _, err := provider.connect(t.Context(), "sbx_no_poison")
		freshDone <- err
	}()
	<-connectEntered
	close(releaseStale)
	if err := <-staleDone; !errors.Is(err, errStaleSandboxConnect) {
		close(releaseConnect)
		t.Fatalf("stale caller error = %v, want %v", err, errStaleSandboxConnect)
	}
	close(releaseConnect)
	if err := <-freshDone; err != nil {
		t.Fatalf("newer-epoch caller poisoned by stale caller: %v", err)
	}
	if connects.Load() != 1 {
		t.Fatalf("connects = %d, want 1", connects.Load())
	}
}

func TestWaitingCommandUsesReplacementHandleInsteadOfReplacedStaleEndpoint(t *testing.T) {
	var connects, oldStarts, newStarts atomic.Int32
	oldEnvd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		oldStarts.Add(1)
		http.Error(w, "stale endpoint", http.StatusServiceUnavailable)
	}))
	defer oldEnvd.Close()

	freshEnvd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		newStarts.Add(1)
		w.Header().Set("Content-Type", "application/connect+json")
		_, _ = w.Write(connectStartFrame(42))
	}))
	defer freshEnvd.Close()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/sandboxes/sbx_replaced/timeout" {
			http.Error(w, `{"message":"paused"}`, http.StatusConflict)
			return
		}
		dst := oldEnvd.URL
		if connects.Add(1) > 1 {
			dst = freshEnvd.URL
		}
		_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_replaced","envdURL":%q}`, dst)
	}))
	defer api.Close()

	provider := NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         api.URL,
		SandboxURL:     api.URL,
		RequestTimeout: 3 * time.Second,
		SandboxTimeout: 30 * time.Second,
	})
	ctx := &parkedDoneContext{
		Context: t.Context(),
		parked:  make(chan struct{}),
		release: make(chan struct{}),
	}
	result := make(chan error, 1)
	go func() {
		result <- provider.StartBackgroundCommand(ctx, "sbx_replaced", "echo hi", nil)
	}()
	<-ctx.parked

	deadline := time.Now().Add(time.Second)
	for {
		if _, ok := provider.handles.get("sbx_replaced", time.Now()); ok {
			break
		}
		if time.Now().After(deadline) {
			close(ctx.release)
			t.Fatal("timed out waiting for H1 to enter cache")
		}
		time.Sleep(time.Millisecond)
	}
	if err := provider.SetTimeout(t.Context(), "sbx_replaced", 0); err != nil {
		close(ctx.release)
		t.Fatalf("replacement SetTimeout() error = %v", err)
	}
	close(ctx.release)
	if err := <-result; err != nil {
		t.Fatalf("StartBackgroundCommand() error = %v, want nil", err)
	}
	if oldStarts.Load() != 0 || newStarts.Load() != 1 || connects.Load() != 2 {
		t.Fatalf("oldStarts=%d newStarts=%d connects=%d, want 0/1/2", oldStarts.Load(), newStarts.Load(), connects.Load())
	}
}

func TestPauseAndKillDrainAcceptedRemoteConnectWithoutOverlap(t *testing.T) {
	for _, op := range []string{"pause", "kill"} {
		t.Run(op, func(t *testing.T) {
			entered, done := make(chan struct{}), make(chan struct{})
			var busy, overlap, running atomic.Bool
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/sandboxes/sbx_remote_drain/connect" {
					busy.Store(true)
					close(entered)
					time.Sleep(150 * time.Millisecond)
					running.Store(true)
					busy.Store(false)
					_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_remote_drain","envdURL":"http://127.0.0.1:1"}`)
					close(done)
					return
				}
				overlap.Store(busy.Load())
				running.Store(false)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer api.Close()

			provider := NewProvider(config.E2BConfig{
				APIKey:         "e2b_0000000000000000000000000000000000000000",
				APIURL:         api.URL,
				SandboxURL:     api.URL,
				RequestTimeout: 3 * time.Second,
				SandboxTimeout: 30 * time.Second,
			})
			connectDone := make(chan error, 1)
			go func() {
				connectDone <- provider.SetTimeout(t.Context(), "sbx_remote_drain", 0)
			}()
			<-entered

			var stopErr error
			if op == "pause" {
				stopErr = provider.Pause(t.Context(), "sbx_remote_drain")
			} else {
				stopErr = provider.Kill(t.Context(), "sbx_remote_drain")
			}
			<-done
			connectErr := <-connectDone
			if stopErr != nil {
				t.Fatalf("%s() error = %v, want nil", op, stopErr)
			}
			if !errors.Is(connectErr, errStaleSandboxConnect) {
				t.Fatalf("connect error = %v, want %v", connectErr, errStaleSandboxConnect)
			}
			if overlap.Load() || running.Load() {
				t.Fatalf("overlap=%t runningAfter=%t, want false/false", overlap.Load(), running.Load())
			}
		})
	}

	t.Run("ambiguous dispatched connect timeout fails Pause without remote pause", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		var pauses atomic.Int32
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if r.URL.Path == "/sandboxes/sbx_ambiguous/connect" {
				close(entered)
				<-release
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_ambiguous","envdURL":"http://127.0.0.1:1"}`)
				return
			}
			pauses.Add(1)
			w.WriteHeader(http.StatusNoContent)
		}))
		defer api.Close()
		defer close(release)

		provider := NewProvider(config.E2BConfig{
			APIKey:         "e2b_0000000000000000000000000000000000000000",
			APIURL:         api.URL,
			SandboxURL:     api.URL,
			RequestTimeout: 80 * time.Millisecond,
			SandboxTimeout: 30 * time.Second,
		})
		connectDone := make(chan error, 1)
		go func() {
			connectDone <- provider.SetTimeout(t.Context(), "sbx_ambiguous", 0)
		}()
		<-entered

		if err := provider.Pause(t.Context(), "sbx_ambiguous"); err == nil {
			t.Fatal("Pause() error = nil after ambiguous connect timeout, want non-nil error")
		}
		if err := <-connectDone; !errors.Is(err, errStaleSandboxConnect) {
			t.Fatalf("connect error = %v, want %v", err, errStaleSandboxConnect)
		}
		if pauses.Load() != 0 {
			t.Fatalf("POST /pause calls = %d, want 0 on uncertain connect drain", pauses.Load())
		}
	})
}

func TestFreshCallerDetachesFromFlightSupersededByEvictedFloor(t *testing.T) {
	for _, count := range []int{4095, 4096, 4097} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if calls.Add(1) == 1 {
					close(entered)
					<-release
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_floor","envdURL":"http://127.0.0.1:1"}`)
			}))
			defer api.Close()

			provider := NewProvider(config.E2BConfig{
				APIKey:         "e2b_0000000000000000000000000000000000000000",
				APIURL:         api.URL,
				SandboxURL:     api.URL,
				RequestTimeout: 3 * time.Second,
				SandboxTimeout: 30 * time.Second,
			})
			runConnect := func(ctx context.Context) <-chan error {
				ch := make(chan error, 1)
				go func() {
					_, _, _, err := provider.connect(ctx, "sbx_floor")
					ch <- err
				}()
				return ch
			}
			first := runConnect(t.Context())
			<-entered
			for i := range count {
				id := fmt.Sprintf("unrelated_%d", i)
				provider.handles.startLifecycle(id)
				provider.handles.finishLifecycle(id)
			}
			second := runConnect(t.Context())
			if count > defaultMaxCachedHandles {
				if err := <-second; err != nil {
					close(release)
					t.Fatalf("fresh caller error = %v, want nil (floor=%d snapshot=%d)", err, provider.handles.evictedFloor, provider.handles.globalEpoch)
				}
				close(release)
				if err := <-first; !errors.Is(err, errStaleSandboxConnect) {
					t.Fatalf("old caller error = %v, want %v", err, errStaleSandboxConnect)
				}
				if calls.Load() != 2 {
					t.Fatalf("connect calls = %d, want 2", calls.Load())
				}
				return
			}
			close(release)
			if err := <-first; err != nil {
				t.Fatalf("first caller error = %v", err)
			}
			if err := <-second; err != nil {
				t.Fatalf("second caller error = %v", err)
			}
		})
	}
}

func TestConcurrentLifecycleDrainDeadlinesAndStressLeaveMapsEmpty(t *testing.T) {
	var controls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sandboxes/sbx_stress/connect" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_stress","envdURL":"http://127.0.0.1:1"}`)
			return
		}
		controls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer api.Close()

	provider := NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         api.URL,
		SandboxURL:     api.URL,
		RequestTimeout: 3 * time.Second,
		SandboxTimeout: 30 * time.Second,
	})
	entered, release := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	provider.beforeRemoteConnect = func(string) {
		if first.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	}
	connectDone := make(chan error, 1)
	go func() {
		connectDone <- provider.SetTimeout(t.Context(), "sbx_stress", 0)
	}()
	<-entered

	stopCtx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	stops := make(chan error, 2)
	go func() { stops <- provider.Pause(stopCtx, "sbx_stress") }()
	go func() { stops <- provider.Kill(stopCtx, "sbx_stress") }()
	a, b := <-stops, <-stops
	close(release)
	<-connectDone
	if !errors.Is(a, context.DeadlineExceeded) || !errors.Is(b, context.DeadlineExceeded) || controls.Load() != 0 {
		t.Fatalf("a=%v b=%v controls=%d", a, b, controls.Load())
	}

	const total = 100
	var wg sync.WaitGroup
	for i := range total {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			switch i % 4 {
			case 0:
				if err := provider.Pause(t.Context(), "sbx_stress"); err != nil {
					t.Errorf("Pause() error = %v, want nil", err)
				}
			case 1:
				if err := provider.Kill(t.Context(), "sbx_stress"); err != nil {
					t.Errorf("Kill() error = %v, want nil", err)
				}
			case 2:
				if err := provider.SetTimeout(t.Context(), "sbx_stress", 0); err != nil && !errors.Is(err, errStaleSandboxConnect) {
					t.Errorf("SetTimeout() error = %v, want nil or stale", err)
				}
			case 3:
				if err := provider.ResumeSandbox(t.Context(), "sbx_stress", 0); err != nil && !errors.Is(err, errStaleSandboxConnect) {
					t.Errorf("ResumeSandbox() error = %v, want nil or stale", err)
				}
			}
		}(i)
	}
	wg.Wait()

	provider.handles.mu.Lock()
	retained := len(provider.handles.flights) + len(provider.handles.inflight) + len(provider.handles.lifecycles) + len(provider.handles.uncertain)
	provider.handles.mu.Unlock()
	if retained != 0 {
		t.Fatalf("retained active maps = %d, want 0", retained)
	}
}

func TestPauseAndKillUncertainConnectOutcomesAndRetryPersistence(t *testing.T) {
	for _, op := range []string{"pause", "kill"} {
		for _, mode := range []string{"reset", "partial", "504", "eof", "retry", "timeout", "404", "409"} {
			t.Run(op+"/"+mode, func(t *testing.T) {
				entered, reply, finish, done := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
				var controls atomic.Int32
				var active, overlap, running atomic.Bool
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					if r.URL.Path != "/sandboxes/sbx_r2_drain/connect" {
						controls.Add(1)
						overlap.Store(active.Load())
						running.Store(false)
						w.WriteHeader(http.StatusNoContent)
						return
					}
					active.Store(true)
					close(entered)
					<-reply
					defer close(done)
					if mode == "404" || mode == "409" {
						active.Store(false)
						status := http.StatusNotFound
						if mode == "409" {
							status = http.StatusConflict
						}
						http.Error(w, `{"message":"rejected"}`, status)
						return
					}
					if mode == "504" {
						w.Header().Set("Connection", "close")
						w.Header().Set("Content-Length", "29")
						w.WriteHeader(http.StatusGatewayTimeout)
						_, _ = fmt.Fprint(w, `{"message":"gateway timeout"}`)
						if flusher, ok := w.(http.Flusher); ok {
							flusher.Flush()
						}
					} else if mode != "timeout" {
						conn, buf, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						if mode == "reset" {
							_, _ = fmt.Fprint(buf, "HTTP/1.1 200 OK\r\nContent-Length: 120\r\n\r\n{")
							_ = buf.Flush()
							time.Sleep(10 * time.Millisecond)
							if tcpConn, ok := conn.(*net.TCPConn); ok {
								_ = tcpConn.SetLinger(0)
							}
						}
						if mode == "partial" {
							_, _ = fmt.Fprint(buf, "HTTP/1.1 20")
							_ = buf.Flush()
						}
						_ = conn.Close()
					}
					<-finish
					running.Store(true)
					active.Store(false)
				}))
				defer api.Close()

				reqTimeout := 3 * time.Second
				if mode == "timeout" {
					reqTimeout = 120 * time.Millisecond
				}
				provider := NewProvider(config.E2BConfig{
					APIKey:         "e2b_0000000000000000000000000000000000000000",
					APIURL:         api.URL,
					SandboxURL:     api.URL,
					RequestTimeout: reqTimeout,
					SandboxTimeout: 30 * time.Second,
				})
				connectDone := make(chan error, 1)
				go func() {
					connectDone <- provider.SetTimeout(t.Context(), "sbx_r2_drain", 0)
				}()
				<-entered
				provider.handles.mu.Lock()
				flight := provider.handles.flights["sbx_r2_drain"]
				provider.handles.mu.Unlock()

				stop := provider.Pause
				if op == "kill" {
					stop = provider.Kill
				}
				stopped := make(chan error, 1)
				go func() {
					stopped <- stop(t.Context(), "sbx_r2_drain")
				}()
				staleErr := <-connectDone
				close(reply)
				err := <-stopped
				if mode == "retry" && op == "pause" {
					if err == nil {
						t.Error("first pause succeeded despite EOF")
					}
					err = stop(t.Context(), "sbx_r2_drain")
				}
				close(finish)
				<-done
				<-flight.done
				if !errors.Is(staleErr, errStaleSandboxConnect) {
					t.Fatalf("waiter error = %v, want %v", staleErr, errStaleSandboxConnect)
				}
				if op == "kill" {
					provider.handles.mu.Lock()
					uncertainLen := len(provider.handles.uncertain)
					provider.handles.mu.Unlock()
					if err != nil || controls.Load() != 1 || uncertainLen != 0 {
						t.Fatalf("kill %s: err=%v controls=%d uncertain=%d, want nil/1/0", mode, err, controls.Load(), uncertainLen)
					}
				} else if mode == "404" || mode == "409" {
					if err != nil || controls.Load() != 1 {
						t.Fatalf("definitive %s rejection: err=%v controls=%d, want nil/1", mode, err, controls.Load())
					}
				} else if err == nil || controls.Load() != 0 {
					t.Fatalf("uncertain %s outcome: err=%v controls=%d overlap=%t running=%t, want non-nil/0", mode, err, controls.Load(), overlap.Load(), running.Load())
				}
			})
		}
	}

	for _, reconcileStatus := range []int{http.StatusOK, http.StatusCreated, http.StatusNotFound} {
		t.Run(fmt.Sprintf("reconcile_%d_clears_uncertain_state", reconcileStatus), func(t *testing.T) {
			var connects, pauses atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if r.URL.Path == "/sandboxes/sbx_reconcile/connect" {
					if connects.Add(1) == 1 {
						conn, _, err := w.(http.Hijacker).Hijack()
						if err == nil {
							_ = conn.Close()
						}
						return
					}
					if reconcileStatus == http.StatusOK || reconcileStatus == http.StatusCreated {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(reconcileStatus)
						_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_reconcile","envdURL":"http://127.0.0.1:1"}`)
						return
					}
					http.Error(w, `{"message":"rejected"}`, reconcileStatus)
					return
				}
				pauses.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer api.Close()

			provider := NewProvider(config.E2BConfig{
				APIKey:         "e2b_0000000000000000000000000000000000000000",
				APIURL:         api.URL,
				SandboxURL:     api.URL,
				RequestTimeout: 2 * time.Second,
				SandboxTimeout: 30 * time.Second,
			})
			if err := provider.SetTimeout(t.Context(), "sbx_reconcile", 0); err == nil {
				t.Fatal("initial EOF SetTimeout() error = nil, want error")
			}
			if err := provider.Pause(t.Context(), "sbx_reconcile"); err == nil || pauses.Load() != 0 {
				t.Fatalf("Pause() after EOF = (%v, pauses=%d), want error and 0 pauses", err, pauses.Load())
			}
			_ = provider.SetTimeout(t.Context(), "sbx_reconcile", 0)
			if err := provider.Pause(t.Context(), "sbx_reconcile"); err != nil || pauses.Load() != 1 {
				t.Fatalf("Pause() after %d reconciliation = (%v, pauses=%d), want nil and 1 pause", reconcileStatus, err, pauses.Load())
			}
		})
	}
}

func TestWaitingCommandReacquiresWhenReplacementHandleExpired(t *testing.T) {
	var connects, expiredStarts, liveStarts atomic.Int32
	expiredEnvd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		expiredStarts.Add(1)
		http.Error(w, "expired endpoint", http.StatusServiceUnavailable)
	}))
	defer expiredEnvd.Close()

	liveEnvd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		liveStarts.Add(1)
		w.Header().Set("Content-Type", "application/connect+json")
		_, _ = w.Write(connectStartFrame(42))
	}))
	defer liveEnvd.Close()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/sandboxes/sbx_exp_repl/timeout" {
			http.Error(w, `{"message":"paused"}`, http.StatusConflict)
			return
		}
		dst := expiredEnvd.URL
		if connects.Add(1) > 2 {
			dst = liveEnvd.URL
		}
		_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_exp_repl","envdURL":%q}`, dst)
	}))
	defer api.Close()

	provider := NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         api.URL,
		SandboxURL:     api.URL,
		RequestTimeout: 3 * time.Second,
		SandboxTimeout: time.Second,
	})
	ctx := &parkedDoneContext{
		Context: t.Context(),
		parked:  make(chan struct{}),
		release: make(chan struct{}),
	}
	result := make(chan error, 1)
	go func() {
		result <- provider.StartBackgroundCommand(ctx, "sbx_exp_repl", "echo hi", nil)
	}()
	<-ctx.parked

	deadline := time.Now().Add(time.Second)
	for {
		if _, ok := provider.handles.get("sbx_exp_repl", time.Now()); ok {
			break
		}
		if time.Now().After(deadline) {
			close(ctx.release)
			t.Fatal("timed out waiting for H1")
		}
		time.Sleep(time.Millisecond)
	}
	if err := provider.SetTimeout(t.Context(), "sbx_exp_repl", 0); err != nil {
		close(ctx.release)
		t.Fatalf("replacement SetTimeout() error = %v", err)
	}
	time.Sleep(1100 * time.Millisecond)
	close(ctx.release)
	if err := <-result; err != nil {
		t.Fatalf("StartBackgroundCommand() error = %v, want nil", err)
	}
	if expiredStarts.Load() != 0 || liveStarts.Load() != 1 || connects.Load() != 3 {
		t.Fatalf("expiredStarts=%d liveStarts=%d connects=%d, want 0/1/3", expiredStarts.Load(), liveStarts.Load(), connects.Load())
	}
}

func TestQueuedConnectSupersededByEvictedFloorDoesNotDial(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_floor_dispatch","envdURL":"http://127.0.0.1:1"}`)
	}))
	defer api.Close()

	provider := NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         api.URL,
		SandboxURL:     api.URL,
		RequestTimeout: 3 * time.Second,
		SandboxTimeout: 30 * time.Second,
	})
	entered, release := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	provider.beforeRemoteConnect = func(string) {
		if first.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	}
	oldDone := make(chan error, 1)
	go func() {
		oldDone <- provider.SetTimeout(t.Context(), "sbx_floor_dispatch", 0)
	}()
	<-entered
	for i := range 4097 {
		id := fmt.Sprintf("floor_pre_%d", i)
		provider.handles.startLifecycle(id)
		provider.handles.finishLifecycle(id)
	}
	freshErr := provider.SetTimeout(t.Context(), "sbx_floor_dispatch", 0)
	close(release)
	staleErr := <-oldDone
	if calls.Load() != 1 || freshErr != nil || !errors.Is(staleErr, errStaleSandboxConnect) {
		t.Fatalf("calls=%d fresh=%v stale=%v, want 1/nil/%v", calls.Load(), freshErr, staleErr, errStaleSandboxConnect)
	}
}

func TestGatewayAuthAndRateLimitDoNotClearPriorUncertainConnect(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests, http.StatusBadRequest, http.StatusConflict} {
		t.Run(fmt.Sprintf("%d", code), func(t *testing.T) {
			release, done := make(chan struct{}), make(chan struct{})
			var calls, pauses, deletes atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				switch {
				case r.URL.Path == "/sandboxes/sbx_gw/connect":
					if calls.Add(1) == 1 {
						conn, _, err := w.(http.Hijacker).Hijack()
						if err == nil {
							_ = conn.Close()
						}
						<-release
						close(done)
						return
					}
					http.Error(w, `{"message":"gateway refused"}`, code)
				case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_gw/pause":
					pauses.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					deletes.Add(1)
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer api.Close()

			provider := NewProvider(config.E2BConfig{
				APIKey:         "e2b_0000000000000000000000000000000000000000",
				APIURL:         api.URL,
				SandboxURL:     api.URL,
				RequestTimeout: 3 * time.Second,
				SandboxTimeout: 30 * time.Second,
			})
			e1 := provider.SetTimeout(t.Context(), "sbx_gw", 0)
			blocked := provider.Pause(t.Context(), "sbx_gw")
			e2 := provider.SetTimeout(t.Context(), "sbx_gw", 0)
			stillBlocked := provider.Pause(t.Context(), "sbx_gw")
			killErr := provider.Kill(t.Context(), "sbx_gw")
			close(release)
			<-done
			provider.handles.mu.Lock()
			uncertainLen := len(provider.handles.uncertain)
			provider.handles.mu.Unlock()
			if e1 == nil || e2 == nil || blocked == nil || stillBlocked == nil || pauses.Load() != 0 || killErr != nil || deletes.Load() != 1 || uncertainLen != 0 {
				t.Fatalf("code=%d priorBlocked=%t stillBlocked=%t connects=%d pauses=%d kill=%v deletes=%d uncertain=%d", code, blocked != nil, stillBlocked != nil, calls.Load(), pauses.Load(), killErr, deletes.Load(), uncertainLen)
			}
		})
	}
}

func TestUncertainConnectCapacityReservesBeforeDispatchAndPreservesFirstID(t *testing.T) {
	var controls, connects atomic.Int32
	var succeedConnect atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/connect") {
			connects.Add(1)
			if succeedConnect.Load() {
				id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/sandboxes/"), "/connect")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = fmt.Fprintf(w, `{"sandboxID":%q,"envdURL":"http://127.0.0.1:1"}`, id)
				return
			}
			http.Error(w, `{"message":"gateway timeout"}`, http.StatusGatewayTimeout)
			return
		}
		controls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer api.Close()

	var clockMu sync.Mutex
	now := time.Unix(1_700_000_000, 0)
	provider := NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         api.URL,
		SandboxURL:     api.URL,
		RequestTimeout: 15 * time.Second,
		SandboxTimeout: 30 * time.Second,
	})
	provider.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	for n := 1; n <= defaultMaxCachedHandles+1; n++ {
		id := fmt.Sprint(n)
		err := provider.SetTimeout(t.Context(), id, 0)
		if err == nil {
			t.Fatalf("SetTimeout(%s) error = nil, want error", id)
		}
		if n == defaultMaxCachedHandles+1 && !errors.Is(err, errUncertainConnectCapacity) {
			t.Fatalf("4097th error = %v, want %v", err, errUncertainConnectCapacity)
		}
		if n < defaultMaxCachedHandles-1 {
			continue
		}
		pauseErr := provider.Pause(t.Context(), "1")
		provider.handles.mu.Lock()
		uncertainLen := len(provider.handles.uncertain)
		provider.handles.mu.Unlock()
		if pauseErr == nil || uncertainLen > defaultMaxCachedHandles || controls.Load() != 0 {
			t.Fatalf("n=%d uncertain=%d connects=%d controls=%d pauseErr=%v", n, uncertainLen, connects.Load(), controls.Load(), pauseErr)
		}
	}
	if connects.Load() != defaultMaxCachedHandles {
		t.Fatalf("connects at capacity = %d, want %d (4097th must fail pre-dispatch)", connects.Load(), defaultMaxCachedHandles)
	}
	clockMu.Lock()
	now = now.Add(15*time.Second + time.Millisecond)
	clockMu.Unlock()
	succeedConnect.Store(true)
	if err := provider.SetTimeout(t.Context(), "4097", 0); err != nil {
		t.Fatalf("SetTimeout(4097) after TTL expiry error = %v, want nil", err)
	}
	provider.handles.mu.Lock()
	remainingUncertain := len(provider.handles.uncertain)
	provider.handles.mu.Unlock()
	if remainingUncertain != 0 || connects.Load() != defaultMaxCachedHandles+1 {
		t.Fatalf("after TTL reclamation: uncertain=%d connects=%d, want 0/%d", remainingUncertain, connects.Load(), defaultMaxCachedHandles+1)
	}
	if err := provider.Pause(t.Context(), "1"); err != nil || controls.Load() != 1 {
		t.Fatalf("Pause(1) after TTL expiry = (%v, controls=%d), want nil/1", err, controls.Load())
	}
}

func TestWaitingAndSlowConnectDoNotStartOnExpiredOriginalHandle(t *testing.T) {
	t.Run("parked caller reacquires after original handle expires", func(t *testing.T) {
		var connects, expiredStarts, liveStarts atomic.Int32
		expiredEnvd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			expiredStarts.Add(1)
			http.Error(w, "expired endpoint", http.StatusServiceUnavailable)
		}))
		defer expiredEnvd.Close()

		liveEnvd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			liveStarts.Add(1)
			w.Header().Set("Content-Type", "application/connect+json")
			_, _ = w.Write(connectStartFrame(42))
		}))
		defer liveEnvd.Close()

		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/sandboxes/sbx_exp_orig/timeout" {
				http.Error(w, `{"message":"paused"}`, http.StatusConflict)
				return
			}
			dst := expiredEnvd.URL
			if connects.Add(1) > 1 {
				dst = liveEnvd.URL
			}
			_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_exp_orig","envdURL":%q}`, dst)
		}))
		defer api.Close()

		provider := NewProvider(config.E2BConfig{
			APIKey:         "e2b_0000000000000000000000000000000000000000",
			APIURL:         api.URL,
			SandboxURL:     api.URL,
			RequestTimeout: 3 * time.Second,
			SandboxTimeout: time.Second,
		})
		ctx := &parkedDoneContext{
			Context: t.Context(),
			parked:  make(chan struct{}),
			release: make(chan struct{}),
		}
		result := make(chan error, 1)
		go func() {
			result <- provider.StartBackgroundCommand(ctx, "sbx_exp_orig", "echo hi", nil)
		}()
		<-ctx.parked

		deadline := time.Now().Add(time.Second)
		for {
			if _, ok := provider.handles.get("sbx_exp_orig", time.Now()); ok {
				break
			}
			if time.Now().After(deadline) {
				close(ctx.release)
				t.Fatal("timed out waiting for H1")
			}
			time.Sleep(time.Millisecond)
		}
		time.Sleep(1100 * time.Millisecond)
		close(ctx.release)
		if err := <-result; err != nil {
			t.Fatalf("StartBackgroundCommand() error = %v, want nil", err)
		}
		if expiredStarts.Load() != 0 || liveStarts.Load() != 1 || connects.Load() != 2 {
			t.Fatalf("expiredStarts=%d liveStarts=%d connects=%d, want 0/1/2", expiredStarts.Load(), liveStarts.Load(), connects.Load())
		}
	})

	t.Run("slow connect response exceeding lease reacquires before command Start", func(t *testing.T) {
		var connects, expiredStarts, liveStarts atomic.Int32
		expiredEnvd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			expiredStarts.Add(1)
			http.Error(w, "expired endpoint", http.StatusServiceUnavailable)
		}))
		defer expiredEnvd.Close()

		liveEnvd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			liveStarts.Add(1)
			w.Header().Set("Content-Type", "application/connect+json")
			_, _ = w.Write(connectStartFrame(42))
		}))
		defer liveEnvd.Close()

		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/sandboxes/sbx_slow_orig/timeout" {
				http.Error(w, `{"message":"paused"}`, http.StatusConflict)
				return
			}
			dst := expiredEnvd.URL
			if connects.Add(1) > 1 {
				dst = liveEnvd.URL
			} else {
				time.Sleep(1100 * time.Millisecond)
			}
			_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_slow_orig","envdURL":%q}`, dst)
		}))
		defer api.Close()

		provider := NewProvider(config.E2BConfig{
			APIKey:         "e2b_0000000000000000000000000000000000000000",
			APIURL:         api.URL,
			SandboxURL:     api.URL,
			RequestTimeout: 3 * time.Second,
			SandboxTimeout: time.Second,
		})
		if err := provider.StartBackgroundCommand(t.Context(), "sbx_slow_orig", "echo hi", nil); err != nil {
			t.Fatalf("StartBackgroundCommand() error = %v, want nil", err)
		}
		if expiredStarts.Load() != 0 || liveStarts.Load() != 1 || connects.Load() != 2 {
			t.Fatalf("expiredStarts=%d liveStarts=%d connects=%d, want 0/1/2", expiredStarts.Load(), liveStarts.Load(), connects.Load())
		}
	})
}

func TestConnectSuccessRequires200Or201AndMatchingSandboxID(t *testing.T) {
	t.Run("reconciliation status matrix", func(t *testing.T) {
		statuses := []int{
			http.StatusOK,
			http.StatusCreated,
			http.StatusAccepted,
			http.StatusPartialContent,
			http.StatusFound,
			http.StatusBadRequest,
			http.StatusUnauthorized,
			http.StatusForbidden,
			http.StatusNotFound,
			http.StatusRequestTimeout,
			http.StatusConflict,
			http.StatusTooManyRequests,
			http.StatusGatewayTimeout,
		}
		for _, status := range statuses {
			t.Run(fmt.Sprintf("%d", status), func(t *testing.T) {
				var connects, pauses, deletes atomic.Int32
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch {
					case r.URL.Path == "/sandboxes/sbx_status/connect":
						if connects.Add(1) == 1 {
							http.Error(w, `{"message":"gateway"}`, http.StatusGatewayTimeout)
							return
						}
						w.WriteHeader(status)
						_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_status","envdURL":"http://127.0.0.1:1"}`)
					case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_status/pause":
						pauses.Add(1)
						w.WriteHeader(http.StatusNoContent)
					default:
						deletes.Add(1)
						w.WriteHeader(http.StatusNoContent)
					}
				}))
				defer api.Close()

				provider := NewProvider(config.E2BConfig{
					APIKey:         "e2b_0000000000000000000000000000000000000000",
					APIURL:         api.URL,
					SandboxURL:     api.URL,
					RequestTimeout: 2 * time.Second,
					SandboxTimeout: 20 * time.Second,
				})
				if err := provider.SetTimeout(t.Context(), "sbx_status", 0); err == nil {
					t.Fatal("initial 504 SetTimeout() succeeded, want error")
				}
				if err := provider.Pause(t.Context(), "sbx_status"); err == nil || pauses.Load() != 0 {
					t.Fatalf("Pause() while uncertain guard active = (%v, pauses=%d)", err, pauses.Load())
				}
				secondErr := provider.SetTimeout(t.Context(), "sbx_status", 0)
				pauseErr := provider.Pause(t.Context(), "sbx_status")
				wantSuccess := status == http.StatusOK || status == http.StatusCreated
				wantCleared := wantSuccess || status == http.StatusNotFound
				if (pauseErr == nil) != wantCleared || (pauses.Load() == 1) != wantCleared {
					t.Fatalf("status=%d secondErr=%v pauseErr=%v pauses=%d wantCleared=%t", status, secondErr, pauseErr, pauses.Load(), wantCleared)
				}
				if (secondErr == nil) != wantSuccess {
					t.Fatalf("status=%d SetTimeout() error = %v, wantSuccess=%t", status, secondErr, wantSuccess)
				}
				if err := provider.Kill(t.Context(), "sbx_status"); err != nil || deletes.Load() != 1 {
					t.Fatalf("status=%d Kill() = (%v, deletes=%d), want nil/1", status, err, deletes.Load())
				}
			})
		}
	})

	t.Run("non-200/201 or mismatched sandbox id never caches or clears pause guard", func(t *testing.T) {
		cases := []struct {
			name   string
			status int
			body   string
		}{
			{name: "202_accepted", status: http.StatusAccepted, body: `{"sandboxID":"sbx_x","envdURL":"http://127.0.0.1:1"}`},
			{name: "200_wrong_id", status: http.StatusOK, body: `{"sandboxID":"sbx_y","envdURL":"http://127.0.0.1:1"}`},
			{name: "201_wrong_id", status: http.StatusCreated, body: `{"sandboxID":"sbx_y","envdURL":"http://127.0.0.1:1"}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var connects, pauses, deletes atomic.Int32
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch {
					case r.URL.Path == "/sandboxes/sbx_x/connect":
						if connects.Add(1) == 1 {
							http.Error(w, `{"message":"gateway"}`, http.StatusGatewayTimeout)
							return
						}
						w.WriteHeader(tc.status)
						_, _ = fmt.Fprint(w, tc.body)
					case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_x/pause":
						pauses.Add(1)
						w.WriteHeader(http.StatusNoContent)
					default:
						deletes.Add(1)
						w.WriteHeader(http.StatusNoContent)
					}
				}))
				defer api.Close()

				provider := NewProvider(config.E2BConfig{
					APIKey:         "e2b_0000000000000000000000000000000000000000",
					APIURL:         api.URL,
					SandboxURL:     api.URL,
					RequestTimeout: 2 * time.Second,
					SandboxTimeout: 20 * time.Second,
				})
				if err := provider.SetTimeout(t.Context(), "sbx_x", 0); err == nil {
					t.Fatal("initial 504 SetTimeout() succeeded, want error")
				}
				if err := provider.Pause(t.Context(), "sbx_x"); err == nil {
					t.Fatal("Pause() succeeded while uncertain guard active")
				}
				if err := provider.SetTimeout(t.Context(), "sbx_x", 0); err == nil {
					t.Fatalf("%s SetTimeout() succeeded, want error", tc.name)
				}
				if cached, ok := provider.handles.get("sbx_x", time.Now()); ok {
					t.Fatalf("cache unexpectedly stored handle %q for sbx_x", cached.SandboxID)
				}
				if err := provider.Pause(t.Context(), "sbx_x"); err == nil || pauses.Load() != 0 {
					t.Fatalf("%s Pause() = (%v, pauses=%d), want uncertain error and 0 pauses", tc.name, err, pauses.Load())
				}
				if err := provider.Kill(t.Context(), "sbx_x"); err != nil || deletes.Load() != 1 {
					t.Fatalf("%s Kill() = (%v, deletes=%d), want nil/1", tc.name, err, deletes.Load())
				}
			})
		}
	})
}

func TestMissingCacheEntryReacquiresWhenLeaseShortenedOrExpired(t *testing.T) {
	for _, shorten := range []bool{false, true} {
		t.Run(fmt.Sprintf("shorten_%t", shorten), func(t *testing.T) {
			var connects, oldStarts, liveStarts atomic.Int32
			oldEnvd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				oldStarts.Add(1)
				http.Error(w, "expired", http.StatusServiceUnavailable)
			}))
			defer oldEnvd.Close()

			liveEnvd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				liveStarts.Add(1)
				w.Header().Set("Content-Type", "application/connect+json")
				_, _ = w.Write(connectStartFrame(42))
			}))
			defer liveEnvd.Close()

			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/sandboxes/sbx_fb/timeout":
					w.WriteHeader(http.StatusNoContent)
				case "/sandboxes/sbx_other/connect":
					_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_other","envdURL":"http://127.0.0.1:1"}`)
				case "/sandboxes/sbx_fb/connect":
					dst := oldEnvd.URL
					if connects.Add(1) > 1 {
						dst = liveEnvd.URL
					}
					_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_fb","envdURL":%q}`, dst)
				default:
					http.NotFound(w, r)
				}
			}))
			defer api.Close()

			sandboxTimeout := 20 * time.Second
			if !shorten {
				sandboxTimeout = time.Second
			}
			provider := NewProvider(config.E2BConfig{
				APIKey:         "e2b_0000000000000000000000000000000000000000",
				APIURL:         api.URL,
				SandboxURL:     api.URL,
				RequestTimeout: 3 * time.Second,
				SandboxTimeout: sandboxTimeout,
			})
			ctx := &parkedDoneContext{
				Context: t.Context(),
				parked:  make(chan struct{}),
				release: make(chan struct{}),
			}
			result := make(chan error, 1)
			go func() {
				result <- provider.StartBackgroundCommand(ctx, "sbx_fb", "echo hi", nil)
			}()
			<-ctx.parked

			deadline := time.Now().Add(time.Second)
			for {
				if _, ok := provider.handles.get("sbx_fb", time.Now()); ok {
					break
				}
				if time.Now().After(deadline) {
					close(ctx.release)
					t.Fatal("timed out waiting for sbx_fb handle")
				}
				time.Sleep(time.Millisecond)
			}
			if shorten {
				if err := provider.SetTimeout(t.Context(), "sbx_fb", time.Second); err != nil {
					close(ctx.release)
					t.Fatalf("shorten SetTimeout() error = %v", err)
				}
			}
			time.Sleep(1100 * time.Millisecond)
			if err := provider.SetTimeout(t.Context(), "sbx_other", 0); err != nil {
				close(ctx.release)
				t.Fatalf("sbx_other SetTimeout() error = %v", err)
			}
			provider.handles.mu.Lock()
			absent := provider.handles.entries["sbx_fb"] == nil
			provider.handles.mu.Unlock()
			close(ctx.release)
			err := <-result
			if !absent || err != nil || oldStarts.Load() != 0 || liveStarts.Load() != 1 || connects.Load() != 2 {
				t.Fatalf("absent=%t oldStarts=%d liveStarts=%d connects=%d err=%v", absent, oldStarts.Load(), liveStarts.Load(), connects.Load(), err)
			}
		})
	}
}

type panicErrContext struct {
	context.Context
}

func (panicErrContext) Err() error {
	panic("context check panicked after slot reservation")
}

func TestRunConnectFlightReleasesSlotOnCancelPanicAndRefusal(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"denied"}`, http.StatusForbidden)
	}))
	defer api.Close()

	provider := NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         api.URL,
		SandboxURL:     api.URL,
		RequestTimeout: 2 * time.Second,
		SandboxTimeout: 20 * time.Second,
	})
	provider.handles.maxEntries = 1

	for _, mode := range []string{"cancel", "panic", "refusal"} {
		t.Run(mode, func(t *testing.T) {
			flight, _, connectCtx, err := provider.handles.acquireConnectFlight("sbx_rel", 0, time.Second)
			if err != nil {
				t.Fatalf("acquireConnectFlight() error = %v", err)
			}
			if mode == "cancel" {
				flight.cancel()
			}
			if mode == "panic" {
				connectCtx = panicErrContext{Context: connectCtx}
			}
			func() {
				defer func() {
					if (recover() != nil) != (mode == "panic") {
						t.Errorf("mode=%s panic expectation mismatch", mode)
					}
				}()
				provider.runConnectFlight("sbx_rel", flight, connectCtx)
			}()
			<-flight.done
			provider.handles.mu.Lock()
			leaked := len(provider.handles.uncertain) + len(provider.handles.flights) + len(provider.handles.inflight)
			dispatched := flight.dispatched
			released := flight.slotReleased
			provider.handles.mu.Unlock()
			if !dispatched || !released || leaked != 0 {
				t.Fatalf("mode=%s dispatched=%t released=%t leaked=%d", mode, dispatched, released, leaked)
			}
		})
	}
}

func TestRedirectedConnectResponsesNeverConfirmOrClassifyMissing(t *testing.T) {
	for _, redirect := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
		for _, status := range []int{
			http.StatusOK,
			http.StatusCreated,
			http.StatusNotFound,
			http.StatusConflict,
			http.StatusTooManyRequests,
			http.StatusGatewayTimeout,
		} {
			t.Run(fmt.Sprintf("%d_%d", redirect, status), func(t *testing.T) {
				var connects, pauses, followed atomic.Int32
				release := make(chan struct{})
				done := make(chan struct{})
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					switch r.URL.Path {
					case "/sandboxes/sbx_redir/connect":
						if connects.Add(1) == 1 {
							conn, _, err := w.(http.Hijacker).Hijack()
							if err != nil {
								t.Error(err)
								return
							}
							_ = conn.Close()
							<-release
							close(done)
							return
						}
						w.Header().Set("Location", "/unrelated")
						w.WriteHeader(redirect)
					case "/unrelated":
						followed.Add(1)
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(status)
						_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_redir","envdURL":"http://127.0.0.1:1"}`)
					default:
						pauses.Add(1)
						w.WriteHeader(http.StatusNoContent)
					}
				}))
				defer api.Close()

				provider := NewProvider(config.E2BConfig{
					APIKey:         "e2b_0000000000000000000000000000000000000000",
					APIURL:         api.URL,
					SandboxURL:     api.URL,
					RequestTimeout: 2 * time.Second,
					SandboxTimeout: 20 * time.Second,
				})
				firstErr := provider.SetTimeout(t.Context(), "sbx_redir", 0)
				blockedErr := provider.Pause(t.Context(), "sbx_redir")
				secondErr := provider.SetTimeout(t.Context(), "sbx_redir", 0)
				_, cached := provider.handles.get("sbx_redir", time.Now())
				stopErr := provider.Pause(t.Context(), "sbx_redir")
				close(release)
				<-done
				if firstErr == nil || blockedErr == nil || secondErr == nil || errors.Is(secondErr, sandboxruntime.ErrSandboxNotFound) || cached || stopErr == nil || pauses.Load() != 0 || followed.Load() != 1 {
					t.Fatalf(
						"redirect=%d status=%d first=%v blocked=%v second=%v missing=%t cached=%t stop=%v pauses=%d followed=%d",
						redirect, status, firstErr, blockedErr, secondErr, errors.Is(secondErr, sandboxruntime.ErrSandboxNotFound), cached, stopErr, pauses.Load(), followed.Load(),
					)
				}
			})
		}
	}
}

func TestSetTimeoutUsesDirectNonRedirectingControlClient(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		location    string
		body        string
		rawTruncate string
		wantErr     bool
		wantMissing bool
		wantCached  bool
	}{
		{name: "302_login_redirect", status: http.StatusFound, location: "/login", wantErr: true},
		{name: "307_login_redirect", status: http.StatusTemporaryRedirect, location: "/login", wantErr: true},
		{name: "200_html", status: http.StatusOK, body: "<html><body>login</body></html>", wantErr: true},
		{name: "200_empty", status: http.StatusOK, body: "", wantErr: true},
		{name: "200_null", status: http.StatusOK, body: "null", wantErr: true},
		{name: "200_array", status: http.StatusOK, body: "[]", wantErr: true},
		{name: "200_trailing_garbage", status: http.StatusOK, body: "{} extra", wantErr: true},
		{name: "202_accepted", status: http.StatusAccepted, body: `{}`, wantErr: true},
		{name: "201_created", status: http.StatusCreated, body: `{}`, wantErr: true},
		{name: "204_no_content", status: http.StatusNoContent, wantCached: true},
		{name: "200_json_object", status: http.StatusOK, body: `{}`, wantCached: true},
		{name: "404_not_found", status: http.StatusNotFound, body: `{"message":"not found"}`, wantErr: true, wantMissing: true},
		{name: "truncated_204_headers", rawTruncate: "HTTP/1.1 204 No Content\r\n", wantErr: true},
		{name: "truncated_200_body", rawTruncate: "HTTP/1.1 200 OK\r\nContent-Length: 20\r\n\r\n{", wantErr: true},
		{name: "truncated_404_body", rawTruncate: "HTTP/1.1 404 Not Found\r\nContent-Length: 50\r\n\r\n{\"message\":", wantErr: true},
	}

	for _, pathMode := range []string{"hot_cache", "post_connect"} {
		for _, tc := range cases {
			t.Run(pathMode+"/"+tc.name, func(t *testing.T) {
				var connects, timeouts, loginHits atomic.Int32
				var failConnect atomic.Bool
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/sandboxes/sbx_to/connect":
						connects.Add(1)
						if failConnect.Load() {
							if tc.wantMissing {
								http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
								return
							}
							http.Error(w, `{"message":"unavailable"}`, http.StatusServiceUnavailable)
							return
						}
						w.Header().Set("Content-Type", "application/json")
						_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_to","envdURL":"http://127.0.0.1:1"}`)
					case "/sandboxes/sbx_to/timeout":
						timeouts.Add(1)
						if tc.rawTruncate != "" {
							conn, buf, herr := w.(http.Hijacker).Hijack()
							if herr == nil {
								_, _ = fmt.Fprint(buf, tc.rawTruncate)
								_ = buf.Flush()
								_ = conn.Close()
							}
							return
						}
						if tc.location != "" {
							w.Header().Set("Location", tc.location)
						}
						w.WriteHeader(tc.status)
						if tc.body != "" {
							_, _ = fmt.Fprint(w, tc.body)
						}
					case "/login":
						loginHits.Add(1)
						w.Header().Set("Content-Type", "text/html")
						w.WriteHeader(http.StatusOK)
						_, _ = fmt.Fprint(w, "<html><body>Sign in</body></html>")
					default:
						http.NotFound(w, r)
					}
				}))
				defer api.Close()

				provider := NewProvider(config.E2BConfig{
					APIKey:         "e2b_0000000000000000000000000000000000000000",
					APIURL:         api.URL,
					SandboxURL:     api.URL,
					RequestTimeout: 2 * time.Second,
					SandboxTimeout: 20 * time.Second,
				})

				var initialExpiry time.Time
				reqTimeout := 45 * time.Second
				if pathMode == "hot_cache" {
					if err := provider.SetTimeout(t.Context(), "sbx_to", 20*time.Second); err != nil {
						t.Fatalf("warm cache SetTimeout() error = %v", err)
					}
					provider.handles.mu.Lock()
					initialExpiry = provider.handles.entries["sbx_to"].Value.(cachedSandboxHandle).expiresAt
					provider.handles.mu.Unlock()
					if tc.wantMissing || tc.rawTruncate != "" {
						failConnect.Store(true)
					}
					reqTimeout = 20 * time.Second
					time.Sleep(5 * time.Millisecond)
				}

				err := provider.SetTimeout(t.Context(), "sbx_to", reqTimeout)
				provider.handles.mu.Lock()
				elem, cached := provider.handles.entries["sbx_to"]
				var afterExpiry time.Time
				if cached {
					afterExpiry = elem.Value.(cachedSandboxHandle).expiresAt
				}
				provider.handles.mu.Unlock()

				if (err != nil) != tc.wantErr {
					t.Fatalf("err=%v wantErr=%t", err, tc.wantErr)
				}
				if errors.Is(err, sandboxruntime.ErrSandboxNotFound) != tc.wantMissing {
					t.Fatalf("err=%v wantMissing=%t", err, tc.wantMissing)
				}
				if loginHits.Load() != 0 {
					t.Fatalf("loginHits=%d, want 0 (must not follow redirects)", loginHits.Load())
				}
				if cached != tc.wantCached {
					t.Fatalf("cached=%t wantCached=%t", cached, tc.wantCached)
				}
				if tc.wantCached && pathMode == "hot_cache" && !afterExpiry.After(initialExpiry) {
					t.Fatalf("expiry did not advance on success: before=%s after=%s", initialExpiry, afterExpiry)
				}
				if !tc.wantCached && !afterExpiry.IsZero() {
					t.Fatalf("unexpected retained expiry=%s", afterExpiry)
				}
				if pathMode == "hot_cache" && tc.wantErr && !tc.wantMissing && tc.rawTruncate == "" && connects.Load() != 1 {
					t.Fatalf("connects=%d, want 1 (unconfirmed timeout must not trigger spurious connect)", connects.Load())
				}
			})
		}
	}
}
