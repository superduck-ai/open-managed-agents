package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/harnesssupervisor"
)

type process struct {
	supervisor *harnesssupervisor.Child
	name       string
	cmd        *exec.Cmd
	done       <-chan struct{}
}

func (p *process) stop() error {
	select {
	case <-p.done:
		return nil
	default:
	}
	err := p.cmd.Process.Kill()
	if err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	select {
	case <-p.done:
		return nil
	case <-time.After(5 * time.Second):
		return fmt.Errorf("cannot stop %s", p.name)
	}
}

type stack struct {
	stormPressureMode           bool
	accepted                    bool
	compaction                  bool
	peerURL                     string
	withPeer                    bool
	webhook                     bool
	sandboxLoss                 bool
	realSandbox                 bool
	providerChaos               bool
	chaosLoad                   bool
	toolLoss                    bool
	responseLoss                bool
	settlement                  bool
	ledger, priced              bool
	loadedInfra                 bool
	netChaos                    bool
	oomMode                     bool
	releaseMode                 bool
	shardedParent               bool
	prebuiltDir                 string
	oomContainer                string
	pgPrimary                   string
	standbyAddr                 string
	services                    map[string]*partitionLink
	links                       map[string]*workerLinks
	pauseClaim                  string
	stormLoad                   bool
	stormSlots                  bool
	traceShutdown               bool
	recoveryOnly                bool
	strategy                    string
	dir, project, endpoint, url string
	children                    map[int]*process
}

func (s *stack) start(ctx context.Context, name string) error {
	bin, args := "oma-server", []string{}
	if name == "tool" {
		bin, args = "oma-tool-worker", []string{"-api-url", s.url, "-worker-id", name, "-state-file", s.dir + "/tool.json"}
	} else if name != "server" && name != "peer" {
		bin = "oma-harness-worker"
		args = []string{"-serve", "-worker-id", name, "-state-file", s.dir + "/" + name + ".json", "-cache-dir", filepath.Join(s.dir, name)}
		if s.strategy == scaleMigrationStrategy {
			args = append(args, "-max-concurrent-deliveries", "4")
		}
	}
	if s.stormPressureMode && bin == "oma-harness-worker" {
		args = append(args, "-timeout", pressureDeliveryTimeout)
	}
	cmd := exec.Command(filepath.Join(s.dir, bin), args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = []string{"BENCH_STRATEGY=" + s.strategy, "PATH=" + os.Getenv("PATH"), "HOME=" + s.dir, "BENCH_ENDPOINT=" + s.endpoint, "CONFIG_FILE=" + s.configPath(name)}
	if s.links[name] != nil {
		cmd.Env = append(cmd.Env, "BENCH_PARTITION=1")
	}
	if s.pauseClaim != "" && bin == "oma-harness-worker" {
		cmd.Env = append(cmd.Env, "BENCH_PAUSE_CLAIM="+s.pauseClaim)
	}
	if s.strategy == "api-only" && bin == "oma-server" {
		cmd.Env = append(cmd.Env, "BENCH_API_SCAN_DIR="+s.dir)
	}
	if bin == "oma-harness-worker" {
		if runtimeExperiment(s.strategy) {
			cmd.Env = append(cmd.Env, "GOMAXPROCS=2")
		}
		if s.oomMode {
			cmd.Env = append(cmd.Env, "GOMEMLIMIT="+oomSurvivorMemoryLimit)
		}
		cmd.Env = append(cmd.Env, "BENCH_READY_DIR="+s.dir)
		if s.stormPressureMode && name == "w3" {
			cmd.Env = append(cmd.Env, "BENCH_STORM_PRESSURE=1")
		}
	}
	if s.traceShutdown && bin == "oma-harness-worker" {
		cmd.Env = append(cmd.Env, "BENCH_SHUTDOWN_DIR="+s.dir)
	}
	log, err := os.OpenFile(filepath.Join(s.dir, name+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd.Stderr, cmd.Stdout = log, log
	claims, err := startObservedChild(cmd, s.strategy == confirmedExit && bin == "oma-harness-worker")
	if err != nil {
		return err
	}
	p := &process{name: name, cmd: cmd, supervisor: claims}
	s.children[cmd.Process.Pid] = p
	if claims != nil {
		p.done = claims.Done()
	} else {
		done := make(chan struct{})
		p.done = done
		go func() { _ = cmd.Wait(); close(done) }()
	}
	if err = os.WriteFile(filepath.Join(s.dir, name+".pid"), []byte(strconv.Itoa(cmd.Process.Pid)), 0600); err != nil {
		return err
	}
	if bin != "oma-server" {
		return nil
	}
	base := s.url
	if name == "peer" {
		base = s.peerURL
	}
	return poll(ctx, 45*time.Second, func() (bool, error) {
		select {
		case <-p.done:
			return false, errors.New("server exited, see server.log")
		default:
		}
		req, err := http.NewRequestWithContext(ctx, "GET", base+"/readyz", nil)
		if err != nil {
			return false, err
		}
		r, err := (&http.Client{Timeout: time.Second}).Do(req)
		if err != nil {
			return false, nil
		}
		r.Body.Close()
		return r.StatusCode == 200, nil
	})
}

func poll(ctx context.Context, limit time.Duration, check func() (bool, error)) error {
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	for {
		if ok, err := check(); ok || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("deadline after %s", limit)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (s *stack) compose(ctx context.Context, args ...string) (string, error) {
	base := []string{"compose", "-p", s.project, "-f", "deploy/docker-compose/harness-bench.yaml"}
	if s.strategy == pgFailoverStrategy {
		base = append(base, "-f", "deploy/docker-compose/harness-bench-pg-ha.yaml")
	}
	cmd := exec.CommandContext(ctx, "docker", append(base, args...)...)
	cmd.Stderr = os.Stderr
	b, err := cmd.Output()
	return strings.TrimSpace(string(b)), err
}

func (s *stack) cleanup() error {
	var err error
	for _, p := range s.children {
		err = errors.Join(err, p.stop())
	}
	if s.shardedParent {
		return os.RemoveAll(s.dir)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if s.oomContainer != "" {
		_, _ = exec.CommandContext(ctx, "docker", "rm", "-f", s.oomContainer).CombinedOutput()
	}
	_, down := s.compose(ctx, "down", "-v", "--timeout", "3")
	if e := errors.Join(err, down); e != nil {
		return e
	}
	return os.RemoveAll(s.dir)
}

func (s *stack) configure(ctx context.Context) error {
	if _, err := s.compose(ctx, "up", "-d", "--wait", "--wait-timeout", "60"); err != nil {
		return err
	}
	if s.strategy == pgFailoverStrategy {
		if err := s.enablePGSyncReplication(ctx); err != nil {
			return err
		}
	}
	addr := map[string]string{}
	for name, port := range map[string]string{"postgres": "5432", "redis": "6379", "nats1": "4222", "nats2": "4222", "nats3": "4222", "minio": "9000"} {
		a, err := s.compose(ctx, "port", name, port)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(a, "127.0.0.1:") {
			return fmt.Errorf("unexpected address %s", a)
		}
		addr[name] = a
	}
	if err := s.configureServiceProxies(addr); err != nil {
		return err
	}
	bindAddr := "127.0.0.1:0"
	if s.realSandbox {
		bindAddr = "0.0.0.0:0"
	}
	l, err := net.Listen("tcp", bindAddr)
	if err != nil {
		return err
	}
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	api := l.Addr().String()
	l.Close()
	if s.realSandbox {
		s.url = "http://127.0.0.1:" + port
	} else {
		s.url = "http://" + api
	}
	if err = keys(s.dir); err != nil {
		return err
	}
	key := make([]byte, 32)
	if _, err = rand.Read(key); err != nil {
		return err
	}

	token := make([]byte, 32)
	if _, err = rand.Read(token); err != nil {
		return err
	}
	if err = os.WriteFile(s.dir+"/claim", []byte(base64.StdEncoding.EncodeToString(token)), 0600); err != nil {
		return err
	}
	dbCfg := map[string]any{"url": "postgresql://bench:bench@" + addr["postgres"] + "/bench?sslmode=disable"}
	if s.strategy == scaleMigrationStrategy {
		dbCfg["max_conns"] = 12
	}
	codeSessionCfg := map[string]string{
		"brain_claim_token_file":       s.dir + "/claim",
		"jwt_signing_private_key_file": s.dir + "/jwt.pem",
		"upstream_proxy_ca_key_file":   s.dir + "/ca.pem",
	}
	if s.realSandbox {
		codeSessionCfg["sandbox_api_base_url"] = "http://host.docker.internal:" + port
	}
	envRunnerCfg := map[string]any{"enabled": true, "cloud_harness": true}
	if s.realSandbox {
		envRunnerCfg["agent_mode"] = "brain"
		if artifact := resolveRealManagerArtifact(); len(artifact) > 0 {
			envRunnerCfg["manager_artifact"] = artifact
		}
	}
	settings := map[string]any{
		"pricing": map[string]bool{"read_only": true},
		"env":     "dev", "server": map[string]string{"addr": api},
		"environment_runner": envRunnerCfg,
		"database":           dbCfg,
		"redis":              map[string]string{"url": "redis://" + addr["redis"]},
		"nats":               map[string]any{"url": "nats://" + addr["nats1"] + ",nats://" + addr["nats2"] + ",nats://" + addr["nats3"]},
		"tunnel":             map[string]string{"public_base_url": s.url},
		"storage":            map[string]any{"type": "s3", "s3": map[string]any{"endpoint": "http://" + addr["minio"], "bucket": "bench", "region": "us-east-1", "access_key_id": "benchlocal", "secret_access_key": "benchlocalonly", "force_path_style": true}},
		"vault":              map[string]any{"master_key": map[string]any{"version": 1, "kek": base64.StdEncoding.EncodeToString(key)}},
		"code_session":       codeSessionCfg,
	}
	if s.priced {
		if err := s.ledgerPricing(settings); err != nil {
			return err
		}
	}
	if s.webhook {
		settings["webhook"] = map[string]bool{"allow_insecure": true}
	}
	if s.sandboxLoss {
		settings["e2b"] = map[string]string{"api_url": s.endpoint, "api_key": "e2b_0000000000000000000000000000000000000000"}
	} else if s.realSandbox {
		settings["e2b"] = resolveRealE2BConfig()
	}
	path := filepath.Join(s.dir, "config.json")
	if err = writeJSON(path, settings); err != nil {
		return err
	}
	if s.withPeer {
		if err = s.configurePeer(settings); err != nil {
			return err
		}
	}
	if s.links != nil {
		if err := s.workerLinks(settings, addr); err != nil {
			return err
		}
	}
	return os.Setenv("CONFIG_FILE", path)
}

func (s *stack) configureServiceProxies(addr map[string]string) error {
	if s.services == nil {
		return nil
	}
	names := []string{"postgres", "redis"}
	_, _, isPGRTT := perfPGRTTPolicy(s.strategy)
	if s.strategy == stickyStall || wireExperiment(s.strategy) || isPGRTT {
		names = []string{"postgres"}
	} else if redisFault(s.strategy) {
		names = []string{"redis"}
	} else if s.netChaos || s.chaosLoad {
		names = []string{"postgres", "redis", "nats1", "nats2", "nats3"}
	} else if s.loadedInfra {
		names = []string{"postgres", "nats1", "nats2", "nats3"}
		if s.strategy == combinedStrategy {
			names = append(names, "redis")
		}
	}
	for _, name := range names {
		link, err := newPartitionLink(addr[name], s.strategy == redisSlow || s.strategy == redisBlackhole || s.strategy == stickyStall)
		if err != nil {
			return err
		}
		link.allowChaos = s.netChaos || s.chaosLoad || isPGRTT
		if wireExperiment(s.strategy) {
			link.capture.Store(&pgCapture{})
		}
		s.services[name] = link
		addr[name] = link.addr()
	}
	return nil
}

func keys(dir string) error {
	_, jwt, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	ca, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	for name, k := range map[string]any{"jwt": jwt, "ca": ca} {
		der, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			return err
		}
		if err = os.WriteFile(filepath.Join(dir, name+".pem"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600); err != nil {
			return err
		}
	}
	return nil
}

func (s *stack) boot(ctx context.Context) (config.Config, error) {
	if err := s.build(ctx); err != nil {
		return config.Config{}, err
	}
	if err := s.configure(ctx); err != nil {
		return config.Config{}, err
	}
	cfg, err := config.Load()
	if err != nil {
		return cfg, err
	}
	for _, name := range []string{"server", "w1", "w2", "w3"} {
		if err = s.start(ctx, name); err != nil {
			return cfg, err
		}
	}
	return cfg, nil
}
