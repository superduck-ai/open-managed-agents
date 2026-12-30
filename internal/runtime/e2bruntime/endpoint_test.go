package e2bruntime

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/sandboxruntime"
)

func TestLocalServiceEndpointConnectsBeforeLookup(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		connectStatus int
		lookupStatus  int
		missing       bool
		wantError     bool
	}{
		{"missing sandbox", 404, 200, true, true},
		{"provider failure", 503, 200, false, true},
		{"removed after connect", 200, 404, true, true},
		{"lookup failure", 200, 503, false, true},
		{"connected sandbox", 200, 200, false, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			connected := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/sandboxes/local/connect":
					connected = true
					w.WriteHeader(scenario.connectStatus)
					_, _ = fmt.Fprint(w, `{"sandboxID":"local","envdURL":"http://127.0.0.1:1"}`)
				case "/sandboxes/local/ports/3001":
					if !connected {
						t.Error("port lookup preceded sandbox connect")
					}
					w.WriteHeader(scenario.lookupStatus)
					_, _ = fmt.Fprint(w, `{"containerPort":3001,"hostPort":40000,"url":"http://127.0.0.1:40000"}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			provider := NewProvider(config.E2BConfig{LocalPortLookup: true, APIURL: server.URL, SandboxURL: server.URL, APIKey: "e2b_0000000000000000000000000000000000000000", RequestTimeout: time.Second})
			endpoint, err := provider.ServiceEndpoint(t.Context(), "local", 3001, "/mcp")
			if (err != nil) != scenario.wantError || errors.Is(err, sandboxruntime.ErrSandboxNotFound) != scenario.missing {
				t.Fatalf("endpoint error = %v, wantError=%t, missing=%t", err, scenario.wantError, scenario.missing)
			}
			if !scenario.wantError && endpoint != "http://127.0.0.1:40000/mcp" {
				t.Fatalf("endpoint = %q", endpoint)
			}
		})
	}
}

func TestLocalServiceEndpointReconnectsOnStaleCachedHandle(t *testing.T) {
	t.Run("paused sandbox reconnects and succeeds", func(t *testing.T) {
		var connects atomic.Int32
		var lookups atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/sandboxes/local_stale/connect":
				connects.Add(1)
				_, _ = fmt.Fprint(w, `{"sandboxID":"local_stale","envdURL":"http://127.0.0.1:1"}`)
			case "/sandboxes/local_stale/ports/3001":
				if lookups.Add(1) == 1 {
					http.NotFound(w, r)
					return
				}
				_, _ = fmt.Fprint(w, `{"containerPort":3001,"hostPort":40001,"url":"http://127.0.0.1:40001"}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		provider := NewProvider(config.E2BConfig{
			LocalPortLookup: true,
			APIURL:          server.URL,
			SandboxURL:      server.URL,
			APIKey:          "e2b_0000000000000000000000000000000000000000",
			RequestTimeout:  time.Second,
			SandboxTimeout:  20 * time.Second,
		})
		if err := provider.SetTimeout(t.Context(), "local_stale", 20*time.Second); err != nil {
			t.Fatalf("warm SetTimeout() error = %v", err)
		}
		endpoint, err := provider.ServiceEndpoint(t.Context(), "local_stale", 3001, "/mcp")
		if err != nil {
			t.Fatalf("ServiceEndpoint() error = %v", err)
		}
		if endpoint != "http://127.0.0.1:40001/mcp" {
			t.Fatalf("endpoint = %q, want http://127.0.0.1:40001/mcp", endpoint)
		}
		if connects.Load() != 2 || lookups.Load() != 2 {
			t.Fatalf("connects=%d lookups=%d, want 2/2", connects.Load(), lookups.Load())
		}
	})

	t.Run("deleted sandbox returns ErrSandboxNotFound after reconnect 404", func(t *testing.T) {
		var connects atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/sandboxes/local_gone/connect":
				if connects.Add(1) == 1 {
					_, _ = fmt.Fprint(w, `{"sandboxID":"local_gone","envdURL":"http://127.0.0.1:1"}`)
					return
				}
				http.Error(w, `{"message":"sandbox not found"}`, http.StatusNotFound)
			case "/sandboxes/local_gone/ports/3001":
				http.NotFound(w, r)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		provider := NewProvider(config.E2BConfig{
			LocalPortLookup: true,
			APIURL:          server.URL,
			SandboxURL:      server.URL,
			APIKey:          "e2b_0000000000000000000000000000000000000000",
			RequestTimeout:  time.Second,
			SandboxTimeout:  20 * time.Second,
		})
		if err := provider.SetTimeout(t.Context(), "local_gone", 20*time.Second); err != nil {
			t.Fatalf("warm SetTimeout() error = %v", err)
		}
		_, err := provider.ServiceEndpoint(t.Context(), "local_gone", 3001, "/mcp")
		if !errors.Is(err, sandboxruntime.ErrSandboxNotFound) {
			t.Fatalf("ServiceEndpoint() error = %v, want ErrSandboxNotFound", err)
		}
		if connects.Load() != 2 {
			t.Fatalf("connects = %d, want 2", connects.Load())
		}
	})

	t.Run("transient reconnect failure does not falsely classify as ErrSandboxNotFound", func(t *testing.T) {
		var connects atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/sandboxes/local_503/connect":
				if connects.Add(1) == 1 {
					_, _ = fmt.Fprint(w, `{"sandboxID":"local_503","envdURL":"http://127.0.0.1:1"}`)
					return
				}
				http.Error(w, `{"message":"unavailable"}`, http.StatusServiceUnavailable)
			case "/sandboxes/local_503/ports/3001":
				http.NotFound(w, r)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		provider := NewProvider(config.E2BConfig{
			LocalPortLookup: true,
			APIURL:          server.URL,
			SandboxURL:      server.URL,
			APIKey:          "e2b_0000000000000000000000000000000000000000",
			RequestTimeout:  time.Second,
			SandboxTimeout:  20 * time.Second,
		})
		if err := provider.SetTimeout(t.Context(), "local_503", 20*time.Second); err != nil {
			t.Fatalf("warm SetTimeout() error = %v", err)
		}
		_, err := provider.ServiceEndpoint(t.Context(), "local_503", 3001, "/mcp")
		if err == nil || errors.Is(err, sandboxruntime.ErrSandboxNotFound) {
			t.Fatalf("ServiceEndpoint() error = %v, want non-not-found error", err)
		}
	})
}
