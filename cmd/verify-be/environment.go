package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/listeners"
	"github.com/superduck-ai/open-managed-agents/internal/pricing"
)

type environment struct {
	apiPort                                    int
	backendRef, backendCommit, diagnosticsAddr string
	diagnostics                                bool
	files                                      bool
	suite                                      bool
	dependenciesOnly                           bool
	publicSandbox, brain                       bool
	brainBudget                                bool
	observability                              bool
	sandboxAPI                                 *httptest.Server
	storageFault                               *storageFault
	root, directory, runID                     string
	compose                                    []string
	server                                     *exec.Cmd
	serverDone                                 chan error
	serverLog                                  *os.File
	diagnosticsFile                            *os.File
}

func newEnvironment(root, directory, runID string) *environment {
	return &environment{apiPort: 18080, root: root, directory: directory, runID: runID, compose: []string{"docker", "compose", "-p", runID, "-f", filepath.Join(directory, "compose.json")}}
}
func (e *environment) env() []string {
	values := append(isolatedModelEnvironment(os.Environ()), "CONFIG_FILE="+filepath.Join(e.directory, "config.json"), "LIVE_WORKER_API_URL=http://"+e.apiAddress(), "LIVE_WORKER_REAL_CLAUDE=1", "TEST_API_KEY=sk-ant-local-default", "VERIFY_BE_SERVER="+filepath.Join(e.directory, "server"), "VERIFY_BE_PROFILE_READY="+filepath.Join(e.directory, "profile.ready"), "VERIFY_BE_RUN_ID="+e.runID, "VERIFY_BE_API_URL=http://"+e.apiAddress())
	if e.storageFault != nil {
		values = append(values, "VERIFY_BE_STORAGE_CONTROL="+e.storageFault.control.URL)
	}
	return values
}
func (e *environment) composeArgs(args ...string) []string {
	return append(slices.Clone(e.compose), args...)
}
func (e *environment) logged(ctx context.Context, name string, timeout time.Duration, args ...string) error {
	return loggedCommand(ctx, e.root, e.env(), filepath.Join(e.directory, name), timeout, args...)
}
func (e *environment) port(ctx context.Context, name string, target int) (string, error) {
	addr, err := capture(ctx, e.root, e.composeArgs("port", name, strconv.Itoa(target))...)
	if err != nil {
		return "", err
	}
	_, port, err := net.SplitHostPort(addr)
	return port, err
}
func (e *environment) writeConfig(ctx context.Context) error {
	ports := map[string]string{}
	for name, target := range map[string]int{"postgres": 5432, "redis": 6379, "minio": 9000, "nats1": 4222, "nats2": 4222, "nats3": 4222} {
		port, err := e.port(ctx, name, target)
		if err != nil {
			return err
		}
		ports[name] = port
	}
	kek := make([]byte, 32)
	if _, err := rand.Read(kek); err != nil {
		return err
	}
	config := map[string]any{
		"environment_runner": map[string]bool{"enabled": false},
		"env":                "dev", "server": map[string]string{"addr": e.apiAddress()},
		"database":     map[string]string{"url": "postgresql://verify:verify@127.0.0.1:" + ports["postgres"] + "/verify?sslmode=disable"},
		"redis":        map[string]string{"url": "redis://127.0.0.1:" + ports["redis"]},
		"nats":         map[string]string{"url": fmt.Sprintf("nats://127.0.0.1:%s,nats://127.0.0.1:%s,nats://127.0.0.1:%s", ports["nats1"], ports["nats2"], ports["nats3"])},
		"tunnel":       map[string]string{"public_base_url": "http://" + e.apiAddress()},
		"storage":      map[string]any{"type": "s3", "s3": map[string]any{"endpoint": "http://127.0.0.1:" + ports["minio"], "bucket": "verify-be", "region": "us-east-1", "access_key_id": "verifychat", "secret_access_key": "verifychat-local-only", "force_path_style": true}},
		"vault":        map[string]any{"master_key": map[string]any{"version": 1, "kek": base64.StdEncoding.EncodeToString(kek)}},
		"code_session": map[string]string{"jwt_signing_private_key_file": filepath.Join(e.directory, "jwt.pem"), "upstream_proxy_ca_key_file": filepath.Join(e.directory, "proxy-ca.pem")},
	}
	if e.supportsLLMProvidersConfig() {
		config["llm_providers"] = map[string]any{"allow_insecure": true}
	}
	if e.observability {
		port, err := e.port(ctx, "openobserve", 5080)
		if err != nil {
			return err
		}
		config["telemetry_export"] = map[string]any{"allow_insecure": true}
		config["observability"] = map[string]any{"enabled": true, "openobserve": map[string]any{"base_url": "http://127.0.0.1:" + port, "organization": "default", "logs_stream": "oma_dsh", "ingestion": map[string]string{"username": "verify@oma.local", "password": "Verify-Be-OpenObserve-Local-Only9!"}, "query": map[string]string{"username": "verify@oma.local", "password": "Verify-Be-OpenObserve-Local-Only9!"}}}
	}
	if e.brain {
		if err := e.writeBrainClaimToken(); err != nil {
			return err
		}
		config["code_session"].(map[string]string)["brain_claim_token_file"] = filepath.Join(e.directory, "brain-claim-token")
	}
	if err := e.configureBrainBudgetPricing(config); err != nil {
		return err
	}
	if e.publicSandbox {
		e.sandboxAPI = newLocalSandboxAPI(e.runID)
		config["e2b"] = map[string]any{"api_key": "e2b_0000000000000000000000000000000000000000", "api_url": e.sandboxAPI.URL, "sandbox_url": e.sandboxAPI.URL}
	}
	if e.files {
		storage := config["storage"].(map[string]any)
		fault, err := newStorageFault("http://127.0.0.1:" + ports["minio"])
		if err != nil {
			return err
		}
		e.storageFault = fault
		storage["s3"].(map[string]any)["endpoint"] = fault.proxy.URL
		storage["max_file_bytes"] = 65536
		storage["workspace_limit_bytes"] = 98304
	}
	if e.diagnostics {
		addr, file, err := listeners.Reserve()
		if err != nil {
			return err
		}
		e.diagnosticsAddr, e.diagnosticsFile = addr, file
		config["server"] = map[string]string{"addr": e.apiAddress(), "diagnostics_addr": e.diagnosticsAddr}
	}
	if err := writeJSON(filepath.Join(e.directory, "config.json"), config); err != nil {
		return err
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	proxyKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	for name, signingKey := range map[string]any{"jwt.pem": key, "proxy-ca.pem": proxyKey} {
		encoded, err := x509.MarshalPKCS8PrivateKey(signingKey)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(e.directory, name), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded}), 0o600); err != nil {
			return err
		}
	}
	return nil
}

func (e *environment) configureBrainBudgetPricing(settings map[string]any) error {
	if !e.brainBudget {
		return nil
	}
	const model = "claude-sonnet-4-6"
	const source = "narrows"
	path := filepath.Join(e.directory, "budget-model-prices.json")
	store := pricing.NewStore(config.PricingConfig{SnapshotFile: path}, nil)
	price := billing.ModelPrice{Source: source, SourceModel: model, SourceCurrency: "CNY", ExchangeRate: pricing.NarrowsCNYPerUSD,
		Version: "brain-budget-fixture", Rates: &billing.Rates{Input: new("7200"), Output: new("7200")}}
	if err := store.Replace(source, []pricing.CatalogPrice{{Model: model, Price: price, Original: []byte(`{}`)}}); err != nil {
		return fmt.Errorf("write Brain budget price fixture: %w", err)
	}
	settings["pricing"] = map[string]any{"snapshot_file": path, "read_only": true}
	return nil
}

func (e *environment) writeBrainClaimToken() error {
	token := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(e.directory, "brain-claim-token"), []byte(base64.RawURLEncoding.EncodeToString(token)), 0o600)
}

func (e *environment) supportsLLMProvidersConfig() bool {
	if e.backendRef == "" {
		return true
	}
	return configSourceSupportsYAMLField(filepath.Join(e.directory, "backend-source", "internal", "config"), "yamlConfig", "llm_providers")
}

func configSourceSupportsYAMLField(configDir, structName, yamlKey string) bool {
	matches, err := filepath.Glob(filepath.Join(configDir, "*.go"))
	if err != nil {
		return false
	}
	fset := token.NewFileSet()
	for _, path := range matches {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			continue
		}
		if fileHasStructYAMLTag(file, structName, yamlKey) {
			return true
		}
	}
	return false
}

func fileHasStructYAMLTag(file *ast.File, structName, yamlKey string) bool {
	for _, decl := range file.Decls {
		genDecl, ok := decl.(*ast.GenDecl)
		if !ok || genDecl.Tok != token.TYPE {
			continue
		}
		for _, spec := range genDecl.Specs {
			typeSpec, ok := spec.(*ast.TypeSpec)
			if !ok || typeSpec.Name.Name != structName {
				continue
			}
			structType, ok := typeSpec.Type.(*ast.StructType)
			if ok && structType.Fields != nil && structHasYAMLTag(structType, yamlKey) {
				return true
			}
		}
	}
	return false
}

func structHasYAMLTag(structType *ast.StructType, yamlKey string) bool {
	for _, field := range structType.Fields.List {
		if field.Tag == nil {
			continue
		}
		rawTag, err := strconv.Unquote(field.Tag.Value)
		if err != nil {
			continue
		}
		name, _, _ := strings.Cut(reflect.StructTag(rawTag).Get("yaml"), ",")
		if name == yamlKey {
			return true
		}
	}
	return false
}

func (e *environment) start(ctx context.Context, images map[string]string) error {
	if err := writeJSON(filepath.Join(e.directory, "compose.json"), dependencySpec(images)); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(e.directory, "nats.conf"), []byte("max_payload: 2097152\njetstream { max_file_store: 16GB }\n"), 0o600); err != nil {
		return err
	}
	if err := e.logged(ctx, "dependencies.log", 180*time.Second, e.composeArgs("up", "-d", "--wait", "--wait-timeout", "120", "--pull", "never")...); err != nil {
		return err
	}
	if e.suite || e.dependenciesOnly {
		return e.writeConfig(ctx)
	}
	buildRoot, err := e.backendSource(ctx)
	if err != nil {
		return err
	}
	if err := e.writeConfig(ctx); err != nil {
		return err
	}
	if err := loggedCommand(ctx, buildRoot, e.env(), filepath.Join(e.directory, "build.log"), 5*time.Minute, "./scripts/generate-go.sh"); err != nil {
		return err
	}
	serverPackage := "./cmd/oma-server"
	if _, err := os.Stat(filepath.Join(buildRoot, serverPackage)); os.IsNotExist(err) {
		serverPackage = "."
	}
	if err := loggedCommand(ctx, buildRoot, e.env(), filepath.Join(e.directory, "build.log"), 10*time.Minute, "go", "build", "-o", filepath.Join(e.directory, "server"), serverPackage); err != nil {
		return err
	}
	log, err := os.OpenFile(filepath.Join(e.directory, "server.log"), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	e.serverLog = log
	e.server = exec.Command(filepath.Join(e.directory, "server"))
	e.server.Dir, e.server.Env = e.root, e.env()
	e.server.Stdout, e.server.Stderr = log, log
	e.server.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if e.diagnosticsFile != nil {
		e.server.ExtraFiles = []*os.File{e.diagnosticsFile}
		e.server.Env = append(e.server.Env, "OMA_DIAGNOSTICS_LISTENER_FD=3")
	}
	if err := e.server.Start(); err != nil {
		return err
	}
	if e.diagnosticsFile != nil {
		_ = e.diagnosticsFile.Close()
		e.diagnosticsFile = nil
	}
	e.serverDone = make(chan error, 1)
	go func() { e.serverDone <- e.server.Wait(); close(e.serverDone) }()
	if err := os.WriteFile(filepath.Join(e.directory, "server.pid"), []byte(strconv.Itoa(e.server.Process.Pid)+"\n"), 0o600); err != nil {
		return err
	}
	return e.ready(ctx)
}
func (e *environment) ready(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	client := http.Client{Timeout: 2 * time.Second}
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("backend readiness: %w", ctx.Err())
		case <-e.serverDone:
			return errors.New("backend exited before readiness; see server.log")
		case <-tick.C:
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+e.apiAddress()+"/readyz", nil)
			if err != nil {
				return err
			}
			response, err := client.Do(req)
			if err != nil {
				continue
			}
			var status struct {
				Status string `json:"status"`
			}
			err = json.NewDecoder(response.Body).Decode(&status)
			_ = response.Body.Close()
			if err == nil && response.StatusCode == 200 && status.Status == "ready" {
				return nil
			}
		}
	}
}
func (e *environment) close() []string {
	failures := []string{}
	if e.diagnosticsFile != nil {
		_ = e.diagnosticsFile.Close()
		e.diagnosticsFile = nil
	}
	if e.serverDone != nil {
		_ = e.server.Process.Signal(syscall.SIGTERM)
		select {
		case <-e.serverDone:
		case <-time.After(20 * time.Second):
			_ = syscall.Kill(-e.server.Process.Pid, syscall.SIGKILL)
			<-e.serverDone
			failures = append(failures, "backend required forced termination")
		}
	}
	if e.serverLog != nil {
		_ = e.serverLog.Close()
	}
	if e.storageFault != nil {
		e.storageFault.close()
	}
	if e.sandboxAPI != nil {
		e.sandboxAPI.Close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	workers, err := capture(ctx, e.root, "docker", "ps", "-aq", "--filter", "label=oma.verify-be.run="+e.runID)
	if err == nil && workers != "" {
		err = e.logged(ctx, "cleanup.log", 30*time.Second, append([]string{"docker", "rm", "-f"}, strings.Fields(workers)...)...)
	}
	if err != nil {
		failures = append(failures, "Worker cleanup: "+err.Error())
	}
	if err := e.logged(ctx, "cleanup.log", 90*time.Second, e.composeArgs("down", "--volumes", "--remove-orphans", "--timeout", "5")...); err != nil {
		failures = append(failures, "dependencies cleanup: "+err.Error())
	}
	for _, filter := range []string{"label=oma.verify-be.run=" + e.runID, "label=com.docker.compose.project=" + e.runID} {
		remaining, err := capture(ctx, e.root, "docker", "ps", "-aq", "--filter", filter)
		if err != nil || remaining != "" {
			failures = append(failures, "could not confirm container cleanup: "+filter)
		}
	}
	for _, name := range []string{"config.json", "jwt.pem", "proxy-ca.pem", "brain-claim-token", "server", "server.pid"} {
		if err := os.Remove(filepath.Join(e.directory, name)); err != nil && !os.IsNotExist(err) {
			failures = append(failures, "could not remove "+name)
		}
	}
	for _, name := range []string{"backend-source", "backend.tar"} {
		if err := os.RemoveAll(filepath.Join(e.directory, name)); err != nil {
			failures = append(failures, "could not remove "+name)
		}
	}
	return failures
}

func (e *environment) apiAddress() string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(e.apiPort))
}
