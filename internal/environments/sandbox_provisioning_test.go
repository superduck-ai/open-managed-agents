package environments

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestBrainSandboxManagerStartsEmbeddedMCP(t *testing.T) {
	cfg := config.Config{CodeSession: config.CodeSessionConfig{SandboxAPIBaseURL: "http://sandbox.example"}}
	cfg.EnvironmentRunner.AgentMode = "brain"
	launch, err := brainSandboxManagerCommandWithOptions("cse_test", "/workspace/project", cfg, map[string]string{
		"APP_ID": "app", "TOKEN": "configured", "CLAUDE_CODE_REMOTE": "false",
	}, map[string]string{"TOKEN": "oma_ph_test"}, "ingress-test", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	shellCommand := environmentManagerShellCommand("cse_test", cfg, nil, false)
	if !strings.Contains(shellCommand, "export ENVRUNNER_SKIP_CLAUDE_CODE=true") ||
		!strings.Contains(shellCommand, "export MCP_ALLOWED_HOSTS=") ||
		!strings.Contains(shellCommand, "'/usr/local/bin/environment-manager' task-run") ||
		strings.Contains(shellCommand, "export SKIP_GIT_CONFIG=true") ||
		strings.Contains(shellCommand, "mcp-server") {
		t.Fatalf("unexpected launch command: %q", shellCommand)
	}
	skipGitShellCommand := environmentManagerShellCommand("cse_test", cfg, nil, true)
	if !strings.Contains(skipGitShellCommand, "export SKIP_GIT_CONFIG=true") {
		t.Fatalf("expected SKIP_GIT_CONFIG=true in launch command: %q", skipGitShellCommand)
	}
	var payload struct {
		Auth           []AuthConfig `json:"auth"`
		StartupContext struct {
			APIBaseURL           string            `json:"api_base_url"`
			UseCodeSessions      bool              `json:"use_code_sessions"`
			SessionID            string            `json:"session_id"`
			EnvironmentVariables map[string]string `json:"environment_variables"`
		} `json:"startup_context"`
		Environment struct {
			Type string `json:"environment_type"`
			CWD  string `json:"cwd"`
		} `json:"environment"`
	}
	if err := json.Unmarshal(launch.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	variables := payload.StartupContext.EnvironmentVariables
	if variables["APP_ID"] != "app" || variables["TOKEN"] != "oma_ph_test" {
		t.Fatal("Brain sandbox lost environment settings or Vault precedence")
	}
	if !payload.StartupContext.UseCodeSessions || payload.StartupContext.SessionID != "cse_test" || payload.StartupContext.EnvironmentVariables["CCR_UPSTREAM_PROXY_ENABLED"] != "1" || payload.StartupContext.EnvironmentVariables["CLAUDE_CODE_REMOTE"] != "true" || len(payload.Auth) != 1 || payload.Auth[0].Token != "ingress-test" {
		t.Fatal("relay startup configuration missing")
	}
	if payload.StartupContext.APIBaseURL != "http://sandbox.example" || payload.Environment.Type != "anthropic" || payload.Environment.CWD != "/workspace/project" {
		t.Fatalf("unexpected manager payload: %+v", payload)
	}
}

func TestBrainSandboxManagerReceivesRepositorySources(t *testing.T) {
	resource := db.SessionResource{ResourceType: "github_repository", GitHubRepository: &db.SessionResourceGitHubRepository{URL: "https://github.com/octocat/Hello-World.git", MountPath: "/workspace/probe", Checkout: &db.SessionResourceGitHubCheckout{Type: "commit", SHA: "7fd1a60b01f91b314f59955a4e4d4e80d8edf11d"}}, SecretPayload: json.RawMessage(`{"must_not_forward":"private-test-material"}`)}
	resolved, err := resolveManagedAgentRuntimeResources([]db.SessionResource{resource})
	if err != nil {
		t.Fatal(err)
	}
	launch, err := brainSandboxManagerCommandWithOptions("cse_owned", resolved.workDir, config.Config{}, nil, nil, "ingress-test", resolved.sources, true)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Startup struct {
			Sources []gitRepositoryRuntimeSource `json:"sources"`
		} `json:"startup_context"`
	}
	if err := json.Unmarshal(launch.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Startup.Sources) != 1 {
		t.Fatal("Brain sandbox startup omitted repository sources")
	}
	source := payload.Startup.Sources[0]
	if source.Type != "git_repository" || source.MountPath != "/workspace/probe" || source.GitInfo.URL != "https://github.com/octocat/Hello-World.git" || source.GitInfo.Ref != "7fd1a60b01f91b314f59955a4e4d4e80d8edf11d" {
		t.Fatal("repository source identity changed")
	}
	if strings.Contains(string(launch.Payload), "private-test-material") {
		t.Fatal("repository secret forwarded to sandbox")
	}
}

func TestBrainUpstreamProxyEnabledGuardsSecurityBoundaries(t *testing.T) {
	unrestricted := json.RawMessage(`{"type":"cloud","networking":{"type":"unrestricted"}}`)
	limited := json.RawMessage(`{"type":"cloud","networking":{"type":"limited","allowed_hosts":["example.com"]}}`)
	malformed := json.RawMessage(`{"type":"cloud","networking":{"type":"unknown"}}`)
	cfg := config.Config{
		EnvironmentRunner: config.EnvironmentRunnerConfig{AgentMode: "brain"},
		CodeSession:       config.CodeSessionConfig{UpstreamProxyDisableSSRFProtection: true},
	}
	if brainUpstreamProxyEnabled(cfg, unrestricted, nil, nil) {
		t.Fatal("expected unrestricted brain sandbox with SSRF disabled and no credentials to skip upstream proxy")
	}
	if !brainUpstreamProxyEnabled(cfg, limited, nil, nil) {
		t.Fatal("limited networking must enable upstream proxy")
	}
	if !brainUpstreamProxyEnabled(cfg, malformed, nil, nil) {
		t.Fatal("malformed networking config must fail closed and enable upstream proxy")
	}
	if !brainUpstreamProxyEnabled(cfg, unrestricted, map[string]string{"KEY": "ph"}, nil) {
		t.Fatal("vault placeholders must enable upstream proxy")
	}
	if !brainUpstreamProxyEnabled(cfg, unrestricted, nil, []json.RawMessage{json.RawMessage(`{}`)}) {
		t.Fatal("repository sources must enable upstream proxy")
	}
	ssrfCfg := cfg
	ssrfCfg.CodeSession.UpstreamProxyDisableSSRFProtection = false
	if !brainUpstreamProxyEnabled(ssrfCfg, unrestricted, nil, nil) {
		t.Fatal("SSRF protection enabled must keep upstream proxy enabled")
	}
}

func TestProvisionSessionSandboxTwoConsecutiveDisappearancesReturnsError(t *testing.T) {
	attempts := 0
	sandbox, renewedAt, err := provisionSessionSandboxWithRetry(2, func() (db.EnvironmentSandbox, time.Time, bool, error) {
		attempts++
		return db.EnvironmentSandbox{}, time.Time{}, true, nil
	})
	if !errors.Is(err, db.ErrInvalidState) {
		t.Fatalf("two consecutive disappearances err = %v, want ErrInvalidState", err)
	}
	if attempts != 2 || sandbox.UUID != "" || !renewedAt.IsZero() {
		t.Fatalf("attempts=%d sandbox=%+v renewedAt=%v", attempts, sandbox, renewedAt)
	}

	providerID := "prov_recovered"
	wantTime := time.Now().UTC()
	attempts = 0
	sandbox, renewedAt, err = provisionSessionSandboxWithRetry(2, func() (db.EnvironmentSandbox, time.Time, bool, error) {
		attempts++
		if attempts == 1 {
			return db.EnvironmentSandbox{}, time.Time{}, true, nil
		}
		return db.EnvironmentSandbox{UUID: "sbx-ok", State: "running", ProviderSandboxID: &providerID}, wantTime, false, nil
	})
	if err != nil || attempts != 2 || sandbox.UUID != "sbx-ok" || !renewedAt.Equal(wantTime) {
		t.Fatalf("recovery after single disappearance = (%+v, %v, %v, attempts=%d)", sandbox, renewedAt, err, attempts)
	}

	fatalErr := errors.New("provider timeout")
	attempts = 0
	_, _, err = provisionSessionSandboxWithRetry(2, func() (db.EnvironmentSandbox, time.Time, bool, error) {
		attempts++
		return db.EnvironmentSandbox{}, time.Time{}, false, fatalErr
	})
	if !errors.Is(err, fatalErr) || attempts != 1 {
		t.Fatalf("fatal error = (%v, attempts=%d), want (%v, 1)", err, attempts, fatalErr)
	}

	attempts = 0
	sandbox, renewedAt, err = provisionSessionSandboxWithRetry(2, func() (db.EnvironmentSandbox, time.Time, bool, error) {
		attempts++
		if attempts == 1 {
			return classifyProvisionedSandboxRenewResult(
				db.EnvironmentSandbox{UUID: "sbx-stopping", State: "running", ProviderSandboxID: &providerID},
				time.Time{},
				db.ErrSandboxNotRunning,
			)
		}
		return classifyProvisionedSandboxRenewResult(
			db.EnvironmentSandbox{UUID: "sbx-replaced", State: "running", ProviderSandboxID: &providerID},
			wantTime,
			nil,
		)
	})
	if err != nil || attempts != 2 || sandbox.UUID != "sbx-replaced" || !renewedAt.Equal(wantTime) {
		t.Fatalf("pause-race replacement = (%+v, %v, %v, attempts=%d)", sandbox, renewedAt, err, attempts)
	}

	attempts = 0
	_, _, err = provisionSessionSandboxWithRetry(2, func() (db.EnvironmentSandbox, time.Time, bool, error) {
		attempts++
		return classifyProvisionedSandboxRenewResult(
			db.EnvironmentSandbox{UUID: "sbx-err", State: "running", ProviderSandboxID: &providerID},
			time.Time{},
			fatalErr,
		)
	})
	if !errors.Is(err, fatalErr) || attempts != 1 {
		t.Fatalf("non-retryable renew error = (%v, attempts=%d), want (%v, 1)", err, attempts, fatalErr)
	}
}

func TestFreshRunningSandboxLeaseSkipsRedundantRenewal(t *testing.T) {
	now := time.Now().UTC()
	ttl := 30 * time.Second
	freshExp := now.Add(25 * time.Second)
	staleExp := now.Add(15 * time.Second)

	timeoutAt, fresh := freshRunningSandboxLease(db.EnvironmentSandbox{
		State: "running", LeaseExpiresAt: &freshExp,
	}, now, ttl)
	if !fresh || !timeoutAt.Equal(freshExp.Add(-ttl)) {
		t.Fatalf("fresh running lease = (%v, %t), want (%v, true)", timeoutAt, fresh, freshExp.Add(-ttl))
	}

	if _, ok := freshRunningSandboxLease(db.EnvironmentSandbox{State: "running", LeaseExpiresAt: &staleExp}, now, ttl); ok {
		t.Fatal("stale running lease must not skip renewal")
	}
	if _, ok := freshRunningSandboxLease(db.EnvironmentSandbox{State: "running", PausePending: true, LeaseExpiresAt: &freshExp}, now, ttl); ok {
		t.Fatal("pause_pending sandbox must not skip renewal")
	}
	if _, ok := freshRunningSandboxLease(db.EnvironmentSandbox{State: "paused", LeaseExpiresAt: &freshExp}, now, ttl); ok {
		t.Fatal("paused sandbox must not skip renewal")
	}
}
