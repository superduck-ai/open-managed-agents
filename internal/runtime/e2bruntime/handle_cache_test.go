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

const testAPIKey = "e2b_0000000000000000000000000000000000000000"

func (c *sandboxHandleCache) get(id string, now time.Time) (*e2b.Sandbox, bool) {
	sbx, _, ok := c.getWithEpoch(id, now)
	return sbx, ok
}

func (c *sandboxHandleCache) evict(id string) uint64 {
	c.mu.Lock()
	epoch, _, cancels := c.invalidateLocked(id)
	c.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
	return epoch
}

func newTestServer(t *testing.T, fn http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(fn)
	t.Cleanup(srv.Close)
	return srv
}

func newTestProvider(t *testing.T, apiURL string, opts ...func(*config.E2BConfig)) *E2BProvider {
	t.Helper()
	cfg := config.E2BConfig{
		APIKey: testAPIKey, APIURL: apiURL, SandboxURL: apiURL,
		RequestTimeout: 2 * time.Second, SandboxTimeout: 20 * time.Second,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	return NewProvider(cfg)
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprint(w, body)
}

func writeConnectOK(w http.ResponseWriter, status int, id, envdURL string) {
	writeJSON(w, status, fmt.Sprintf(`{"sandboxID":%q,"envdURL":%q}`, id, envdURL))
}

func writeCreateOK(w http.ResponseWriter, id, envdURL string) {
	writeJSON(w, http.StatusOK, fmt.Sprintf(`{"sandboxID":%q,"templateID":"base","envdVersion":"0.1.0","envdURL":%q}`, id, envdURL))
}

type fakeE2B struct {
	srv                                             *httptest.Server
	envdURL                                         string
	connects, timeouts, pauses, deletes, infos      atomic.Int32
	onConnect, onTimeout, onPause, onDelete, onInfo func(http.ResponseWriter, *http.Request, int32)
	onOther                                         func(http.ResponseWriter, *http.Request)
}

func newFakeE2B(t *testing.T, configure ...func(*fakeE2B)) *fakeE2B {
	t.Helper()
	f := &fakeE2B{envdURL: "http://127.0.0.1:1"}
	for _, fn := range configure {
		fn(f)
	}
	f.srv = newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case r.Method == http.MethodPost && p == "/sandboxes":
			writeCreateOK(w, "sbx", f.envdURL)
		case r.Method == http.MethodPost && strings.HasPrefix(p, "/sandboxes/") && strings.HasSuffix(p, "/connect"):
			if n := f.connects.Add(1); f.onConnect != nil {
				f.onConnect(w, r, n)
			} else {
				_, _ = io.Copy(io.Discard, r.Body)
				writeConnectOK(w, http.StatusOK, strings.TrimSuffix(strings.TrimPrefix(p, "/sandboxes/"), "/connect"), f.envdURL)
			}
		case r.Method == http.MethodPost && strings.HasPrefix(p, "/sandboxes/") && strings.HasSuffix(p, "/timeout"):
			if n := f.timeouts.Add(1); f.onTimeout != nil {
				f.onTimeout(w, r, n)
			} else {
				w.WriteHeader(http.StatusNoContent)
			}
		case r.Method == http.MethodPost && strings.HasPrefix(p, "/sandboxes/") && strings.HasSuffix(p, "/pause"):
			if n := f.pauses.Add(1); f.onPause != nil {
				f.onPause(w, r, n)
			} else {
				w.WriteHeader(http.StatusNoContent)
			}
		case r.Method == http.MethodDelete && strings.HasPrefix(p, "/sandboxes/"):
			if n := f.deletes.Add(1); f.onDelete != nil {
				f.onDelete(w, r, n)
			} else {
				w.WriteHeader(http.StatusNoContent)
			}
		case r.Method == http.MethodGet && strings.HasPrefix(p, "/sandboxes/") && !strings.Contains(strings.TrimPrefix(p, "/sandboxes/"), "/"):
			if n := f.infos.Add(1); f.onInfo != nil {
				f.onInfo(w, r, n)
			} else {
				writeJSON(w, http.StatusOK, fmt.Sprintf(`{"sandboxID":%q,"state":"paused"}`, strings.TrimPrefix(p, "/sandboxes/")))
			}
		default:
			if f.onOther != nil {
				f.onOther(w, r)
			} else {
				http.NotFound(w, r)
			}
		}
	})
	return f
}

func (f *fakeE2B) provider(t *testing.T, opts ...func(*config.E2BConfig)) *E2BProvider {
	t.Helper()
	return newTestProvider(t, f.srv.URL, opts...)
}

func connectFrame(payload string) []byte {
	var b bytes.Buffer
	b.WriteByte(0)
	_ = binary.Write(&b, binary.BigEndian, uint32(len(payload)))
	b.WriteString(payload)
	return b.Bytes()
}

func connectStartFrame(pid uint32) []byte {
	return connectFrame(fmt.Sprintf(`{"event":{"start":{"pid":%d}}}`, pid))
}

func newOKEnvd(t *testing.T, pid uint32, withEnd bool) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/connect+json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(connectStartFrame(pid))
		if withEnd {
			_, _ = w.Write(connectFrame(`{"event":{"end":{"exitCode":0}}}`))
		}
	})
	return srv, &hits
}

func newErrEnvd(t *testing.T, status int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.Error(w, "envd error", status)
	})
	return srv, &hits
}

func newDeadEnvd(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	return srv
}

func hijackRaw(t *testing.T, w http.ResponseWriter, raw string, lingerZero bool) {
	t.Helper()
	conn, buf, err := w.(http.Hijacker).Hijack()
	if err != nil {
		t.Error(err)
		return
	}
	if raw != "" {
		_, _ = fmt.Fprint(buf, raw)
		_ = buf.Flush()
	}
	if lingerZero {
		time.Sleep(10 * time.Millisecond)
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetLinger(0)
		}
	}
	_ = conn.Close()
}

func waitUntil(t *testing.T, cond func() bool, onTimeout func(), msg string) {
	t.Helper()
	for deadline := time.Now().Add(time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			if onTimeout != nil {
				onTimeout()
			}
			t.Fatal(msg)
		}
	}
}

func waitCached(t *testing.T, p *E2BProvider, id string, onTimeout func()) {
	t.Helper()
	waitUntil(t, func() bool { _, ok := p.handles.get(id, time.Now()); return ok }, onTimeout, "handle "+id+" not cached")
}

func asyncErr(fn func() error) <-chan error {
	ch := make(chan error, 1)
	go func() { ch <- fn() }()
	return ch
}

type syncGate struct {
	hitOnce          atomic.Bool
	entered, release chan struct{}
}

func newGate() *syncGate {
	return &syncGate{entered: make(chan struct{}), release: make(chan struct{})}
}

func (g *syncGate) hit() {
	if g.hitOnce.CompareAndSwap(false, true) {
		close(g.entered)
		<-g.release
	}
}

func callOp(ctx context.Context, p *E2BProvider, op, id string) error {
	if op == "pause" {
		return p.Pause(ctx, id)
	}
	return p.Kill(ctx, id)
}

func mustCreate(t *testing.T, p *E2BProvider) Sandbox {
	t.Helper()
	sbx, err := p.Create(t.Context(), db.Environment{}, nil, Resolution{Template: "base", Timeout: 20 * time.Second, AllowInternetAccess: true})
	if err != nil {
		t.Fatalf("Create() = %v", err)
	}
	return sbx
}

func bumpFloor(p *E2BProvider, count int) {
	for i := range count {
		id := fmt.Sprintf("floor_%d", i)
		p.handles.startLifecycle(id)
		p.handles.finishLifecycle(id)
	}
}

type parkedDoneContext struct {
	context.Context
	once            sync.Once
	parked, release chan struct{}
}

func newParkedContext(parent context.Context) *parkedDoneContext {
	return &parkedDoneContext{Context: parent, parked: make(chan struct{}), release: make(chan struct{})}
}

func (c *parkedDoneContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.parked); <-c.release })
	return c.Context.Done()
}

type panicErrContext struct{ context.Context }

func (panicErrContext) Err() error { panic("context check panicked after slot reservation") }

func TestHandleCacheUnits(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)

	t.Run("put_get_evict_expiry_and_lru", func(t *testing.T) {
		c := sandboxHandleCache{maxEntries: 3}
		s1, s2, s3, s4 := &e2b.Sandbox{SandboxID: "s1"}, &e2b.Sandbox{SandboxID: "s2"}, &e2b.Sandbox{SandboxID: "s3"}, &e2b.Sandbox{SandboxID: "s4"}
		c.put("s1", s1, 10*time.Second, now)
		if got, ok := c.get("s1", now.Add(5*time.Second)); !ok || got != s1 {
			t.Fatalf("get(s1) = (%v, %t)", got, ok)
		}
		if _, ok := c.get("s1", now.Add(10*time.Second)); ok {
			t.Fatal("expired entry returned")
		}
		c.put("s1", s1, 10*time.Second, now)
		c.put("s2", s2, 10*time.Second, now)
		c.put("s3", s3, 10*time.Second, now)
		_, _ = c.get("s1", now)
		c.put("s4", s4, 10*time.Second, now)
		if _, ok := c.get("s2", now); ok || len(c.entries) != 3 {
			t.Fatalf("LRU eviction failed: len=%d", len(c.entries))
		}
		c.evict("s1")
		if _, ok := c.get("s1", now); ok || c.refresh("s1", s1, 20*time.Second, now) {
			t.Fatal("evicted entry returned or refreshed")
		}
		var burst sandboxHandleCache
		for i := range 5000 {
			id := fmt.Sprintf("b_%d", i)
			burst.put(id, &e2b.Sandbox{SandboxID: id}, time.Second, now)
		}
		if len(burst.entries) != defaultMaxCachedHandles {
			t.Fatalf("burst len=%d, want %d", len(burst.entries), defaultMaxCachedHandles)
		}
		if _, ok := burst.get("b_4999", now.Add(2*time.Second)); ok || len(burst.entries) != 0 {
			t.Fatalf("expired burst retained: len=%d", len(burst.entries))
		}
	})

	t.Run("bounded_epochs_and_evicted_floor", func(t *testing.T) {
		var c sandboxHandleCache
		for i := range 10000 {
			id := fmt.Sprintf("e_%d", i)
			_, ep, _ := c.getWithEpoch(id, now)
			f, _, _, err := c.acquireConnectFlight(id, ep, time.Second)
			if err != nil {
				t.Fatalf("acquire(%s) = %v", id, err)
			}
			c.evict(id)
			if _, ok := c.finishConnect(id, f, &e2b.Sandbox{SandboxID: id}, 10*time.Second, now); ok {
				t.Fatalf("finishConnect succeeded after evict for %s", id)
			}
			f.cancel()
		}
		if len(c.entries)+len(c.inflight)+len(c.flights) != 0 || len(c.epochs) > defaultMaxCachedHandles {
			t.Fatalf("unbounded state: epochs=%d", len(c.epochs))
		}
		small := sandboxHandleCache{maxEntries: 2}
		small.put("a", &e2b.Sandbox{SandboxID: "a"}, 10*time.Second, now)
		_, epA, _ := small.getWithEpoch("a", now)
		small.evict("1")
		small.evict("2")
		small.evict("3")
		if _, _, _, err := small.acquireConnectFlight("a", epA, time.Second); !errors.Is(err, errStaleSandboxConnect) || len(small.epochs) != 2 {
			t.Fatalf("err=%v epochs=%d", err, len(small.epochs))
		}
	})

	t.Run("dual_flight_out_of_order_and_generation_guard", func(t *testing.T) {
		var c sandboxHandleCache
		_, ep1, _ := c.getWithEpoch("d", now)
		f1, _, _, _ := c.acquireConnectFlight("d", ep1, time.Second)
		defer f1.cancel()
		ep2 := c.evict("d")
		f2, _, _, _ := c.acquireConnectFlight("d", ep2, time.Second)
		defer f2.cancel()
		c.abortConnect("d", f1)
		h1, h2 := &e2b.Sandbox{SandboxID: "d"}, &e2b.Sandbox{SandboxID: "d"}
		if _, ok := c.finishConnect("d", f2, h2, 10*time.Second, now); !ok {
			t.Fatal("f2 failed")
		}
		if _, ok := c.finishConnect("d", f1, h1, 10*time.Second, now); ok {
			t.Fatal("stale f1 overwrote H2")
		}
		if got, ok := c.get("d", now); !ok || got != h2 || len(c.inflight)+len(c.flights) != 0 {
			t.Fatalf("got=%p want=%p", got, h2)
		}
		_, ep3, _ := c.getWithEpoch("g", now)
		low, _, _, _ := c.acquireConnectFlight("g", ep3, time.Second)
		defer low.cancel()
		high := &e2b.Sandbox{SandboxID: "g"}
		c.put("g", high, 10*time.Second, now)
		if _, ok := c.finishConnect("g", low, &e2b.Sandbox{SandboxID: "g"}, 10*time.Second, now); ok {
			t.Fatal("lower-gen flight overwrote higher-gen handle")
		}
	})

	t.Run("default_uncertain_capacity_4096_and_ttl_reclamation", func(t *testing.T) {
		var c sandboxHandleCache
		for n := 1; n <= defaultMaxCachedHandles+1; n++ {
			id := fmt.Sprint(n)
			f, _, _, _ := c.acquireConnectFlight(id, 0, time.Second)
			err := c.markConnectDispatched(id, f, now)
			if n <= defaultMaxCachedHandles {
				if err != nil {
					t.Fatalf("mark(%s) = %v", id, err)
				}
				c.completeDispatchedConnect(id, f, errors.New("504"), false, 15*time.Second, now)
			} else if !errors.Is(err, errUncertainConnectCapacity) {
				t.Fatalf("4097th err = %v", err)
			}
			c.abortConnect(id, f)
			f.cancel()
		}
		if len(c.uncertain) != defaultMaxCachedHandles || c.uncertainConnectError("1", now) == nil {
			t.Fatalf("uncertain len=%d", len(c.uncertain))
		}
		later := now.Add(15*time.Second + time.Millisecond)
		f, _, _, _ := c.acquireConnectFlight("4097", 0, time.Second)
		defer f.cancel()
		if err := c.markConnectDispatched("4097", f, later); err != nil {
			t.Fatalf("mark after TTL = %v", err)
		}
		c.completeDispatchedConnect("4097", f, nil, true, 0, later)
		c.abortConnect("4097", f)
		if len(c.uncertain) != 0 || c.uncertainConnectError("1", later) != nil {
			t.Fatalf("uncertain not reclaimed: len=%d", len(c.uncertain))
		}
	})
}

func TestHandleTTLStaysNearSandboxLease(t *testing.T) {
	p := NewProvider(config.E2BConfig{SandboxTimeout: 20 * time.Second})
	for _, tc := range []struct{ in, want time.Duration }{
		{0, 18 * time.Second}, {20 * time.Second, 18 * time.Second}, {10 * time.Second, 8 * time.Second},
		{3 * time.Second, 1500 * time.Millisecond}, {time.Second, time.Second}, {60 * time.Second, 28 * time.Second},
	} {
		if got := p.handleTTL(tc.in); got != tc.want {
			t.Fatalf("handleTTL(%s) = %s, want %s", tc.in, got, tc.want)
		}
	}
}

func TestProviderHandleLifecycleAndCoalescing(t *testing.T) {
	t.Run("caches_across_renewal_evicts_on_pause_and_resumes", func(t *testing.T) {
		f := newFakeE2B(t)
		p := f.provider(t)
		if got := mustCreate(t, p); got.ID != "sbx" {
			t.Fatalf("Create().ID = %q", got.ID)
		}
		if err := p.SetTimeout(t.Context(), "sbx", 20*time.Second); err != nil || f.connects.Load() != 0 || f.timeouts.Load() != 1 {
			t.Fatalf("hot SetTimeout: err=%v c=%d to=%d", err, f.connects.Load(), f.timeouts.Load())
		}
		if err := p.Pause(t.Context(), "sbx"); err != nil || f.pauses.Load() != 1 {
			t.Fatalf("Pause: err=%v p=%d", err, f.pauses.Load())
		}
		if err := p.SetTimeout(t.Context(), "sbx", 20*time.Second); err != nil || f.connects.Load() != 1 {
			t.Fatalf("wake SetTimeout: err=%v c=%d", err, f.connects.Load())
		}
		if err := p.ResumeSandbox(t.Context(), "sbx", 20*time.Second); err != nil || f.connects.Load() != 2 || f.timeouts.Load() != 1 {
			t.Fatalf("ResumeSandbox: err=%v c=%d to=%d", err, f.connects.Load(), f.timeouts.Load())
		}
	})

	t.Run("coalesces_concurrent_connects_and_isolates_leader_cancel", func(t *testing.T) {
		g := newGate()
		f := newFakeE2B(t, func(f *fakeE2B) {
			f.onConnect = func(w http.ResponseWriter, _ *http.Request, _ int32) {
				g.hit()
				writeConnectOK(w, http.StatusOK, "sbx_sf", f.envdURL)
			}
		})
		p := f.provider(t)
		lCtx, cancelLeader := context.WithCancel(t.Context())
		lDone := asyncErr(func() error { return p.SetTimeout(lCtx, "sbx_sf", 20*time.Second) })
		<-g.entered
		cancelLeader()
		if err := <-lDone; !errors.Is(err, context.Canceled) {
			close(g.release)
			t.Fatalf("leader err = %v", err)
		}
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if sbx, _, _, err := p.connect(t.Context(), "sbx_sf"); err != nil || sbx == nil || sbx.SandboxID != "sbx_sf" {
					errs <- fmt.Errorf("connect=(%v, %v)", sbx, err)
				}
			}()
		}
		time.Sleep(25 * time.Millisecond)
		close(g.release)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		if f.connects.Load() != 1 {
			t.Fatalf("connects = %d, want 1", f.connects.Load())
		}
	})

	t.Run("stale_failure_preserves_replacement_and_late_renewal_never_revives", func(t *testing.T) {
		g := newGate()
		oldEnvd := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
			g.hit()
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		})
		freshEnvd, freshStarts := newOKEnvd(t, 21, false)
		f := newFakeE2B(t, func(f *fakeE2B) {
			f.onConnect = func(w http.ResponseWriter, _ *http.Request, n int32) {
				dst := freshEnvd.URL
				if n == 1 {
					dst = oldEnvd.URL
				}
				writeConnectOK(w, http.StatusOK, "sbx_ev", dst)
			}
		})
		p := f.provider(t)
		_ = p.SetTimeout(t.Context(), "sbx_ev", 20*time.Second)
		oldDone := asyncErr(func() error { return p.StartBackgroundCommand(t.Context(), "sbx_ev", "echo old", nil) })
		<-g.entered
		if err := p.ResumeSandbox(t.Context(), "sbx_ev", 20*time.Second); err != nil {
			close(g.release)
			t.Fatalf("ResumeSandbox() = %v", err)
		}
		close(g.release)
		if <-oldDone == nil {
			t.Fatal("expected old Start failure")
		}
		if err := p.StartBackgroundCommand(t.Context(), "sbx_ev", "echo new", nil); err != nil || f.connects.Load() != 2 || freshStarts.Load() != 1 {
			t.Fatalf("err=%v connects=%d freshStarts=%d", err, f.connects.Load(), freshStarts.Load())
		}

		cg, rg := newGate(), newGate()
		staleEnvd, staleStarts := newErrEnvd(t, http.StatusServiceUnavailable)
		liveEnvd, liveStarts := newOKEnvd(t, 43, false)
		f2 := newFakeE2B(t, func(f *fakeE2B) {
			f.onConnect = func(w http.ResponseWriter, _ *http.Request, n int32) {
				dst := liveEnvd.URL
				if n == 1 {
					dst = staleEnvd.URL
					cg.hit()
				}
				writeConnectOK(w, http.StatusOK, "sbx_rv", dst)
			}
			f.onTimeout = func(w http.ResponseWriter, _ *http.Request, n int32) {
				if n == 1 {
					rg.hit()
				}
				w.WriteHeader(http.StatusNoContent)
			}
		})
		p2 := f2.provider(t, func(c *config.E2BConfig) { c.SandboxTimeout = 30 * time.Second })
		leader := asyncErr(func() error { return p2.SetTimeout(t.Context(), "sbx_rv", 0) })
		<-cg.entered
		follower := asyncErr(func() error { return p2.SetTimeout(t.Context(), "sbx_rv", 0) })
		time.Sleep(40 * time.Millisecond)
		close(cg.release)
		<-rg.entered
		if err := <-leader; err != nil {
			close(rg.release)
			t.Fatalf("leader = %v", err)
		}
		if p2.StartBackgroundCommand(t.Context(), "sbx_rv", "echo 1", nil) == nil {
			close(rg.release)
			t.Fatal("expected first Start failure")
		}
		close(rg.release)
		if err := <-follower; err != nil {
			t.Fatalf("follower = %v", err)
		}
		if _, cached := p2.handles.get("sbx_rv", time.Now()); cached {
			t.Fatal("late 204 restored evicted handle")
		}
		if err := p2.StartBackgroundCommand(t.Context(), "sbx_rv", "echo 2", nil); err != nil || staleStarts.Load() != 1 || liveStarts.Load() != 1 || f2.connects.Load() != 2 {
			t.Fatalf("err=%v stale=%d live=%d connects=%d", err, staleStarts.Load(), liveStarts.Load(), f2.connects.Load())
		}
	})
}

func TestControlPlanePauseAndKillDirectResponses(t *testing.T) {
	t.Run("pause_matrix", func(t *testing.T) {
		for _, tc := range []struct {
			name, pauseLoc, infoLoc, infoBody string
			pauseStatus, infoStatus           int
			wantErr, wantMissing              bool
			wantInfo                          int32
		}{
			{"204_ok", "", "", "", http.StatusNoContent, 0, false, false, 0},
			{"404_missing", "", "", "", http.StatusNotFound, 0, true, true, 0},
			{"302_redirect", "/other", "", "", http.StatusFound, 0, true, false, 0},
			{"202_unconfirmed", "", "", "", http.StatusAccepted, 0, true, false, 0},
			{"200_unconfirmed", "", "", "", http.StatusOK, 0, true, false, 0},
			{"409_paused", "", "", `{"sandboxID":"sbx_p","state":"paused"}`, http.StatusConflict, http.StatusOK, false, false, 1},
			{"409_PAUSED_ci", "", "", `{"sandboxID":"sbx_p","state":"PAUSED"}`, http.StatusConflict, http.StatusOK, false, false, 1},
			{"409_running", "", "", `{"sandboxID":"sbx_p","state":"running"}`, http.StatusConflict, http.StatusOK, true, false, 1},
			{"409_resuming", "", "", `{"sandboxID":"sbx_p","state":"resuming"}`, http.StatusConflict, http.StatusOK, true, false, 1},
			{"409_wrong_id", "", "", `{"sandboxID":"sbx_other","state":"paused"}`, http.StatusConflict, http.StatusOK, true, false, 1},
			{"409_info_404", "", "", `{"message":"gone"}`, http.StatusConflict, http.StatusNotFound, true, true, 1},
			{"409_info_302", "", "/other", "", http.StatusConflict, http.StatusFound, true, false, 1},
			{"409_info_202", "", "", `{"sandboxID":"sbx_p","state":"paused"}`, http.StatusConflict, http.StatusAccepted, true, false, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var otherHits atomic.Int32
				f := newFakeE2B(t, func(f *fakeE2B) {
					f.onPause = func(w http.ResponseWriter, _ *http.Request, _ int32) {
						if tc.pauseLoc != "" {
							w.Header().Set("Location", tc.pauseLoc)
						}
						w.WriteHeader(tc.pauseStatus)
					}
					f.onInfo = func(w http.ResponseWriter, _ *http.Request, _ int32) {
						if tc.infoLoc != "" {
							w.Header().Set("Location", tc.infoLoc)
						}
						writeJSON(w, tc.infoStatus, tc.infoBody)
					}
					f.onOther = func(w http.ResponseWriter, _ *http.Request) {
						otherHits.Add(1)
						writeJSON(w, http.StatusOK, `{"sandboxID":"sbx_p","state":"paused"}`)
					}
				})
				err := f.provider(t).Pause(t.Context(), "sbx_p")
				if (err != nil) != tc.wantErr || errors.Is(err, sandboxruntime.ErrSandboxNotFound) != tc.wantMissing || f.infos.Load() != tc.wantInfo || f.connects.Load() != 0 || otherHits.Load() != 0 {
					t.Fatalf("err=%v missing=%t infos=%d connects=%d other=%d", err, errors.Is(err, sandboxruntime.ErrSandboxNotFound), f.infos.Load(), f.connects.Load(), otherHits.Load())
				}
			})
		}
	})

	t.Run("kill_direct_and_unconfirmed", func(t *testing.T) {
		for _, tc := range []struct {
			name, loc            string
			status               int
			wantErr, wantCleared bool
		}{
			{"204_direct", "", http.StatusNoContent, false, true},
			{"404_direct", "", http.StatusNotFound, false, true},
			{"302_to_404", "/other", http.StatusFound, true, false},
			{"202_accepted", "", http.StatusAccepted, true, false},
			{"200_ok", "", http.StatusOK, true, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var otherHits atomic.Int32
				f := newFakeE2B(t, func(f *fakeE2B) {
					f.onConnect = func(w http.ResponseWriter, _ *http.Request, _ int32) { w.WriteHeader(http.StatusGatewayTimeout) }
					f.onDelete = func(w http.ResponseWriter, _ *http.Request, _ int32) {
						if tc.loc != "" {
							w.Header().Set("Location", tc.loc)
						}
						w.WriteHeader(tc.status)
					}
					f.onOther = func(w http.ResponseWriter, _ *http.Request) { otherHits.Add(1); w.WriteHeader(http.StatusNotFound) }
				})
				p := f.provider(t)
				_ = p.SetTimeout(t.Context(), "sbx_k", 0)
				if kErr, pErr := p.Kill(t.Context(), "sbx_k"), p.Pause(t.Context(), "sbx_k"); (kErr != nil) != tc.wantErr || (pErr == nil) != tc.wantCleared || otherHits.Load() != 0 {
					t.Fatalf("kill=%v pause=%v other=%d", kErr, pErr, otherHits.Load())
				}
			})
		}
	})
}

func TestCanceledContextAndValidation(t *testing.T) {
	t.Run("canceled_and_hot_deadline", func(t *testing.T) {
		var slow atomic.Bool
		slow.Store(true)
		f := newFakeE2B(t, func(f *fakeE2B) {
			f.onTimeout = func(w http.ResponseWriter, _ *http.Request, _ int32) {
				if slow.Load() {
					time.Sleep(120 * time.Millisecond)
					w.WriteHeader(http.StatusNoContent)
					return
				}
				http.Error(w, `{"message":"paused"}`, http.StatusConflict)
			}
		})
		p := f.provider(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		p.handles.put("sbx_r", &e2b.Sandbox{SandboxID: "sbx_r"}, 10*time.Second, time.Now())
		if !errors.Is(p.SetTimeout(ctx, "sbx_c", 20*time.Second), context.Canceled) || !errors.Is(p.ResumeSandbox(ctx, "sbx_r", 20*time.Second), context.Canceled) {
			t.Fatal("expected context.Canceled")
		}
		time.Sleep(25 * time.Millisecond)
		_, cOK := p.handles.get("sbx_c", time.Now())
		_, rOK := p.handles.get("sbx_r", time.Now())
		if f.connects.Load() != 0 || cOK || !rOK {
			t.Fatalf("connects=%d cOK=%t rOK=%t", f.connects.Load(), cOK, rOK)
		}

		mustCreate(t, p)
		tCtx, tCancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
		defer tCancel()
		if !errors.Is(p.SetTimeout(tCtx, "sbx", 20*time.Second), context.DeadlineExceeded) {
			t.Fatal("expected DeadlineExceeded")
		}
		time.Sleep(25 * time.Millisecond)
		if _, ok := p.handles.get("sbx", time.Now()); !ok || f.connects.Load() != 0 {
			t.Fatalf("hot deadline cached=%t connects=%d", ok, f.connects.Load())
		}
		slow.Store(false)
		if err := p.SetTimeout(t.Context(), "sbx", 20*time.Second); err != nil || f.connects.Load() != 1 {
			t.Fatalf("409 fallback err=%v connects=%d", err, f.connects.Load())
		}
	})

	t.Run("validation_and_default_timeout", func(t *testing.T) {
		var connectTimeout int
		f := newFakeE2B(t, func(f *fakeE2B) {
			f.onConnect = func(w http.ResponseWriter, r *http.Request, _ int32) {
				var body struct {
					Timeout int `json:"timeout"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				connectTimeout = body.Timeout
				writeConnectOK(w, http.StatusOK, "sbx_z", f.envdURL)
			}
			f.onTimeout = func(w http.ResponseWriter, _ *http.Request, _ int32) { w.WriteHeader(http.StatusBadRequest) }
		})
		p := f.provider(t, func(c *config.E2BConfig) { c.SandboxTimeout = 25 * time.Second })
		if p.ResumeSandbox(t.Context(), "   ", 20*time.Second) == nil || f.connects.Load() != 0 {
			t.Fatal("expected blank ResumeSandbox error")
		}
		if err := p.ResumeSandbox(t.Context(), "sbx_z", 0); err != nil || f.connects.Load() != 1 || f.timeouts.Load() != 0 || connectTimeout != 25 {
			t.Fatalf("err=%v c=%d to=%d timeout=%d", err, f.connects.Load(), f.timeouts.Load(), connectTimeout)
		}
		if err := p.WriteFile(t.Context(), "   ", "/tmp/a", []byte("x")); err == nil || !strings.Contains(err.Error(), "sandbox id is required") {
			t.Fatalf("WriteFile(blank id) = %v", err)
		}
		if err := p.WriteFile(t.Context(), "sbx", "   ", []byte("x")); err == nil || !strings.Contains(err.Error(), "sandbox file path is required") {
			t.Fatalf("WriteFile(blank path) = %v", err)
		}
	})
}

func TestCommandSafetyAndBudget(t *testing.T) {
	t.Run("timeouts_and_total_budget", func(t *testing.T) {
		for _, tc := range []struct {
			req, cmd               time.Duration
			wantTimeout, wantReqMs int
		}{
			{10 * time.Second, 10 * time.Second, 10000, 10000},
			{60 * time.Second, 10 * time.Second, 10000, 10000},
			{10 * time.Second, 60 * time.Second, 60000, 10000},
			{0, 12 * time.Second, 12000, 12000},
			{10 * time.Second, 500 * time.Microsecond, 1, 1},
		} {
			if gotT, gotR := commandStartTimeouts(tc.req, tc.cmd); gotT != tc.wantTimeout || gotR != tc.wantReqMs {
				t.Fatalf("(%s,%s)=(%d,%d), want (%d,%d)", tc.req, tc.cmd, gotT, gotR, tc.wantTimeout, tc.wantReqMs)
			}
		}
		var starts atomic.Int32
		envd := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) { starts.Add(1); w.WriteHeader(http.StatusOK) })
		f := newFakeE2B(t, func(f *fakeE2B) { f.envdURL = envd.URL })
		p := f.provider(t)
		mustCreate(t, p)
		if _, err := p.RunCommand(t.Context(), "sbx", CommandRequest{Command: "echo hi", Timeout: 2 * time.Second}); err == nil {
			t.Fatal("expected Start EOF error")
		}
		if _, cached := p.handles.get("sbx", time.Now()); cached || starts.Load() != 1 || f.connects.Load() != 0 {
			t.Fatalf("EOF: cached=%t starts=%d connects=%d", cached, starts.Load(), f.connects.Load())
		}
		starts.Store(0)
		f.onConnect = func(w http.ResponseWriter, _ *http.Request, _ int32) {
			time.Sleep(180 * time.Millisecond)
			writeConnectOK(w, http.StatusOK, "sbx_to", envd.URL)
		}
		t0 := time.Now()
		_, err := p.RunCommand(t.Context(), "sbx_to", CommandRequest{Command: "echo hi", Timeout: 40 * time.Millisecond})
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(t0) > 150*time.Millisecond || starts.Load() != 0 {
			t.Fatalf("budget: err=%v elapsed=%v starts=%d", err, time.Since(t0), starts.Load())
		}
	})

	for _, bg := range []bool{false, true} {
		mode := "run"
		if bg {
			mode = "bg"
		}
		execCmd := func(p *E2BProvider, id string, stdin []byte) error {
			if bg {
				return p.StartBackgroundCommand(t.Context(), id, "cat", stdin)
			}
			_, err := p.RunCommand(t.Context(), id, CommandRequest{Command: "cat", Stdin: stdin, Timeout: time.Second})
			return err
		}

		t.Run("no_replay_after_pid_stdin_dial_fail/"+mode, func(t *testing.T) {
			var starts atomic.Int32
			var envd *httptest.Server
			envd = newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "Start") {
					starts.Add(1)
					w.Header().Set("Content-Type", "application/connect+json")
					_, _ = w.Write(connectStartFrame(42))
					if fl, ok := w.(http.Flusher); ok {
						fl.Flush()
					}
					go envd.Close()
					return
				}
				http.NotFound(w, r)
			})
			f := newFakeE2B(t, func(f *fakeE2B) { f.envdURL = envd.URL })
			p := f.provider(t)
			mustCreate(t, p)
			if err := execCmd(p, "sbx", []byte("payload")); err == nil || starts.Load() != 1 || f.connects.Load() != 0 {
				t.Fatalf("err=%v starts=%d connects=%d", err, starts.Load(), f.connects.Load())
			}
		})

		t.Run("no_replay_after_sdk_eof_retry_dial_err/"+mode, func(t *testing.T) {
			var oldStarts atomic.Int32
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
			t.Cleanup(oldEnvd.Close)
			newEnvd, newStarts := newOKEnvd(t, 77, true)
			f := newFakeE2B(t, func(f *fakeE2B) {
				f.onConnect = func(w http.ResponseWriter, _ *http.Request, n int32) {
					dst := newEnvd.URL
					if n == 1 {
						dst = oldEnvd.URL
					}
					writeConnectOK(w, http.StatusOK, "sbx_eof", dst)
				}
			})
			p := f.provider(t)
			_ = p.SetTimeout(t.Context(), "sbx_eof", 20*time.Second)
			if err := execCmd(p, "sbx_eof", nil); err == nil || oldStarts.Load() != 1 || newStarts.Load() != 0 || f.connects.Load() != 1 {
				t.Fatalf("err=%v old=%d new=%d connects=%d", err, oldStarts.Load(), newStarts.Load(), f.connects.Load())
			}
			if _, cached := p.handles.get("sbx_eof", time.Now()); cached {
				t.Fatal("stale handle not evicted")
			}
		})

		t.Run("retries_once_on_pure_first_dial_err/"+mode, func(t *testing.T) {
			dead := newDeadEnvd(t)
			live, liveStarts := newOKEnvd(t, 99, true)
			f := newFakeE2B(t, func(f *fakeE2B) {
				f.onConnect = func(w http.ResponseWriter, _ *http.Request, n int32) {
					dst := live.URL
					if n == 1 {
						dst = dead.URL
					}
					writeConnectOK(w, http.StatusOK, "sbx_dial", dst)
				}
			})
			p := f.provider(t)
			_ = p.SetTimeout(t.Context(), "sbx_dial", 20*time.Second)
			if err := execCmd(p, "sbx_dial", nil); err != nil || liveStarts.Load() != 1 || f.connects.Load() != 2 {
				t.Fatalf("err=%v liveStarts=%d connects=%d", err, liveStarts.Load(), f.connects.Load())
			}
		})
	}

	t.Run("bg_kills_on_stdin_cancel_and_write_file_retries", func(t *testing.T) {
		var kills, writes atomic.Int32
		var fail404 atomic.Bool
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		envd := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/Start"):
				w.Header().Set("Content-Type", "application/connect+json")
				_, _ = w.Write(connectStartFrame(11))
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				<-r.Context().Done()
			case strings.HasSuffix(r.URL.Path, "/SendInput"):
				cancel()
				time.Sleep(25 * time.Millisecond)
			case strings.HasSuffix(r.URL.Path, "/SendSignal"):
				kills.Add(1)
				writeJSON(w, http.StatusOK, `{}`)
			case r.URL.Path == "/files":
				if fail404.Load() || writes.Add(1) == 1 {
					http.Error(w, `{"message":"stale"}`, http.StatusBadGateway)
					return
				}
				writeJSON(w, http.StatusOK, `[{"name":"c.json","path":"/tmp/c.json","type":"file"}]`)
			default:
				http.NotFound(w, r)
			}
		})
		f := newFakeE2B(t, func(f *fakeE2B) {
			f.envdURL = envd.URL
			f.onConnect = func(w http.ResponseWriter, r *http.Request, _ int32) {
				if fail404.Load() {
					http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
					return
				}
				id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/sandboxes/"), "/connect")
				writeConnectOK(w, http.StatusOK, id, envd.URL)
			}
		})
		p := f.provider(t)
		if p.StartBackgroundCommand(ctx, "sbx_bg", "cat", []byte("test")) == nil || kills.Load() != 1 {
			t.Fatalf("kills=%d, want 1", kills.Load())
		}
		mustCreate(t, p)
		if err := p.WriteFile(t.Context(), "sbx", "/tmp/c.json", []byte(`{}`)); err != nil || writes.Load() != 2 {
			t.Fatalf("WriteFile retry: err=%v writes=%d", err, writes.Load())
		}
		fail404.Store(true)
		if err := p.WriteFile(t.Context(), "sbx", "/tmp/c.json", []byte(`{}`)); !errors.Is(err, sandboxruntime.ErrSandboxNotFound) {
			t.Fatalf("WriteFile(404) = %v", err)
		}
		dead := newDeadEnvd(t)
		f2 := newFakeE2B(t, func(f *fakeE2B) {
			f.onConnect = func(w http.ResponseWriter, _ *http.Request, n int32) {
				if n > 1 {
					time.Sleep(200 * time.Millisecond)
				}
				writeConnectOK(w, http.StatusOK, "sbx_rd", dead.URL)
			}
		})
		p2 := f2.provider(t)
		_ = p2.SetTimeout(t.Context(), "sbx_rd", 20*time.Second)
		if _, err := p2.RunCommand(t.Context(), "sbx_rd", CommandRequest{Command: "echo x", Timeout: 90 * time.Millisecond}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("slow reconnect = %v", err)
		}
	})

	t.Run("write_file_from_does_not_replay_on_502", func(t *testing.T) {
		var uploads atomic.Int32
		envd := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/files" {
				_, _ = io.Copy(io.Discard, r.Body)
				uploads.Add(1)
				http.Error(w, `{"message":"bad gateway"}`, http.StatusBadGateway)
				return
			}
			http.NotFound(w, r)
		})
		f := newFakeE2B(t, func(f *fakeE2B) { f.envdURL = envd.URL })
		p := f.provider(t)
		if err := p.SetTimeout(t.Context(), "sbx_wff", 20*time.Second); err != nil {
			t.Fatalf("warm SetTimeout() = %v", err)
		}
		if err := p.WriteFileFrom(t.Context(), "sbx_wff", "/tmp/blob.bin", strings.NewReader("artifact-payload")); err == nil {
			t.Fatal("WriteFileFrom(502) succeeded, want error")
		}
		if _, cached := p.handles.get("sbx_wff", time.Now()); cached || uploads.Load() != 1 || f.connects.Load() != 1 {
			t.Fatalf("cached=%t uploads=%d connects=%d, want false/1/1", cached, uploads.Load(), f.connects.Load())
		}
	})
}

func TestCachedFallbackDoesNotWakeSandboxAfterPause(t *testing.T) {
	for _, mode := range []string{"command_dial", "set_timeout_409", "local_port_404"} {
		t.Run(mode, func(t *testing.T) {
			dead := newDeadEnvd(t)
			live, liveStarts := newOKEnvd(t, 55, false)
			g := newGate()
			f := newFakeE2B(t, func(f *fakeE2B) {
				f.onConnect = func(w http.ResponseWriter, _ *http.Request, n int32) {
					dst := live.URL
					if n == 1 {
						dst = dead.URL
					}
					writeConnectOK(w, http.StatusOK, "sbx_fb", dst)
				}
				f.onTimeout = func(w http.ResponseWriter, _ *http.Request, _ int32) {
					g.hit()
					http.Error(w, `{"message":"conflict"}`, http.StatusConflict)
				}
				f.onOther = func(w http.ResponseWriter, _ *http.Request) { g.hit(); w.WriteHeader(http.StatusNotFound) }
			})
			p := f.provider(t, func(c *config.E2BConfig) { c.LocalPortLookup = mode == "local_port_404" })
			_ = p.SetTimeout(t.Context(), "sbx_fb", 20*time.Second)
			done := asyncErr(func() error {
				switch mode {
				case "command_dial":
					_, err := withSandboxHandle(p, t.Context(), "sbx_fb", 0, isUnacceptedCommandStartError, func(sbx *e2b.Sandbox) (struct{}, error) {
						tctx, tr := withStartAttemptTrace(t.Context())
						_, sErr := sbx.Commands.Run(tctx, "echo x", &e2b.CommandStartOpts{Background: true})
						if sErr != nil {
							g.hit()
							return struct{}{}, wrapUnacceptedStartError(sErr, tr.unaccepted())
						}
						return struct{}{}, nil
					})
					return err
				case "set_timeout_409":
					return p.SetTimeout(t.Context(), "sbx_fb", 20*time.Second)
				default:
					_, err := p.ServiceEndpoint(t.Context(), "sbx_fb", 3001, "/mcp")
					return err
				}
			})
			<-g.entered
			if err := p.Pause(t.Context(), "sbx_fb"); err != nil {
				close(g.release)
				t.Fatalf("Pause() = %v", err)
			}
			close(g.release)
			if err := <-done; !errors.Is(err, errStaleSandboxConnect) || f.connects.Load() != 1 || liveStarts.Load() != 0 {
				t.Fatalf("err=%v connects=%d liveStarts=%d", err, f.connects.Load(), liveStarts.Load())
			}
		})
	}
}

func TestLateSetTimeoutCallerRenewsStaleSharedConnect(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		timeoutStatus                int
		slowAll, wantErr, wantCached bool
		wantMinConn                  int32
	}{
		{"renews_stale_shared_connect", http.StatusNoContent, false, false, true, 1},
		{"reconnects_on_409", http.StatusConflict, false, false, true, 2},
		{"second_slow_connect_fails_without_third", http.StatusConflict, true, true, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGate()
			f := newFakeE2B(t, func(f *fakeE2B) {
				f.onConnect = func(w http.ResponseWriter, _ *http.Request, n int32) {
					if tc.slowAll {
						time.Sleep(1050 * time.Millisecond)
					} else if n == 1 {
						g.hit()
					}
					writeConnectOK(w, http.StatusOK, "sbx_sl", f.envdURL)
				}
				f.onTimeout = func(w http.ResponseWriter, _ *http.Request, _ int32) { w.WriteHeader(tc.timeoutStatus) }
			})
			p := f.provider(t, func(c *config.E2BConfig) { c.RequestTimeout, c.SandboxTimeout = 5*time.Second, time.Second })
			if tc.slowAll {
				err := p.SetTimeout(t.Context(), "sbx_sl", time.Second)
				_, cached := p.handles.get("sbx_sl", time.Now())
				if (err != nil) != tc.wantErr || f.connects.Load() != 2 || f.timeouts.Load() != 2 || cached {
					t.Fatalf("err=%v c=%d to=%d cached=%t", err, f.connects.Load(), f.timeouts.Load(), cached)
				}
				return
			}
			first := asyncErr(func() error { return p.SetTimeout(t.Context(), "sbx_sl", time.Second) })
			<-g.entered
			time.Sleep(1050 * time.Millisecond)
			second := asyncErr(func() error { return p.SetTimeout(t.Context(), "sbx_sl", time.Second) })
			time.Sleep(25 * time.Millisecond)
			close(g.release)
			if e1, e2 := <-first, <-second; e1 != nil || e2 != nil {
				t.Fatalf("first=%v second=%v", e1, e2)
			}
			if _, cached := p.handles.get("sbx_sl", time.Now()); f.connects.Load() < tc.wantMinConn || f.timeouts.Load() < 1 || cached != tc.wantCached {
				t.Fatalf("c=%d to=%d cached=%t", f.connects.Load(), f.timeouts.Load(), cached)
			}
		})
	}
}

func TestWaitingCommandHandleResolution(t *testing.T) {
	for _, tc := range []struct {
		name                                            string
		sandboxTimeout                                  time.Duration
		liveAfter, wantConnects                         int32
		slowFirst, replace, shorten, expireSleep, sweep bool
	}{
		{"uses_replacement_handle", 30 * time.Second, 1, 2, false, true, false, false, false},
		{"expired_replacement_reacquires", time.Second, 2, 3, false, true, false, true, false},
		{"expired_original_reacquires", time.Second, 1, 2, false, false, false, true, false},
		{"slow_connect_expired_reacquires", time.Second, 1, 2, true, false, false, false, false},
		{"missing_after_expiry_reacquires", time.Second, 1, 2, false, false, false, true, true},
		{"missing_after_shortened_lease_reacquires", 20 * time.Second, 1, 2, false, false, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldEnvd, oldStarts := newErrEnvd(t, http.StatusServiceUnavailable)
			liveEnvd, liveStarts := newOKEnvd(t, 42, false)
			var resConnects atomic.Int32
			f := newFakeE2B(t, func(f *fakeE2B) {
				f.onConnect = func(w http.ResponseWriter, r *http.Request, _ int32) {
					if r.URL.Path == "/sandboxes/sbx_other/connect" {
						writeConnectOK(w, http.StatusOK, "sbx_other", f.envdURL)
						return
					}
					n := resConnects.Add(1)
					if tc.slowFirst && n == 1 {
						time.Sleep(1100 * time.Millisecond)
					}
					dst := oldEnvd.URL
					if n > tc.liveAfter {
						dst = liveEnvd.URL
					}
					writeConnectOK(w, http.StatusOK, "sbx_res", dst)
				}
				f.onTimeout = func(w http.ResponseWriter, _ *http.Request, _ int32) {
					if tc.shorten {
						w.WriteHeader(http.StatusNoContent)
					} else {
						http.Error(w, `{"message":"paused"}`, http.StatusConflict)
					}
				}
			})
			p := f.provider(t, func(c *config.E2BConfig) { c.RequestTimeout, c.SandboxTimeout = 3*time.Second, tc.sandboxTimeout })
			if tc.slowFirst {
				if err := p.StartBackgroundCommand(t.Context(), "sbx_res", "echo hi", nil); err != nil || oldStarts.Load() != 0 || liveStarts.Load() != 1 || resConnects.Load() != tc.wantConnects {
					t.Fatalf("err=%v old=%d live=%d c=%d", err, oldStarts.Load(), liveStarts.Load(), resConnects.Load())
				}
				return
			}
			ctx := newParkedContext(t.Context())
			result := asyncErr(func() error { return p.StartBackgroundCommand(ctx, "sbx_res", "echo hi", nil) })
			<-ctx.parked
			waitCached(t, p, "sbx_res", func() { close(ctx.release) })
			if tc.replace {
				_ = p.SetTimeout(t.Context(), "sbx_res", 0)
			}
			if tc.shorten {
				_ = p.SetTimeout(t.Context(), "sbx_res", time.Second)
			}
			if tc.expireSleep {
				time.Sleep(1100 * time.Millisecond)
			}
			if tc.sweep {
				_ = p.SetTimeout(t.Context(), "sbx_other", 0)
				p.handles.mu.Lock()
				absent := p.handles.entries["sbx_res"] == nil
				p.handles.mu.Unlock()
				if !absent {
					close(ctx.release)
					t.Fatal("expected sbx_res swept")
				}
			}
			close(ctx.release)
			if err := <-result; err != nil || oldStarts.Load() != 0 || liveStarts.Load() != 1 || resConnects.Load() != tc.wantConnects {
				t.Fatalf("err=%v old=%d live=%d c=%d", err, oldStarts.Load(), liveStarts.Load(), resConnects.Load())
			}
		})
	}
}

func TestPauseAndKillLifecycleOrdering(t *testing.T) {
	t.Run("pre_acquire_and_queued_flight_cancellation", func(t *testing.T) {
		for _, path := range []string{"connect", "set_timeout", "resume_sandbox"} {
			for _, op := range []string{"pause", "kill"} {
				t.Run(path+"_"+op, func(t *testing.T) {
					f := newFakeE2B(t)
					p := f.provider(t)
					g := newGate()
					p.beforeAcquireConnect = func(string) { g.hit() }
					done := asyncErr(func() error {
						switch path {
						case "connect":
							_, _, _, err := p.connect(t.Context(), "sbx_b")
							return err
						case "set_timeout":
							return p.SetTimeout(t.Context(), "sbx_b", 20*time.Second)
						default:
							return p.ResumeSandbox(t.Context(), "sbx_b", 20*time.Second)
						}
					})
					<-g.entered
					actErr := callOp(t.Context(), p, op, "sbx_b")
					close(g.release)
					if err := <-done; actErr != nil || !errors.Is(err, errStaleSandboxConnect) || f.connects.Load() != 0 {
						t.Fatalf("act=%v err=%v c=%d", actErr, err, f.connects.Load())
					}
				})
			}
		}
		for _, cancelPause := range []bool{false, true} {
			t.Run(fmt.Sprintf("queued_cancel_%t", cancelPause), func(t *testing.T) {
				f := newFakeE2B(t)
				p := f.provider(t)
				g := newGate()
				p.beforeRemoteConnect = func(string) { g.hit() }
				cDone := asyncErr(func() error { _, _, _, err := p.connect(t.Context(), "sbx_q"); return err })
				<-g.entered
				if cancelPause {
					pCtx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
					defer cancel()
					pErr := p.Pause(pCtx, "sbx_q")
					close(g.release)
					if cErr := <-cDone; !errors.Is(pErr, context.DeadlineExceeded) || !errors.Is(cErr, errStaleSandboxConnect) || f.pauses.Load() != 0 || f.connects.Load() != 0 {
						t.Fatalf("p=%v c=%v pauses=%d connects=%d", pErr, cErr, f.pauses.Load(), f.connects.Load())
					}
					return
				}
				pDone := asyncErr(func() error { return p.Pause(t.Context(), "sbx_q") })
				waitUntil(t, func() bool {
					p.handles.mu.Lock()
					defer p.handles.mu.Unlock()
					return p.handles.lifecycles["sbx_q"] != nil
				}, func() { close(g.release) }, "no lifecycle gate")
				if f.pauses.Load() != 0 {
					close(g.release)
					t.Fatal("POST /pause issued before drain")
				}
				close(g.release)
				if pErr, cErr := <-pDone, <-cDone; pErr != nil || !errors.Is(cErr, errStaleSandboxConnect) || f.connects.Load() != 0 || f.pauses.Load() != 1 {
					t.Fatalf("p=%v c=%v connects=%d pauses=%d", pErr, cErr, f.connects.Load(), f.pauses.Load())
				}
			})
		}
	})

	t.Run("remote_pause_gate_and_epoch_isolation", func(t *testing.T) {
		pg := newGate()
		f := newFakeE2B(t, func(f *fakeE2B) {
			f.onPause = func(w http.ResponseWriter, _ *http.Request, _ int32) { pg.hit(); w.WriteHeader(http.StatusNoContent) }
		})
		p := f.provider(t)
		pDone := asyncErr(func() error { return p.Pause(t.Context(), "sbx_dp") })
		<-pg.entered
		_, _, _, cErr := p.connect(t.Context(), "sbx_dp")
		tErr := p.SetTimeout(t.Context(), "sbx_dp", 20*time.Second)
		close(pg.release)
		if pErr := <-pDone; pErr != nil || !errors.Is(cErr, errStaleSandboxConnect) || !errors.Is(tErr, errStaleSandboxConnect) || f.connects.Load() != 0 {
			t.Fatalf("p=%v c=%v t=%v connects=%d", pErr, cErr, tErr, f.connects.Load())
		}

		cg, sg := newGate(), newGate()
		f2 := newFakeE2B(t, func(f *fakeE2B) {
			f.onConnect = func(w http.ResponseWriter, _ *http.Request, _ int32) {
				cg.hit()
				writeConnectOK(w, http.StatusOK, "sbx_np", f.envdURL)
			}
		})
		p2 := f2.provider(t)
		p2.beforeAcquireConnect = func(string) { sg.hit() }
		staleDone := asyncErr(func() error { _, _, _, err := p2.connect(t.Context(), "sbx_np"); return err })
		<-sg.entered
		if err := p2.Pause(t.Context(), "sbx_np"); err != nil {
			close(sg.release)
			t.Fatalf("Pause() = %v", err)
		}
		freshDone := asyncErr(func() error { _, _, _, err := p2.connect(t.Context(), "sbx_np"); return err })
		<-cg.entered
		close(sg.release)
		if err := <-staleDone; !errors.Is(err, errStaleSandboxConnect) {
			close(cg.release)
			t.Fatalf("stale = %v", err)
		}
		close(cg.release)
		if err := <-freshDone; err != nil || f2.connects.Load() != 1 {
			t.Fatalf("fresh=%v connects=%d", err, f2.connects.Load())
		}
	})

	t.Run("buffered_and_late_connect_rejected_same_id_reconnects_cleanly", func(t *testing.T) {
		for _, op := range []string{"pause", "kill"} {
			t.Run("buffered_"+op, func(t *testing.T) {
				envd, starts := newOKEnvd(t, 41, false)
				f := newFakeE2B(t, func(f *fakeE2B) { f.envdURL = envd.URL })
				p := f.provider(t)
				ctx := newParkedContext(t.Context())
				done := asyncErr(func() error { return p.StartBackgroundCommand(ctx, "sbx_w", "echo 1", nil) })
				<-ctx.parked
				waitCached(t, p, "sbx_w", func() { close(ctx.release) })
				err := callOp(t.Context(), p, op, "sbx_w")
				close(ctx.release)
				if cmdErr := <-done; err != nil || !errors.Is(cmdErr, errStaleSandboxConnect) || starts.Load() != 0 || f.connects.Load() != 1 {
					t.Fatalf("err=%v cmd=%v starts=%d c=%d", err, cmdErr, starts.Load(), f.connects.Load())
				}
			})
		}

		oldEnvd, oldStarts := newOKEnvd(t, 11, false)
		newEnvd, newStarts := newOKEnvd(t, 22, false)
		g := newGate()
		f := newFakeE2B(t, func(f *fakeE2B) {
			f.onConnect = func(w http.ResponseWriter, _ *http.Request, n int32) {
				if n == 1 {
					g.hit()
					writeConnectOK(w, http.StatusOK, "sbx_same", oldEnvd.URL)
					return
				}
				writeConnectOK(w, http.StatusOK, "sbx_same", newEnvd.URL)
			}
		})
		p := f.provider(t)
		firstDone := asyncErr(func() error { return p.StartBackgroundCommand(t.Context(), "sbx_same", "echo old", nil) })
		<-g.entered
		pauseDone := asyncErr(func() error { return p.Pause(t.Context(), "sbx_same") })
		if err := <-firstDone; !errors.Is(err, errStaleSandboxConnect) {
			close(g.release)
			t.Fatalf("first = %v", err)
		}
		close(g.release)
		if err := <-pauseDone; err != nil {
			t.Fatalf("Pause() = %v", err)
		}
		if _, cached := p.handles.get("sbx_same", time.Now()); cached {
			t.Fatal("late Connect repopulated cache")
		}
		if err := p.ResumeSandbox(t.Context(), "sbx_same", 20*time.Second); err != nil {
			t.Fatalf("ResumeSandbox() = %v", err)
		}
		if err := p.StartBackgroundCommand(t.Context(), "sbx_same", "echo ok", nil); err != nil || oldStarts.Load() != 0 || newStarts.Load() != 1 || f.connects.Load() != 2 {
			t.Fatalf("err=%v old=%d new=%d c=%d", err, oldStarts.Load(), newStarts.Load(), f.connects.Load())
		}
	})

	t.Run("drains_remote_connect_and_stress_leaves_maps_empty", func(t *testing.T) {
		for _, op := range []string{"pause", "kill"} {
			t.Run("drain_"+op, func(t *testing.T) {
				entered, done := make(chan struct{}), make(chan struct{})
				var busy, overlap, running atomic.Bool
				f := newFakeE2B(t, func(f *fakeE2B) {
					f.onConnect = func(w http.ResponseWriter, _ *http.Request, _ int32) {
						busy.Store(true)
						close(entered)
						time.Sleep(120 * time.Millisecond)
						running.Store(true)
						busy.Store(false)
						writeConnectOK(w, http.StatusOK, "sbx_dr", f.envdURL)
						close(done)
					}
					check := func(w http.ResponseWriter, _ *http.Request, _ int32) {
						overlap.Store(busy.Load())
						running.Store(false)
						w.WriteHeader(http.StatusNoContent)
					}
					f.onPause, f.onDelete = check, check
				})
				p := f.provider(t)
				cDone := asyncErr(func() error { return p.SetTimeout(t.Context(), "sbx_dr", 0) })
				<-entered
				sErr := callOp(t.Context(), p, op, "sbx_dr")
				<-done
				if cErr := <-cDone; sErr != nil || !errors.Is(cErr, errStaleSandboxConnect) || overlap.Load() || running.Load() {
					t.Fatalf("s=%v c=%v overlap=%t running=%t", sErr, cErr, overlap.Load(), running.Load())
				}
			})
		}

		t.Run("ambiguous_timeout_and_stress", func(t *testing.T) {
			ag := newGate()
			defer close(ag.release)
			f := newFakeE2B(t, func(f *fakeE2B) {
				f.onConnect = func(w http.ResponseWriter, _ *http.Request, _ int32) {
					ag.hit()
					writeConnectOK(w, http.StatusOK, "sbx_amb", f.envdURL)
				}
			})
			p := f.provider(t, func(c *config.E2BConfig) { c.RequestTimeout = 80 * time.Millisecond })
			cDone := asyncErr(func() error { return p.SetTimeout(t.Context(), "sbx_amb", 0) })
			<-ag.entered
			if err := p.Pause(t.Context(), "sbx_amb"); err == nil || f.pauses.Load() != 0 {
				t.Fatalf("Pause() = (%v, pauses=%d)", err, f.pauses.Load())
			}
			if !errors.Is(<-cDone, errStaleSandboxConnect) {
				t.Fatal("expected stale connect err")
			}

			f2 := newFakeE2B(t)
			p2 := f2.provider(t)
			g := newGate()
			p2.beforeRemoteConnect = func(string) { g.hit() }
			c2 := asyncErr(func() error { return p2.SetTimeout(t.Context(), "sbx_st", 0) })
			<-g.entered
			sCtx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer cancel()
			pCh, kCh := asyncErr(func() error { return p2.Pause(sCtx, "sbx_st") }), asyncErr(func() error { return p2.Kill(sCtx, "sbx_st") })
			a, b := <-pCh, <-kCh
			close(g.release)
			<-c2
			if !errors.Is(a, context.DeadlineExceeded) || !errors.Is(b, context.DeadlineExceeded) || f2.pauses.Load()+f2.deletes.Load() != 0 {
				t.Fatalf("a=%v b=%v controls=%d", a, b, f2.pauses.Load()+f2.deletes.Load())
			}
			var wg sync.WaitGroup
			for i := range 100 {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					switch i % 4 {
					case 0:
						if err := p2.Pause(t.Context(), "sbx_st"); err != nil {
							t.Errorf("Pause() = %v", err)
						}
					case 1:
						if err := p2.Kill(t.Context(), "sbx_st"); err != nil {
							t.Errorf("Kill() = %v", err)
						}
					case 2:
						if err := p2.SetTimeout(t.Context(), "sbx_st", 0); err != nil && !errors.Is(err, errStaleSandboxConnect) {
							t.Errorf("SetTimeout() = %v", err)
						}
					case 3:
						if err := p2.ResumeSandbox(t.Context(), "sbx_st", 0); err != nil && !errors.Is(err, errStaleSandboxConnect) {
							t.Errorf("ResumeSandbox() = %v", err)
						}
					}
				}(i)
			}
			wg.Wait()
			p2.handles.mu.Lock()
			retained := len(p2.handles.flights) + len(p2.handles.inflight) + len(p2.handles.lifecycles) + len(p2.handles.uncertain)
			p2.handles.mu.Unlock()
			if retained != 0 {
				t.Fatalf("retained = %d", retained)
			}
		})
	})
}

func TestEvictedFloorHandling(t *testing.T) {
	for _, count := range []int{4095, 4096, 4097} {
		t.Run(fmt.Sprintf("unrelated_kill_%d", count), func(t *testing.T) {
			g := newGate()
			f := newFakeE2B(t, func(f *fakeE2B) {
				f.onTimeout = func(w http.ResponseWriter, _ *http.Request, _ int32) {
					g.hit()
					http.Error(w, `{"message":"paused"}`, http.StatusConflict)
				}
			})
			p := f.provider(t)
			for i := range count {
				p.handles.evict(fmt.Sprintf("hist_%d", i))
			}
			_ = p.SetTimeout(t.Context(), "sbx_act", 0)
			done := asyncErr(func() error { return p.SetTimeout(t.Context(), "sbx_act", 0) })
			<-g.entered
			_ = p.Kill(t.Context(), "sbx_unrel")
			close(g.release)
			if err := <-done; err != nil || f.connects.Load() != 2 {
				t.Fatalf("err=%v c=%d", err, f.connects.Load())
			}
		})

		t.Run(fmt.Sprintf("detach_superseded_flight_%d", count), func(t *testing.T) {
			g := newGate()
			f := newFakeE2B(t, func(f *fakeE2B) {
				f.onConnect = func(w http.ResponseWriter, _ *http.Request, n int32) {
					if n == 1 {
						g.hit()
					}
					writeConnectOK(w, http.StatusOK, "sbx_fl", f.envdURL)
				}
			})
			p := f.provider(t)
			first := asyncErr(func() error { _, _, _, err := p.connect(t.Context(), "sbx_fl"); return err })
			<-g.entered
			bumpFloor(p, count)
			second := asyncErr(func() error { _, _, _, err := p.connect(t.Context(), "sbx_fl"); return err })
			if count > defaultMaxCachedHandles {
				if err := <-second; err != nil {
					close(g.release)
					t.Fatalf("fresh err = %v", err)
				}
				close(g.release)
				if err := <-first; !errors.Is(err, errStaleSandboxConnect) || f.connects.Load() != 2 {
					t.Fatalf("old=%v c=%d", err, f.connects.Load())
				}
				return
			}
			close(g.release)
			if e1, e2 := <-first, <-second; e1 != nil || e2 != nil {
				t.Fatalf("first=%v second=%v", e1, e2)
			}
		})
	}

	t.Run("queued_superseded_does_not_dial", func(t *testing.T) {
		f := newFakeE2B(t)
		p := f.provider(t)
		g := newGate()
		p.beforeRemoteConnect = func(string) { g.hit() }
		oldDone := asyncErr(func() error { return p.SetTimeout(t.Context(), "sbx_fd", 0) })
		<-g.entered
		bumpFloor(p, defaultMaxCachedHandles+1)
		freshErr := p.SetTimeout(t.Context(), "sbx_fd", 0)
		close(g.release)
		if staleErr := <-oldDone; f.connects.Load() != 1 || freshErr != nil || !errors.Is(staleErr, errStaleSandboxConnect) {
			t.Fatalf("c=%d fresh=%v stale=%v", f.connects.Load(), freshErr, staleErr)
		}
	})
}

func TestUncertainConnectOutcomesAndReconciliation(t *testing.T) {
	t.Run("pause_and_kill_outcomes", func(t *testing.T) {
		for _, op := range []string{"pause", "kill"} {
			for _, mode := range []string{"reset", "partial", "504", "eof", "retry", "timeout", "404", "409"} {
				t.Run(op+"/"+mode, func(t *testing.T) {
					entered, reply, finish, done := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
					f := newFakeE2B(t, func(f *fakeE2B) {
						f.onConnect = func(w http.ResponseWriter, _ *http.Request, _ int32) {
							close(entered)
							<-reply
							defer close(done)
							switch mode {
							case "404":
								http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
								return
							case "409":
								http.Error(w, `{"message":"conflict"}`, http.StatusConflict)
								return
							case "504":
								w.Header().Set("Connection", "close")
								w.WriteHeader(http.StatusGatewayTimeout)
								_, _ = fmt.Fprint(w, `{"message":"timeout"}`)
								if fl, ok := w.(http.Flusher); ok {
									fl.Flush()
								}
							case "reset":
								hijackRaw(t, w, "HTTP/1.1 200 OK\r\nContent-Length: 120\r\n\r\n{", true)
							case "partial":
								hijackRaw(t, w, "HTTP/1.1 20", false)
							case "eof", "retry":
								hijackRaw(t, w, "", false)
							}
							<-finish
						}
					})
					p := f.provider(t, func(c *config.E2BConfig) {
						if mode == "timeout" {
							c.RequestTimeout = 120 * time.Millisecond
						}
					})
					cDone := asyncErr(func() error { return p.SetTimeout(t.Context(), "sbx_u", 0) })
					<-entered
					p.handles.mu.Lock()
					flight := p.handles.flights["sbx_u"]
					p.handles.mu.Unlock()
					stopped := asyncErr(func() error { return callOp(t.Context(), p, op, "sbx_u") })
					staleErr := <-cDone
					close(reply)
					err := <-stopped
					if mode == "retry" && op == "pause" {
						if err == nil {
							t.Error("first pause succeeded despite EOF")
						}
						err = p.Pause(t.Context(), "sbx_u")
					}
					close(finish)
					<-done
					<-flight.done
					if !errors.Is(staleErr, errStaleSandboxConnect) {
						t.Fatalf("waiter = %v", staleErr)
					}
					p.handles.mu.Lock()
					uLen := len(p.handles.uncertain)
					p.handles.mu.Unlock()
					controls := f.pauses.Load() + f.deletes.Load()
					switch {
					case op == "kill":
						if err != nil || controls != 1 || uLen != 0 {
							t.Fatalf("kill %s: err=%v controls=%d uncertain=%d", mode, err, controls, uLen)
						}
					case mode == "404" || mode == "409":
						if err != nil || controls != 1 {
							t.Fatalf("definitive %s: err=%v controls=%d", mode, err, controls)
						}
					default:
						if err == nil || controls != 0 {
							t.Fatalf("uncertain %s: err=%v controls=%d", mode, err, controls)
						}
					}
				})
			}
		}
	})

	t.Run("reconciliation_matrix", func(t *testing.T) {
		type reconCase struct {
			name, respID                         string
			status                               int
			triggerEOF, wantSuccess, wantCleared bool
		}
		cases := []reconCase{
			{"200_match", "sbx_m", http.StatusOK, false, true, true},
			{"201_match", "sbx_m", http.StatusCreated, false, true, true},
			{"404_clears", "sbx_m", http.StatusNotFound, false, false, true},
			{"eof_200", "sbx_m", http.StatusOK, true, true, true},
			{"eof_404", "sbx_m", http.StatusNotFound, true, false, true},
			{"eof_409", "sbx_m", http.StatusConflict, true, false, false},
			{"200_wrong_id", "sbx_other", http.StatusOK, false, false, false},
			{"201_wrong_id", "sbx_other", http.StatusCreated, false, false, false},
		}
		for _, status := range []int{202, 206, 302, 400, 401, 403, 408, 409, 429, 504} {
			cases = append(cases, reconCase{name: fmt.Sprintf("status_%d", status), respID: "sbx_m", status: status})
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newFakeE2B(t, func(f *fakeE2B) {
					f.onConnect = func(w http.ResponseWriter, _ *http.Request, n int32) {
						if n == 1 {
							if tc.triggerEOF {
								hijackRaw(t, w, "", false)
								return
							}
							http.Error(w, `{"message":"gw"}`, http.StatusGatewayTimeout)
							return
						}
						writeConnectOK(w, tc.status, tc.respID, f.envdURL)
					}
				})
				p := f.provider(t)
				if p.SetTimeout(t.Context(), "sbx_m", 0) == nil || p.Pause(t.Context(), "sbx_m") == nil || f.pauses.Load() != 0 {
					t.Fatal("initial uncertain guard failed")
				}
				secondErr := p.SetTimeout(t.Context(), "sbx_m", 0)
				_, cached := p.handles.get("sbx_m", time.Now())
				pauseErr := p.Pause(t.Context(), "sbx_m")
				if (secondErr == nil) != tc.wantSuccess || cached != tc.wantSuccess || (pauseErr == nil) != tc.wantCleared || (f.pauses.Load() == 1) != tc.wantCleared {
					t.Fatalf("second=%v cached=%t pause=%v pauses=%d", secondErr, cached, pauseErr, f.pauses.Load())
				}
				if err := p.Kill(t.Context(), "sbx_m"); err != nil || f.deletes.Load() != 1 {
					t.Fatalf("Kill() = (%v, deletes=%d)", err, f.deletes.Load())
				}
			})
		}
	})

	t.Run("http_capacity_ttl_and_slot_release", func(t *testing.T) {
		var succeed atomic.Bool
		f := newFakeE2B(t, func(f *fakeE2B) {
			f.onConnect = func(w http.ResponseWriter, r *http.Request, _ int32) {
				if succeed.Load() {
					id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/sandboxes/"), "/connect")
					writeConnectOK(w, http.StatusCreated, id, f.envdURL)
					return
				}
				http.Error(w, `{"message":"gw"}`, http.StatusGatewayTimeout)
			}
		})
		var clockMu sync.Mutex
		now := time.Unix(1_700_000_000, 0)
		p := f.provider(t, func(c *config.E2BConfig) { c.RequestTimeout = 15 * time.Second })
		p.handles.maxEntries = 8
		p.now = func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }
		for n := 1; n <= 9; n++ {
			err := p.SetTimeout(t.Context(), fmt.Sprint(n), 0)
			if err == nil || (n == 9 && !errors.Is(err, errUncertainConnectCapacity)) {
				t.Fatalf("n=%d err=%v", n, err)
			}
		}
		if f.connects.Load() != 8 || p.Pause(t.Context(), "1") == nil || f.pauses.Load() != 0 {
			t.Fatalf("capacity: c=%d pauses=%d", f.connects.Load(), f.pauses.Load())
		}
		clockMu.Lock()
		now = now.Add(15*time.Second + time.Millisecond)
		clockMu.Unlock()
		succeed.Store(true)
		if p.SetTimeout(t.Context(), "9", 0) != nil || p.Pause(t.Context(), "1") != nil || f.pauses.Load() != 1 {
			t.Fatalf("TTL reclamation failed: pauses=%d", f.pauses.Load())
		}

		f2 := newFakeE2B(t, func(f *fakeE2B) {
			f.onConnect = func(w http.ResponseWriter, _ *http.Request, _ int32) {
				http.Error(w, `{"message":"denied"}`, http.StatusForbidden)
			}
		})
		p2 := f2.provider(t)
		p2.handles.maxEntries = 1
		for _, mode := range []string{"cancel", "panic", "refusal"} {
			flight, _, cCtx, _ := p2.handles.acquireConnectFlight("sbx_rel", 0, time.Second)
			if mode == "cancel" {
				flight.cancel()
			} else if mode == "panic" {
				cCtx = panicErrContext{Context: cCtx}
			}
			func() {
				defer func() {
					if (recover() != nil) != (mode == "panic") {
						t.Errorf("mode=%s panic mismatch", mode)
					}
				}()
				p2.runConnectFlight("sbx_rel", flight, cCtx)
			}()
			<-flight.done
			p2.handles.mu.Lock()
			leaked := len(p2.handles.uncertain) + len(p2.handles.flights) + len(p2.handles.inflight)
			ok := flight.dispatched && flight.slotReleased && leaked == 0
			p2.handles.mu.Unlock()
			if !ok {
				t.Fatalf("mode=%s dispatched=%t released=%t leaked=%d", mode, flight.dispatched, flight.slotReleased, leaked)
			}
		}
	})
}

func TestRedirectedConnectResponsesNeverConfirmOrClassifyMissing(t *testing.T) {
	for _, redirect := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
		for _, status := range []int{200, 201, 404, 409, 429, 504} {
			t.Run(fmt.Sprintf("%d_%d", redirect, status), func(t *testing.T) {
				var followed atomic.Int32
				f := newFakeE2B(t, func(f *fakeE2B) {
					f.onConnect = func(w http.ResponseWriter, _ *http.Request, n int32) {
						if n == 1 {
							hijackRaw(t, w, "", false)
							return
						}
						w.Header().Set("Location", "/unrelated")
						w.WriteHeader(redirect)
					}
					f.onOther = func(w http.ResponseWriter, _ *http.Request) {
						followed.Add(1)
						writeConnectOK(w, status, "sbx_r", f.envdURL)
					}
				})
				p := f.provider(t)
				e1, b1, e2 := p.SetTimeout(t.Context(), "sbx_r", 0), p.Pause(t.Context(), "sbx_r"), p.SetTimeout(t.Context(), "sbx_r", 0)
				_, cached := p.handles.get("sbx_r", time.Now())
				b2 := p.Pause(t.Context(), "sbx_r")
				if e1 == nil || b1 == nil || e2 == nil || errors.Is(e2, sandboxruntime.ErrSandboxNotFound) || cached || b2 == nil || f.pauses.Load() != 0 || followed.Load() != 1 {
					t.Fatalf("e2=%v missing=%t cached=%t pauses=%d followed=%d", e2, errors.Is(e2, sandboxruntime.ErrSandboxNotFound), cached, f.pauses.Load(), followed.Load())
				}
			})
		}
	}
}

func TestSetTimeoutDirectControlClient(t *testing.T) {
	cases := []struct {
		name, location, body, rawTruncate string
		status                            int
		wantErr, wantMissing, wantCached  bool
	}{
		{"302_redirect", "/login", "", "", http.StatusFound, true, false, false},
		{"302_malformed_location", "http://%xx", "", "", http.StatusFound, true, false, false},
		{"307_redirect", "/login", "", "", http.StatusTemporaryRedirect, true, false, false},
		{"200_html", "", "<html>login</html>", "", http.StatusOK, true, false, false},
		{"200_empty", "", "", "", http.StatusOK, true, false, false},
		{"200_null", "", "null", "", http.StatusOK, true, false, false},
		{"200_array", "", "[]", "", http.StatusOK, true, false, false},
		{"200_string", "", `"ok"`, "", http.StatusOK, true, false, false},
		{"200_number", "", "123", "", http.StatusOK, true, false, false},
		{"200_bool", "", "true", "", http.StatusOK, true, false, false},
		{"200_trailing_garbage", "", "{} extra", "", http.StatusOK, true, false, false},
		{"200_second_object", "", "{}{}", "", http.StatusOK, true, false, false},
		{"202_accepted", "", `{}`, "", http.StatusAccepted, true, false, false},
		{"201_created", "", `{}`, "", http.StatusCreated, true, false, false},
		{"204_no_content", "", "", "", http.StatusNoContent, false, false, true},
		{"200_json_object", "", `{}`, "", http.StatusOK, false, false, true},
		{"200_nonempty_object", "", `{"ok":true}`, "", http.StatusOK, false, false, true},
		{"404_not_found", "", `{"message":"not found"}`, "", http.StatusNotFound, true, true, false},
		{"truncated_204_headers", "", "", "HTTP/1.1 204 No Content\r\n", 0, true, false, false},
		{"truncated_200_body", "", "", "HTTP/1.1 200 OK\r\nContent-Length: 20\r\n\r\n{", 0, true, false, false},
		{"truncated_404_body", "", "", "HTTP/1.1 404 Not Found\r\nContent-Length: 50\r\n\r\n{\"message\":", 0, true, false, false},
		{"truncated_409_body", "", "", "HTTP/1.1 409 Conflict\r\nContent-Length: 50\r\n\r\n{\"message\":", 0, true, false, false},
	}

	for _, pathMode := range []string{"hot_cache", "post_connect"} {
		for _, tc := range cases {
			t.Run(pathMode+"/"+tc.name, func(t *testing.T) {
				var loginHits atomic.Int32
				var failConnect atomic.Bool
				f := newFakeE2B(t, func(f *fakeE2B) {
					f.onConnect = func(w http.ResponseWriter, _ *http.Request, _ int32) {
						if failConnect.Load() {
							http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
							return
						}
						writeConnectOK(w, http.StatusOK, "sbx_to", f.envdURL)
					}
					f.onTimeout = func(w http.ResponseWriter, _ *http.Request, _ int32) {
						if tc.rawTruncate != "" {
							hijackRaw(t, w, tc.rawTruncate, false)
							return
						}
						if tc.location != "" {
							w.Header().Set("Location", tc.location)
						}
						w.WriteHeader(tc.status)
						if tc.body != "" {
							_, _ = fmt.Fprint(w, tc.body)
						}
					}
					f.onOther = func(w http.ResponseWriter, _ *http.Request) { loginHits.Add(1); w.WriteHeader(http.StatusOK) }
				})
				p := f.provider(t)
				var initialExpiry time.Time
				reqTimeout := 45 * time.Second
				if pathMode == "hot_cache" {
					_ = p.SetTimeout(t.Context(), "sbx_to", 20*time.Second)
					p.handles.mu.Lock()
					initialExpiry = p.handles.entries["sbx_to"].Value.(cachedSandboxHandle).expiresAt
					p.handles.mu.Unlock()
					if tc.wantMissing {
						failConnect.Store(true)
					}
					reqTimeout = 20 * time.Second
					time.Sleep(5 * time.Millisecond)
				}
				err := p.SetTimeout(t.Context(), "sbx_to", reqTimeout)
				p.handles.mu.Lock()
				elem, cached := p.handles.entries["sbx_to"]
				var afterExpiry time.Time
				if cached {
					afterExpiry = elem.Value.(cachedSandboxHandle).expiresAt
				}
				p.handles.mu.Unlock()
				if (err != nil) != tc.wantErr || errors.Is(err, sandboxruntime.ErrSandboxNotFound) != tc.wantMissing || loginHits.Load() != 0 || cached != tc.wantCached {
					t.Fatalf("err=%v missing=%t login=%d cached=%t", err, errors.Is(err, sandboxruntime.ErrSandboxNotFound), loginHits.Load(), cached)
				}
				if tc.wantCached && pathMode == "hot_cache" && !afterExpiry.After(initialExpiry) {
					t.Fatal("expiry did not advance")
				}
				if pathMode == "hot_cache" && tc.wantErr && !tc.wantMissing && f.connects.Load() != 1 {
					t.Fatalf("connects=%d, want 1", f.connects.Load())
				}
			})
		}
	}

	for _, tc := range []struct {
		name, loc, raw string
		status         int
	}{
		{"truncated_204", "", "HTTP/1.1 204 No Content\r\n", 0},
		{"truncated_404", "", "HTTP/1.1 404 Not Found\r\nContent-Length: 50\r\n\r\n{\"message\":", 0},
		{"malformed_302", "http://%xx", "", http.StatusFound},
	} {
		t.Run("concurrent_replacement_survives/"+tc.name, func(t *testing.T) {
			g := newGate()
			f := newFakeE2B(t, func(f *fakeE2B) {
				f.onTimeout = func(w http.ResponseWriter, _ *http.Request, n int32) {
					if n == 1 {
						g.hit()
						if tc.raw != "" {
							hijackRaw(t, w, tc.raw, false)
							return
						}
						w.Header().Set("Location", tc.loc)
						w.WriteHeader(tc.status)
						return
					}
					http.Error(w, `{"message":"paused"}`, http.StatusConflict)
				}
			})
			p := f.provider(t)
			if err := p.SetTimeout(t.Context(), "sbx_cr", 20*time.Second); err != nil {
				t.Fatalf("warm SetTimeout() = %v", err)
			}
			aDone := asyncErr(func() error { return p.SetTimeout(t.Context(), "sbx_cr", 20*time.Second) })
			<-g.entered
			if err := p.SetTimeout(t.Context(), "sbx_cr", 20*time.Second); err != nil {
				close(g.release)
				t.Fatalf("replacement SetTimeout() = %v", err)
			}
			replaced, ok := p.handles.get("sbx_cr", time.Now())
			if !ok {
				close(g.release)
				t.Fatal("replacement handle missing")
			}
			close(g.release)
			if err := <-aDone; err == nil {
				t.Fatal("broken renewal A succeeded, want error")
			}
			after, stillCached := p.handles.get("sbx_cr", time.Now())
			if !stillCached || after != replaced || f.connects.Load() != 2 {
				t.Fatalf("stillCached=%t same=%t connects=%d, want true/true/2", stillCached, after == replaced, f.connects.Load())
			}
		})

		t.Run("stale_shared_renewal_fails_closed/"+tc.name, func(t *testing.T) {
			f := newFakeE2B(t, func(f *fakeE2B) {
				f.onConnect = func(w http.ResponseWriter, _ *http.Request, _ int32) {
					time.Sleep(1050 * time.Millisecond)
					writeConnectOK(w, http.StatusOK, "sbx_ss", f.envdURL)
				}
				f.onTimeout = func(w http.ResponseWriter, _ *http.Request, _ int32) {
					if tc.raw != "" {
						hijackRaw(t, w, tc.raw, false)
						return
					}
					w.Header().Set("Location", tc.loc)
					w.WriteHeader(tc.status)
				}
			})
			p := f.provider(t, func(c *config.E2BConfig) { c.RequestTimeout, c.SandboxTimeout = 3*time.Second, time.Second })
			if err := p.SetTimeout(t.Context(), "sbx_ss", time.Second); err == nil {
				t.Fatal("stale shared renewal with broken response succeeded, want error")
			}
			if _, cached := p.handles.get("sbx_ss", time.Now()); cached || f.connects.Load() != 1 {
				t.Fatalf("cached=%t connects=%d, want false/1", cached, f.connects.Load())
			}
		})
	}
}

type stubLeaseStore struct {
	sandbox db.EnvironmentSandbox
}

func (s *stubLeaseStore) GetEnvironmentSandboxByUUID(context.Context, string, string, string) (db.EnvironmentSandbox, error) {
	return s.sandbox, nil
}

func (s *stubLeaseStore) TransitionSandboxPhase(_ context.Context, tr db.SandboxPhaseTransition) (db.SandboxPhaseDelta, error) {
	if tr.RequireRunning && s.sandbox.State != "running" {
		return db.SandboxPhaseDelta{}, db.ErrSandboxNotRunning
	}
	return db.SandboxPhaseDelta{}, nil
}

func TestRenewRunningLeaseThroughE2BProviderNeverCallsConnectAfterPause(t *testing.T) {
	var connects atomic.Int32
	var timeouts atomic.Int32
	var paused atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/sandboxes/sbx_pause_race/connect":
			connects.Add(1)
			_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_pause_race","envdURL":"http://127.0.0.1:1"}`)
		case "/sandboxes/sbx_pause_race/pause":
			paused.Store(true)
			w.WriteHeader(http.StatusNoContent)
		case "/sandboxes/sbx_pause_race/timeout":
			timeouts.Add(1)
			if paused.Load() {
				http.Error(w, `{"message":"sandbox is paused"}`, http.StatusConflict)
				return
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
		RequestTimeout: time.Second,
		SandboxTimeout: 30 * time.Second,
	})
	providerID := "sbx_pause_race"
	runningSandbox := db.EnvironmentSandbox{
		UUID: "sbx-uuid-race", OrganizationUUID: "org", WorkspaceUUID: "ws",
		State: "running", ProviderSandboxID: &providerID,
	}
	store := &stubLeaseStore{sandbox: runningSandbox}

	if _, err := sandboxruntime.RenewRunningLease(t.Context(), store, provider, runningSandbox, 30*time.Second, db.SandboxPhaseToolExecuting); err != nil {
		t.Fatalf("running RenewRunningLease() error = %v", err)
	}
	if connects.Load() != 0 || timeouts.Load() != 1 {
		t.Fatalf("before pause connects=%d timeouts=%d, want 0/1", connects.Load(), timeouts.Load())
	}

	if err := provider.Pause(t.Context(), providerID); err != nil {
		t.Fatalf("Pause() error = %v", err)
	}
	store.sandbox.State = "paused"

	if _, err := sandboxruntime.RenewRunningLease(t.Context(), store, provider, runningSandbox, 30*time.Second, db.SandboxPhaseToolExecuting); err == nil {
		t.Fatal("expected late RenewRunningLease after Pause to fail")
	}
	if connects.Load() != 0 {
		t.Fatalf("late heartbeat called POST /connect %d times, want 0", connects.Load())
	}
	if timeouts.Load() != 2 {
		t.Fatalf("timeout calls = %d, want 2", timeouts.Load())
	}
}
