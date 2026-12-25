package portgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/codes"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/porttunnel"
	"github.com/superduck-ai/open-managed-agents/internal/sessionports"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry/telemetrytest"
)

type scriptedSandboxes struct {
	calls atomic.Int64
	fn    func(ctx context.Context, attempt int64) error
}

func (s *scriptedSandboxes) SetTimeout(ctx context.Context, _ string, _ time.Duration) error {
	attempt := s.calls.Add(1)
	if s.fn != nil {
		return s.fn(ctx, attempt)
	}
	return nil
}

func newWakeTestGateway(t *testing.T, ports config.SessionPortsConfig, sandboxes SandboxTimeoutExtender, router *fakeRouter, coordinator WakeCoordinator, logger *slog.Logger) (*Gateway, string) {
	t.Helper()
	codec, err := sessionports.NewLabelCodec(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	settings := sessionports.NewWithCodec(ports, 3001, codec)
	store := &fakeStore{target: db.SessionPortTarget{
		SessionUUID: testSessionUUID, SessionExternalID: "sesn_wake", OrganizationUUID: "org_1", WorkspaceUUID: "ws_1",
		CodeSessionUUID: "cs-wake", CodeSessionExternalID: "cse_wake", ProviderSandboxID: "sbx_wake", SandboxState: sandboxRunning,
	}}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	gateway := New(Deps{
		Settings:                settings,
		Config:                  ports,
		SandboxTimeout:          30 * time.Second,
		Store:                   store,
		Router:                  router,
		Sandboxes:               sandboxes,
		WakeCoordinator:         coordinator,
		Logger:                  logger,
		WakeMaxAttempts:         3,
		WakeRetryBaseDelay:      10 * time.Millisecond,
		WakeRetryMaxDelay:       25 * time.Millisecond,
		WakeLeaseTTL:            2 * time.Second,
		RemoteWakeTakeoverDelay: 40 * time.Millisecond,
	})
	address, err := settings.URL(testSessionUUID, 8000)
	if err != nil {
		t.Fatal(err)
	}
	host := strings.TrimSuffix(strings.TrimPrefix(address, "https://"), "/")
	return gateway, host
}

func serveWakeRequest(gateway *Gateway, host string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, "http://"+host+"/", nil)
	request.Host = host
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	return recorder
}

func bringTunnelOnline(router *fakeRouter, body string) {
	router.mu.Lock()
	router.tunnel = &fakeTunnel{newBody: func() porttunnel.ResponseBody { return &fakeBody{chunks: [][]byte{[]byte(body)}} }}
	router.mu.Unlock()
	close(router.online)
}

func wakeTestPorts(wakeTimeout time.Duration) config.SessionPortsConfig {
	return config.SessionPortsConfig{
		HostPattern: "*.preview.example.com", URLScheme: "https", WakeTimeout: wakeTimeout,
		ResponseIdleTimeout: time.Minute, MaxRequestBodyBytes: 64,
	}
}

func TestGatewayWakeReportsBackendErrorAfterWakeTimeout(t *testing.T) {
	backendErr := errors.New("500: envd init timeout")
	sandboxes := &scriptedSandboxes{fn: func(context.Context, int64) error { return backendErr }}
	gateway, host := newWakeTestGateway(t, wakeTestPorts(300*time.Millisecond), sandboxes, &fakeRouter{}, nil, nil)
	recorder := serveWakeRequest(gateway, host)

	assertGatewayError(t, recorder, http.StatusServiceUnavailable, codeWaking)
	if sandboxes.calls.Load() != 3 {
		t.Fatalf("wake attempts = %d, want 3", sandboxes.calls.Load())
	}
	if got := failureOutcome(t.Context(), waking(backendErr)); got != telemetry.OutcomeError {
		t.Fatalf("backend failure outcome = %q, want error", got)
	}
	if got := failureOutcome(t.Context(), waking(context.DeadlineExceeded)); got != telemetry.OutcomeTimeout {
		t.Fatalf("deadline outcome = %q, want timeout", got)
	}
}

func TestGatewayWakeWaitsForConcurrentResumeAfterAttemptsExhausted(t *testing.T) {
	router := &fakeRouter{online: make(chan struct{})}
	sandboxes := &scriptedSandboxes{fn: func(_ context.Context, attempt int64) error {
		if attempt == 3 {
			time.AfterFunc(100*time.Millisecond, func() { bringTunnelOnline(router, "resumed") })
		}
		return errors.New("503: sandbox is still paused; retry connect after 2 seconds")
	}}
	gateway, host := newWakeTestGateway(t, wakeTestPorts(5*time.Second), sandboxes, router, nil, nil)
	recorder := serveWakeRequest(gateway, host)

	if recorder.Code != http.StatusOK || recorder.Body.String() != "resumed" {
		t.Fatalf("status=%d body=%q, want 200 resumed", recorder.Code, recorder.Body.String())
	}
	deadline := time.Now().Add(time.Second)
	for sandboxes.calls.Load() < 4 {
		if time.Now().After(deadline) {
			t.Fatal("failed wake must leave the sandbox due for renewal")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestGatewayWakeTakesOverLeaseOfDeadHolder(t *testing.T) {
	mini := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mini.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	coordinator := NewRedisWakeCoordinator(client)
	router := &fakeRouter{online: make(chan struct{})}
	sandboxes := &scriptedSandboxes{fn: func(context.Context, int64) error {
		bringTunnelOnline(router, "taken-over")
		return nil
	}}
	gateway, host := newWakeTestGateway(t, wakeTestPorts(5*time.Second), sandboxes, router, coordinator, nil)
	if acquired, err := coordinator.TryAcquire(t.Context(), "sbx_wake", "dead", gateway.wakeLeaseTTL); err != nil || !acquired {
		t.Fatalf("seed lease: acquired=%v err=%v", acquired, err)
	}
	time.AfterFunc(60*time.Millisecond, func() { mini.FastForward(gateway.wakeLeaseTTL) })
	recorder := serveWakeRequest(gateway, host)

	if recorder.Code != http.StatusOK || recorder.Body.String() != "taken-over" {
		t.Fatalf("status=%d body=%q, want 200 taken-over", recorder.Code, recorder.Body.String())
	}
}

func TestGatewayWakeRenewsLeaseWhileResumeIsRunning(t *testing.T) {
	mini := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mini.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	coordinator := NewRedisWakeCoordinator(client)
	router := &fakeRouter{online: make(chan struct{})}
	key := wakeLeaseKey("sbx_wake")
	var lost atomic.Bool
	sandboxes := &scriptedSandboxes{fn: func(context.Context, int64) error {
		for range 4 {
			mini.FastForward(200 * time.Millisecond)
			time.Sleep(150 * time.Millisecond)
			if !mini.Exists(key) {
				lost.Store(true)
			}
		}
		bringTunnelOnline(router, "ok")
		return nil
	}}
	gateway, host := newWakeTestGateway(t, wakeTestPorts(5*time.Second), sandboxes, router, coordinator, nil)
	gateway.wakeLeaseTTL = 300 * time.Millisecond
	recorder := serveWakeRequest(gateway, host)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if lost.Load() {
		t.Fatal("lease expired while the holder was still resuming the sandbox")
	}
	if held, err := coordinator.Renew(t.Context(), "sbx_wake", "someone-else", time.Second); err != nil || held {
		t.Fatalf("foreign renew: held=%v err=%v, want false", held, err)
	}
}

func TestGatewayWakeRetriesTransientFailureAndSucceeds(t *testing.T) {
	ports := config.SessionPortsConfig{
		HostPattern: "*.preview.example.com", URLScheme: "https", WakeTimeout: 2 * time.Second,
		ResponseIdleTimeout: time.Minute, MaxRequestBodyBytes: 64,
	}
	router := &fakeRouter{online: make(chan struct{})}
	sandboxes := &scriptedSandboxes{fn: func(_ context.Context, attempt int64) error {
		if attempt == 1 {
			return errors.New("500: cold snapshot envd init failed")
		}
		router.mu.Lock()
		router.tunnel = &fakeTunnel{newBody: func() porttunnel.ResponseBody { return &fakeBody{chunks: [][]byte{[]byte("recovered")}} }}
		router.mu.Unlock()
		close(router.online)
		return nil
	}}
	gateway, host := newWakeTestGateway(t, ports, sandboxes, router, nil, nil)
	request := httptest.NewRequest(http.MethodGet, "http://"+host+"/", nil)
	request.Host = host
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK || recorder.Body.String() != "recovered" {
		t.Fatalf("status=%d body=%q, want 200 recovered", recorder.Code, recorder.Body.String())
	}
	if sandboxes.calls.Load() != 2 {
		t.Fatalf("wake attempts = %d, want 2", sandboxes.calls.Load())
	}
}

func TestGatewayWakeSkipsRetryWhenTunnelComesOnlineDuringBackoff(t *testing.T) {
	ports := config.SessionPortsConfig{
		HostPattern: "*.preview.example.com", URLScheme: "https", WakeTimeout: 2 * time.Second,
		ResponseIdleTimeout: time.Minute, MaxRequestBodyBytes: 64,
	}
	router := &fakeRouter{online: make(chan struct{})}
	var once sync.Once
	sandboxes := &scriptedSandboxes{fn: func(_ context.Context, attempt int64) error {
		if attempt > 1 {
			return nil
		}
		go func() {
			time.Sleep(5 * time.Millisecond)
			router.mu.Lock()
			router.tunnel = &fakeTunnel{newBody: func() porttunnel.ResponseBody { return &fakeBody{chunks: [][]byte{[]byte("early")}} }}
			router.mu.Unlock()
			once.Do(func() { close(router.online) })
		}()
		return errors.New("500: transient")
	}}
	gateway, host := newWakeTestGateway(t, ports, sandboxes, router, nil, nil)
	gateway.wakeRetryBaseDelay = 200 * time.Millisecond
	request := httptest.NewRequest(http.MethodGet, "http://"+host+"/", nil)
	request.Host = host
	startedAt := time.Now()
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK || recorder.Body.String() != "early" {
		t.Fatalf("status=%d body=%q", recorder.Code, recorder.Body.String())
	}
	if time.Since(startedAt) > 150*time.Millisecond {
		t.Fatalf("did not unblock promptly when tunnel came online during backoff: %s", time.Since(startedAt))
	}
}

func TestGatewayWakeUnblocksImmediatelyWhenTunnelArrivesBeforeSetTimeoutReturns(t *testing.T) {
	ports := config.SessionPortsConfig{
		HostPattern: "*.preview.example.com", URLScheme: "https", WakeTimeout: 5 * time.Second,
		ResponseIdleTimeout: time.Minute, MaxRequestBodyBytes: 64,
	}
	router := &fakeRouter{online: make(chan struct{})}
	releaseSetTimeout := make(chan struct{})
	t.Cleanup(func() { close(releaseSetTimeout) })
	var once sync.Once
	sandboxes := &scriptedSandboxes{fn: func(_ context.Context, attempt int64) error {
		if attempt > 1 {
			return nil
		}
		go func() {
			time.Sleep(15 * time.Millisecond)
			router.mu.Lock()
			router.tunnel = &fakeTunnel{newBody: func() porttunnel.ResponseBody { return &fakeBody{chunks: [][]byte{[]byte("fast")}} }}
			router.mu.Unlock()
			once.Do(func() { close(router.online) })
		}()
		<-releaseSetTimeout
		return nil
	}}
	gateway, host := newWakeTestGateway(t, ports, sandboxes, router, nil, nil)
	request := httptest.NewRequest(http.MethodGet, "http://"+host+"/", nil)
	request.Host = host
	startedAt := time.Now()
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK || recorder.Body.String() != "fast" {
		t.Fatalf("status=%d body=%q", recorder.Code, recorder.Body.String())
	}
	if elapsed := time.Since(startedAt); elapsed > 500*time.Millisecond {
		t.Fatalf("blocked on SetTimeout tail: %s", elapsed)
	}
}

func TestGatewayWakeCoordinatorDeduplicatesAcrossInstancesAndTakesOverOnFailure(t *testing.T) {
	mini := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mini.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	coordinator := NewRedisWakeCoordinator(client)

	ports := config.SessionPortsConfig{
		HostPattern: "*.preview.example.com", URLScheme: "https", WakeTimeout: 2 * time.Second,
		ResponseIdleTimeout: time.Minute, MaxRequestBodyBytes: 64,
	}

	t.Run("deduplicates concurrent wakes across instances", func(t *testing.T) {
		routerA := &fakeRouter{online: make(chan struct{})}
		routerB := &fakeRouter{online: make(chan struct{})}
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		var totalCalls atomic.Int64
		makeSandbox := func() *scriptedSandboxes {
			return &scriptedSandboxes{fn: func(_ context.Context, _ int64) error {
				totalCalls.Add(1)
				select {
				case entered <- struct{}{}:
				default:
				}
				<-release
				return nil
			}}
		}
		gwA, host := newWakeTestGateway(t, ports, makeSandbox(), routerA, coordinator, nil)
		gwB, _ := newWakeTestGateway(t, ports, makeSandbox(), routerB, coordinator, nil)

		var wg sync.WaitGroup
		wg.Add(2)
		codes := make(chan int, 2)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "http://"+host+"/", nil)
			req.Host = host
			rec := httptest.NewRecorder()
			gwA.ServeHTTP(rec, req)
			codes <- rec.Code
		}()
		<-entered
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "http://"+host+"/", nil)
			req.Host = host
			rec := httptest.NewRecorder()
			gwB.ServeHTTP(rec, req)
			codes <- rec.Code
		}()
		time.Sleep(30 * time.Millisecond)
		close(release)
		for _, r := range []*fakeRouter{routerA, routerB} {
			r.mu.Lock()
			r.tunnel = &fakeTunnel{newBody: func() porttunnel.ResponseBody { return &fakeBody{chunks: [][]byte{[]byte("ok")}} }}
			r.mu.Unlock()
			close(r.online)
		}
		wg.Wait()
		close(codes)
		for code := range codes {
			if code != http.StatusOK {
				t.Fatalf("status = %d, want 200", code)
			}
		}
		if got := totalCalls.Load(); got != 1 {
			t.Fatalf("SetTimeout calls across 2 pods = %d, want 1", got)
		}
	})

	t.Run("releases lease on failure so peer instance can take over", func(t *testing.T) {
		mini.FlushAll()
		routerA := &fakeRouter{}
		routerB := &fakeRouter{online: make(chan struct{})}
		enteredA := make(chan struct{}, 1)
		failA := make(chan struct{})
		sbxA := &scriptedSandboxes{fn: func(_ context.Context, _ int64) error {
			select {
			case enteredA <- struct{}{}:
			default:
			}
			<-failA
			return errors.New("500: pod A failed")
		}}
		sbxB := &scriptedSandboxes{fn: func(_ context.Context, _ int64) error {
			routerB.mu.Lock()
			routerB.tunnel = &fakeTunnel{newBody: func() porttunnel.ResponseBody { return &fakeBody{chunks: [][]byte{[]byte("from-b")}} }}
			routerB.mu.Unlock()
			close(routerB.online)
			return nil
		}}
		gwA, host := newWakeTestGateway(t, ports, sbxA, routerA, coordinator, nil)
		gwA.wakeMaxAttempts = 1
		gwB, _ := newWakeTestGateway(t, ports, sbxB, routerB, coordinator, nil)

		doneA := make(chan int, 1)
		go func() {
			req := httptest.NewRequest(http.MethodGet, "http://"+host+"/", nil)
			req.Host = host
			rec := httptest.NewRecorder()
			gwA.ServeHTTP(rec, req)
			doneA <- rec.Code
		}()
		<-enteredA
		doneB := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			req := httptest.NewRequest(http.MethodGet, "http://"+host+"/", nil)
			req.Host = host
			rec := httptest.NewRecorder()
			gwB.ServeHTTP(rec, req)
			doneB <- rec
		}()
		time.Sleep(15 * time.Millisecond)
		close(failA)
		if codeA := <-doneA; codeA != http.StatusServiceUnavailable {
			t.Fatalf("pod A status = %d, want 503", codeA)
		}
		recB := <-doneB
		if recB.Code != http.StatusOK || recB.Body.String() != "from-b" {
			t.Fatalf("pod B response = %d %q, want 200 from-b", recB.Code, recB.Body.String())
		}
		if sbxB.calls.Load() != 1 {
			t.Fatalf("pod B wake calls = %d, want 1", sbxB.calls.Load())
		}
	})
}

func TestGatewayTelemetryRecordsRouteSpansMetricsAndWakeFailureLog(t *testing.T) {
	recorder := telemetrytest.SpanRecorder(t)
	reader := telemetrytest.MetricReader(t)
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))

	ports := config.SessionPortsConfig{
		HostPattern: "*.preview.example.com", URLScheme: "https", WakeTimeout: 2 * time.Second,
		ResponseIdleTimeout: time.Minute, MaxRequestBodyBytes: 64,
	}

	t.Run("records spans metrics and chi route on successful wake", func(t *testing.T) {
		router := &fakeRouter{online: make(chan struct{})}
		sandboxes := &scriptedSandboxes{fn: func(_ context.Context, _ int64) error {
			time.Sleep(10 * time.Millisecond)
			go func() {
				time.Sleep(10 * time.Millisecond)
				router.mu.Lock()
				router.tunnel = &fakeTunnel{newBody: func() porttunnel.ResponseBody { return &fakeBody{chunks: [][]byte{[]byte("ok")}} }}
				router.mu.Unlock()
				close(router.online)
			}()
			return nil
		}}
		gateway, host := newWakeTestGateway(t, ports, sandboxes, router, nil, logger)
		mux := chi.NewRouter()
		mux.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx, span := telemetry.StartRoot(r.Context(), r.Method, "")
				next.ServeHTTP(w, r.WithContext(ctx))
				if rctx := chi.RouteContext(r.Context()); rctx != nil {
					span.SetName(r.Method + " " + rctx.RoutePattern())
				}
				span.End()
			})
		})
		mux.Use(gateway.Middleware)
		mux.NotFound(http.NotFound)
		mux.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

		request := httptest.NewRequest(http.MethodGet, "http://"+host+"/dashboard", nil)
		request.Host = host
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("status = %d", response.Code)
		}

		spanNames := map[string]bool{}
		var rootAttrs map[string]string
		var wakeLinks int
		for _, span := range recorder.Ended() {
			spanNames[span.Name()] = true
			if span.Name() == "GET /session-port" {
				rootAttrs = map[string]string{}
				for _, attr := range span.Attributes() {
					rootAttrs[string(attr.Key)] = attr.Value.Emit()
				}
			}
			if span.Name() == "oma.portgateway.wake" {
				wakeLinks = len(span.Links())
			}
		}
		for _, want := range []string{"GET /session-port", "oma.portgateway.connect", "oma.portgateway.wake", "oma.portgateway.wait_online", "oma.portgateway.proxy"} {
			if !spanNames[want] {
				t.Fatalf("missing span %q in %v", want, spanNames)
			}
		}
		if wakeLinks != 1 {
			t.Fatalf("wake span links = %d, want 1", wakeLinks)
		}
		for key, want := range map[string]string{
			"oma.organization.uuid":   "org_1",
			"oma.workspace.uuid":      "ws_1",
			"oma.provider_sandbox.id": "sbx_wake",
			"oma.port":                "8000",
		} {
			if rootAttrs[key] != want {
				t.Fatalf("root span attr %s = %q, want %q", key, rootAttrs[key], want)
			}
		}

		data := telemetrytest.Collect(t, reader)
		telemetrytest.AssertSingle(t, data, "oma.session_port.requests", 1, map[string]string{
			"oma.operation": "http", "oma.outcome": "ok", "oma.reason": "woke",
		})
		telemetrytest.AssertSingle(t, data, "oma.session_port.wake.duration", 0, map[string]string{
			"oma.outcome": "ok",
		})
		telemetrytest.AssertSingle(t, data, "oma.session_port.wake.attempts", 1, map[string]string{
			"oma.outcome": "ok",
		})
		stages := map[string]bool{}
		for _, point := range telemetrytest.Points(t, data, "oma.session_port.wake.stage.duration") {
			if val, ok := point.Attributes.Value(telemetry.AttrStage); ok {
				stages[val.Emit()] = true
			}
		}
		for _, want := range []string{"resume", "wait_online", "tunnel_reconnect"} {
			if !stages[want] {
				t.Fatalf("missing stage %q in %v", want, stages)
			}
		}
	})

	t.Run("logs structured warning on 503 waking failure", func(t *testing.T) {
		logs.Reset()
		router := &fakeRouter{}
		sandboxes := &scriptedSandboxes{fn: func(_ context.Context, _ int64) error {
			return errors.New("500: backend failed")
		}}
		gateway, host := newWakeTestGateway(t, ports, sandboxes, router, nil, logger)
		request := httptest.NewRequest(http.MethodGet, "http://"+host+"/", nil)
		request.Host = host
		response := httptest.NewRecorder()
		gateway.ServeHTTP(response, request)
		assertGatewayError(t, response, http.StatusServiceUnavailable, codeWaking)

		found := false
		for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
			var record map[string]any
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				t.Fatalf("unmarshal log %q: %v", line, err)
			}
			if record["msg"] == "session port wake failed" {
				found = true
				if record["session_id"] != "sesn_wake" || record["sandbox_id"] != "sbx_wake" || record["outcome"] != "error" {
					t.Fatalf("unexpected wake failed log record: %v", record)
				}
			}
		}
		if !found {
			t.Fatalf("missing session port wake failed log: %s", logs.String())
		}
		var wakeErrSpan bool
		for _, span := range recorder.Ended() {
			if span.Name() == "oma.portgateway.wake" && span.Status().Code == codes.Error {
				wakeErrSpan = true
			}
		}
		if !wakeErrSpan {
			t.Fatal("expected error status on oma.portgateway.wake span")
		}
	})
}

func TestGatewayDefaultWakeLeaseLeavesRoomForTakeover(t *testing.T) {
	gateway := New(Deps{Config: config.SessionPortsConfig{WakeTimeout: 30 * time.Second}})
	if budget := gateway.wakeLeaseTTL + gateway.remoteWakeTakeoverDelay; budget > gateway.cfg.WakeTimeout/2 {
		t.Fatalf("worst-case takeover = %s, want at most half of wake timeout", budget)
	}
	custom := New(Deps{Config: config.SessionPortsConfig{WakeTimeout: 30 * time.Second}, WakeLeaseTTL: 2 * time.Second})
	if custom.wakeLeaseTTL != 2*time.Second {
		t.Fatalf("wakeLeaseTTL = %s, want explicit override 2s", custom.wakeLeaseTTL)
	}
}
