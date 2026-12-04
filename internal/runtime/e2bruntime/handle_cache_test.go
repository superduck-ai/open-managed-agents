package e2bruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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
