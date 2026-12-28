package devinit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type StackPorts struct {
	OpenObservePort int   `json:"openobserve_port,omitempty"`
	APIPort         int   `json:"api_port"`
	APIServerPorts  []int `json:"api_server_ports,omitempty"`
	WebPort         int   `json:"web_port"`
	PGPort          int   `json:"pg_port"`
	RedisPort       int   `json:"redis_port"`
	NATSPort        int   `json:"nats_port"`
	NATSPort2       int   `json:"nats_port_2"`
	NATSPort3       int   `json:"nats_port_3"`
	MinIOPort       int   `json:"minio_port"`
	E2BPort         int   `json:"e2b_port"`
}

const (
	pgPortScanBase     = 45432
	redisPortScanBase  = 46379
	natsPortScanBase   = 44222
	minioPortScanBase  = 49000
	e2bPortScanBase    = 43099
	caddyHealthPath    = "/.oma-lb-healthz"
	stackStartTimeout  = 90 * time.Second
	stackHealthTimeout = 2 * time.Second
)

var stackServices = []string{"postgres", "redis", "nats", "nats-2", "nats-3", "minio"}

func EnsureStack(ctx context.Context, repoRoot string, binding EnvBinding, previous *StackPorts) (StackPorts, error) {
	unlock, err := lockStack(binding)
	if err != nil {
		return StackPorts{}, err
	}
	defer unlock()
	if err := checkStackOwnership(ctx, binding); err != nil {
		return StackPorts{}, err
	}
	spec, err := LoadSpec(binding.InitFile)
	if err != nil {
		return StackPorts{}, err
	}
	ports, err := reconcileStackWithSpec(ctx, repoRoot, binding, previous, spec)
	if err == nil && spec.LocalOpenObserve {
		ports.OpenObservePort, err = ensureLocalOpenObserve(ctx, repoRoot, binding)
	}

	if previous != nil && previous.WebPort != 0 {
		ports.WebPort = previous.WebPort
	}
	return ports, err
}

func reconcileStack(ctx context.Context, repoRoot string, binding EnvBinding, previous *StackPorts) (StackPorts, error) {
	return reconcileStackWithSpec(ctx, repoRoot, binding, previous, Spec{})
}

func reconcileStackWithSpec(ctx context.Context, repoRoot string, binding EnvBinding, previous *StackPorts, spec Spec) (StackPorts, error) {
	if adopted, ok := adoptStackPorts(ctx, repoRoot, binding); ok {
		mergePreviousAPIPorts(&adopted, previous)
		if healthy, err := stackHealthy(ctx, repoRoot, binding, adopted); err == nil && healthy {
			if err := ensureAPIServerPorts(binding, &adopted); err != nil {
				return StackPorts{}, err
			}
			return refreshHealthyStackWithSpec(ctx, repoRoot, binding, adopted, spec)
		}
		previous = &adopted
	} else if previous != nil {
		candidate := *previous
		candidate.APIServerPorts = clonePorts(previous.APIServerPorts)
		if healthy, err := stackHealthy(ctx, repoRoot, binding, candidate); err == nil && healthy {
			if err := ensureAPIServerPorts(binding, &candidate); err != nil {
				return StackPorts{}, err
			}
			return refreshHealthyStackWithSpec(ctx, repoRoot, binding, candidate, spec)
		}
	}
	var lastErr error
	for attempt := 0; attempt < stackReconcileAttempts; attempt++ {
		ports := StackPorts{}
		if previous != nil {
			ports = *previous
			ports.APIServerPorts = clonePorts(previous.APIServerPorts)
		}
		if ports.APIPort != 0 && caddyHealthy(ctx, ports.APIPort) != nil && !loopbackPortFree(ports.APIPort) {
			ports.APIPort = 0
		}
		if err := fillStackPorts(binding, &ports); err != nil {
			return StackPorts{}, err
		}
		if err := writeStackFilesForSpec(ctx, repoRoot, binding, ports, spec); err != nil {
			return StackPorts{}, err
		}
		command := composeCommand(ctx, repoRoot, binding, "up", "--detach")
		output, err := command.CombinedOutput()
		if err != nil {
			lastErr = fmt.Errorf("compose up for %s: %s: %w", binding.Name, strings.TrimSpace(string(output)), err)
		} else if err := awaitStack(ctx, repoRoot, binding, ports); err == nil {
			if err := syncManagerArtifactForSpec(ctx, repoRoot, binding, spec); err != nil {
				return StackPorts{}, err
			}
			return ports, nil
		} else {
			lastErr = err
		}
		probeFreshStackPorts(&ports)
		previous = &ports
	}
	return StackPorts{}, lastErr
}

func mergePreviousAPIPorts(target *StackPorts, previous *StackPorts) {
	if previous == nil {
		return
	}
	if previous.APIPort != 0 {
		target.APIPort = previous.APIPort
	}
	if len(previous.APIServerPorts) > 0 {
		target.APIServerPorts = clonePorts(previous.APIServerPorts)
	}
}

func clonePorts(ports []int) []int {
	if len(ports) == 0 {
		return nil
	}
	cloned := make([]int, len(ports))
	copy(cloned, ports)
	return cloned
}

const stackReconcileAttempts = 3

func portScanOffset(binding EnvBinding) int {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(binding.EnvID))
	return int(hash.Sum32() % 200)
}

func fillStackPorts(binding EnvBinding, ports *StackPorts) error {
	offset := portScanOffset(binding)
	var err error
	if ports.PGPort == 0 {
		if ports.PGPort, err = ProbeFreePort(pgPortScanBase + offset); err != nil {
			return err
		}
	}
	if ports.RedisPort == 0 {
		if ports.RedisPort, err = ProbeFreePort(redisPortScanBase + offset); err != nil {
			return err
		}
	}
	if ports.NATSPort == 0 {
		if ports.NATSPort, err = ProbeFreePort(natsPortScanBase + offset); err != nil {
			return err
		}
	}
	if ports.NATSPort2 == 0 {
		if ports.NATSPort2, err = ProbeFreePort(ports.NATSPort + 1); err != nil {
			return err
		}
	}
	if ports.NATSPort3 == 0 {
		if ports.NATSPort3, err = ProbeFreePort(ports.NATSPort2 + 1); err != nil {
			return err
		}
	}
	if ports.MinIOPort == 0 {
		if ports.MinIOPort, err = ProbeFreePort(minioPortScanBase + offset); err != nil {
			return err
		}
	}
	if ports.E2BPort == 0 {
		if ports.E2BPort, err = ProbeFreePort(e2bPortScanBase + offset); err != nil {
			return err
		}
	}
	if ports.APIPort == 0 {
		probed, probeErr := ProbeFreePorts(apiPortScanBase+offset, 1, ports.APIServerPorts...)
		if probeErr != nil {
			return probeErr
		}
		ports.APIPort = probed[0]
	}
	return ensureAPIServerPorts(binding, ports)
}

func ensureAPIServerPorts(binding EnvBinding, ports *StackPorts) error {
	valid := make([]int, 0, ServerReplicaCount)
	seen := map[int]bool{ports.APIPort: ports.APIPort > 0}
	for _, port := range ports.APIServerPorts {
		if port > 0 && !seen[port] {
			valid = append(valid, port)
			seen[port] = true
		}
	}
	if len(valid) >= ServerReplicaCount {
		ports.APIServerPorts = valid[:ServerReplicaCount]
		return nil
	}
	exclude := append([]int{ports.APIPort}, valid...)
	missing := ServerReplicaCount - len(valid)
	probed, err := ProbeFreePorts(apiServerPortScanBase+portScanOffset(binding), missing, exclude...)
	if err != nil {
		return err
	}
	ports.APIServerPorts = append(valid, probed...)
	return nil
}

func probeFreshStackPorts(ports *StackPorts) {
	ports.PGPort = 0
	ports.RedisPort = 0
	ports.NATSPort = 0
	ports.NATSPort2 = 0
	ports.NATSPort3 = 0
	ports.MinIOPort = 0
	ports.E2BPort = 0
	ports.APIPort = 0
}

// TeardownStack removes the per-environment stack including data volumes.
func TeardownStack(ctx context.Context, repoRoot string, binding EnvBinding) error {
	unlock, err := lockStack(binding)
	if err != nil {
		return err
	}
	defer unlock()
	if err := checkStackOwnership(ctx, binding); err != nil {
		return err
	}
	command := teardownCommand(ctx, repoRoot, binding)
	output, err := command.CombinedOutput()
	if err != nil && !strings.Contains(string(output), "no such project") {
		return fmt.Errorf("compose down for %s: %s: %w", binding.Name, strings.TrimSpace(string(output)), err)
	}
	return checkStackRemoved(ctx, binding)
}

func composeProjectName(binding EnvBinding) string {
	return "oma-" + binding.Name
}

func composeCommand(ctx context.Context, repoRoot string, binding EnvBinding, args ...string) *exec.Cmd {
	full := append([]string{
		"compose", "-p", composeProjectName(binding),
		"--project-directory", repoRoot,
		"-f", "deploy/docker-compose/dev-env.yaml",
		"--env-file", filepath.Join(".run", "generated", "stack.env"),
	}, args...)
	command := exec.CommandContext(ctx, "docker", full...)
	command.Dir = repoRoot
	return command
}

func writeStackFiles(ctx context.Context, repoRoot string, binding EnvBinding, ports StackPorts) error {
	return writeStackFilesForSpec(ctx, repoRoot, binding, ports, Spec{})
}

func writeStackFilesForSpec(ctx context.Context, repoRoot string, binding EnvBinding, ports StackPorts, spec Spec) error {
	images, err := loadImagesConfig()
	if err != nil {
		return err
	}
	stateDir := generatedDir(repoRoot)
	caddyDir := filepath.Join(stateDir, "caddy")
	if err := os.MkdirAll(caddyDir, 0o700); err != nil {
		return err
	}
	envFile := fmt.Sprintf(`OMA_PG_PORT=%d
OMA_REDIS_PORT=%d
OMA_NATS_PORT=%d
OMA_NATS_PORT_2=%d
OMA_NATS_PORT_3=%d
OMA_MINIO_PORT=%d
OMA_E2B_PORT=%d
OMA_E2B_LOCAL_IMAGE=%s
OMA_ENVD_BIN_DIR=%s
OMA_E2B_CONFIG=%s
OMA_CADDY_CONFIG_DIR=%s
OMA_WORKTREE=%s
OMA_ENV_NAME=%s
OMA_ENV_ID=%s
`, ports.PGPort, ports.RedisPort, ports.NATSPort, ports.NATSPort2, ports.NATSPort3, ports.MinIOPort, ports.E2BPort, images.reference("e2b-local"),
		filepath.Join(repoRoot, "envd-bin"),
		filepath.Join(stateDir, "e2b-local.yaml"),
		caddyDir,
		repoRoot, binding.Name, binding.EnvID)
	if err := os.WriteFile(filepath.Join(stateDir, "stack.env"), []byte(envFile), 0o600); err != nil {
		return err
	}
	if err := renderCaddyConfig(caddyDir, ports); err != nil {
		return err
	}
	return renderE2BConfigForSpec(ctx, repoRoot, binding.Name, ports.E2BPort, spec)
}

func renderCaddyConfig(caddyDir string, ports StackPorts) error {
	content := renderCaddyConfigContent(ports)
	return os.WriteFile(filepath.Join(caddyDir, "Caddyfile"), []byte(content), 0o600)
}

func renderCaddyConfigContent(ports StackPorts) string {
	targets := make([]string, 0, len(ports.APIServerPorts))
	for _, port := range ports.APIServerPorts {
		if port > 0 {
			targets = append(targets, "127.0.0.1:"+strconv.Itoa(port))
		}
	}
	if len(targets) == 0 {
		fallback := ports.APIPort
		if fallback <= 0 {
			fallback = apiServerPortScanBase
		}
		targets = append(targets, "127.0.0.1:"+strconv.Itoa(fallback))
	}
	return fmt.Sprintf(`{
	admin unix//tmp/oma-caddy.sock
	auto_https off
}

:%d {
	@oma_lb_health path %s
	respond @oma_lb_health 200

	reverse_proxy %s {
		lb_policy round_robin
		lb_try_duration 3s
		lb_try_interval 100ms
		fail_duration 5s
		max_fails 1
		flush_interval -1
		header_up Host {http.request.host}
		transport http {
			keepalive off
		}
	}
}
`, ports.APIPort, caddyHealthPath, strings.Join(targets, " "))
}

const (
	managerArtifactReadOnlyTarget = "/opt/env-runner-ro"
	managerArtifactStampFile      = "manager-volume.sha256"
)

func renderE2BConfigForSpec(ctx context.Context, repoRoot, name string, e2bPort int, spec Spec) error {
	if spec.E2BBackend == "sandboxd" {
		vmIP, err := resolveSandboxdVMIP(ctx, spec.SandboxdVM)
		if err != nil {
			return err
		}
		rendered := renderE2BSandboxdConfig(e2bPort, vmIP)
		return os.WriteFile(filepath.Join(generatedDir(repoRoot), "e2b-local.yaml"), []byte(rendered), 0o600)
	}
	template, err := os.ReadFile(filepath.Join(repoRoot, "deploy", "docker-compose", "e2b-local.yaml"))
	if err != nil {
		return err
	}
	base, err := loadBaseConfig(repoRoot)
	if err != nil {
		return err
	}
	command := exec.CommandContext(ctx, "docker", "image", "inspect", base.E2B.Template, "--format", "{{.Architecture}}")
	output, err := command.Output()
	if err != nil {
		return fmt.Errorf("inspect sandbox image %s; build or pull it before dev-init: %w", base.E2B.Template, err)
	}
	architecture := strings.TrimSpace(string(output))
	if architecture != "amd64" && architecture != "arm64" {
		return fmt.Errorf("unsupported sandbox image architecture %q", architecture)
	}
	rendered := renderE2BConfigTemplate(string(template), name, e2bPort, architecture)
	if base.EnvironmentRunner.ManagerArtifact.Path != "" {
		rendered = appendManagerExtraMount(rendered, name)
	}
	return os.WriteFile(filepath.Join(generatedDir(repoRoot), "e2b-local.yaml"), []byte(rendered), 0o600)
}

func envdVolumeName(name string) string {
	return "oma-" + name + "-envdbin"
}

func managerVolumeName(name string) string {
	return "oma-" + name + "-managerbin"
}

func appendManagerExtraMount(rendered, name string) string {
	base := strings.TrimRight(rendered, "\n")
	if base != "" {
		base += "\n"
	}
	return base + fmt.Sprintf("  extra_mounts:\n    - volume: %q\n      target: %q\n      read_only: true\n", managerVolumeName(name), managerArtifactReadOnlyTarget)
}

func syncManagerArtifactForSpec(ctx context.Context, repoRoot string, binding EnvBinding, spec Spec) error {
	if spec.E2BBackend == "sandboxd" {
		return syncManagerArtifactSandboxd(ctx, repoRoot, spec.SandboxdVM)
	}
	return syncManagerArtifactVolume(ctx, repoRoot, binding)
}

func syncManagerArtifactVolume(ctx context.Context, repoRoot string, binding EnvBinding) error {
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
	volumeName := managerVolumeName(binding.Name)
	stampPath := filepath.Join(generatedDir(repoRoot), managerArtifactStampFile)
	wantStamp := volumeName + ":" + sha + "\n"
	volumeExists := exec.CommandContext(ctx, "docker", "volume", "inspect", volumeName).Run() == nil
	if volumeExists {
		if stamp, readErr := os.ReadFile(stampPath); readErr == nil && string(stamp) == wantStamp {
			return nil
		}
	} else {
		output, upErr := composeCommand(ctx, repoRoot, binding, "up", "--detach", "init-envd").CombinedOutput()
		if upErr != nil {
			return fmt.Errorf("prepare manager artifact volume %s: %s: %w", volumeName, strings.TrimSpace(string(output)), upErr)
		}
	}
	images, err := loadImagesConfig()
	if err != nil {
		return err
	}
	copyCmd := exec.CommandContext(
		ctx,
		"docker", "run", "--rm", "--entrypoint", "sh",
		"-v", artifactPath+":/src/environment-manager:ro",
		"-v", volumeName+":/dst",
		images.reference("e2b-local"),
		"-ec",
		`mkdir -p "/dst/$1" && cp /src/environment-manager "/dst/$1/environment-manager.tmp" && chmod 0755 "/dst/$1/environment-manager.tmp" && mv -f "/dst/$1/environment-manager.tmp" "/dst/$1/environment-manager"`,
		"_",
		sha,
	)
	if output, err := copyCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("populate manager artifact volume %s: %s: %w", volumeName, strings.TrimSpace(string(output)), err)
	}
	return os.WriteFile(stampPath, []byte(wantStamp), 0o600)
}

func hashFileSHA256(filePath string) (string, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func renderE2BConfigTemplate(template, name string, e2bPort int, architecture string) string {
	volumeLine := fmt.Sprintf("envd_volume: %q\n  envd_binary: %q", envdVolumeName(name), "envd-linux-"+architecture)
	rendered := strings.ReplaceAll(template, `envd_binary: "__ENVD_BIN_DIR__/envd-linux-amd64"`, volumeLine)
	rendered = strings.ReplaceAll(rendered, "envd_binary: __ENVD_BIN_DIR__/envd-linux-amd64", volumeLine)
	rendered = strings.ReplaceAll(rendered, "__ENVD_BIN_DIR__/envd-linux-amd64", "envd-linux-"+architecture)
	rendered = strings.ReplaceAll(rendered, "envd-linux-amd64", "envd-linux-"+architecture)
	rendered = strings.ReplaceAll(rendered, `addr: "0.0.0.0:3099"`, fmt.Sprintf(`addr: "0.0.0.0:%d"`, e2bPort))
	return strings.ReplaceAll(rendered, `container_name_prefix: "e2b-envd-"`, fmt.Sprintf(`container_name_prefix: "e2b-envd-%s-"`, name))
}

func awaitStack(ctx context.Context, repoRoot string, binding EnvBinding, ports StackPorts) error {
	deadline := time.Now().Add(stackStartTimeout)
	for time.Now().Before(deadline) {
		healthy, err := stackHealthy(ctx, repoRoot, binding, ports)
		if err == nil && healthy {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("stack %s did not become healthy within %s", composeProjectName(binding), stackStartTimeout)
}

func servicePortBindings(ctx context.Context, repoRoot string, binding EnvBinding) (map[string]map[int]int, int, bool) {
	ps := exec.CommandContext(ctx, "docker", "compose", "-p", composeProjectName(binding), "ps", "-aq")
	ps.Dir = repoRoot
	output, err := ps.Output()
	if err != nil || strings.TrimSpace(string(output)) == "" {
		return nil, 0, false
	}
	bindings := map[string]map[int]int{}
	for _, containerID := range strings.Fields(string(output)) {
		inspect := exec.CommandContext(ctx, "docker", "inspect", "-f",
			`{{json .Config.Labels}}{{"\n"}}{{json .HostConfig.NetworkMode}}{{"\n"}}{{json .NetworkSettings.Ports}}`, containerID)
		raw, err := inspect.Output()
		if err != nil {
			continue
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) != 3 {
			continue
		}
		var labels map[string]string
		if err := jsonUnmarshalLine(lines[0], &labels); err != nil {
			continue
		}
		service := labels["com.docker.compose.service"]
		if service == "" {
			continue
		}
		ports := map[int]int{}
		if lines[1] != `"host"` {
			var published map[string][]struct {
				HostPort string
			}
			if err := jsonUnmarshalLine(lines[2], &published); err == nil {
				for containerPort, hosts := range published {
					if len(hosts) == 0 {
						continue
					}
					var container, host int
					if _, err := fmt.Sscanf(containerPort, "%d/tcp", &container); err != nil {
						continue
					}
					if _, err := fmt.Sscanf(hosts[0].HostPort, "%d", &host); err != nil {
						continue
					}
					ports[container] = host
				}
			}
		}
		bindings[service] = ports
	}
	e2bPort, _ := renderedE2BPort(repoRoot)
	return bindings, e2bPort, true
}

func jsonUnmarshalLine(line string, target any) error {
	return json.Unmarshal([]byte(line), target)
}

func renderedE2BPort(repoRoot string) (int, bool) {
	data, err := os.ReadFile(filepath.Join(generatedDir(repoRoot), "e2b-local.yaml"))
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "addr:") {
			continue
		}
		var port int
		if _, err := fmt.Sscanf(line, `addr: "0.0.0.0:%d"`, &port); err == nil {
			return port, true
		}
	}
	return 0, false
}

func renderedCaddyPort(repoRoot string) (int, bool) {
	data, err := os.ReadFile(filepath.Join(generatedDir(repoRoot), "caddy", "Caddyfile"))
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, ":") || !strings.HasSuffix(line, "{") {
			continue
		}
		var port int
		if _, err := fmt.Sscanf(line, ":%d {", &port); err == nil && port > 0 {
			return port, true
		}
	}
	return 0, false
}

func adoptStackPorts(ctx context.Context, repoRoot string, binding EnvBinding) (StackPorts, bool) {
	bindings, e2bPort, _ := servicePortBindings(ctx, repoRoot, binding)
	if len(bindings) == 0 {
		return StackPorts{}, false
	}
	caddyPort, _ := renderedCaddyPort(repoRoot)
	ports := StackPorts{E2BPort: e2bPort, APIPort: caddyPort}
	ports.PGPort = bindings["postgres"][5432]
	ports.RedisPort = bindings["redis"][6379]
	ports.NATSPort = bindings["nats"][4222]
	ports.NATSPort2 = bindings["nats-2"][4222]
	ports.NATSPort3 = bindings["nats-3"][4222]
	ports.MinIOPort = bindings["minio"][9000]
	if ports.PGPort == 0 || ports.RedisPort == 0 || ports.NATSPort == 0 || ports.NATSPort2 == 0 || ports.NATSPort3 == 0 || ports.MinIOPort == 0 || ports.E2BPort == 0 {
		return StackPorts{}, false
	}
	return ports, true
}

func composeServiceState(ctx context.Context, repoRoot string, binding EnvBinding, service string) (string, error) {
	ps := exec.CommandContext(ctx, "docker", "compose", "-p", composeProjectName(binding), "ps", "-q", service)
	ps.Dir = repoRoot
	containerID, err := ps.Output()
	if err != nil || strings.TrimSpace(string(containerID)) == "" {
		return "", fmt.Errorf("stack %s service %s not present", binding.Name, service)
	}
	inspect := exec.CommandContext(ctx, "docker", "inspect", "-f", "{{.State.Status}}", strings.TrimSpace(string(containerID)))
	status, err := inspect.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(status)), nil
}

func composeServiceHealth(ctx context.Context, repoRoot string, binding EnvBinding, service string) (string, error) {
	ps := exec.CommandContext(ctx, "docker", "compose", "-p", composeProjectName(binding), "ps", "-q", service)
	ps.Dir = repoRoot
	containerID, err := ps.Output()
	if err != nil || strings.TrimSpace(string(containerID)) == "" {
		return "", fmt.Errorf("stack %s service %s not running", binding.Name, service)
	}
	inspect := exec.CommandContext(ctx, "docker", "inspect", "-f", "{{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}}", strings.TrimSpace(string(containerID)))
	status, err := inspect.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(status)), nil
}

func stackHealthy(ctx context.Context, repoRoot string, binding EnvBinding, ports StackPorts) (bool, error) {
	for _, service := range stackServices {
		status, err := composeServiceHealth(ctx, repoRoot, binding, service)
		if err != nil || status != "healthy" {
			return false, err
		}
	}
	e2bStatus, err := composeServiceState(ctx, repoRoot, binding, "e2b-local")
	if err != nil || !e2bServiceReusable(ctx, e2bStatus, ports.E2BPort) {
		return false, err
	}
	caddyStatus, err := composeServiceState(ctx, repoRoot, binding, "caddy")
	if err != nil || caddyStatus != "running" {
		return false, err
	}
	return caddyHealthy(ctx, ports.APIPort) == nil, nil
}

func e2bServiceReusable(ctx context.Context, state string, port int) bool {
	if state == "paused" {
		return port > 0
	}
	return state == "running" && e2bHealthy(ctx, port) == nil
}

func e2bHealthy(ctx context.Context, port int) error {
	return httpEndpointHealthy(ctx, port, "/health", "e2b")
}

func caddyHealthy(ctx context.Context, port int) error {
	return httpEndpointHealthy(ctx, port, caddyHealthPath, "caddy")
}

func httpEndpointHealthy(ctx context.Context, port int, path string, label string) error {
	if port == 0 {
		return fmt.Errorf("%s port is zero", label)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: stackHealthTimeout}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, response.Body)
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("%s health on :%d returned %d", label, port, response.StatusCode)
	}
	return nil
}

func readOptionalFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	return data, err
}

func restoreOptionalFile(path string, data []byte) error {
	if data == nil {
		err := os.Remove(path)
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func refreshHealthyStack(ctx context.Context, repoRoot string, binding EnvBinding, ports StackPorts) (StackPorts, error) {
	return refreshHealthyStackWithSpec(ctx, repoRoot, binding, ports, Spec{})
}

func refreshHealthyStackWithSpec(ctx context.Context, repoRoot string, binding EnvBinding, ports StackPorts, spec Spec) (StackPorts, error) {
	stateDir := generatedDir(repoRoot)
	e2bPath := filepath.Join(stateDir, "e2b-local.yaml")
	previousE2B, err := os.ReadFile(e2bPath)
	if err != nil {
		return StackPorts{}, err
	}
	envPath := filepath.Join(stateDir, "stack.env")
	previousEnv, err := readOptionalFile(envPath)
	if err != nil {
		return StackPorts{}, err
	}
	caddyPath := filepath.Join(stateDir, "caddy", "Caddyfile")
	previousCaddy, err := readOptionalFile(caddyPath)
	if err != nil {
		return StackPorts{}, err
	}
	if err := writeStackFilesForSpec(ctx, repoRoot, binding, ports, spec); err != nil {
		return StackPorts{}, err
	}
	currentE2B, err := os.ReadFile(e2bPath)
	if err != nil {
		return StackPorts{}, err
	}
	currentEnv, err := os.ReadFile(envPath)
	if err != nil {
		return StackPorts{}, err
	}
	currentCaddy, err := os.ReadFile(caddyPath)
	if err != nil {
		return StackPorts{}, err
	}
	envChanged := string(previousEnv) != string(currentEnv)
	e2bChanged := envChanged || string(previousE2B) != string(currentE2B)
	caddyChanged := envChanged || string(previousCaddy) != string(currentCaddy)
	if !e2bChanged && !caddyChanged {
		if err := syncManagerArtifactForSpec(ctx, repoRoot, binding, spec); err != nil {
			return StackPorts{}, err
		}
		return ports, nil
	}
	if err := refreshStackServices(ctx, repoRoot, binding, ports, envChanged, e2bChanged, caddyChanged); err != nil {
		return StackPorts{}, errors.Join(
			err,
			os.WriteFile(e2bPath, previousE2B, 0o600),
			restoreOptionalFile(envPath, previousEnv),
			restoreOptionalFile(caddyPath, previousCaddy),
		)
	}
	if err := syncManagerArtifactForSpec(ctx, repoRoot, binding, spec); err != nil {
		return StackPorts{}, err
	}
	return ports, nil
}

func refreshStackServices(ctx context.Context, repoRoot string, binding EnvBinding, ports StackPorts, envChanged, e2bChanged, caddyChanged bool) error {
	if e2bChanged {
		e2bStatus, statusErr := composeServiceState(ctx, repoRoot, binding, "e2b-local")
		if statusErr != nil || e2bStatus != "paused" {
			output, err := composeCommand(ctx, repoRoot, binding, "up", "--detach", "--force-recreate", "e2b-local").CombinedOutput()
			if err != nil {
				return fmt.Errorf("refresh e2b-local config: %s: %w", strings.TrimSpace(string(output)), err)
			}
		}
	}
	if caddyChanged {
		reloaded := false
		if !envChanged {
			if err := composeCommand(ctx, repoRoot, binding, "exec", "-T", "caddy", "caddy", "reload", "--config", "/etc/oma-caddy/Caddyfile", "--adapter", "caddyfile").Run(); err == nil {
				reloaded = true
			}
		}
		if !reloaded {
			output, err := composeCommand(ctx, repoRoot, binding, "up", "--detach", "--force-recreate", "caddy").CombinedOutput()
			if err != nil {
				return fmt.Errorf("refresh caddy config: %s: %w", strings.TrimSpace(string(output)), err)
			}
		}
	}
	return awaitStack(ctx, repoRoot, binding, ports)
}
