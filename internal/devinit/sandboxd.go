package devinit

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"
)

const (
	defaultSandboxdVM           = "e2b-engine"
	sandboxdExtraManagerBaseDir = "/var/lib/e2b-sandboxd/extra/env-runner-ro"
	sandboxdManagerStampFile    = "manager-sandboxd.sha256"
)

func resolveSandboxdVMIP(ctx context.Context, vmName string) (string, error) {
	if strings.TrimSpace(vmName) == "" {
		vmName = defaultSandboxdVM
	}
	out, err := exec.CommandContext(ctx, "orb", "run", "-m", vmName, "sh", "-c", "ip -4 -o addr show eth0 | awk '{print $4}' | cut -d/ -f1").Output()
	if err != nil {
		return "", fmt.Errorf("resolve sandboxd VM %q IP via orb: %w", vmName, err)
	}
	ip := strings.TrimSpace(string(out))
	if ip == "" {
		return "", fmt.Errorf("sandboxd VM %q returned empty eth0 IPv4 address", vmName)
	}
	return ip, nil
}

func renderE2BSandboxdConfig(e2bPort int, vmIP string) string {
	return fmt.Sprintf(`server:
  addr: "0.0.0.0:%d"

traffic:
  advertised_host: "127.0.0.1"
  advertised_probe_addr: "8.8.8.8:80"

runtime:
  type: "sandboxd"

sandboxd:
  endpoint: "http://%s:19090"
  proxy_addr: "%s:19091"
  published_ports: [3001]
  health_timeout_seconds: 30
`, e2bPort, vmIP, vmIP)
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func syncManagerArtifactSandboxd(ctx context.Context, repoRoot, vmName string) error {
	base, err := loadBaseConfig(repoRoot)
	if err != nil {
		return err
	}
	artifactPath := base.EnvironmentRunner.ManagerArtifact.Path
	if artifactPath == "" {
		return nil
	}
	if !filepath.IsAbs(artifactPath) {
		artifactPath = filepath.Join(repoRoot, artifactPath)
	}
	sha, err := hashFileSHA256(artifactPath)
	if err != nil {
		return fmt.Errorf("hash environment manager artifact %s: %w", artifactPath, err)
	}
	if expected := base.EnvironmentRunner.ManagerArtifact.SHA256; expected != "" && sha != expected {
		return fmt.Errorf("environment manager artifact %s sha256 = %s, want %s", artifactPath, sha, expected)
	}
	if strings.TrimSpace(vmName) == "" {
		vmName = defaultSandboxdVM
	}
	stampPath := filepath.Join(generatedDir(repoRoot), sandboxdManagerStampFile)
	wantStamp := vmName + ":" + sha + "\n"
	remoteDir := sandboxdExtraManagerBaseDir + "/" + sha
	remoteBin := remoteDir + "/environment-manager"

	checkScript := fmt.Sprintf("test -x %s && test \"$(sha256sum %s | awk '{print $1}')\" = %s",
		shellSingleQuote(remoteBin), shellSingleQuote(remoteBin), shellSingleQuote(sha))
	if stamp, readErr := os.ReadFile(stampPath); readErr == nil && string(stamp) == wantStamp {
		if exec.CommandContext(ctx, "orb", "run", "-m", vmName, "sudo", "sh", "-c", checkScript).Run() == nil {
			return nil
		}
	} else if exec.CommandContext(ctx, "orb", "run", "-m", vmName, "sudo", "sh", "-c", checkScript).Run() == nil {
		return os.WriteFile(stampPath, []byte(wantStamp), 0o600)
	}

	tmpBin := remoteBin + ".tmp"
	syncScript := fmt.Sprintf("set -eu; mkdir -p %s; cat > %s; chmod 0755 %s; mv -f %s %s",
		shellSingleQuote(remoteDir), shellSingleQuote(tmpBin), shellSingleQuote(tmpBin), shellSingleQuote(tmpBin), shellSingleQuote(remoteBin))
	f, err := os.Open(artifactPath)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd := exec.CommandContext(ctx, "orb", "run", "-m", vmName, "sudo", "sh", "-c", syncScript)
	cmd.Stdin = f
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("sync manager artifact to sandboxd VM %s: %s: %w", vmName, strings.TrimSpace(stderr.String()), err)
	}
	return os.WriteFile(stampPath, []byte(wantStamp), 0o600)
}

func isSandboxdE2BConfig(repoRoot string) bool {
	data, err := os.ReadFile(filepath.Join(generatedDir(repoRoot), "e2b-local.yaml"))
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == `type: "sandboxd"` || trimmed == "type: sandboxd" || trimmed == `type: 'sandboxd'` {
			return true
		}
	}
	return false
}

func resolveSandboxdEndpoint(repoRoot string) string {
	data, err := os.ReadFile(filepath.Join(generatedDir(repoRoot), "e2b-local.yaml"))
	if err != nil {
		return ""
	}
	var parsed struct {
		Sandboxd struct {
			Endpoint string `yaml:"endpoint"`
		} `yaml:"sandboxd"`
	}
	if err := yaml.Unmarshal(data, &parsed); err != nil {
		return ""
	}
	return strings.TrimRight(strings.TrimSpace(parsed.Sandboxd.Endpoint), "/")
}
