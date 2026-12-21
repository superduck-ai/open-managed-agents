package e2bruntime

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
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
	if err := provider.ResumeSandbox(t.Context(), created.ID, 20*time.Second); err != nil || connects.Load() != 2 || timeouts.Load() != 1 {
		t.Fatalf("wake with cached handle: connects=%d timeouts=%d err=%v", connects.Load(), timeouts.Load(), err)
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
			sbx, _, err := provider.connect(context.Background(), "sbx_sf")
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
		_, _, err := provider.connect(context.Background(), "sbx_gen")
		connectDone <- err
	}()
	<-connectEntered
	if err := provider.Pause(context.Background(), "sbx_gen"); err != nil {
		t.Fatalf("Pause() error = %v", err)
	}
	close(releaseConnect)
	if err := <-connectDone; err != nil {
		t.Fatalf("connect() error = %v", err)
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
		token := cache.beginConnect(id)
		cache.evict(id)
		if cache.finishConnect(id, token, &e2b.Sandbox{SandboxID: id}, 10*time.Second, now) {
			t.Fatalf("finishConnect succeeded after evict for %s", id)
		}
	}
	if len(cache.entries) != 0 || len(cache.inflight) != 0 {
		t.Fatalf("unbounded cache state: entries=%d inflight=%d", len(cache.entries), len(cache.inflight))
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
		if err := provider.Pause(context.Background(), "sbx_same"); err != nil {
			t.Fatalf("Pause() error = %v", err)
		}
		secondDone := make(chan error, 1)
		go func() {
			secondDone <- provider.ResumeSandbox(context.Background(), "sbx_same", 20*time.Second)
		}()
		<-secondEntered
		close(releaseFirst)
		if err := <-firstDone; err != nil {
			t.Fatalf("first SetTimeout() error = %v", err)
		}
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
		tokenA := cache.beginConnect("sbx_same")
		cache.evict("sbx_same")
		tokenB := cache.beginConnect("sbx_same")
		if tokenA == tokenB {
			t.Fatalf("reused connect token %d across reconnect", tokenA)
		}
		cache.cancelConnect("sbx_same", tokenA)
		sbxB := &e2b.Sandbox{SandboxID: "sbx_same"}
		if !cache.finishConnect("sbx_same", tokenB, sbxB, 10*time.Second, now) {
			t.Fatal("newer connect was rejected after stale connect canceled")
		}
		if got, ok := cache.get("sbx_same", now); !ok || got != sbxB {
			t.Fatalf("cache.get() = (%v, %t), want newer handle", got, ok)
		}
	})
}
