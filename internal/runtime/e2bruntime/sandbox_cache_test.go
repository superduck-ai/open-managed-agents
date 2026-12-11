package e2bruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	e2b "github.com/superduck-ai/e2b-go-sdk"
	"github.com/superduck-ai/e2b-go-sdk/envd"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestSandboxHandleCacheLRUAndTTL(t *testing.T) {
	cache := sandboxHandleCache{maxSize: 2}
	now := time.Unix(1_700_000_000, 0)
	sbxA := &e2b.Sandbox{SandboxID: "sbx_a"}
	sbxB := &e2b.Sandbox{SandboxID: "sbx_b"}
	sbxC := &e2b.Sandbox{SandboxID: "sbx_c"}

	cache.put("sbx_a", sbxA, now, 10*time.Second)
	cache.put("sbx_b", sbxB, now, 10*time.Second)

	if got, ok := cache.get("sbx_a", now.Add(5*time.Second)); !ok || got != sbxA {
		t.Fatalf("get(sbx_a) = (%v, %t), want %v", got, ok, sbxA)
	}

	cache.put("sbx_c", sbxC, now.Add(5*time.Second), 10*time.Second)
	if _, ok := cache.get("sbx_b", now.Add(5*time.Second)); ok {
		t.Fatal("expected least-recently-used sbx_b to be evicted")
	}

	cache.extendTTL("sbx_a", now.Add(5*time.Second), 20*time.Second)
	if got, ok := cache.get("sbx_a", now.Add(15*time.Second)); !ok || got != sbxA {
		t.Fatalf("get(sbx_a) after extendTTL = (%v, %t), want %v", got, ok, sbxA)
	}
	if _, ok := cache.get("sbx_c", now.Add(15*time.Second)); ok {
		t.Fatal("expected sbx_c to be expired at +15s")
	}

	cache.evictIfSame("sbx_a", sbxB)
	if got, ok := cache.get("sbx_a", now.Add(16*time.Second)); !ok || got != sbxA {
		t.Fatal("evictIfSame evicted wrong pointer")
	}
	cache.evictIfSame("sbx_a", sbxA)
	if _, ok := cache.get("sbx_a", now.Add(16*time.Second)); ok {
		t.Fatal("evictIfSame did not evict matching pointer")
	}
}

func TestSandboxHandleCacheTTLCap(t *testing.T) {
	if got := sandboxHandleCacheTTL(0); got != 0 {
		t.Fatalf("ttl(0) = %s, want 0", got)
	}
	if got := sandboxHandleCacheTTL(30 * time.Second); got != 15*time.Second {
		t.Fatalf("ttl(30s) = %s, want 15s", got)
	}
	if got := sandboxHandleCacheTTL(10 * time.Minute); got != 60*time.Second {
		t.Fatalf("ttl(10m) = %s, want 60s", got)
	}
}

func TestCreateSeedsCacheAvoidsConnectForDataAndTimeoutCalls(t *testing.T) {
	var createCalls, connectCalls, timeoutCalls atomic.Int32
	var statCalls, writeCalls, startCalls atomic.Int32
	var sawMkdir atomic.Bool

	envdServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/filesystem.Filesystem/Stat":
			statCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"entry":{"name":"ready","type":"FILE_TYPE_FILE","path":"/tmp/rclone-mounts/ready"}}`)
		case "/files":
			writeCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[{"name":"config.json","type":"file","path":"/tmp/rclone-mount-config.json"}]`)
		case "/process.Process/Start":
			startCalls.Add(1)
			bodyBytes, _ := io.ReadAll(r.Body)
			if strings.Contains(string(bodyBytes), "mkdir -p") {
				sawMkdir.Store(true)
			}
			writeMockProcessStartResponse(w, 101, true)
		default:
			http.NotFound(w, r)
		}
	}))
	defer envdServer.Close()

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/sandboxes":
			createCalls.Add(1)
			_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_cached","templateID":"base","envdVersion":"0.5.0","envdURL":%q}`, envdServer.URL)
		case "/sandboxes/sbx_cached/connect":
			connectCalls.Add(1)
			_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_cached","envdVersion":"0.5.0","envdURL":%q}`, envdServer.URL)
		case "/sandboxes/sbx_cached/timeout":
			timeoutCalls.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiServer.Close()

	provider := NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         apiServer.URL,
		SandboxURL:     apiServer.URL,
		RequestTimeout: 5 * time.Second,
		SandboxTimeout: 2 * time.Minute,
	})

	created, err := provider.Create(context.Background(), db.Environment{}, nil, Resolution{
		Template:            "base",
		Timeout:             2 * time.Minute,
		AllowInternetAccess: true,
	})
	if err != nil || created.ID != "sbx_cached" {
		t.Fatalf("Create() = (%+v, %v)", created, err)
	}

	if exists, err := provider.FileExists(context.Background(), "sbx_cached", "/tmp/rclone-mounts/ready"); err != nil || !exists {
		t.Fatalf("FileExists() = (%t, %v), want true, nil", exists, err)
	}
	if err := provider.WriteFile(context.Background(), "sbx_cached", "/tmp/rclone-mount-config.json", []byte("{}")); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if sawMkdir.Load() {
		t.Fatal("WriteFile under /tmp ran unexpected mkdir -p command")
	}
	if _, err := provider.RunCommand(context.Background(), "sbx_cached", CommandRequest{Command: "echo ok", Timeout: 5 * time.Second}); err != nil {
		t.Fatalf("RunCommand() error = %v", err)
	}
	if err := provider.StartBackgroundCommand(context.Background(), "sbx_cached", "sleep 1", nil); err != nil {
		t.Fatalf("StartBackgroundCommand() error = %v", err)
	}
	if err := provider.SetTimeout(context.Background(), "sbx_cached", 2*time.Minute); err != nil {
		t.Fatalf("SetTimeout() error = %v", err)
	}

	if createCalls.Load() != 1 || connectCalls.Load() != 0 || timeoutCalls.Load() != 1 {
		t.Fatalf("control plane calls create=%d connect=%d timeout=%d, want 1/0/1", createCalls.Load(), connectCalls.Load(), timeoutCalls.Load())
	}
	if statCalls.Load() != 1 || writeCalls.Load() != 1 || startCalls.Load() != 2 {
		t.Fatalf("envd calls stat=%d write=%d start=%d, want 1/1/2", statCalls.Load(), writeCalls.Load(), startCalls.Load())
	}
}

func TestSingleflightCoalescesConcurrentConnects(t *testing.T) {
	var connectCalls atomic.Int32
	gate := make(chan struct{})

	envdServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/filesystem.Filesystem/Stat" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"entry":{"name":"ok","type":"FILE_TYPE_FILE","path":"/tmp/ok"}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer envdServer.Close()

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sandboxes/sbx_sf/connect" {
			if connectCalls.Add(1) == 1 {
				<-gate
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_sf","envdVersion":"0.5.0","envdURL":%q}`, envdServer.URL)
			return
		}
		http.NotFound(w, r)
	}))
	defer apiServer.Close()

	provider := NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         apiServer.URL,
		SandboxURL:     apiServer.URL,
		RequestTimeout: 5 * time.Second,
		SandboxTimeout: 2 * time.Minute,
	})

	const workers = 12
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := provider.FileExists(context.Background(), "sbx_sf", "/tmp/ok")
			if err == nil && !ok {
				err = errors.New("expected file to exist")
			}
			errs <- err
		}()
	}

	deadline := time.Now().Add(2 * time.Second)
	for connectCalls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	close(gate)
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent FileExists() error = %v", err)
		}
	}
	if connectCalls.Load() != 1 {
		t.Fatalf("connect calls = %d, want 1", connectCalls.Load())
	}
}

func TestStaleHandleAutoHealAndWaitSafety(t *testing.T) {
	var staleStartCalls, freshEnvdCalls atomic.Int32
	var failStartOnStale atomic.Bool
	failStartOnStale.Store(true)
	staleEnvd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/filesystem.Filesystem/Stat", "/files":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprint(w, `{"message":"stale token"}`)
		case "/process.Process/Start":
			staleStartCalls.Add(1)
			if failStartOnStale.Load() {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = fmt.Fprint(w, `{"code":"unauthenticated","message":"stale token"}`)
				return
			}
			writeMockProcessStartResponse(w, 202, false)
		case "/process.Process/SendSignal":
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer staleEnvd.Close()

	freshEnvd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		freshEnvdCalls.Add(1)
		switch r.URL.Path {
		case "/filesystem.Filesystem/Stat":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"entry":{"name":"ok","type":"FILE_TYPE_FILE","path":"/tmp/ok"}}`)
		case "/files":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[{"name":"f","type":"file","path":"/tmp/f"}]`)
		case "/process.Process/Start":
			writeMockProcessStartResponse(w, 303, true)
		default:
			http.NotFound(w, r)
		}
	}))
	defer freshEnvd.Close()

	var connectPhase atomic.Int32
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/sandboxes":
			_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_heal","templateID":"base","envdVersion":"0.5.0","envdURL":%q}`, staleEnvd.URL)
		case "/sandboxes/sbx_heal/connect":
			connectPhase.Add(1)
			_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_heal","envdVersion":"0.5.0","envdURL":%q}`, freshEnvd.URL)
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiServer.Close()

	provider := NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         apiServer.URL,
		SandboxURL:     apiServer.URL,
		RequestTimeout: 5 * time.Second,
		SandboxTimeout: 2 * time.Minute,
	})

	if _, err := provider.Create(context.Background(), db.Environment{}, nil, Resolution{Template: "base", Timeout: 2 * time.Minute}); err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	if ok, err := provider.FileExists(context.Background(), "sbx_heal", "/tmp/ok"); err != nil || !ok {
		t.Fatalf("FileExists() auto-heal = (%t, %v), want true, nil", ok, err)
	}
	if connectPhase.Load() != 1 || freshEnvdCalls.Load() != 1 {
		t.Fatalf("after FileExists heal: connects=%d fresh=%d, want 1/1", connectPhase.Load(), freshEnvdCalls.Load())
	}

	provider.sandboxHandles.put("sbx_heal", mustCachedTestSandbox(t, "sbx_heal", staleEnvd.URL), time.Now(), 30*time.Second)
	if err := provider.WriteFileFrom(context.Background(), "sbx_heal", "/tmp/f", bytes.NewReader([]byte("payload"))); err != nil {
		t.Fatalf("WriteFileFrom() auto-heal error = %v", err)
	}
	if connectPhase.Load() != 2 || freshEnvdCalls.Load() != 2 {
		t.Fatalf("after WriteFileFrom heal: connects=%d fresh=%d, want 2/2", connectPhase.Load(), freshEnvdCalls.Load())
	}

	provider.sandboxHandles.put("sbx_heal", mustCachedTestSandbox(t, "sbx_heal", staleEnvd.URL), time.Now(), 30*time.Second)
	if _, err := provider.RunCommand(context.Background(), "sbx_heal", CommandRequest{Command: "idempotent-start", Timeout: 2 * time.Second}); err != nil {
		t.Fatalf("RunCommand() start auto-heal error = %v", err)
	}
	if connectPhase.Load() != 3 || freshEnvdCalls.Load() != 3 || staleStartCalls.Load() != 1 {
		t.Fatalf("after RunCommand start heal: connects=%d fresh=%d staleStarts=%d, want 3/3/1", connectPhase.Load(), freshEnvdCalls.Load(), staleStartCalls.Load())
	}

	failStartOnStale.Store(false)
	provider.sandboxHandles.put("sbx_heal", mustCachedTestSandbox(t, "sbx_heal", staleEnvd.URL), time.Now(), 30*time.Second)

	_, err := provider.RunCommand(context.Background(), "sbx_heal", CommandRequest{Command: "side-effect", Timeout: 2 * time.Second})
	if err == nil {
		t.Fatal("RunCommand() expected mid-wait stream failure error, got nil")
	}
	if staleStartCalls.Load() != 2 || connectPhase.Load() != 3 {
		t.Fatalf("staleStartCalls=%d connectPhase=%d, want 2/3 (Wait failure must NOT re-run command)", staleStartCalls.Load(), connectPhase.Load())
	}
	if _, ok := provider.sandboxHandles.get("sbx_heal", time.Now()); ok {
		t.Fatal("Wait failure did not evict handle")
	}
}

func TestKillEvictsAndSetTimeoutResumesPausedSandbox(t *testing.T) {
	var connectCalls, timeoutCalls, killCalls atomic.Int32
	var failTimeout atomic.Bool
	failTimeout.Store(true)

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/sandboxes":
			_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_ttl","templateID":"base","envdVersion":"0.5.0","envdURL":"http://127.0.0.1:1"}`)
		case "/sandboxes/sbx_ttl/timeout":
			timeoutCalls.Add(1)
			if failTimeout.Load() {
				http.Error(w, `{"message":"sandbox paused"}`, http.StatusConflict)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "/sandboxes/sbx_ttl/connect":
			connectCalls.Add(1)
			_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_ttl","envdVersion":"0.5.0","envdURL":"http://127.0.0.1:1"}`)
		case "/sandboxes/sbx_ttl":
			if r.Method == http.MethodDelete {
				killCalls.Add(1)
				w.WriteHeader(http.StatusNoContent)
				return
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiServer.Close()

	provider := NewProvider(config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         apiServer.URL,
		SandboxURL:     apiServer.URL,
		RequestTimeout: 5 * time.Second,
		SandboxTimeout: 2 * time.Minute,
	})

	if _, err := provider.Create(context.Background(), db.Environment{}, nil, Resolution{Template: "base", Timeout: 2 * time.Minute}); err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	if err := provider.SetTimeout(context.Background(), "sbx_ttl", 2*time.Minute); err != nil {
		t.Fatalf("SetTimeout() fallback resume error = %v", err)
	}
	if timeoutCalls.Load() != 1 || connectCalls.Load() != 1 {
		t.Fatalf("after paused fallback: timeoutCalls=%d connectCalls=%d, want 1/1", timeoutCalls.Load(), connectCalls.Load())
	}

	failTimeout.Store(false)
	if err := provider.SetTimeout(context.Background(), "sbx_ttl", 2*time.Minute); err != nil {
		t.Fatalf("SetTimeout() steady-state error = %v", err)
	}
	if timeoutCalls.Load() != 2 || connectCalls.Load() != 1 {
		t.Fatalf("steady-state SetTimeout: timeoutCalls=%d connectCalls=%d, want 2/1", timeoutCalls.Load(), connectCalls.Load())
	}

	if err := provider.Kill(context.Background(), "sbx_ttl"); err != nil {
		t.Fatalf("Kill() error = %v", err)
	}
	if killCalls.Load() != 1 {
		t.Fatalf("killCalls = %d, want 1", killCalls.Load())
	}
	if _, ok := provider.sandboxHandles.get("sbx_ttl", time.Now()); ok {
		t.Fatal("Kill() did not evict handle")
	}
}

func TestLocalServiceEndpointReusesCacheAndReheals(t *testing.T) {
	var connectCalls, portCalls atomic.Int32
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/sandboxes/sbx_port/connect":
			connectCalls.Add(1)
			_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_port","envdVersion":"0.5.0","envdURL":"http://127.0.0.1:1"}`)
		case "/sandboxes/sbx_port/ports/3001":
			if portCalls.Add(1) == 2 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = fmt.Fprint(w, `{"containerPort":3001,"hostPort":40001,"url":"http://127.0.0.1:40001"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiServer.Close()

	provider := NewProvider(config.E2BConfig{
		LocalPortLookup: true,
		APIURL:          apiServer.URL,
		SandboxURL:      apiServer.URL,
		APIKey:          "e2b_0000000000000000000000000000000000000000",
		RequestTimeout:  2 * time.Second,
		SandboxTimeout:  2 * time.Minute,
	})

	ep, err := provider.ServiceEndpoint(context.Background(), "sbx_port", 3001, "/mcp")
	if err != nil || ep != "http://127.0.0.1:40001/mcp" {
		t.Fatalf("ServiceEndpoint #1 = (%q, %v)", ep, err)
	}
	if connectCalls.Load() != 1 || portCalls.Load() != 1 {
		t.Fatalf("after call 1: connect=%d port=%d, want 1/1", connectCalls.Load(), portCalls.Load())
	}

	ep, err = provider.ServiceEndpoint(context.Background(), "sbx_port", 3001, "/mcp")
	if err != nil || ep != "http://127.0.0.1:40001/mcp" {
		t.Fatalf("ServiceEndpoint #2 = (%q, %v)", ep, err)
	}
	if connectCalls.Load() != 2 || portCalls.Load() != 3 {
		t.Fatalf("after call 2 (reheal on 404): connect=%d port=%d, want 2/3", connectCalls.Load(), portCalls.Load())
	}

	ep, err = provider.ServiceEndpoint(context.Background(), "sbx_port", 3001, "/mcp")
	if err != nil || ep != "http://127.0.0.1:40001/mcp" {
		t.Fatalf("ServiceEndpoint #3 = (%q, %v)", ep, err)
	}
	if connectCalls.Load() != 2 || portCalls.Load() != 4 {
		t.Fatalf("after call 3 (cache hit): connect=%d port=%d, want 2/4", connectCalls.Load(), portCalls.Load())
	}
}

func TestStaleErrorClassification(t *testing.T) {
	if isStaleSandboxHandleError(&e2b.CommandExitError{Message: "exit 1"}) {
		t.Fatal("CommandExitError must not be classified as stale handle")
	}
	if isStaleSandboxHandleError(context.DeadlineExceeded) || isStaleSandboxHandleError(context.Canceled) {
		t.Fatal("context errors must not be classified as stale handle")
	}
	if isStaleSandboxHandleError(&e2b.SandboxNotFoundError{}) {
		t.Fatal("SandboxNotFoundError must not be classified as stale handle")
	}
	if !isStaleSandboxHandleError(&e2b.AuthenticationError{Message: "401"}) {
		t.Fatal("AuthenticationError must be classified as stale handle")
	}
	if !isStaleSandboxHandleError(&envd.EnvdApiError{StatusCode: http.StatusBadGateway, Body: "bad gateway"}) {
		t.Fatal("502 EnvdApiError must be classified as stale handle")
	}
	if !isStaleSandboxHandleError(errors.New("connect RPC error: 503 service unavailable")) {
		t.Fatal("connect RPC 503 must be classified as stale handle")
	}
	if !isStaleSandboxHandleError(io.EOF) {
		t.Fatal("io.EOF must be classified as stale handle")
	}
}

func writeMockProcessStartResponse(w http.ResponseWriter, pid int, withEnd bool) {
	w.Header().Set("Content-Type", "application/connect+json")
	startPayload, _ := json.Marshal(map[string]any{"start": map[string]any{"pid": pid}})
	_, _ = w.Write(envd.EncodeConnectEnvelope(startPayload))
	if withEnd {
		endPayload, _ := json.Marshal(map[string]any{"end": map[string]any{"exitCode": 0, "exited": true}})
		_, _ = w.Write(envd.EncodeConnectEnvelope(endPayload))
		return
	}
	trailerPayload, _ := json.Marshal(map[string]any{"error": map[string]any{"code": "unavailable", "message": "gateway dropped"}})
	envelope := envd.EncodeConnectEnvelope(trailerPayload)
	envelope[0] = 0x02
	_, _ = w.Write(envelope)
}

func mustCachedTestSandbox(t *testing.T, sandboxID, envdURL string) *e2b.Sandbox {
	t.Helper()
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"sandboxID":%q,"envdVersion":"0.5.0","envdURL":%q}`, sandboxID, envdURL)
	}))
	defer apiServer.Close()
	sbx, err := e2b.Connect(context.Background(), sandboxID, &e2b.SandboxConnectOpts{
		ConnectionOpts: e2b.ConnectionOpts{
			ApiKey: "e2b_0000000000000000000000000000000000000000",
			ApiUrl: apiServer.URL,
		},
	})
	if err != nil {
		t.Fatalf("Connect helper error = %v", err)
	}
	return sbx
}
