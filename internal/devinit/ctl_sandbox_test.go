package devinit

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func newSandboxTestEnv(t *testing.T, gatewayURL, e2bLocalYAML string) controlEnvironment {
	t.Helper()
	root := t.TempDir()
	gen := generatedDir(root)
	if err := os.MkdirAll(gen, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(gen, "config.yaml")
	cfgContent := fmt.Sprintf("e2b:\n  api_key: test-key\n  api_url: %s\n", gatewayURL)
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if e2bLocalYAML != "" {
		if err := os.WriteFile(filepath.Join(gen, "e2b-local.yaml"), []byte(e2bLocalYAML), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return controlEnvironment{
		root:       root,
		bound:      true,
		binding:    EnvBinding{Name: "testenv", EnvID: "env-1"},
		layout:     Layout{RepoRoot: root, APIRoute: "oma-test-api"},
		configPath: cfgPath,
		workerMode: "harness",
	}
}

func TestInspectEnvironmentSandboxesViaAPIUsesV2AndIncludesPaused(t *testing.T) {
	var gotPath, gotKey string
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotKey = r.Header.Get("X-API-Key")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"sandboxID":"sbx-run","state":"running","metadata":{"environment_id":"env_1","work_id":"wrk_1","workspace_id":"ws_1"}},
			{"sandboxID":"sbx-pause","state":"paused","metadata":{"environment_id":"env_2","work_id":"wrk_2","workspace_id":"ws_2"}}
		]`))
	}))
	defer gw.Close()

	env := newSandboxTestEnv(t, gw.URL, "runtime:\n  type: \"sandboxd\"\n")
	sandboxes, err := inspectEnvironmentSandboxesViaAPI(t.Context(), env)
	if err != nil {
		t.Fatalf("inspectEnvironmentSandboxesViaAPI: %v", err)
	}
	if gotPath != "/v2/sandboxes" {
		t.Fatalf("path = %q, want /v2/sandboxes", gotPath)
	}
	if gotKey != "test-key" {
		t.Fatalf("X-API-Key = %q, want test-key", gotKey)
	}
	if len(sandboxes) != 2 {
		t.Fatalf("len(sandboxes) = %d, want 2", len(sandboxes))
	}
	if sandboxes[0].SandboxID != "sbx-pause" || sandboxes[0].State != "paused" || sandboxes[0].EnvironmentID != "env_2" {
		t.Fatalf("unexpected paused sandbox: %+v", sandboxes[0])
	}
	if sandboxes[1].SandboxID != "sbx-run" || sandboxes[1].State != "running" || sandboxes[1].WorkID != "wrk_1" {
		t.Fatalf("unexpected running sandbox: %+v", sandboxes[1])
	}
}

func TestExecuteSandboxActionViaAPIRouting(t *testing.T) {
	var gwCalls, daemonCalls []string
	var daemonSawKey bool
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gwCalls = append(gwCalls, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer gw.Close()

	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		daemonCalls = append(daemonCalls, r.Method+" "+r.URL.Path)
		if r.Header.Get("X-API-Key") != "" {
			daemonSawKey = true
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer daemon.Close()

	sbx := SandboxStatus{SandboxID: "sbx-123"}
	envWithDaemon := newSandboxTestEnv(t, gw.URL, fmt.Sprintf("runtime:\n  type: \"sandboxd\"\nsandboxd:\n  endpoint: \"%s/\"\n", daemon.URL))

	if state, err := executeSandboxActionViaAPI(t.Context(), envWithDaemon, sbx, ControlOptions{Action: "pause"}); err != nil || state != "paused" {
		t.Fatalf("pause with daemon: state=%q err=%v", state, err)
	}
	if state, err := executeSandboxActionViaAPI(t.Context(), envWithDaemon, sbx, ControlOptions{Action: "unpause"}); err != nil || state != "running" {
		t.Fatalf("unpause with daemon: state=%q err=%v", state, err)
	}
	if state, err := executeSandboxActionViaAPI(t.Context(), envWithDaemon, sbx, ControlOptions{Action: "kill"}); err != nil || state != "removed" {
		t.Fatalf("kill with daemon: state=%q err=%v", state, err)
	}

	if daemonSawKey {
		t.Fatal("expected sandboxd direct requests to omit X-API-Key")
	}
	if len(daemonCalls) != 2 || daemonCalls[0] != "POST /sandboxes/sbx-123/pause" || daemonCalls[1] != "POST /sandboxes/sbx-123/resume" {
		t.Fatalf("daemonCalls = %v", daemonCalls)
	}
	if len(gwCalls) != 1 || gwCalls[0] != "DELETE /sandboxes/sbx-123" {
		t.Fatalf("gwCalls = %v", gwCalls)
	}

	gwCalls = nil
	envFallback := newSandboxTestEnv(t, gw.URL, "runtime:\n  type: \"sandboxd\"\n")
	if _, err := executeSandboxActionViaAPI(t.Context(), envFallback, sbx, ControlOptions{Action: "pause"}); err != nil {
		t.Fatalf("pause fallback: %v", err)
	}
	if _, err := executeSandboxActionViaAPI(t.Context(), envFallback, sbx, ControlOptions{Action: "unpause"}); err != nil {
		t.Fatalf("unpause fallback: %v", err)
	}
	if len(gwCalls) != 2 || gwCalls[0] != "POST /sandboxes/sbx-123/pause" || gwCalls[1] != "POST /sandboxes/sbx-123/resume" {
		t.Fatalf("fallback gwCalls = %v", gwCalls)
	}
}

func TestCollectServiceStatusSkipsSandboxInspection(t *testing.T) {
	var hits atomic.Int32
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer gw.Close()

	env := newSandboxTestEnv(t, gw.URL, "runtime:\n  type: \"sandboxd\"\n")
	report, err := collectServiceStatus(t.Context(), env)
	if err != nil {
		t.Fatalf("collectServiceStatus: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("collectServiceStatus hit e2b-local %d times, want 0", hits.Load())
	}
	if len(report.Sandboxes) != 0 {
		t.Fatalf("len(report.Sandboxes) = %d, want 0", len(report.Sandboxes))
	}
	if _, err := collectEnvironmentStatus(t.Context(), env); err != nil {
		t.Fatalf("collectEnvironmentStatus: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("collectEnvironmentStatus hit e2b-local %d times, want 1", hits.Load())
	}
}
