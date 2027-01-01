package e2bruntime

import (
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/sandboxruntime"
)

func TestLocalServiceEndpointConnectsBeforeLookup(t *testing.T) {
	for _, sc := range []struct {
		name                        string
		connectStatus, lookupStatus int
		missing, wantErr            bool
	}{
		{"missing sandbox", 404, 200, true, true},
		{"provider failure", 503, 200, false, true},
		{"removed after connect", 200, 404, true, true},
		{"lookup failure", 200, 503, false, true},
		{"connected sandbox", 200, 200, false, false},
	} {
		t.Run(sc.name, func(t *testing.T) {
			f := newFakeE2B(t, func(f *fakeE2B) {
				f.onConnect = func(w http.ResponseWriter, _ *http.Request, _ int32) {
					writeConnectOK(w, sc.connectStatus, "local", "http://127.0.0.1:1")
				}
				f.onOther = func(w http.ResponseWriter, _ *http.Request) {
					if f.connects.Load() == 0 {
						t.Error("port lookup preceded sandbox connect")
					}
					writeJSON(w, sc.lookupStatus, `{"containerPort":3001,"hostPort":40000,"url":"http://127.0.0.1:40000"}`)
				}
			})
			p := f.provider(t, func(c *config.E2BConfig) { c.LocalPortLookup = true })
			ep, err := p.ServiceEndpoint(t.Context(), "local", 3001, "/mcp")
			if (err != nil) != sc.wantErr || errors.Is(err, sandboxruntime.ErrSandboxNotFound) != sc.missing || (!sc.wantErr && ep != "http://127.0.0.1:40000/mcp") {
				t.Fatalf("ep=%q err=%v wantErr=%t missing=%t", ep, err, sc.wantErr, sc.missing)
			}
		})
	}
}

func TestLocalServiceEndpointReconnectsOnStaleCachedHandle(t *testing.T) {
	for _, tc := range []struct {
		name, firstBody                         string
		firstStatus, secondConnect              int
		firstDrop, wantErr, wantMissing, cached bool
		wantConnects, wantLookups               int32
	}{
		{"paused_404_reconnects", "", 404, 200, false, false, false, true, 2, 2},
		{"conflict_409_reconnects", `{"message":"paused"}`, 409, 200, false, false, false, true, 2, 2},
		{"transport_drop_reconnects", "", 0, 200, true, false, false, true, 2, 2},
		{"deleted_404_after_reconnect", "", 404, 404, false, true, true, false, 2, 1},
		{"transient_503_reconnect", "", 404, 503, false, true, false, false, 2, 1},
		{"non_stale_503_keeps_cache", `{"message":"unavailable"}`, 503, 0, false, true, false, true, 1, 1},
		{"non_stale_401_keeps_cache", `{"message":"unauthorized"}`, 401, 0, false, true, false, true, 1, 1},
		{"non_stale_malformed_keeps_cache", `{"containerPort":9999,"hostPort":40001,"url":"http://127.0.0.1:40001"}`, 200, 0, false, true, false, true, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lookups atomic.Int32
			f := newFakeE2B(t, func(f *fakeE2B) {
				f.onConnect = func(w http.ResponseWriter, _ *http.Request, n int32) {
					if n == 1 || tc.secondConnect == 200 {
						writeConnectOK(w, 200, "local_ep", "http://127.0.0.1:1")
						return
					}
					http.Error(w, `{"message":"err"}`, tc.secondConnect)
				}
				f.onOther = func(w http.ResponseWriter, _ *http.Request) {
					if lookups.Add(1) == 1 {
						if tc.firstDrop {
							hijackRaw(t, w, "", false)
							return
						}
						if tc.firstBody != "" {
							writeJSON(w, tc.firstStatus, tc.firstBody)
						} else {
							w.WriteHeader(tc.firstStatus)
						}
						return
					}
					writeJSON(w, 200, `{"containerPort":3001,"hostPort":40001,"url":"http://127.0.0.1:40001"}`)
				}
			})
			p := f.provider(t, func(c *config.E2BConfig) { c.LocalPortLookup = true })
			if err := p.SetTimeout(t.Context(), "local_ep", 20*time.Second); err != nil {
				t.Fatalf("warm SetTimeout() = %v", err)
			}
			ep, err := p.ServiceEndpoint(t.Context(), "local_ep", 3001, "/mcp")
			_, gotCached := p.handles.get("local_ep", time.Now())
			if (err != nil) != tc.wantErr || errors.Is(err, sandboxruntime.ErrSandboxNotFound) != tc.wantMissing || (!tc.wantErr && ep != "http://127.0.0.1:40001/mcp") || f.connects.Load() != tc.wantConnects || lookups.Load() != tc.wantLookups || gotCached != tc.cached {
				t.Fatalf("ep=%q err=%v c=%d l=%d cached=%t", ep, err, f.connects.Load(), lookups.Load(), gotCached)
			}
		})
	}
}
