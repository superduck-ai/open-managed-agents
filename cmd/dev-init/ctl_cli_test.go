package main

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestParseControlArgsAcceptsInterspersedFlags(t *testing.T) {
	cases := []struct {
		name         string
		args         []string
		wantResource string
		wantAction   string
		wantInstance int
		wantAll      bool
		wantSession  string
		wantSandbox  string
		wantService  string
		wantSignal   string
		wantJSON     bool
		wantReuse    bool
		wantTimeout  time.Duration
	}{
		{
			name:         "status json",
			args:         []string{"status", "--json", "--worktree=/tmp/wt"},
			wantResource: "status",
			wantAction:   "status",
			wantJSON:     true,
		},
		{
			name:         "server kill positional replica with trailing json",
			args:         []string{"server", "kill", "2", "--json", "--signal", "TERM"},
			wantResource: "server",
			wantAction:   "kill",
			wantInstance: 2,
			wantSignal:   "TERM",
			wantJSON:     true,
		},
		{
			name:         "server restart all reuse build",
			args:         []string{"server", "restart", "all", "--reuse-build", "--timeout", "45s"},
			wantResource: "server",
			wantAction:   "restart",
			wantAll:      true,
			wantReuse:    true,
			wantTimeout:  45 * time.Second,
		},
		{
			name:         "worker kill by session",
			args:         []string{"--json", "worker", "kill", "--session", "sesn_abc123"},
			wantResource: "worker",
			wantAction:   "kill",
			wantSession:  "sesn_abc123",
			wantJSON:     true,
		},
		{
			name:         "tool-worker restart all",
			args:         []string{"tool-worker", "restart", "all", "--reuse-build"},
			wantResource: "tool-worker",
			wantAction:   "restart",
			wantAll:      true,
			wantReuse:    true,
		},
		{
			name:         "sandbox kill positional",
			args:         []string{"sandbox", "kill", "sbx_999", "--container-only"},
			wantResource: "sandbox",
			wantAction:   "kill",
			wantSandbox:  "sbx_999",
		},
		{
			name:         "infra restart service",
			args:         []string{"infra", "restart", "e2b-local", "--json"},
			wantResource: "infra",
			wantAction:   "restart",
			wantService:  "e2b-local",
			wantJSON:     true,
		},
		{
			name:         "sandbox duplicate execute",
			args:         []string{"sandbox", "duplicate-execute", "--session", "sesn_abc", "--call-id", "toolu_1", "--count", "2", "--json"},
			wantResource: "sandbox",
			wantAction:   "duplicate-execute",
			wantSession:  "sesn_abc",
			wantJSON:     true,
		},
		{
			name:         "llm provider upsert",
			args:         []string{"llm-provider", "upsert", "--slug", "mock-chaos", "--base-url", "http://127.0.0.1:9999", "--model", "model-mock", "--json"},
			wantResource: "llm-provider",
			wantAction:   "upsert",
			wantJSON:     true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts, help, err := parseControlArgs(tc.args)
			if err != nil || help {
				t.Fatalf("parseControlArgs(%v) = help=%v, err=%v", tc.args, help, err)
			}
			if opts.Resource != tc.wantResource || opts.Action != tc.wantAction || opts.Instance != tc.wantInstance ||
				opts.All != tc.wantAll || opts.SessionID != tc.wantSession || opts.SandboxID != tc.wantSandbox ||
				opts.Service != tc.wantService || opts.Signal != tc.wantSignal || opts.JSON != tc.wantJSON ||
				opts.ReuseBuild != tc.wantReuse || opts.Timeout != tc.wantTimeout {
				t.Fatalf("unexpected parsed options: %+v", opts)
			}
		})
	}
}

func TestParseControlArgsRejectsInvalidInputs(t *testing.T) {
	invalid := [][]string{
		{"unknown"},
		{"status", "extra"},
		{"server"},
		{"server", "explode", "1"},
		{"server", "kill", "0"},
		{"worker", "kill", "bad"},
		{"sandbox", "destroy", "sbx_1"},
		{"infra", "restart"},
		{"server", "kill", "1", "--unknown-flag"},
		{"server", "kill", "1", "--timeout", "0s"},
		{"server", "kill", "1", "2"},
	}
	for _, args := range invalid {
		if _, _, err := parseControlArgs(args); err == nil {
			t.Fatalf("parseControlArgs(%v) expected error, got nil", args)
		}
	}
}

func TestRunControlHelpPrintsUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"--help"}, {"server", "-h"}} {
		var stdout, stderr bytes.Buffer
		if err := runControl(args, &stdout, &stderr); err != nil {
			t.Fatalf("runControl(%v) error = %v", args, err)
		}
		if !strings.Contains(stdout.String(), "dev-init ctl worker") {
			t.Fatalf("missing usage output: %q", stdout.String())
		}
	}
}
