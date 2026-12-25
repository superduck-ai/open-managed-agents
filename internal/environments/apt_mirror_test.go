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
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
)

const aptTestUbuntuSources = `## Ubuntu sources
Types: deb
URIs: https://mirrors.aliyun.com/ubuntu/
Suites: noble noble-updates noble-backports noble-security
Components: main universe restricted multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
`

const aptTestThirdPartySources = `types: deb
uris: https://download.docker.com/linux/ubuntu
suites: noble
components: stable
signed-by: /etc/apt/keyrings/docker.asc

Types: deb
URIs: https://ppa.launchpadcontent.net/example/ppa/ubuntu
Suites: noble
Components: main

Types: deb
URIs: http://archive.ubuntu.com/ubuntu/
Suites: noble
Components: main
Signed-By: /etc/apt/keyrings/custom.gpg

Types: deb
URIs: http://archive.ubuntu.com/ubuntu/
Suites: noble
Components: main
Trusted: yes
`

func runAPTMirror(t *testing.T, mirror, dir string) (string, error) {
	t.Helper()
	output, err := exec.Command("/bin/sh", "-c", aptMirrorScript, aptMirrorScriptName, mirror, dir).CombinedOutput()
	return string(output), err
}

func mustRunAPTMirror(t *testing.T, mirror, dir string) {
	t.Helper()
	if output, err := runAPTMirror(t, mirror, dir); err != nil {
		t.Fatalf("apt mirror script failed: %v\n%s", err, output)
	}
}

func TestAPTMirrorFailsOnUnwritableSourcesDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	sources := filepath.Join(dir, "sources.list.d")
	writeTestFile(t, filepath.Join(sources, "ubuntu.sources"), aptTestUbuntuSources)
	if err := os.Chmod(sources, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sources, 0o755) })
	if output, err := runAPTMirror(t, "https://mirrors.example.internal/ubuntu/", dir); err == nil {
		t.Fatalf("script succeeded on unwritable directory:\n%s", output)
	}
	if got := readTestFile(t, filepath.Join(sources, "ubuntu.sources")); got != aptTestUbuntuSources {
		t.Fatalf("ubuntu.sources changed after failure:\n%s", got)
	}
	entries, err := os.ReadDir(sources)
	if err != nil || len(entries) != 1 {
		t.Fatalf("temporary files left behind: %v %v", entries, err)
	}
}

func TestAPTMirrorSkipsSymlinkedSources(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.sources")
	writeTestFile(t, target, aptTestUbuntuSources)
	if err := os.MkdirAll(filepath.Join(dir, "sources.list.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "sources.list.d", "ubuntu.sources")); err != nil {
		t.Fatal(err)
	}
	output, err := runAPTMirror(t, "https://mirrors.example.internal/ubuntu/", dir)
	if err != nil || !strings.Contains(output, "skipping symlinked apt source") {
		t.Fatalf("output = %q, err = %v", output, err)
	}
	if got := readTestFile(t, target); got != aptTestUbuntuSources {
		t.Fatalf("symlink target changed:\n%s", got)
	}
}

func TestAPTMirrorLeavesThirdPartySourcesUnchanged(t *testing.T) {
	dir := t.TempDir()
	third := filepath.Join(dir, "sources.list.d", "third.sources")
	list := filepath.Join(dir, "sources.list.d", "third.list")
	writeTestFile(t, third, aptTestThirdPartySources)
	legacy := "deb https://ppa.launchpadcontent.net/example/ppa/ubuntu noble main\n" +
		"deb [trusted=yes] http://archive.ubuntu.com/ubuntu noble main\n" +
		"deb [signed-by=/etc/apt/keyrings/other.gpg] http://archive.ubuntu.com/ubuntu noble main\n" +
		"deb [signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu noble stable\n" +
		"deb http://archive.ubuntu.com/ubuntu noble partner\n"
	writeTestFile(t, list, legacy)
	mustRunAPTMirror(t, "https://mirrors.example.internal/ubuntu/", dir)
	if got := readTestFile(t, third); got != aptTestThirdPartySources {
		t.Fatalf("third-party deb822 changed:\n%s", got)
	}
	if got := readTestFile(t, list); got != legacy {
		t.Fatalf("third-party list changed:\n%s", got)
	}
}

func TestAPTMirrorRewritesUbuntuStanzasOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sources.list.d", "ubuntu.sources")
	writeTestFile(t, path, aptTestUbuntuSources+`
types: deb deb-src
uris: http://archive.ubuntu.com/ubuntu/
 http://security.ubuntu.com/ubuntu/
# kept comment
suites: noble
components: main
 universe
`+"\n"+aptTestThirdPartySources)
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	mustRunAPTMirror(t, "https://mirrors.example.internal/ubuntu/", dir)
	want := "# oma-apt-mirror\n" + strings.Replace(aptTestUbuntuSources, "https://mirrors.aliyun.com/ubuntu/", "https://mirrors.example.internal/ubuntu/", 1) + `
# oma-apt-mirror
types: deb deb-src
URIs: https://mirrors.example.internal/ubuntu/
# kept comment
suites: noble
components: main
 universe
` + "\n" + aptTestThirdPartySources
	if got := readTestFile(t, path); got != want {
		t.Fatalf("ubuntu.sources =\n%s\nwant\n%s", got, want)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %v, err = %v", info.Mode(), err)
	}
}

func TestAPTMirrorRewritesLegacySourcesList(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sources.list")
	writeTestFile(t, path, "# deb http://archive.ubuntu.com/ubuntu noble main\n"+
		"deb [arch=amd64] http://archive.ubuntu.com/ubuntu/ noble main restricted\n"+
		"deb-src http://cn.archive.ubuntu.com/ubuntu noble main\n"+
		"deb [ signed-by=/usr/share/keyrings/ubuntu-archive-keyring.gpg ] http://ports.ubuntu.com/ubuntu-ports noble-security main universe # trailing\n"+
		"deb https://ppa.launchpadcontent.net/example/ppa/ubuntu noble main\n")
	mustRunAPTMirror(t, "https://mirrors.example.internal/ubuntu/", dir)
	want := "# deb http://archive.ubuntu.com/ubuntu noble main\n" +
		"# oma-apt-mirror\ndeb [arch=amd64] https://mirrors.example.internal/ubuntu/ noble main restricted\n" +
		"# oma-apt-mirror\ndeb-src https://mirrors.example.internal/ubuntu/ noble main\n" +
		"# oma-apt-mirror\ndeb [ signed-by=/usr/share/keyrings/ubuntu-archive-keyring.gpg ] https://mirrors.example.internal/ubuntu/ noble-security main universe # trailing\n" +
		"deb https://ppa.launchpadcontent.net/example/ppa/ubuntu noble main\n"
	if got := readTestFile(t, path); got != want {
		t.Fatalf("sources.list =\n%s\nwant\n%s", got, want)
	}
	comments := "# deb http://archive.ubuntu.com/ubuntu noble main\n"
	writeTestFile(t, path, comments)
	mustRunAPTMirror(t, "https://mirrors.example.internal/ubuntu/", dir)
	if got := readTestFile(t, path); got != comments {
		t.Fatalf("comment-only sources.list changed:\n%s", got)
	}
}

func TestAPTMirrorIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sources.list.d", "ubuntu.sources")
	writeTestFile(t, path, aptTestUbuntuSources)
	mustRunAPTMirror(t, "https://mirrors.example.internal/ubuntu/", dir)
	first := readTestFile(t, path)
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
	mustRunAPTMirror(t, "https://mirrors.example.internal/ubuntu/", dir)
	info, err := os.Stat(path)
	if err != nil || !info.ModTime().Equal(past) || readTestFile(t, path) != first {
		t.Fatalf("second run rewrote the file: %v %v", info.ModTime(), err)
	}
	if strings.Count(first, "# oma-apt-mirror") != 1 {
		t.Fatalf("marker repeated:\n%s", first)
	}
}

func TestAPTMirrorFollowsOwnershipMarkerAcrossMirrors(t *testing.T) {
	dir := t.TempDir()
	sources := filepath.Join(dir, "sources.list.d", "ubuntu.sources")
	list := filepath.Join(dir, "sources.list")
	writeTestFile(t, sources, strings.Replace(aptTestUbuntuSources, "Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg\n", "", 1)+"\n"+aptTestThirdPartySources)
	writeTestFile(t, list, "deb http://archive.ubuntu.com/ubuntu noble main\ndeb https://ppa.launchpadcontent.net/example/ppa/ubuntu noble main\n")
	mustRunAPTMirror(t, "https://artifactory.example.internal/api/deb/ubuntu-a/", dir)
	mustRunAPTMirror(t, "https://nexus.example.internal/repository/ubuntu-b/", dir)
	got := readTestFile(t, sources)
	if !strings.Contains(got, "URIs: https://nexus.example.internal/repository/ubuntu-b/\n") || strings.Contains(got, "ubuntu-a") || !strings.HasSuffix(got, "\n"+aptTestThirdPartySources) {
		t.Fatalf("ubuntu.sources =\n%s", got)
	}
	wantList := "# oma-apt-mirror\ndeb https://nexus.example.internal/repository/ubuntu-b/ noble main\ndeb https://ppa.launchpadcontent.net/example/ppa/ubuntu noble main\n"
	if gotList := readTestFile(t, list); gotList != wantList {
		t.Fatalf("sources.list =\n%s", gotList)
	}
}

func TestAPTMirrorPassesURLAsData(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sources.list.d", "ubuntu.sources")
	writeTestFile(t, path, aptTestUbuntuSources)
	mirror := "https://mirrors.example.internal/a'b;touch&c/"
	command := exec.Command("/bin/sh", "-c", aptMirrorCommand(mirror, dir))
	command.Dir = dir
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("apt mirror command failed: %v\n%s", err, output)
	}
	if got := readTestFile(t, path); !strings.Contains(got, "URIs: "+mirror+"\n") {
		t.Fatalf("ubuntu.sources =\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "c")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("mirror URL was executed: %v", err)
	}
}

func TestAPTMirrorBuildStepDoesNotFailBuild(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	sources := filepath.Join(dir, "sources.list.d")
	writeTestFile(t, filepath.Join(sources, "ubuntu.sources"), aptTestUbuntuSources)
	if err := os.Chmod(sources, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sources, 0o755) })
	argv := aptMirrorBuildCommand("https://mirrors.example.internal/ubuntu/")
	argv[2] = strings.Replace(argv[2], aptSourcesDir, dir, 1)
	output, err := exec.Command(argv[0], argv[1:]...).CombinedOutput()
	if err != nil || !strings.Contains(string(output), "warning: apt mirror was not applied") {
		t.Fatalf("build step output = %q, err = %v", output, err)
	}
}

func TestPackageDockerfileAppliesAPTMirrorBeforeInstalls(t *testing.T) {
	sources := config.EnvironmentPackageConfig{APT: config.APTRegistryConfig{MirrorURL: "https://mirrors.example.internal/ubuntu/"}}
	file := testPackageDockerfile("registry.example.internal/base:stable", &environmentPackages{APT: []string{"jq"}, NPM: []string{"left-pad"}}, sources)
	encoded, err := json.Marshal(aptMirrorBuildCommand(sources.APT.MirrorURL))
	if err != nil {
		t.Fatal(err)
	}
	mirror := strings.Index(file, "RUN "+string(encoded)+"\n")
	install := strings.Index(file, `RUN ["sh","-c","apt-get update`)
	if mirror < 0 || install < mirror || mirror < strings.Index(file, "WORKDIR") {
		t.Fatalf("unexpected Dockerfile:\n%s", file)
	}
	if bare := testPackageDockerfile("registry.example.internal/base:stable", &environmentPackages{}, sources); !strings.Contains(bare, aptMirrorScriptName) {
		t.Fatalf("apt mirror missing without apt packages:\n%s", bare)
	}
	if plain := testPackageDockerfile("registry.example.internal/base:stable", &environmentPackages{APT: []string{"jq"}}, config.EnvironmentPackageConfig{}); strings.Contains(plain, aptMirrorScriptName) {
		t.Fatalf("apt mirror added without configuration:\n%s", plain)
	}
	if persist := packageSourcePersistScript(sources); persist != "" {
		t.Fatalf("apt-only persist script = %q", persist)
	}
}

func TestPersistPackageSourcesWarnsOnAPTMirrorFailureAndContinues(t *testing.T) {
	provider := &rcloneTestProvider{runErrors: []error{errors.New("sandbox unavailable")}}
	recorder := &prebuildLogRecorder{}
	runner := &Runner{provider: provider, logger: slog.New(recorder), cfg: config.Config{EnvironmentPackages: config.EnvironmentPackageConfig{
		APT: config.APTRegistryConfig{MirrorURL: "https://mirrors.example.internal/ubuntu/"},
		NPM: config.NPMRegistryConfig{Registry: "https://packages.example.internal/npm/"},
	}}}
	runner.persistPackageSources(context.Background(), "sbx-1")
	if len(provider.runCommands) != 2 || !strings.Contains(provider.runCommands[0], aptMirrorScriptName) || !strings.Contains(provider.runCommands[1], "https://packages.example.internal/npm/") {
		t.Fatalf("RunCommand calls = %q", provider.runCommands)
	}
	if len(recorder.records) != 1 {
		t.Fatalf("log records = %+v", recorder.records)
	}
	record := recorder.records[0]
	if record.level != slog.LevelWarn || record.message != "persist apt mirror failed" || record.attrs["sandbox_id"] != "sbx-1" {
		t.Fatalf("log record = %+v", record)
	}
	if err, ok := record.attrs["error"].(error); !ok || !strings.Contains(err.Error(), "sandbox unavailable") {
		t.Fatalf("logged error = %v", record.attrs["error"])
	}
}

func TestPersistPackageSourcesRunsAPTMirrorOnly(t *testing.T) {
	provider := &rcloneTestProvider{}
	recorder := &prebuildLogRecorder{}
	runner := &Runner{provider: provider, logger: slog.New(recorder), cfg: config.Config{EnvironmentPackages: config.EnvironmentPackageConfig{
		APT: config.APTRegistryConfig{MirrorURL: "https://mirrors.example.internal/ubuntu/"},
	}}}
	runner.persistPackageSources(context.Background(), "sbx-1")
	if len(provider.runCommands) != 1 || len(recorder.records) != 0 {
		t.Fatalf("RunCommand calls = %q, log records = %+v", provider.runCommands, recorder.records)
	}
	if want := aptMirrorCommand("https://mirrors.example.internal/ubuntu/", aptSourcesDir); provider.runCommands[0] != want {
		t.Fatalf("command = %q, want %q", provider.runCommands[0], want)
	}
}

func TestAPTMirrorLeavesUnmatchedFileWithoutTrailingNewlineUntouched(t *testing.T) {
	dir := t.TempDir()
	third := filepath.Join(dir, "sources.list.d", "third.sources")
	list := filepath.Join(dir, "sources.list.d", "third.list")
	content := strings.TrimSuffix(aptTestThirdPartySources, "\n")
	legacy := "deb https://ppa.launchpadcontent.net/example/ppa/ubuntu noble main"
	writeTestFile(t, third, content)
	writeTestFile(t, list, legacy)
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, path := range []string{third, list} {
		if err := os.Chtimes(path, past, past); err != nil {
			t.Fatal(err)
		}
	}
	mustRunAPTMirror(t, "https://mirrors.example.internal/ubuntu/", dir)
	for path, want := range map[string]string{third: content, list: legacy} {
		info, err := os.Stat(path)
		if err != nil || !info.ModTime().Equal(past) || readTestFile(t, path) != want {
			t.Fatalf("%s rewritten: %v %v\n%q", path, info.ModTime(), err, readTestFile(t, path))
		}
	}
}

func TestPersistPackageSourcesWarnsOnAPTMirrorStderr(t *testing.T) {
	provider := &rcloneTestProvider{runResult: e2bruntime.CommandResult{Stderr: []byte("skipping symlinked apt source: /etc/apt/sources.list.d/ubuntu.sources\n")}}
	recorder := &prebuildLogRecorder{}
	runner := &Runner{provider: provider, logger: slog.New(recorder), cfg: config.Config{EnvironmentPackages: config.EnvironmentPackageConfig{
		APT: config.APTRegistryConfig{MirrorURL: "https://mirrors.example.internal/ubuntu/"},
		NPM: config.NPMRegistryConfig{Registry: "https://packages.example.internal/npm/"},
	}}}
	runner.persistPackageSources(context.Background(), "sbx-1")
	if len(provider.runCommands) != 2 || len(recorder.records) != 1 {
		t.Fatalf("RunCommand calls = %d, log records = %+v", len(provider.runCommands), recorder.records)
	}
	record := recorder.records[0]
	if record.level != slog.LevelWarn || record.message != "persist apt mirror reported warnings" || record.attrs["sandbox_id"] != "sbx-1" ||
		!strings.Contains(record.attrs["stderr"].(string), "skipping symlinked apt source") {
		t.Fatalf("log record = %+v", record)
	}
}
