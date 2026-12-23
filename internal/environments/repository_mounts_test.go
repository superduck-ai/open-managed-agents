package environments

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/gitlease"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
	"github.com/superduck-ai/open-managed-agents/internal/sessionresource"
)

const testGitLease = "git-lease-secret"

type repositoryMountTestProvider struct {
	e2bruntime.Provider
	owner     string
	ready     string
	waitExit  int
	prepare   error
	start     error
	cleanup   error
	commands  []string
	script    string
	startArgs string
}

func (p *repositoryMountTestProvider) RunCommand(_ context.Context, _ string, request e2bruntime.CommandRequest) (e2bruntime.CommandResult, error) {
	p.commands = append(p.commands, request.Command)
	switch {
	case strings.Contains(request.Command, "mkfs.ext4"):
		return e2bruntime.CommandResult{Stdout: []byte(p.owner)}, p.prepare
	case strings.Contains(request.Command, "umount"):
		return e2bruntime.CommandResult{}, p.cleanup
	default:
		return e2bruntime.CommandResult{ExitCode: p.waitExit, Stdout: []byte(p.ready)}, nil
	}
}

func (p *repositoryMountTestProvider) StartBackgroundCommand(_ context.Context, _, command string, stdin []byte) error {
	p.startArgs, p.script = command, string(stdin)
	return p.start
}

func (p *repositoryMountTestProvider) cleaned() bool {
	return len(p.commands) > 0 && strings.Contains(p.commands[len(p.commands)-1], "umount")
}

type testGitLeaseIssuer struct {
	grants []gitlease.Grant
	err    error
}

func (i *testGitLeaseIssuer) Issue(grant gitlease.Grant) (string, error) {
	i.grants = append(i.grants, grant)
	return testGitLease, i.err
}

func testRepository(id, name string, checkout *sessionresource.GitRepositoryCheckout) runtimeRepository {
	return runtimeRepository{ResourceExternalID: id, Spec: sessionresource.GitRepositorySpec{
		URL: "https://github.com/acme/" + name + ".git", MountPath: "/workspace/" + name, Checkout: checkout,
	}}
}

func testRepositoryPreparation() *managedAgentLaunchPreparation {
	return &managedAgentLaunchPreparation{
		Session:       db.Session{ExternalID: "sesn_1"},
		SessionConfig: json.RawMessage(`{"model":"m","max":12345678901234567890,"sources":["original"]}`),
		Repositories: []runtimeRepository{
			testRepository("sesrsc_a", "a", &sessionresource.GitRepositoryCheckout{Type: "branch", Name: "main"}),
			testRepository("sesrsc_b", "b", &sessionresource.GitRepositoryCheckout{Type: "branch", Name: "dev"}),
			testRepository("sesrsc_c", "c", nil),
			testRepository("sesrsc_d", "d", &sessionresource.GitRepositoryCheckout{Type: "commit", SHA: strings.Repeat("a", 64)}),
		},
	}
}

func testRepositoryRunner(provider e2bruntime.Provider, issuer GitLeaseIssuer) *Runner {
	return &Runner{
		provider: provider, gitLeases: issuer, logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		cfg: config.Config{EnvironmentRunner: config.EnvironmentRunnerConfig{RepositoryMounts: config.RepositoryMountsConfig{
			Enabled: true, CtlAddress: "vsock:2:7420", BulkAddress: "vsock:2:7421", Wait: time.Minute,
		}}},
	}
}

func TestRepositoryMountFailuresFallBackToClone(t *testing.T) {
	failure := errors.New("provider failed")
	for name, test := range map[string]struct {
		provider repositoryMountTestProvider
		issuer   testGitLeaseIssuer
	}{
		"lease":           {issuer: testGitLeaseIssuer{err: failure}},
		"prepare":         {provider: repositoryMountTestProvider{prepare: failure}},
		"unknown owner":   {provider: repositoryMountTestProvider{owner: "root"}},
		"start":           {provider: repositoryMountTestProvider{owner: "0 0", start: failure}},
		"process exited":  {provider: repositoryMountTestProvider{owner: "0 0", waitExit: 3}},
		"invalid status":  {provider: repositoryMountTestProvider{owner: "0 0", ready: "{"}},
		"unknown mount":   {provider: repositoryMountTestProvider{owner: "0 0", ready: `{"git":[{"index":9,"status":"mounted"}]}`}},
		"all failed":      {provider: repositoryMountTestProvider{owner: "0 0", ready: `{"git":[{"index":0,"status":"failed"},{"index":1,"status":"failed"},{"index":2,"status":"failed"}]}`}},
		"negative number": {provider: repositoryMountTestProvider{owner: "0 0", ready: `{"git":[{"index":-1,"status":"mounted"}]}`}},
	} {
		t.Run(name, func(t *testing.T) {
			preparation := testRepositoryPreparation()
			runner := testRepositoryRunner(&test.provider, &test.issuer)
			if err := runner.mountSessionRepositories(context.Background(), context.Background(), db.EnvironmentSandbox{}, "sbx", preparation); err != nil {
				t.Fatalf("error = %v", err)
			}
			if !test.provider.cleaned() {
				t.Fatalf("commands = %q, want cleanup last", test.provider.commands)
			}
			if string(preparation.managerSessionConfig()) != string(preparation.SessionConfig) {
				t.Fatalf("manager config = %s", preparation.managerSessionConfig())
			}
		})
	}
}

func TestRepositoryMountCleanupFailureStopsTheLaunch(t *testing.T) {
	provider := &repositoryMountTestProvider{prepare: errors.New("no loop device"), cleanup: errors.New("still mounted")}
	runner := testRepositoryRunner(provider, &testGitLeaseIssuer{})
	err := runner.mountSessionRepositories(context.Background(), context.Background(), db.EnvironmentSandbox{}, "sbx", testRepositoryPreparation())
	if !errors.Is(err, errRepositoryMountCleanup) {
		t.Fatalf("error = %v", err)
	}
}

func TestRepositoryMountStopsWithTheLaunch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	provider := &repositoryMountTestProvider{prepare: context.Canceled}
	runner := testRepositoryRunner(provider, &testGitLeaseIssuer{})
	if err := runner.mountSessionRepositories(ctx, ctx, db.EnvironmentSandbox{}, "sbx", testRepositoryPreparation()); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
	if provider.cleaned() {
		t.Fatal("cleanup ran for a canceled launch")
	}
}

func TestMountSessionRepositories(t *testing.T) {
	provider := &repositoryMountTestProvider{owner: "1000 1001\n", ready: `{"version":1,"complete":false,"git":[
		{"index":0,"status":"mounted"},{"index":1,"status":"failed","code":"timeout"},{"index":2,"status":"mounted"}]}`}
	issuer := &testGitLeaseIssuer{}
	preparation := testRepositoryPreparation()
	original := string(preparation.SessionConfig)
	record := db.EnvironmentSandbox{UUID: "sandbox-uuid", OrganizationUUID: "org", WorkspaceUUID: "workspace"}
	runner := testRepositoryRunner(provider, issuer)
	if err := runner.mountSessionRepositories(context.Background(), context.Background(), record, "sbx", preparation); err != nil {
		t.Fatal(err)
	}
	if provider.cleaned() {
		t.Fatal("mounts were cleaned up")
	}
	wantGrant := gitlease.Grant{
		OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionExternalID: "sesn_1", SandboxUUID: "sandbox-uuid",
		ProviderSandboxID: "sbx", ResourceExternalID: "sesrsc_a", RepositoryURL: "https://github.com/acme/a.git",
	}
	if len(issuer.grants) != 3 || issuer.grants[0] != wantGrant {
		t.Fatalf("grants = %+v", issuer.grants)
	}
	if strings.Contains(provider.startArgs+strings.Join(provider.commands, ""), testGitLease) {
		t.Fatal("lease appears in a command line")
	}

	wantRefs := []string{"main", "refs/heads/dev", "", strings.Repeat("a", 64)}
	for i, raw := range preparation.RuntimeSources {
		var source gitRepositoryRuntimeSource
		if err := json.Unmarshal(raw, &source); err != nil {
			t.Fatal(err)
		}
		if source.GitInfo.Ref != wantRefs[i] || source.MountPath != preparation.Repositories[i].Spec.MountPath {
			t.Errorf("source %d = %+v, want ref %q", i, source, wantRefs[i])
		}
	}
	managerConfig := string(preparation.managerSessionConfig())
	if !strings.Contains(managerConfig, `"max":12345678901234567890`) || !strings.Contains(managerConfig, `"ref":"main"`) {
		t.Errorf("manager config = %s", managerConfig)
	}
	if string(preparation.SessionConfig) != original {
		t.Error("stored session config changed")
	}
}

func TestRepositoryMountScripts(t *testing.T) {
	repositories := []runtimeRepository{
		testRepository("sesrsc_a", "it's", &sessionresource.GitRepositoryCheckout{Type: "branch", Name: "a'$(id)`b"}),
		testRepository("sesrsc_b", "b", nil),
	}
	settings := config.RepositoryMountsConfig{CtlAddress: "vsock:2:7420", BulkAddress: "vsock:2:7421", Wait: 90 * time.Second}
	script, err := repositoryMountStartScript(settings, repositoryMountOwner{uid: 1000, gid: 1001}, repositories, []string{"lease-a", "lease-b"})
	if err != nil {
		t.Fatal(err)
	}
	for name, command := range map[string]string{
		"prepare": repositoryMountPrepareCommand(),
		"start":   string(script),
		"wait":    repositoryMountWaitCommand(time.Second),
		"cleanup": repositoryMountCleanupCommand(repositories),
	} {
		if output, err := exec.Command("sh", "-n", "-c", command).CombinedOutput(); err != nil {
			t.Errorf("%s: %v: %s", name, err, output)
		}
	}
	marker := "printf '%s' "
	line := string(script[bytes.Index(script, []byte(marker))+len(marker):])
	line, _, _ = strings.Cut(line, " > "+shellQuote(repositoryMountConfigPath))
	raw, err := exec.Command("sh", "-c", marker+line).Output()
	if err != nil {
		t.Fatal(err)
	}
	var decoded repositoryMultimountConfig
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	mount := decoded.Mounts[0]
	if mount.GitRef != "refs/heads/a'$(id)`b" || mount.Destination != "/workspace/it's" || mount.UID != 1000 || mount.GID != 1001 {
		t.Errorf("mount = %+v", mount)
	}
	if mount.Gitcas.LeaseEnv != "OMA_GIT_LEASE_0" || mount.Gitcas.Fallback != "fail" || mount.Gitcas.MountWait != "1m30s" {
		t.Errorf("gitcas = %+v", mount.Gitcas)
	}
	if strings.Contains(string(raw), "lease-a") {
		t.Error("lease written to the config file")
	}
}

func TestRunnerMountsRepositoriesOnlyWhenEnabled(t *testing.T) {
	runner := testRepositoryRunner(nil, nil)
	if runner.mountsRepositories(nil) || runner.mountsRepositories(&managedAgentLaunchPreparation{}) {
		t.Error("nothing to mount")
	}
	if !runner.mountsRepositories(testRepositoryPreparation()) {
		t.Error("repositories are not mounted")
	}
	runner.cfg.EnvironmentRunner.RepositoryMounts.Enabled = false
	if runner.mountsRepositories(testRepositoryPreparation()) {
		t.Error("disabled mounts are used")
	}
}
