package devinit

import (
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	ServerReplicaCount    = 3
	apiPortScanBase       = 40000
	apiServerPortScanBase = 40300
	webPortScanBase       = 61000
	portScanLimit         = 200
)

type Layout struct {
	Name     string
	EnvID    string
	RepoRoot string

	APIRoute     string
	WebRoute     string
	WebPublicURL string

	RunDir          string
	StateDir        string
	SecretsDir      string
	CaddyDir        string
	CaddyConfig     string
	BindingFile     string
	GeneratedConfig string
	StateFile       string
	CredentialsFile string
}

func NewLayout(binding EnvBinding, repoRoot string) (Layout, error) {
	if strings.TrimSpace(binding.Name) == "" || strings.TrimSpace(binding.EnvID) == "" {
		return Layout{}, fmt.Errorf("binding name and env_id are required")
	}

	apiRoute := "oma-" + binding.Name + "-api"
	webRoute := "oma-" + binding.Name + "-web"
	stateDir := generatedDir(repoRoot)
	caddyDir := filepath.Join(stateDir, "caddy")
	return Layout{
		Name:            binding.Name,
		EnvID:           binding.EnvID,
		RepoRoot:        repoRoot,
		APIRoute:        apiRoute,
		WebRoute:        webRoute,
		WebPublicURL:    "http://" + webRoute + ".localhost",
		RunDir:          filepath.Join(repoRoot, ".run"),
		StateDir:        stateDir,
		SecretsDir:      filepath.Join(stateDir, "secrets"),
		CaddyDir:        caddyDir,
		CaddyConfig:     filepath.Join(caddyDir, "Caddyfile"),
		BindingFile:     filepath.Join(repoRoot, ".run", "env.json"),
		GeneratedConfig: filepath.Join(stateDir, "config.yaml"),
		StateFile:       filepath.Join(stateDir, "state.json"),
		CredentialsFile: filepath.Join(stateDir, "credentials.json"),
	}, nil
}

func (l Layout) ServerConfigPath(instance int) string {
	return filepath.Join(l.StateDir, fmt.Sprintf("config.server-%d.yaml", instance))
}

func ProbeFreePort(base int) (int, error) {
	ports, err := ProbeFreePorts(base, 1)
	if err != nil {
		return 0, err
	}
	return ports[0], nil
}

func ProbeFreePorts(base, count int, exclude ...int) ([]int, error) {
	if count < 1 {
		return nil, nil
	}
	skipped := make(map[int]bool, len(exclude))
	for _, port := range exclude {
		if port > 0 {
			skipped[port] = true
		}
	}
	listeners := make([]net.Listener, 0, count)
	defer func() {
		for _, listener := range listeners {
			_ = listener.Close()
		}
	}()
	ports := make([]int, 0, count)
	for offset := 0; offset <= portScanLimit && len(ports) < count; offset++ {
		port := base + offset
		if skipped[port] {
			continue
		}
		listener, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
		if err == nil {
			listeners = append(listeners, listener)
			ports = append(ports, port)
			skipped[port] = true
		}
	}
	if len(ports) < count {
		return nil, fmt.Errorf("no free loopback port between %d and %d", base, base+portScanLimit)
	}
	return ports, nil
}

func loopbackPortFree(port int) bool {
	if port < 1 {
		return false
	}
	listener, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		return false
	}
	_ = listener.Close()
	return true
}

// redisURLWithPort points the generated config at the per-environment Redis
// container, keeping the base URL scheme, credentials and options.
func redisURLWithPort(rawURL string, port int) (string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "redis" && parsed.Scheme != "rediss") {
		return "", fmt.Errorf("redis.url must be a valid Redis URL: %q", rawURL)
	}
	parsed.Host = parsed.Hostname() + ":" + strconv.Itoa(port)
	parsed.Path = ""
	return parsed.String(), nil
}
