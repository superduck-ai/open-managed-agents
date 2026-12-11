package e2bruntime

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	e2b "github.com/superduck-ai/e2b-go-sdk"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestCreateWaitsForLocalEnvdReadyAfterTransientConnectionRefused(t *testing.T) {
	var createCalls, connectCalls atomic.Int32
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/sandboxes":
			createCalls.Add(1)
			_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_local_ready","templateID":"base","envdVersion":"0.5.0","envdURL":"http://127.0.0.1:49983"}`)
		case "/sandboxes/sbx_local_ready/connect":
			connectCalls.Add(1)
			_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_local_ready","envdVersion":"0.5.0","envdURL":"http://127.0.0.1:49983"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiServer.Close()

	var probeCalls atomic.Int32
	var sleepCalls atomic.Int32
	provider := NewProvider(config.E2BConfig{
		APIKey:          "e2b_0000000000000000000000000000000000000000",
		APIURL:          apiServer.URL,
		SandboxURL:      apiServer.URL,
		LocalPortLookup: true,
		RequestTimeout:  5 * time.Second,
		SandboxTimeout:  2 * time.Minute,
	})
	provider.localReadyCheck = func(context.Context, *e2b.Sandbox) (bool, error) {
		if probeCalls.Add(1) <= 2 {
			return false, syscall.ECONNREFUSED
		}
		return true, nil
	}
	provider.readySleep = func(context.Context, time.Duration) error {
		sleepCalls.Add(1)
		return nil
	}

	created, err := provider.Create(context.Background(), db.Environment{}, nil, Resolution{
		Template:            "base",
		Timeout:             2 * time.Minute,
		AllowInternetAccess: true,
	})
	if err != nil || created.ID != "sbx_local_ready" {
		t.Fatalf("Create() = (%+v, %v)", created, err)
	}
	if probeCalls.Load() != 3 || sleepCalls.Load() != 2 {
		t.Fatalf("probeCalls=%d sleepCalls=%d, want 3/2", probeCalls.Load(), sleepCalls.Load())
	}
	if _, ok := provider.sandboxHandles.get("sbx_local_ready", provider.currentTime()); !ok {
		t.Fatal("expected sandbox handle to be cached after readiness")
	}
	if createCalls.Load() != 1 || connectCalls.Load() != 0 {
		t.Fatalf("createCalls=%d connectCalls=%d, want 1/0", createCalls.Load(), connectCalls.Load())
	}
}

func TestCreateSkipsLocalEnvdReadyWhenLocalPortLookupDisabled(t *testing.T) {
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/sandboxes" {
			_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_remote","templateID":"base","envdVersion":"0.5.0","envdURL":"http://127.0.0.1:49983"}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer apiServer.Close()

	var probeCalls atomic.Int32
	provider := NewProvider(config.E2BConfig{
		APIKey:          "e2b_0000000000000000000000000000000000000000",
		APIURL:          apiServer.URL,
		SandboxURL:      apiServer.URL,
		LocalPortLookup: false,
		RequestTimeout:  5 * time.Second,
		SandboxTimeout:  2 * time.Minute,
	})
	provider.localReadyCheck = func(context.Context, *e2b.Sandbox) (bool, error) {
		probeCalls.Add(1)
		return false, syscall.ECONNREFUSED
	}

	created, err := provider.Create(context.Background(), db.Environment{}, nil, Resolution{
		Template:            "base",
		Timeout:             2 * time.Minute,
		AllowInternetAccess: true,
	})
	if err != nil || created.ID != "sbx_remote" {
		t.Fatalf("Create() = (%+v, %v)", created, err)
	}
	if probeCalls.Load() != 0 {
		t.Fatalf("probeCalls = %d, want 0 when local_port_lookup is disabled", probeCalls.Load())
	}
}

func TestCreateKillsSandboxWhenLocalEnvdReadinessFails(t *testing.T) {
	sentinelErr := errors.New("unexpected readiness error")

	for _, scenario := range []struct {
		name      string
		setupCtx  func(context.Context) (context.Context, context.CancelFunc)
		checkFunc func(context.Context, *e2b.Sandbox) (bool, error)
		sleepFunc func(context.Context, time.Duration) error
		wantErr   error
	}{
		{
			name: "non retryable error",
			checkFunc: func(context.Context, *e2b.Sandbox) (bool, error) {
				return false, sentinelErr
			},
			wantErr: sentinelErr,
		},
		{
			name: "deadline expires on connection refused",
			setupCtx: func(ctx context.Context) (context.Context, context.CancelFunc) {
				return context.WithTimeout(ctx, 40*time.Millisecond)
			},
			checkFunc: func(context.Context, *e2b.Sandbox) (bool, error) {
				return false, syscall.ECONNREFUSED
			},
			wantErr: context.DeadlineExceeded,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var deleteCalls atomic.Int32
			apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
					_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_fail","templateID":"base","envdVersion":"0.5.0","envdURL":"http://127.0.0.1:49983"}`)
				case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/sbx_fail":
					deleteCalls.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(w, r)
				}
			}))
			defer apiServer.Close()

			provider := NewProvider(config.E2BConfig{
				APIKey:          "e2b_0000000000000000000000000000000000000000",
				APIURL:          apiServer.URL,
				SandboxURL:      apiServer.URL,
				LocalPortLookup: true,
				RequestTimeout:  5 * time.Second,
				SandboxTimeout:  2 * time.Minute,
			})
			provider.localReadyCheck = scenario.checkFunc
			provider.readySleep = scenario.sleepFunc

			ctx := context.Background()
			if scenario.setupCtx != nil {
				var cancel context.CancelFunc
				ctx, cancel = scenario.setupCtx(ctx)
				defer cancel()
			}

			_, err := provider.Create(ctx, db.Environment{}, nil, Resolution{
				Template:            "base",
				Timeout:             2 * time.Minute,
				AllowInternetAccess: true,
			})
			if !errors.Is(err, scenario.wantErr) {
				t.Fatalf("Create() err = %v, want %v", err, scenario.wantErr)
			}
			if deleteCalls.Load() != 1 {
				t.Fatalf("deleteCalls = %d, want 1", deleteCalls.Load())
			}
			if _, ok := provider.sandboxHandles.get("sbx_fail", provider.currentTime()); ok {
				t.Fatal("failed sandbox must not be cached")
			}
		})
	}
}

func TestCreateLocalEnvdReadyWithRealHealthEndpoint(t *testing.T) {
	var healthCalls atomic.Int32
	envdServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			healthCalls.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	}))
	defer envdServer.Close()

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/sandboxes" {
			_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_real_health","templateID":"base","envdVersion":"0.5.0","envdURL":%q}`, envdServer.URL)
			return
		}
		http.NotFound(w, r)
	}))
	defer apiServer.Close()

	provider := NewProvider(config.E2BConfig{
		APIKey:          "e2b_0000000000000000000000000000000000000000",
		APIURL:          apiServer.URL,
		SandboxURL:      apiServer.URL,
		LocalPortLookup: true,
		RequestTimeout:  5 * time.Second,
		SandboxTimeout:  2 * time.Minute,
	})

	created, err := provider.Create(context.Background(), db.Environment{}, nil, Resolution{
		Template:            "base",
		Timeout:             2 * time.Minute,
		AllowInternetAccess: true,
	})
	if err != nil || created.ID != "sbx_real_health" {
		t.Fatalf("Create() = (%+v, %v)", created, err)
	}
	if healthCalls.Load() != 1 {
		t.Fatalf("healthCalls = %d, want 1", healthCalls.Load())
	}
}
