package environments

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
)

func TestPackageSourcePersistScriptEmptyWithoutSources(t *testing.T) {
	if script := packageSourcePersistScript(config.EnvironmentPackageConfig{}); script != "" {
		t.Fatalf("script = %q", script)
	}
}

func TestPackageSourcePersistScriptRewritesManagerConfigIdempotently(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is required to rewrite pip.conf")
	}
	dir, err := filepath.Abs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	npmrc := filepath.Join(dir, "npmrc")
	pipConf := filepath.Join(dir, "pip.conf")
	cargoHome := filepath.Join(dir, "cargo")
	writeTestFile(t, npmrc, "registry=https://registry.npmmirror.com\ncache=/tmp/npm\n")
	writeTestFile(t, pipConf, "[global]\nindex-url = https://mirrors.aliyun.com/pypi/simple/\n\n[install]\nno-compile = true\n")
	script := packageSourcePersistScript(config.EnvironmentPackageConfig{
		NPM: config.NPMRegistryConfig{
			Registry:         "https://packages.example.internal/npm/",
			ScopedRegistries: map[string]string{"@example": "https://packages.example.internal/npm-private/"},
		},
		PIP:   config.PIPRegistryConfig{IndexURL: "https://packages.example.internal/pypi/simple/"},
		Cargo: config.CargoRegistryConfig{Registries: map[string]string{"example": "https://packages.example.internal/cargo/index/"}},
	})
	runPersistScriptTwice(t, script, dir, "NPM_CONFIG_USERCONFIG="+npmrc, "PIP_CONFIG_FILE="+pipConf, "CARGO_HOME="+cargoHome)

	npm := readTestFile(t, npmrc)
	if strings.Count(npm, "# >>> oma package sources >>>") != 1 || !strings.Contains(npm, "cache=/tmp/npm") ||
		!strings.HasSuffix(npm, "registry=\"https://packages.example.internal/npm/\"\n@example:registry=\"https://packages.example.internal/npm-private/\"\n# <<< oma package sources <<<\n") {
		t.Fatalf("npmrc =\n%s", npm)
	}
	pip := readTestFile(t, pipConf)
	if !strings.Contains(pip, "index-url = https://packages.example.internal/pypi/simple/") || strings.Contains(pip, "aliyun") || !strings.Contains(pip, "no-compile = true") {
		t.Fatalf("pip.conf =\n%s", pip)
	}
	cargo := readTestFile(t, filepath.Join(cargoHome, "config.toml"))
	if strings.Count(cargo, "[registries.example]") != 1 {
		t.Fatalf("cargo config =\n%s", cargo)
	}
	if _, err := exec.LookPath("npm"); err == nil {
		writeTestFile(t, filepath.Join(dir, "package.json"), "{\"name\":\"fixture\",\"version\":\"1.0.0\"}\n")
		for key, want := range map[string]string{"registry": "https://packages.example.internal/npm/", "@example:registry": "https://packages.example.internal/npm-private/"} {
			command := exec.Command("npm", "config", "get", key)
			command.Dir = dir
			command.Env = append(os.Environ(), "NPM_CONFIG_USERCONFIG="+npmrc, "npm_config_userconfig="+npmrc)
			output, err := command.Output()
			if err != nil || strings.TrimSpace(string(output)) != want {
				t.Fatalf("npm config get %s = %q, %v", key, output, err)
			}
		}
	}
}

func TestTemplateDockerfilePersistsSourcesBeforeInitScript(t *testing.T) {
	spec := &environmentBuildSpec{Packages: &environmentPackages{NPM: []string{"left-pad"}}, InitScript: "make"}
	file := templateDockerfile("registry.example.com/base:1", "nonce", spec, config.EnvironmentPackageConfig{PIP: config.PIPRegistryConfig{IndexURL: "https://packages.example.internal/pypi/simple/"}})
	npm := strings.Index(file, `RUN ["npm"`)
	persist := strings.Index(file, `RUN ["sh","-c","set -eu`)
	script := strings.Index(file, `RUN ["bash","-eo","pipefail","-c","[ ! -f /etc/profile.d/zz-oma-package-sources.sh ] || . /etc/profile.d/zz-oma-package-sources.sh\nmake"]`)
	if npm < 0 || persist < npm || script < persist {
		t.Fatalf("unexpected Dockerfile:\n%s", file)
	}
	plain := templateDockerfile("registry.example.com/base:1", "nonce", spec, config.EnvironmentPackageConfig{})
	if strings.Contains(plain, `RUN ["sh","-c"`) || strings.Contains(plain, "zz-oma-package-sources") || !strings.HasSuffix(plain, `RUN ["bash","-eo","pipefail","-c","make"]`+"\n") {
		t.Fatalf("persist step or profile added without configured sources:\n%s", plain)
	}
	if bare := templateDockerfile("registry.example.com/base:1", "nonce", &environmentBuildSpec{Packages: spec.Packages}, config.EnvironmentPackageConfig{PIP: config.PIPRegistryConfig{IndexURL: "https://packages.example.internal/pypi/simple/"}}); strings.Contains(bare, `RUN ["bash"`) {
		t.Fatalf("init script layer added without init_script:\n%s", bare)
	}
}

func TestTemplateInitScriptLoadsPackageSourceProfile(t *testing.T) {
	dir := t.TempDir()
	profile := filepath.Join(dir, "zz-oma-package-sources.sh")
	file := templateDockerfile("registry.example.com/base:1", "nonce", &environmentBuildSpec{InitScript: `printf '%s' "$UV_DEFAULT_INDEX" > "$OUT"`}, config.EnvironmentPackageConfig{PIP: config.PIPRegistryConfig{IndexURL: "https://packages.example.internal/pypi/simple/"}})
	line := file[strings.LastIndex(file, `RUN ["bash"`)+len("RUN "):]
	var argv []string
	if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &argv); err != nil {
		t.Fatal(err)
	}
	argv[len(argv)-1] = strings.ReplaceAll(argv[len(argv)-1], packageSourceProfile, profile)
	for _, tc := range []struct {
		name    string
		profile string
		want    string
	}{
		{name: "missing profile keeps image value", want: "https://mirrors.aliyun.com/pypi/simple/"},
		{name: "profile overrides image value", profile: "export UV_DEFAULT_INDEX='https://packages.example.internal/pypi/simple/'\n", want: "https://packages.example.internal/pypi/simple/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.profile != "" {
				writeTestFile(t, profile, tc.profile)
			}
			out := filepath.Join(dir, "out")
			command := exec.Command(argv[0], argv[1:]...)
			command.Env = append(os.Environ(), "UV_DEFAULT_INDEX=https://mirrors.aliyun.com/pypi/simple/", "OUT="+out)
			if output, err := command.CombinedOutput(); err != nil {
				t.Fatalf("init script failed: %v\n%s", err, output)
			}
			if got := readTestFile(t, out); got != tc.want {
				t.Fatalf("UV_DEFAULT_INDEX = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPersistPackageSourcesWarnsWithoutFailingSandbox(t *testing.T) {
	sources := config.EnvironmentPackageConfig{NPM: config.NPMRegistryConfig{Registry: "https://packages.example.internal/npm/"}}
	for _, tc := range []struct {
		name     string
		provider *rcloneTestProvider
		wantErr  string
	}{
		{name: "command error", provider: &rcloneTestProvider{runErrors: []error{errors.New("sandbox unavailable")}}, wantErr: "sandbox unavailable"},
		{name: "non-zero exit", provider: &rcloneTestProvider{runResult: e2bruntime.CommandResult{ExitCode: 3}}, wantErr: "exit code 3"},
		{name: "non-zero exit with stderr", provider: &rcloneTestProvider{runResult: e2bruntime.CommandResult{ExitCode: 3, Stderr: []byte("npm not found\n")}}, wantErr: "exit code 3: npm not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &prebuildLogRecorder{}
			runner := &Runner{provider: tc.provider, cfg: config.Config{EnvironmentPackages: sources}, logger: slog.New(recorder)}
			runner.persistPackageSources(context.Background(), "sbx-1")
			if len(tc.provider.runCommands) != 1 {
				t.Fatalf("RunCommand calls = %d, want 1", len(tc.provider.runCommands))
			}
			if len(recorder.records) != 1 {
				t.Fatalf("log records = %+v", recorder.records)
			}
			record := recorder.records[0]
			if record.level != slog.LevelWarn || record.message != "persist package sources failed" || record.attrs["sandbox_id"] != "sbx-1" {
				t.Fatalf("log record = %+v", record)
			}
			if err, ok := record.attrs["error"].(error); !ok || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("logged error = %v, want %q", record.attrs["error"], tc.wantErr)
			}
		})
	}
}

func TestPersistPackageSourcesSkipsWithoutConfiguredSources(t *testing.T) {
	provider := &rcloneTestProvider{}
	runner := &Runner{provider: provider, logger: slog.New(&prebuildLogRecorder{})}
	runner.persistPackageSources(context.Background(), "sbx-1")
	if len(provider.runCommands) != 0 {
		t.Fatalf("RunCommand calls = %d, want 0", len(provider.runCommands))
	}
}

func TestPersistPackageSourcesWritesCurrentConfiguration(t *testing.T) {
	provider := &rcloneTestProvider{}
	recorder := &prebuildLogRecorder{}
	runner := &Runner{provider: provider, logger: slog.New(recorder), cfg: config.Config{EnvironmentPackages: config.EnvironmentPackageConfig{
		NPM: config.NPMRegistryConfig{Registry: "https://packages.example.internal/npm/"},
		PIP: config.PIPRegistryConfig{IndexURL: "https://packages.example.internal/pypi/simple/"},
	}}}
	runner.persistPackageSources(context.Background(), "sbx-1")
	if len(provider.runCommands) != 1 || len(recorder.records) != 0 {
		t.Fatalf("RunCommand calls = %d, log records = %+v", len(provider.runCommands), recorder.records)
	}
	command := provider.runCommands[0]
	for _, want := range []string{"https://packages.example.internal/npm/", "https://packages.example.internal/pypi/simple/"} {
		if !strings.Contains(command, want) {
			t.Fatalf("persist command does not contain %q:\n%s", want, command)
		}
	}
}

func runPersistScriptTwice(t *testing.T, script, dir string, env ...string) []string {
	t.Helper()
	script = strings.ReplaceAll(script, " /etc/", " "+dir+"/etc/")
	var snapshots []string
	for range 2 {
		command := exec.Command("sh", "-c", script)
		command.Env = append(append(os.Environ(), "HOME="+dir), env...)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("persist script failed: %v\n%s", err, output)
		}
		snapshots = append(snapshots, snapshotTestTree(t, dir))
	}
	if snapshots[0] != snapshots[1] {
		t.Fatalf("second run changed files:\n%s\n---\n%s", snapshots[0], snapshots[1])
	}
	return snapshots
}

func snapshotTestTree(t *testing.T, dir string) string {
	t.Helper()
	var snapshot strings.Builder
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		snapshot.WriteString(path + "\n" + readTestFile(t, path) + "\n")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot.String()
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
