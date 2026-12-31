package environments

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
)

func TestEnvironmentCreateValidatesBodyRegardlessOfBeta(t *testing.T) {
	handler := NewHandler(config.Config{}, nil, nil)
	tests := []struct {
		name   string
		query  string
		header string
	}{
		{name: "omitted"},
		{name: "false", query: "?beta=false"},
		{name: "legacy", query: "?beta=true", header: "managed-agents-2026-04-01"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/"+tt.query, strings.NewReader(`{}`))
			if tt.header != "" {
				request.Header.Set("Anthropic-Beta", tt.header)
			}
			request = request.WithContext(auth.WithPrincipal(request.Context(), auth.Principal{CredentialType: auth.CredentialTypeAPIKey}))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"message":"name is required"`) {
				t.Fatalf("create response = %d %s, want 400 with name validation error", response.Code, response.Body.String())
			}
		})
	}
}

func TestDecodeEnvironmentWorkStopForceRejectsInvalidBodies(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "malformed", body: `{`},
		{name: "non object", body: `[]`},
		{name: "oversized", body: `{"force":"` + strings.Repeat("x", maxEnvironmentBodySize) + `"}`},
		{name: "invalid force", body: `{"force":"yes"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tt.body))

			if _, err := decodeEnvironmentWorkStopForce(httptest.NewRecorder(), request); err == nil {
				t.Fatal("decodeEnvironmentWorkStopForce() error = nil")
			}
		})
	}
}

func TestDecodeEnvironmentWorkStopForcePreservesEmptyBody(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/", nil)

	force, err := decodeEnvironmentWorkStopForce(httptest.NewRecorder(), request)
	if err != nil {
		t.Fatalf("decodeEnvironmentWorkStopForce() error = %v", err)
	}
	if force {
		t.Fatal("decodeEnvironmentWorkStopForce() = true, want false")
	}
}

func TestDecodeEnvironmentWorkStopForceDecodesFirstObject(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"force":true} trailing`))

	force, err := decodeEnvironmentWorkStopForce(httptest.NewRecorder(), request)
	if err != nil {
		t.Fatalf("decodeEnvironmentWorkStopForce() error = %v", err)
	}
	if !force {
		t.Fatal("decodeEnvironmentWorkStopForce() = false, want true")
	}
}

func TestForceStopKillInvalidatesSharedProviderPendingConnect(t *testing.T) {
	var starts atomic.Int32
	var deletes atomic.Int32
	envd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		starts.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer envd.Close()

	connectEntered := make(chan struct{})
	releaseConnect := make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_force/connect":
			close(connectEntered)
			<-releaseConnect
			_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_force","envdURL":%q}`, envd.URL)
		case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/sbx_force":
			deletes.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()

	e2bCfg := config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         api.URL,
		SandboxURL:     api.URL,
		RequestTimeout: 2 * time.Second,
		SandboxTimeout: 20 * time.Second,
	}
	sharedProvider := e2bruntime.NewProvider(e2bCfg)
	handler := NewHandler(config.Config{E2B: e2bCfg}, nil, nil).WithSandboxKiller(sharedProvider)

	done := make(chan error, 1)
	go func() {
		done <- sharedProvider.StartBackgroundCommand(t.Context(), "sbx_force", "echo hi", nil)
	}()
	<-connectEntered

	killDone := make(chan error, 1)
	go func() {
		killDone <- handler.killProviderSandbox(t.Context(), "sbx_force")
	}()
	if err := <-done; err == nil {
		close(releaseConnect)
		t.Fatal("delayed StartBackgroundCommand() succeeded after force-stop Kill on shared provider")
	}
	close(releaseConnect)
	if err := <-killDone; err != nil {
		t.Fatalf("killProviderSandbox() error = %v", err)
	}
	if deletes.Load() != 1 {
		t.Fatalf("DELETE calls = %d, want 1", deletes.Load())
	}
	if starts.Load() != 0 {
		t.Fatalf("envd Start calls after force-stop = %d, want 0", starts.Load())
	}
}
