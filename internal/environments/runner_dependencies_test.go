package environments

import (
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
	skillsapi "github.com/superduck-ai/open-managed-agents/internal/skills"
)

func TestNewRunnerRejectsMissingDependencies(t *testing.T) {
	database := new(db.DB)
	valid := RunnerDependencies{
		DB:              database,
		Provider:        e2bruntime.NewProvider(config.E2BConfig{}),
		CodeSessions:    codesessions.NewServiceWithCredentials(database, new(codesessions.SessionCredentials), nil),
		Skills:          skillsapi.NewRuntimeResolver(database),
		FilestoreTokens: new(filestore.TokenCredentials),
	}
	tests := []struct {
		name   string
		clear  func(*RunnerDependencies)
		wanted string
	}{
		{
			name:   "database",
			clear:  func(deps *RunnerDependencies) { deps.DB = nil },
			wanted: "database is required",
		},
		{
			name:   "provider",
			clear:  func(deps *RunnerDependencies) { deps.Provider = nil },
			wanted: "sandbox provider is required",
		},
		{
			name:   "code sessions",
			clear:  func(deps *RunnerDependencies) { deps.CodeSessions = nil },
			wanted: "code session runtime is required",
		},
		{
			name:   "skills",
			clear:  func(deps *RunnerDependencies) { deps.Skills = nil },
			wanted: "skill resolver is required",
		},
		{
			name:   "filestore tokens",
			clear:  func(deps *RunnerDependencies) { deps.FilestoreTokens = nil },
			wanted: "filestore token issuer is required",
		},
		{
			name: "upstream proxy CA with MITM",
			clear: func(deps *RunnerDependencies) {
				deps.Config.CodeSession.UpstreamProxyMITMEnabled = true
				deps.UpstreamProxyCACertificatePEM = nil
			},
			wanted: "upstream proxy CA certificate is required when MITM is enabled",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			deps := valid
			test.clear(&deps)
			runner, err := NewRunner(deps)
			if err == nil || !strings.Contains(err.Error(), test.wanted) {
				t.Fatalf("NewRunner() error = %v, want containing %q", err, test.wanted)
			}
			if runner != nil {
				t.Fatalf("NewRunner() runner = %#v, want nil", runner)
			}
		})
	}
}

func TestNewRunnerAcceptsCompleteDependencies(t *testing.T) {
	database := new(db.DB)
	runner, err := NewRunner(RunnerDependencies{
		DB:              database,
		Provider:        e2bruntime.NewProvider(config.E2BConfig{}),
		Config:          config.Config{},
		CodeSessions:    codesessions.NewServiceWithCredentials(database, new(codesessions.SessionCredentials), nil),
		Skills:          skillsapi.NewRuntimeResolver(database),
		FilestoreTokens: new(filestore.TokenCredentials),
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}
	if runner == nil {
		t.Fatal("NewRunner() returned nil runner")
	}
}

func TestNewRunnerKeepsUpstreamProxyCAOnlyWithMITM(t *testing.T) {
	database := new(db.DB)
	pem := []byte("TEST-CA-MARKER")
	for _, mitm := range []bool{false, true} {
		cfg := config.Config{}
		cfg.CodeSession.UpstreamProxyMITMEnabled = mitm
		runner, err := NewRunner(RunnerDependencies{
			DB:                            database,
			Provider:                      e2bruntime.NewProvider(config.E2BConfig{}),
			Config:                        cfg,
			CodeSessions:                  codesessions.NewServiceWithCredentials(database, new(codesessions.SessionCredentials), nil),
			Skills:                        skillsapi.NewRuntimeResolver(database),
			FilestoreTokens:               new(filestore.TokenCredentials),
			UpstreamProxyCACertificatePEM: pem,
		})
		if err != nil {
			t.Fatalf("NewRunner(mitm=%v) error = %v", mitm, err)
		}
		if got := string(runner.upstreamProxyCAPEM); (mitm && got != "TEST-CA-MARKER") || (!mitm && got != "") {
			t.Fatalf("NewRunner(mitm=%v) CA = %q", mitm, got)
		}
		command := environmentManagerShellCommand("cse_runner", runner.cfg, runner.upstreamProxyCAPEM, false)
		if strings.Contains(command, "TEST-CA-MARKER") != mitm {
			t.Fatalf("NewRunner(mitm=%v) command CA presence mismatch:\n%s", mitm, command)
		}
	}
}
