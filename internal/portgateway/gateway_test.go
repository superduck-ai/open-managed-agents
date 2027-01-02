package portgateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/porttunnel"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/sandboxruntime"
	"github.com/superduck-ai/open-managed-agents/internal/sessionports"
)

const testSessionUUID = "8c2b3f61-5a4e-4d2c-9f1a-7b6e5d4c3b2a"

type fakeStore struct {
	mu            sync.Mutex
	target        db.SessionPortTarget
	err           error
	onFind        func(int) error
	findCalls     int
	transitionErr error
	touches       atomic.Int64
	transitions   atomic.Int64
	lastPhase     string
}

func (s *fakeStore) FindSessionPortTarget(_ context.Context, sessionUUID string) (db.SessionPortTarget, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.findCalls++
	if s.onFind != nil {
		if err := s.onFind(s.findCalls); err != nil {
			return db.SessionPortTarget{}, err
		}
	}
	if s.err != nil {
		return db.SessionPortTarget{}, s.err
	}
	if sessionUUID != testSessionUUID {
		return db.SessionPortTarget{}, db.ErrNotFound
	}
	return s.target, nil
}

func (s *fakeStore) GetEnvironmentSandboxByUUID(context.Context, string, string, string) (db.EnvironmentSandbox, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return db.EnvironmentSandbox{UUID: s.target.SandboxUUID, ProviderSandboxID: &s.target.ProviderSandboxID, State: s.target.SandboxState, PhaseStartedAt: time.Now()}, nil
}

func (s *fakeStore) TransitionSandboxPhase(_ context.Context, transition db.SandboxPhaseTransition) (db.SandboxPhaseDelta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.transitions.Add(1)
	s.lastPhase = transition.NextPhase
	if s.transitionErr != nil {
		return db.SandboxPhaseDelta{}, s.transitionErr
	}
	return db.SandboxPhaseDelta{}, nil
}

func (s *fakeStore) TouchCodeSessionPortAccess(context.Context, string, string, string, time.Time, time.Duration) error {
	s.touches.Add(1)
	return nil
}

type fakeSandboxes struct {
	calls   atomic.Int64
	err     error
	started chan struct{}
	release chan struct{}
}

func (s *fakeSandboxes) SetTimeout(context.Context, string, time.Duration) error {
	s.calls.Add(1)
	if s.started != nil {
		select {
		case s.started <- struct{}{}:
		default:
		}
	}
	if s.release != nil {
		<-s.release
	}
	return s.err
}

type fakeRouter struct {
	mu      sync.Mutex
	tunnel  porttunnel.Tunnel
	waits   atomic.Int64
	onWait  func(int64)
	online  chan struct{}
	waitErr error
}

func (r *fakeRouter) Lookup(context.Context, string) (porttunnel.Tunnel, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tunnel == nil {
		return nil, porttunnel.ErrNoTunnel
	}
	return r.tunnel, nil
}

func (r *fakeRouter) WaitOnline(ctx context.Context, _ string) error {
	count := r.waits.Add(1)
	if r.onWait != nil {
		r.onWait(count)
	}
	if r.online == nil {
		<-ctx.Done()
		return ctx.Err()
	}
	select {
	case <-r.online:
		return r.waitErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

type fakeBody struct {
	chunks [][]byte
	block  bool
	closed atomic.Bool
	idle   time.Duration
}

func (b *fakeBody) Next(ctx context.Context, idle time.Duration) ([]byte, error) {
	b.idle = idle
	if b.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if len(b.chunks) == 0 {
		return nil, io.EOF
	}
	chunk := b.chunks[0]
	b.chunks = b.chunks[1:]
	return chunk, nil
}

func (b *fakeBody) Close() {
	b.closed.Store(true)
}

type fakeTunnel struct {
	err      error
	response *porttunnel.HTTPResponse
	requests chan porttunnel.HTTPRequest
	newBody  func() porttunnel.ResponseBody
	onOpenWS func()
	wsStream porttunnel.WebSocketStream
}

func (t *fakeTunnel) RoundTrip(_ context.Context, request porttunnel.HTTPRequest) (*porttunnel.HTTPResponse, error) {
	if t.requests != nil {
		t.requests <- request
	}
	if t.err != nil {
		return nil, t.err
	}
	if t.newBody != nil {
		return &porttunnel.HTTPResponse{StatusCode: http.StatusOK, Body: t.newBody()}, nil
	}
	return t.response, nil
}

func (t *fakeTunnel) FlowControl() bool {
	return false
}

func (t *fakeTunnel) OpenWebSocket(context.Context, porttunnel.WebSocketOpen) (porttunnel.WebSocketStream, error) {
	if t.onOpenWS != nil {
		t.onOpenWS()
	}
	if t.wsStream != nil {
		return t.wsStream, nil
	}
	return nil, t.err
}

type harness struct {
	gateway   *Gateway
	store     *fakeStore
	sandboxes *fakeSandboxes
	router    *fakeRouter
	host      string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	codec, err := sessionports.NewLabelCodec(bytes.Repeat([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	ports := config.SessionPortsConfig{
		HostPattern: "*.preview.example.com", URLScheme: "https", WakeTimeout: 200 * time.Millisecond,
		ResponseIdleTimeout: time.Minute, MaxRequestBodyBytes: 16, StripCookieNames: []string{"sessionKey", "lastActiveOrg"},
	}
	settings := sessionports.NewWithCodec(ports, 3001, codec)
	h := &harness{
		store: &fakeStore{target: db.SessionPortTarget{
			SessionUUID: testSessionUUID, SessionExternalID: "sesn_1", OrganizationUUID: "org", WorkspaceUUID: "ws",
			CodeSessionUUID: "cs-uuid", CodeSessionExternalID: "cse_1", ProviderSandboxID: "sbx_1", SandboxState: sandboxRunning,
		}},
		sandboxes: &fakeSandboxes{},
		router:    &fakeRouter{},
	}
	h.gateway = New(Deps{
		Settings: settings, Config: ports, SandboxTimeout: 30 * time.Second, Store: h.store, Router: h.router,
		Sandboxes: h.sandboxes, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	address, err := settings.URL(testSessionUUID, 4000)
	if err != nil {
		t.Fatal(err)
	}
	h.host = strings.TrimSuffix(strings.TrimPrefix(address, "https://"), "/")
	return h
}

func (h *harness) serve(request *http.Request) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	h.gateway.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})).ServeHTTP(recorder, request)
	return recorder
}

func (h *harness) request(method, body string) *http.Request {
	request := httptest.NewRequest(method, "http://"+h.host+"/app?q=1", strings.NewReader(body))
	request.Host = h.host
	return request
}

func assertGatewayError(t *testing.T, recorder *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if recorder.Code != status || recorder.Header().Get(errorHeader) != code {
		t.Fatalf("status = %d code = %q, want %d %q (body %q)", recorder.Code, recorder.Header().Get(errorHeader), status, code, recorder.Body.String())
	}
	if recorder.Header().Get(referrerPolicyHeader) != referrerPolicy {
		t.Fatal("gateway error missing Referrer-Policy")
	}
}

func TestGatewayReturnsNotFoundForUnknownAddresses(t *testing.T) {
	h := newHarness(t)
	for name, host := range map[string]string{
		"malformed": "nope.preview.example.com",
		"blocked":   strings.Replace(h.host, "4000-", "49983-", 1),
		"forged":    "4000-aaaaaaaaaaaaaaaaaaaaaaaaaa.preview.example.com",
	} {
		t.Run(name, func(t *testing.T) {
			request := h.request(http.MethodGet, "")
			request.Host = host
			assertGatewayError(t, h.serve(request), http.StatusNotFound, codeNotFound)
		})
	}
	h.store.target.Removed = true
	assertGatewayError(t, h.serve(h.request(http.MethodGet, "")), http.StatusNotFound, codeNotFound)
}

func TestGatewayReturnsConflictWhenSandboxIsGone(t *testing.T) {
	for name, mutate := range map[string]func(*harness){
		"never started": func(h *harness) { h.store.target.CodeSessionUUID = "" },
		"reclaimed":     func(h *harness) { h.store.target.SandboxState = "stopped" },
		"provider gone": func(h *harness) { h.sandboxes.err = sandboxruntime.ErrSandboxNotFound },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			mutate(h)
			assertGatewayError(t, h.serve(h.request(http.MethodGet, "")), http.StatusConflict, codeUnavailable)
		})
	}
}

func TestGatewayReturnsWakingAfterTimeout(t *testing.T) {
	h := newHarness(t)
	recorder := h.serve(h.request(http.MethodGet, ""))
	assertGatewayError(t, recorder, http.StatusServiceUnavailable, codeWaking)
	if recorder.Header().Get("Retry-After") != "5" || h.sandboxes.calls.Load() != 1 {
		t.Fatalf("retry-after = %q wakes = %d", recorder.Header().Get("Retry-After"), h.sandboxes.calls.Load())
	}
}

func TestGatewayMapsTunnelFailures(t *testing.T) {
	for name, testCase := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"too many":       {porttunnel.ErrTooManyRequests, http.StatusTooManyRequests, codeTooMany},
		"disconnected":   {porttunnel.ErrTunnelDisconnected, http.StatusBadGateway, codeDisconnected},
		"refused":        {&porttunnel.UpstreamError{Message: "request failed: connect to localhost:4000: refused"}, http.StatusBadGateway, codeUnreachable},
		"forwarded":      {fmt.Errorf("%w: forward disconnected", porttunnel.ErrTunnelDisconnected), http.StatusBadGateway, codeDisconnected},
		"protocol":       {errors.New("unexpected session port tunnel frame"), http.StatusBadGateway, codeDisconnected},
		"header timeout": {&porttunnel.UpstreamError{Message: "request failed: response header timeout"}, http.StatusGatewayTimeout, codeUpstreamTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.router.tunnel = &fakeTunnel{err: testCase.err}
			assertGatewayError(t, h.serve(h.request(http.MethodGet, "")), testCase.status, testCase.code)
		})
	}
}

func TestGatewayRejectsOversizedBodies(t *testing.T) {
	h := newHarness(t)
	h.router.tunnel = &fakeTunnel{err: errors.New("must not be called")}
	assertGatewayError(t, h.serve(h.request(http.MethodPost, strings.Repeat("x", 17))), http.StatusRequestEntityTooLarge, codeTooLarge)
	request := h.request(http.MethodPost, strings.Repeat("x", 17))
	request.ContentLength = -1
	assertGatewayError(t, h.serve(request), http.StatusRequestEntityTooLarge, codeTooLarge)
}

func TestGatewayPassesThroughOtherHosts(t *testing.T) {
	h := newHarness(t)
	request := h.request(http.MethodGet, "")
	request.Host = "oma.example.com"
	if recorder := h.serve(request); recorder.Code != http.StatusTeapot {
		t.Fatalf("status = %d", recorder.Code)
	}
}

func TestGatewaySharesOneWakeAcrossConcurrentRequests(t *testing.T) {
	h := newHarness(t)
	h.gateway.cfg.WakeTimeout = 5 * time.Second
	h.sandboxes.started = make(chan struct{}, 1)
	h.sandboxes.release = make(chan struct{})
	h.router.online = make(chan struct{})
	const callers = 5
	allWaiting := make(chan struct{})
	var waitOnce sync.Once
	h.router.onWait = func(count int64) {
		if count == callers {
			waitOnce.Do(func() { close(allWaiting) })
		}
	}
	go func() {
		<-allWaiting
		<-h.sandboxes.started
		close(h.sandboxes.release)
		h.router.mu.Lock()
		h.router.tunnel = &fakeTunnel{newBody: func() porttunnel.ResponseBody { return &fakeBody{chunks: [][]byte{[]byte("ok")}} }}
		h.router.mu.Unlock()
		close(h.router.online)
	}()
	var wait sync.WaitGroup
	statuses := make(chan int, callers)
	for range callers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			statuses <- h.serve(h.request(http.MethodGet, "")).Code
		}()
	}
	wait.Wait()
	close(statuses)
	for status := range statuses {
		if status != http.StatusOK {
			t.Fatalf("status = %d", status)
		}
	}
	if calls := h.sandboxes.calls.Load(); calls != 1 {
		t.Fatalf("SetTimeout calls = %d", calls)
	}
}

func TestGatewayForwardsRequestAndThrottlesKeepAlive(t *testing.T) {
	h := newHarness(t)
	requests := make(chan porttunnel.HTTPRequest, 2)
	tunnel := &fakeTunnel{requests: requests}
	h.router.tunnel = tunnel
	for range 2 {
		body := &fakeBody{chunks: [][]byte{[]byte("hello "), []byte("world")}}
		tunnel.response = &porttunnel.HTTPResponse{StatusCode: http.StatusCreated, Body: body, Headers: []porttunnel.Header{
			{Name: "content-type", Value: "text/plain"},
			{Name: "set-cookie", Value: "a=1; Domain=.example.com; Path=/; HttpOnly"},
			{Name: "connection", Value: "x-hop"},
			{Name: "x-hop", Value: "drop"},
			{Name: "referrer-policy", Value: "unsafe-url"},
		}}
		request := h.request(http.MethodPost, "data")
		request.Header.Set("Cookie", "sessionKey=s; keep=1; lastActiveOrg=o")
		request.Header.Set("Connection", "keep-alive, x-private")
		request.Header.Set("X-Private", "drop")
		request.Header.Set("X-Forwarded-For", "10.0.0.1")
		recorder := h.serve(request)
		if recorder.Code != http.StatusCreated || recorder.Body.String() != "hello world" {
			t.Fatalf("response = %d %q", recorder.Code, recorder.Body.String())
		}
		if got := recorder.Header().Get("Set-Cookie"); got != "a=1; Path=/; HttpOnly" {
			t.Fatalf("set-cookie = %q", got)
		}
		if recorder.Header().Get("X-Hop") != "" || recorder.Header().Get(referrerPolicyHeader) != referrerPolicy {
			t.Fatalf("response headers = %v", recorder.Header())
		}
		if !body.closed.Load() || body.idle != time.Minute {
			t.Fatalf("body closed = %v idle = %s", body.closed.Load(), body.idle)
		}
	}
	forwarded := <-requests
	if forwarded.Port != 4000 || forwarded.Path != "/app?q=1" || string(forwarded.Body) != "data" || forwarded.Method != http.MethodPost {
		t.Fatalf("forwarded = %+v", forwarded)
	}
	headers := map[string]string{}
	for _, header := range forwarded.Headers {
		headers[header.Name] = header.Value
	}
	if headers["Cookie"] != "keep=1" || headers["X-Private"] != "" || headers["Connection"] != "" || headers["Host"] != "" {
		t.Fatalf("forwarded headers = %v", headers)
	}
	if headers["X-Forwarded-For"] != "10.0.0.1, 192.0.2.1" || headers["X-Forwarded-Proto"] != "http" || headers["X-Forwarded-Host"] != h.host {
		t.Fatalf("forwarding headers = %v", headers)
	}
	deadline := time.Now().Add(5 * time.Second)
	for (h.store.touches.Load() == 0 || h.sandboxes.calls.Load() == 0) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if h.store.touches.Load() != 1 || h.sandboxes.calls.Load() != 1 {
		t.Fatalf("touches = %d renewals = %d", h.store.touches.Load(), h.sandboxes.calls.Load())
	}
}

func TestGatewayCancelsTunnelWhenCallerDisconnects(t *testing.T) {
	h := newHarness(t)
	body := &fakeBody{block: true}
	h.router.tunnel = &fakeTunnel{response: &porttunnel.HTTPResponse{StatusCode: http.StatusOK, Body: body}}
	ctx, cancel := context.WithCancel(context.Background())
	request := h.request(http.MethodGet, "").WithContext(ctx)
	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		h.serve(request)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	if recovered := <-done; recovered != http.ErrAbortHandler {
		t.Fatalf("recovered = %v", recovered)
	}
	if !body.closed.Load() {
		t.Fatal("tunnel stream not cancelled")
	}
}

func TestGatewaySkipsRenewalWhenSandboxTransitionsToStopping(t *testing.T) {
	h := newHarness(t)
	h.store.target.SandboxUUID = "sbx-uuid-stopping"
	snapshot := h.store.target
	h.store.mu.Lock()
	h.store.target.SandboxState = "stopping"
	h.store.mu.Unlock()

	h.gateway.renewIfDue(snapshot, time.Now())
	time.Sleep(50 * time.Millisecond)
	if calls := h.sandboxes.calls.Load(); calls != 0 {
		t.Fatalf("SetTimeout calls for stopping sandbox = %d, want 0", calls)
	}

	if err := h.gateway.wake(target{session: snapshot}); !errors.Is(err, sandboxruntime.ErrSandboxNotFound) {
		t.Fatalf("wake stopping sandbox err = %v, want ErrSandboxNotFound", err)
	}
	if calls := h.sandboxes.calls.Load(); calls != 0 {
		t.Fatalf("SetTimeout calls after wake on stopping sandbox = %d, want 0", calls)
	}
}

func TestGatewayWakesPausedSandboxAndRecordsPortServingPhase(t *testing.T) {
	h := newHarness(t)
	h.store.target.SandboxUUID = "sbx-uuid-paused"
	h.store.target.SandboxState = sandboxPaused
	h.router.online = make(chan struct{})
	h.router.onWait = func(int64) {
		h.router.mu.Lock()
		h.router.tunnel = &fakeTunnel{newBody: func() porttunnel.ResponseBody { return &fakeBody{chunks: [][]byte{[]byte("woken")}} }}
		h.router.mu.Unlock()
		close(h.router.online)
	}

	recorder := h.serve(h.request(http.MethodGet, ""))
	if recorder.Code != http.StatusOK || recorder.Body.String() != "woken" {
		t.Fatalf("response = %d %q", recorder.Code, recorder.Body.String())
	}
	if calls := h.sandboxes.calls.Load(); calls != 1 {
		t.Fatalf("SetTimeout calls = %d, want 1", calls)
	}
	if h.store.transitions.Load() < 1 {
		t.Fatalf("expected port_serving phase transition, got %d", h.store.transitions.Load())
	}
	h.store.mu.Lock()
	gotPhase := h.store.lastPhase
	h.store.mu.Unlock()
	if gotPhase != db.SandboxPhasePortServing {
		t.Fatalf("last phase = %q, want %q", gotPhase, db.SandboxPhasePortServing)
	}
}

func waitForCount(t *testing.T, counter *atomic.Int64, want int64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for counter.Load() < want && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := counter.Load(); got < want {
		t.Fatalf("counter = %d, want at least %d", got, want)
	}
}

func TestGatewayPropagatesRecordPortServingLeaseErrors(t *testing.T) {
	h := newHarness(t)
	h.store.target.SandboxUUID = "sbx-uuid-err"
	h.store.target.SandboxState = sandboxRunning
	h.router.tunnel = &fakeTunnel{newBody: func() porttunnel.ResponseBody { return &fakeBody{chunks: [][]byte{[]byte("o"), []byte("k")}} }}

	if recorder := h.serve(h.request(http.MethodGet, "")); recorder.Code != http.StatusOK {
		t.Fatalf("warm status = %d, want %d", recorder.Code, http.StatusOK)
	}
	waitForCount(t, &h.store.transitions, 1)

	dbErr := errors.New("phase write failed")
	h.store.mu.Lock()
	h.store.transitionErr = dbErr
	snapshot := h.store.target
	h.store.mu.Unlock()

	err := h.gateway.wake(target{session: snapshot})
	if !errors.Is(err, dbErr) {
		t.Fatalf("wake() error = %v, want %v", err, dbErr)
	}

	h.gateway.renewIfDue(snapshot, time.Now())
	waitForCount(t, &h.store.transitions, 3)

	h.store.mu.Lock()
	h.store.transitionErr = nil
	h.store.mu.Unlock()
	deadline := time.Now().Add(2 * time.Second)
	for h.store.transitions.Load() < 4 && time.Now().Before(deadline) {
		h.gateway.renewIfDue(snapshot, time.Now())
		time.Sleep(10 * time.Millisecond)
	}
	if got := h.store.transitions.Load(); got != 4 {
		t.Fatalf("transitions after background failure recovery = %d, want 4", got)
	}
	if calls := h.sandboxes.calls.Load(); calls != 4 {
		t.Fatalf("SetTimeout calls = %d, want 4", calls)
	}
}

func TestGatewayRenewsPausedSandboxWithRegisteredTunnelDespiteThrottle(t *testing.T) {
	h := newHarness(t)
	h.store.target.SandboxUUID = "sbx-uuid-paused-tunnel"
	h.store.target.SandboxState = sandboxRunning
	h.router.tunnel = &fakeTunnel{newBody: func() porttunnel.ResponseBody { return &fakeBody{chunks: [][]byte{[]byte("o"), []byte("k")}} }}

	if recorder := h.serve(h.request(http.MethodGet, "")); recorder.Code != http.StatusOK {
		t.Fatalf("initial status = %d, want %d", recorder.Code, http.StatusOK)
	}
	waitForCount(t, &h.store.transitions, 1)

	if recorder := h.serve(h.request(http.MethodGet, "")); recorder.Code != http.StatusOK {
		t.Fatalf("throttled status = %d, want %d", recorder.Code, http.StatusOK)
	}
	time.Sleep(50 * time.Millisecond)
	if calls := h.sandboxes.calls.Load(); calls != 1 {
		t.Fatalf("throttled SetTimeout calls = %d, want 1", calls)
	}

	h.store.mu.Lock()
	h.store.target.SandboxState = sandboxPaused
	h.store.mu.Unlock()

	if recorder := h.serve(h.request(http.MethodGet, "")); recorder.Code != http.StatusOK {
		t.Fatalf("paused tunnel status = %d, want %d", recorder.Code, http.StatusOK)
	}
	waitForCount(t, &h.store.transitions, 2)
	if calls := h.sandboxes.calls.Load(); calls != 2 {
		t.Fatalf("SetTimeout calls after paused tunnel request = %d, want 2", calls)
	}
	h.store.mu.Lock()
	gotPhase := h.store.lastPhase
	h.store.mu.Unlock()
	if gotPhase != db.SandboxPhasePortServing {
		t.Fatalf("last phase = %q, want %q", gotPhase, db.SandboxPhasePortServing)
	}
}

func TestGatewayWakeCoalescesRecentRunningButAlwaysWakesPaused(t *testing.T) {
	h := newHarness(t)
	h.store.target.SandboxUUID = "sbx-uuid-wake-coalesce"
	snapshot := h.store.target

	if err := h.gateway.wake(target{session: snapshot}); err != nil {
		t.Fatalf("first wake() error = %v", err)
	}
	if err := h.gateway.wake(target{session: snapshot}); err != nil {
		t.Fatalf("coalesced wake() error = %v", err)
	}
	if calls := h.sandboxes.calls.Load(); calls != 1 {
		t.Fatalf("SetTimeout calls after coalesced running wake = %d, want 1", calls)
	}

	h.store.mu.Lock()
	h.store.target.SandboxState = sandboxPaused
	h.store.mu.Unlock()

	if err := h.gateway.wake(target{session: snapshot}); err != nil {
		t.Fatalf("paused wake() error = %v", err)
	}
	if calls := h.sandboxes.calls.Load(); calls != 2 {
		t.Fatalf("SetTimeout calls after paused wake = %d, want 2", calls)
	}
}

func TestGatewayEstablishesPortProtectionBeforeWebSocketOpen(t *testing.T) {
	h := newHarness(t)
	h.store.target.SandboxUUID = "sbx-uuid-ws"
	h.sandboxes.started = make(chan struct{}, 1)
	h.sandboxes.release = make(chan struct{})
	openCalled := make(chan struct{}, 1)
	var transitionsAtOpen atomic.Int64
	h.router.tunnel = &fakeTunnel{
		err: porttunnel.ErrTunnelDisconnected,
		onOpenWS: func() {
			transitionsAtOpen.Store(h.store.transitions.Load())
			openCalled <- struct{}{}
		},
	}

	req := h.request(http.MethodGet, "")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- h.serve(req)
	}()

	select {
	case <-h.sandboxes.started:
	case <-time.After(time.Second):
		t.Fatal("expected synchronous SetTimeout before WebSocket upgrade")
	}
	select {
	case <-openCalled:
		t.Fatal("OpenWebSocket ran before port_serving protection completed")
	case <-time.After(40 * time.Millisecond):
	}
	close(h.sandboxes.release)

	select {
	case <-openCalled:
	case <-time.After(time.Second):
		t.Fatal("expected OpenWebSocket after port_serving protection completed")
	}
	<-done
	if got := transitionsAtOpen.Load(); got != 1 {
		t.Fatalf("transitions before OpenWebSocket = %d, want 1", got)
	}
	if calls := h.sandboxes.calls.Load(); calls != 1 {
		t.Fatalf("SetTimeout calls = %d, want 1", calls)
	}
}

type fakeWSStream struct {
	closed chan struct{}
	once   sync.Once
}

func newFakeWSStream() *fakeWSStream {
	return &fakeWSStream{closed: make(chan struct{})}
}

func (s *fakeWSStream) Protocol() string { return "" }

func (s *fakeWSStream) Send(context.Context, porttunnel.WebSocketMessage) error { return nil }

func (s *fakeWSStream) Receive(ctx context.Context) (porttunnel.WebSocketMessage, error) {
	select {
	case <-s.closed:
		return porttunnel.WebSocketMessage{}, io.EOF
	case <-ctx.Done():
		return porttunnel.WebSocketMessage{}, ctx.Err()
	}
}

func (s *fakeWSStream) Close(int, string) {
	s.once.Do(func() { close(s.closed) })
}

func TestGatewayCreatingTargetProtectsAndRenewsWebSocket(t *testing.T) {
	for _, tunnelReady := range []bool{false, true} {
		name := "waits_for_online"
		if tunnelReady {
			name = "tunnel_already_online"
		}
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.gateway.sandboxTimeout = 3 * time.Second
			h.gateway.renewals = newThrottle(time.Second)
			h.gateway.cfg.WakeTimeout = 2 * time.Second
			h.store.target.SandboxUUID = "sbx-uuid-creating"
			h.store.target.SandboxState = sandboxCreating
			stream := newFakeWSStream()
			var transitionsAtOpen atomic.Int64
			tunnel := &fakeTunnel{
				wsStream: stream,
				onOpenWS: func() {
					transitionsAtOpen.Store(h.store.transitions.Load())
				},
			}
			if tunnelReady {
				h.router.tunnel = tunnel
				go func() {
					time.Sleep(35 * time.Millisecond)
					h.store.mu.Lock()
					h.store.target.SandboxState = sandboxRunning
					h.store.mu.Unlock()
				}()
			} else {
				h.router.online = make(chan struct{})
				h.router.onWait = func(int64) {
					go func() {
						h.store.mu.Lock()
						h.store.target.SandboxState = sandboxRunning
						h.store.mu.Unlock()
						h.router.mu.Lock()
						h.router.tunnel = tunnel
						h.router.mu.Unlock()
						close(h.router.online)
					}()
				}
			}

			srv := httptest.NewServer(h.gateway.Middleware(http.NotFoundHandler()))
			defer srv.Close()
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
			conn, resp, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Host": []string{h.host}})
			if err != nil {
				t.Fatalf("Dial() error = %v", err)
			}
			defer func() {
				_ = conn.Close()
				stream.Close(websocket.CloseNormalClosure, "")
			}()
			if resp.StatusCode != http.StatusSwitchingProtocols {
				t.Fatalf("status = %d, want 101", resp.StatusCode)
			}
			if got := transitionsAtOpen.Load(); got != 1 {
				t.Fatalf("transitions before OpenWebSocket = %d, want 1", got)
			}
			waitForCount(t, &h.store.transitions, 2)
			if calls := h.sandboxes.calls.Load(); calls < 2 {
				t.Fatalf("SetTimeout calls after periodic keepalive = %d, want >= 2", calls)
			}
		})
	}

	t.Run("target replaced while creating returns conflict", func(t *testing.T) {
		h := newHarness(t)
		h.store.target.SandboxUUID = "sbx-uuid-old"
		h.store.target.SandboxState = sandboxCreating
		h.router.online = make(chan struct{})
		h.router.onWait = func(int64) {
			go func() {
				h.store.mu.Lock()
				h.store.target.SandboxUUID = "sbx-uuid-new"
				h.store.target.ProviderSandboxID = "sbx_2"
				h.store.target.SandboxState = sandboxRunning
				h.store.mu.Unlock()
				h.router.mu.Lock()
				h.router.tunnel = &fakeTunnel{newBody: func() porttunnel.ResponseBody { return &fakeBody{chunks: [][]byte{[]byte("ok")}} }}
				h.router.mu.Unlock()
				close(h.router.online)
			}()
		}
		assertGatewayError(t, h.serve(h.request(http.MethodGet, "")), http.StatusConflict, codeUnavailable)
		if calls := h.sandboxes.calls.Load(); calls != 0 {
			t.Fatalf("SetTimeout calls for replaced target = %d, want 0", calls)
		}
	})

	t.Run("still creating past wake timeout returns waking", func(t *testing.T) {
		h := newHarness(t)
		h.gateway.cfg.WakeTimeout = 60 * time.Millisecond
		h.store.target.SandboxUUID = "sbx-uuid-slow"
		h.store.target.SandboxState = sandboxCreating
		h.router.tunnel = &fakeTunnel{newBody: func() porttunnel.ResponseBody { return &fakeBody{chunks: [][]byte{[]byte("ok")}} }}
		assertGatewayError(t, h.serve(h.request(http.MethodGet, "")), http.StatusServiceUnavailable, codeWaking)
		if calls := h.sandboxes.calls.Load(); calls != 0 {
			t.Fatalf("SetTimeout calls while still creating = %d, want 0", calls)
		}
	})
}

type silentSSEBody struct {
	release <-chan struct{}
	sent    bool
	closed  atomic.Bool
}

func (b *silentSSEBody) Next(ctx context.Context, _ time.Duration) ([]byte, error) {
	if !b.sent {
		b.sent = true
		return []byte("data: start\n\n"), nil
	}
	select {
	case <-b.release:
		return nil, io.EOF
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *silentSSEBody) Close() {
	b.closed.Store(true)
}

func TestGatewayHTTPStreamRenewsPortProtectionDuringSilentSSEInterval(t *testing.T) {
	h := newHarness(t)
	h.gateway.sandboxTimeout = 90 * time.Millisecond
	h.gateway.renewals = newThrottle(30 * time.Millisecond)
	h.store.target.SandboxUUID = "sbx-uuid-sse"
	h.store.target.SandboxState = sandboxRunning

	release := make(chan struct{})
	body := &silentSSEBody{release: release}
	h.router.tunnel = &fakeTunnel{
		newBody: func() porttunnel.ResponseBody { return body },
	}

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- h.serve(h.request(http.MethodGet, ""))
	}()

	waitForCount(t, &h.store.transitions, 3)
	close(release)

	recorder := <-done
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusOK)
	}
	if calls := h.sandboxes.calls.Load(); calls < 3 {
		t.Fatalf("SetTimeout calls during silent SSE stream = %d, want >= 3", calls)
	}
	if !body.closed.Load() {
		t.Fatal("expected SSE response body to be closed")
	}
}

type burstBody struct {
	gate      <-chan struct{}
	remaining int
	sentFirst bool
	burstDone chan struct{}
	burstOnce sync.Once
	waitCtx   bool
}

func (b *burstBody) Next(ctx context.Context, _ time.Duration) ([]byte, error) {
	if !b.sentFirst {
		b.sentFirst = true
		return []byte("first"), nil
	}
	if b.gate != nil {
		select {
		case <-b.gate:
			b.gate = nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if b.remaining > 0 {
		b.remaining--
		if b.remaining == 0 && b.burstDone != nil {
			b.burstOnce.Do(func() { close(b.burstDone) })
		}
		return []byte("chunk"), nil
	}
	if b.waitCtx {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, io.EOF
}

func (b *burstBody) Close() {}

type blockingExtender struct {
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (e *blockingExtender) SetTimeout(context.Context, string, time.Duration) error {
	if e.calls.Add(1) == 2 {
		e.once.Do(func() { close(e.entered) })
		<-e.release
	}
	return nil
}

func TestGatewayHTTPBurstDuringBlockedRenewalCancelsCleanlyWithoutExtraWaiters(t *testing.T) {
	h := newHarness(t)
	h.gateway.sandboxTimeout = 60 * time.Millisecond
	h.gateway.renewals = newThrottle(20 * time.Millisecond)
	h.store.target.SandboxUUID = "sbx-uuid-burst"
	h.store.target.SandboxState = sandboxRunning

	var renewAttempts atomic.Int32
	h.gateway.onRenewAttempt = func() { renewAttempts.Add(1) }

	ext := &blockingExtender{entered: make(chan struct{}), release: make(chan struct{})}
	defer close(ext.release)
	burstDone := make(chan struct{})
	h.gateway.sandboxes = ext
	h.router.tunnel = &fakeTunnel{
		newBody: func() porttunnel.ResponseBody {
			return &burstBody{gate: ext.entered, remaining: 200, burstDone: burstDone, waitCtx: true}
		},
	}

	reqCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := h.request(http.MethodGet, "").WithContext(reqCtx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = recover() }()
		_ = h.serve(req)
	}()

	select {
	case <-ext.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for periodic renewal to block")
	}

	select {
	case <-burstDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for 200-chunk burst while renewal was blocked")
	}
	if attempts := renewAttempts.Load(); attempts != 2 {
		t.Fatalf("pre-singleflight renewal attempts during 200-chunk burst = %d, want 2 (initial + single periodic)", attempts)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ServeHTTP did not exit promptly on request cancellation while renewal was blocked")
	}
	if calls := ext.calls.Load(); calls != 2 {
		t.Fatalf("SetTimeout calls during 200-chunk burst = %d, want 2 (initial + single periodic)", calls)
	}
}

func TestGatewaySecondLookupDatabaseTimeoutReturns503Not409(t *testing.T) {
	t.Run("port protection renewal preserves transient DB timeout as 503", func(t *testing.T) {
		h := newHarness(t)
		h.store.target.SandboxUUID = "sbx-uuid-timeout"
		h.store.target.SandboxState = sandboxRunning
		h.store.onFind = func(call int) error {
			if call >= 2 {
				return context.DeadlineExceeded
			}
			return nil
		}
		h.router.tunnel = &fakeTunnel{}

		recorder := h.serve(h.request(http.MethodGet, ""))
		if recorder.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d body = %q, want %d", recorder.Code, recorder.Body.String(), http.StatusServiceUnavailable)
		}
		if recorder.Header().Get("Retry-After") == "" {
			t.Fatal("expected Retry-After header for transient 503 error")
		}
	})

	t.Run("wake path preserves transient DB timeout as 503", func(t *testing.T) {
		h := newHarness(t)
		h.gateway.cfg.WakeTimeout = 50 * time.Millisecond
		h.store.target.SandboxUUID = "sbx-uuid-wake-timeout"
		h.store.target.SandboxState = sandboxPaused
		h.store.onFind = func(call int) error {
			if call >= 2 {
				return context.DeadlineExceeded
			}
			return nil
		}

		recorder := h.serve(h.request(http.MethodGet, ""))
		if recorder.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d body = %q, want %d", recorder.Code, recorder.Body.String(), http.StatusServiceUnavailable)
		}
		if recorder.Header().Get("Retry-After") == "" {
			t.Fatal("expected Retry-After header for transient 503 error")
		}
	})
}
