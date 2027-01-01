package environments

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/config"
)

const (
	aptTrustTestPEM      = "-----BEGIN CERTIFICATE-----\nPROXY'CA\n-----END CERTIFICATE-----"
	aptTrustTestRotated  = "-----BEGIN CERTIFICATE-----\nROTATED\n-----END CERTIFICATE-----"
	aptTrustTestSystemCA = "SYSTEM-CA\n"
)

type aptTrustFixture struct {
	paths  aptCATrustPaths
	conf   string
	bundle string
}

func newAptTrustFixture(t *testing.T) aptTrustFixture {
	t.Helper()
	root := t.TempDir()
	confDir := filepath.Join(root, "apt.conf.d")
	if err := os.Mkdir(confDir, 0o755); err != nil {
		t.Fatal(err)
	}
	systemBundle := filepath.Join(root, "ca-certificates.crt")
	if err := os.WriteFile(systemBundle, []byte(aptTrustTestSystemCA), 0o644); err != nil {
		t.Fatal(err)
	}
	bundleDir := filepath.Join(root, "oma-upstream-proxy")
	return aptTrustFixture{
		paths: aptCATrustPaths{
			confDir:         confDir,
			bundleDir:       bundleDir,
			systemCABundle:  systemBundle,
			logPath:         filepath.Join(root, "apt-ca.log"),
			shellExecutable: "/bin/sh",
		},
		conf:   filepath.Join(confDir, "zz-oma-upstream-proxy-ca"),
		bundle: filepath.Join(bundleDir, "ca-bundle.crt"),
	}
}

func (f aptTrustFixture) run(t *testing.T, pem string) {
	t.Helper()
	script := "set -eu\n" + aptCATrustCommand([]byte(pem), f.paths) + "\necho reached\n"
	output, err := exec.Command("bash", "-c", script).CombinedOutput()
	if err != nil || strings.TrimSpace(string(output)) != "reached" {
		t.Fatalf("startup script did not continue after apt step: err=%v output=%q", err, output)
	}
}

func (f aptTrustFixture) log(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(f.paths.logPath)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

func assertAptTrustAbsent(t *testing.T, filePath string) {
	t.Helper()
	if _, err := os.Lstat(filePath); !os.IsNotExist(err) {
		t.Fatalf("%s exists, want absent (err=%v)", filePath, err)
	}
}

func assertAptTrustNoTemporaryFiles(t *testing.T, directories ...string) {
	t.Helper()
	for _, directory := range directories {
		entries, err := os.ReadDir(directory)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".") {
				t.Fatalf("temporary file %s left in %s", entry.Name(), directory)
			}
		}
	}
}

func assertAptTrustWarning(t *testing.T, f aptTrustFixture, want string) {
	t.Helper()
	log := f.log(t)
	if !strings.Contains(log, "warning: apt upstream proxy CA trust not configured") || !strings.Contains(log, want) {
		t.Fatalf("apt step log = %q, want warning containing %q", log, want)
	}
}

func assertAptTrustConfigured(t *testing.T, f aptTrustFixture, pem string) {
	t.Helper()
	bundle, err := os.ReadFile(f.bundle)
	if err != nil {
		t.Fatal(err)
	}
	if want := aptTrustTestSystemCA + "\n" + pem + "\n"; string(bundle) != want {
		t.Fatalf("bundle = %q, want %q", bundle, want)
	}
	conf, err := os.ReadFile(f.conf)
	if err != nil {
		t.Fatal(err)
	}
	if want := "Acquire::https::CaInfo \"" + f.bundle + "\";\n"; string(conf) != want {
		t.Fatalf("conf = %q, want %q", conf, want)
	}
	for filePath, mode := range map[string]os.FileMode{f.paths.bundleDir: 0o755, f.bundle: 0o644, f.conf: 0o644} {
		info, err := os.Stat(filePath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != mode {
			t.Fatalf("%s mode = %v, want %v", filePath, info.Mode().Perm(), mode)
		}
	}
	assertAptTrustNoTemporaryFiles(t, f.paths.confDir, f.paths.bundleDir)
}

func TestAptCATrustMissingSystemBundleLeavesNoConfig(t *testing.T) {
	t.Parallel()
	f := newAptTrustFixture(t)
	if err := os.Remove(f.paths.systemCABundle); err != nil {
		t.Fatal(err)
	}
	f.run(t, aptTrustTestPEM)
	assertAptTrustAbsent(t, f.conf)
	assertAptTrustAbsent(t, f.bundle)
	assertAptTrustNoTemporaryFiles(t, f.paths.confDir, f.paths.bundleDir)
	assertAptTrustWarning(t, f, "system CA bundle missing or empty")
}

func TestAptCATrustFailedUpdateKeepsPreviousValidConfig(t *testing.T) {
	t.Parallel()
	f := newAptTrustFixture(t)
	f.run(t, aptTrustTestPEM)
	if err := os.WriteFile(f.paths.systemCABundle, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	f.run(t, aptTrustTestRotated)
	if err := os.WriteFile(f.paths.systemCABundle, []byte(aptTrustTestSystemCA), 0o644); err != nil {
		t.Fatal(err)
	}
	assertAptTrustConfigured(t, f, aptTrustTestPEM)
	assertAptTrustWarning(t, f, "system CA bundle missing or empty")
}

func TestAptCATrustFailedUpdateRemovesDanglingConfig(t *testing.T) {
	t.Parallel()
	f := newAptTrustFixture(t)
	if err := os.WriteFile(f.conf, []byte("Acquire::https::CaInfo \"stale\";\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.paths.systemCABundle); err != nil {
		t.Fatal(err)
	}
	f.run(t, aptTrustTestPEM)
	assertAptTrustAbsent(t, f.conf)
}

func TestAptCATrustUnwritableBundleParentLeavesNoConfig(t *testing.T) {
	t.Parallel()
	f := newAptTrustFixture(t)
	blocker := filepath.Join(filepath.Dir(f.paths.bundleDir), "blocker")
	if err := os.WriteFile(blocker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	f.paths.bundleDir = filepath.Join(blocker, "oma-upstream-proxy")
	f.bundle = filepath.Join(f.paths.bundleDir, "ca-bundle.crt")
	f.run(t, aptTrustTestPEM)
	assertAptTrustAbsent(t, f.conf)
	assertAptTrustNoTemporaryFiles(t, f.paths.confDir)
	assertAptTrustWarning(t, f, "exit")
}

func TestAptCATrustRefusesSymlinkedBundleDirectory(t *testing.T) {
	t.Parallel()
	f := newAptTrustFixture(t)
	target := filepath.Join(filepath.Dir(f.paths.bundleDir), "elsewhere")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, f.paths.bundleDir); err != nil {
		t.Fatal(err)
	}
	f.run(t, aptTrustTestPEM)
	assertAptTrustAbsent(t, f.conf)
	assertAptTrustAbsent(t, filepath.Join(target, "ca-bundle.crt"))
	assertAptTrustWarning(t, f, "refusing unsafe CA bundle directory")
}

func TestAptCATrustRefusesSymlinkedConfDirectory(t *testing.T) {
	t.Parallel()
	f := newAptTrustFixture(t)
	target := f.paths.confDir + ".real"
	if err := os.Rename(f.paths.confDir, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, f.paths.confDir); err != nil {
		t.Fatal(err)
	}
	f.run(t, aptTrustTestPEM)
	assertAptTrustAbsent(t, filepath.Join(target, "zz-oma-upstream-proxy-ca"))
	assertAptTrustAbsent(t, f.bundle)
	assertAptTrustWarning(t, f, "refusing unsafe apt config directory")
}

func TestAptCATrustUnwritableLogStillConfiguresAndContinues(t *testing.T) {
	t.Parallel()
	f := newAptTrustFixture(t)
	f.paths.logPath = filepath.Join(f.paths.systemCABundle, "apt-ca.log")
	f.run(t, aptTrustTestPEM)
	assertAptTrustConfigured(t, f, aptTrustTestPEM)
}

func TestAptCATrustUnwritableLogWithFailureStillContinues(t *testing.T) {
	t.Parallel()
	f := newAptTrustFixture(t)
	f.paths.logPath = filepath.Join(f.paths.systemCABundle, "apt-ca.log")
	f.paths.systemCABundle += ".missing"
	f.run(t, aptTrustTestPEM)
	assertAptTrustAbsent(t, f.conf)
}

func TestAptCATrustSkipsImagesWithoutApt(t *testing.T) {
	t.Parallel()
	f := newAptTrustFixture(t)
	if err := os.Remove(f.paths.confDir); err != nil {
		t.Fatal(err)
	}
	f.run(t, aptTrustTestPEM)
	assertAptTrustAbsent(t, f.paths.confDir)
	assertAptTrustAbsent(t, f.paths.bundleDir)
	if log := f.log(t); log != "" {
		t.Fatalf("apt step log = %q, want empty", log)
	}
}

func TestAptCATrustDisabledRemovesPreviousConfig(t *testing.T) {
	t.Parallel()
	f := newAptTrustFixture(t)
	f.run(t, aptTrustTestPEM)
	f.run(t, "")
	assertAptTrustAbsent(t, f.conf)
	assertAptTrustAbsent(t, f.paths.bundleDir)
	if log := f.log(t); log != "" {
		t.Fatalf("apt step log = %q, want empty", log)
	}
}

func TestAptCATrustWritesAndRotatesConfig(t *testing.T) {
	t.Parallel()
	f := newAptTrustFixture(t)
	f.run(t, aptTrustTestPEM)
	assertAptTrustConfigured(t, f, aptTrustTestPEM)
	f.run(t, aptTrustTestRotated)
	assertAptTrustConfigured(t, f, aptTrustTestRotated)
	if log := f.log(t); log != "" {
		t.Fatalf("apt step log = %q, want empty", log)
	}
}

func TestEnvironmentManagerShellCommandRunsAptStepBeforeManager(t *testing.T) {
	t.Parallel()
	for name, pem := range map[string][]byte{"disabled": nil, "enabled": []byte(aptTrustTestPEM)} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			command := environmentManagerShellCommand("cse_apt", config.Config{}, pem, false)
			aptStep := aptCATrustCommand(pem, productionAptCATrustPaths("/tmp/claude-code-sessions/cse_apt"))
			aptIndex := strings.Index(command, aptStep)
			execIndex := strings.Index(command, "\nexec ")
			if aptIndex < 0 || execIndex < 0 || aptIndex > execIndex {
				t.Fatalf("apt step must run before exec:\n%s", command)
			}
			for _, want := range []string{
				"/bin/sh -c ",
				shellQuote(string(pem)) + " '/etc/apt/apt.conf.d' '/etc/apt/oma-upstream-proxy' '/etc/ssl/certs/ca-certificates.crt' '/tmp/claude-code-sessions/cse_apt/apt-ca.log' </dev/null >/dev/null 2>&1 || true",
			} {
				if !strings.Contains(aptStep, want) {
					t.Fatalf("apt step missing %q:\n%s", want, aptStep)
				}
			}
		})
	}
}
