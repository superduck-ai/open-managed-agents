package devinit

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
)

const minimalBaseConfig = `
env: dev
server:
  addr: 127.0.0.1:38080
database:
  url: postgresql://claude:123456@localhost:5432/claude_api?sslmode=disable
redis:
  url: redis://localhost:6379
nats:
  url: nats://localhost:4222
code_session:
  upstream_proxy_mitm_enabled: false
storage:
  type: s3
  s3:
    endpoint: http://localhost:9000
    bucket: claude-files
    region: us-east-1
    access_key_id: minioadmin
    secret_access_key: minioadmin
    force_path_style: true
vault:
  master_key:
    local:
      version: 1
      kek: "rFF/9K42dW9xtX3zvE3rm6HzJshGCVntS62F2884M78="
`

func TestGenerateConfigProducesLoadableEnvironmentConfig(t *testing.T) {
	repoRoot := t.TempDir()
	configDir := filepath.Join(repoRoot, ".run")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	baseConfigPath := filepath.Join(configDir, "config.yaml")
	keyPath := filepath.Join(configDir, "secrets", "upstream-proxy-ca-key.pem")
	writeTestProxyKey(t, keyPath)
	contents := strings.Replace(minimalBaseConfig, "upstream_proxy_mitm_enabled: false", fmt.Sprintf("upstream_proxy_ca_key_file: %q", keyPath), 1)
	presetPath := filepath.Join(configDir, "providers.json")
	if err := os.WriteFile(presetPath, []byte(`{"version":1,"providers":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	contents += "\nllm_provider_presets_file: ./providers.json\noptional_config_file: ./optional.yaml\n"
	if err := os.WriteFile(baseConfigPath, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_FILE", baseConfigPath)
	base, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	base.CodeSession.BrainClaimTokenFile = "/base/shared-brain-token"
	base.CodeSession.JWTSigningPrivateKeyFile = "/base/jwt.pem"
	base.CodeSession.UpstreamProxyCAKeyFile = "/base/ca.pem"
	binding := EnvBinding{
		Name: "feature-x", EnvID: "7d5adf3a-9d08-4179-9cc4-8721d3e83964",
		Worktree: repoRoot, InitFile: "/repo/dev-init.yaml",
	}
	layout, err := NewLayout(binding, repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	writeTestProxyKey(t, filepath.Join(layout.SecretsDir, "upstream-proxy-ca-key.pem"))
	runtime := RuntimePorts{APIPort: 40080, WebPort: 61080, PGPort: 45480, RedisPort: 62080, NATSPort: 44280, NATSPort2: 44281, NATSPort3: 44282, MinIOPort: 49080, E2BPort: 43080}
	spec := Spec{
		Version:          1,
		FixedSecretsDir:  "/tmp",
		OrganizationName: "OMA Local",
		UserEmail:        "test@oma.ai",
		UserName:         "Local Test",
		UserRole:         "admin",
	}
	state := State{
		EnvID:        binding.EnvID,
		Name:         binding.Name,
		Phase:        phaseKeys,
		Organization: &OrganizationState{UUID: "11111111-1111-1111-1111-111111111111", Name: "OMA Local"},
		User:         &UserState{UUID: "22222222-2222-2222-2222-222222222222", ExternalID: "user_devinit", Email: "test@oma.ai", Name: "Local Test"},
		Workspaces: []WorkspaceState{
			{
				Ref: "default", UUID: "33333333-3333-3333-3333-333333333333", ExternalID: "wrkspc_default", Name: "default", IsDefault: true,
				APIKeys: []APIKeyState{{Ref: "key-1", UUID: "44444444-4444-4444-4444-444444444444", ExternalID: "apikey_default_1", Name: "default-key-1"}},
			},
			{
				Ref: "secondary", UUID: "55555555-5555-5555-5555-555555555555", ExternalID: "wrkspc_secondary", Name: "secondary",
				APIKeys: []APIKeyState{
					{Ref: "key-1", UUID: "66666666-6666-6666-6666-666666666666", ExternalID: "apikey_secondary_1", Name: "secondary-key-1"},
					{Ref: "key-2", UUID: "77777777-7777-7777-7777-777777777777", ExternalID: "apikey_secondary_2", Name: "secondary-key-2"},
				},
			},
		},
	}
	if err := GenerateConfig(baseConfigPath, layout, base, spec, state, runtime); err != nil {
		t.Fatal(err)
	}
	generated, err := os.ReadFile(layout.GeneratedConfig)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("CONFIG_FILE", layout.GeneratedConfig)
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("generated config must load: %v\n%s", err, generated)
	}
	if cfg.OptionalConfigFile != filepath.Join(configDir, "optional.yaml") {
		t.Errorf("OptionalConfigFile = %q", cfg.OptionalConfigFile)
	}
	for name, path := range map[string]string{"brain-claim-token": cfg.CodeSession.BrainClaimTokenFile, "code-session-jwt-ed25519.pem": cfg.CodeSession.JWTSigningPrivateKeyFile, "upstream-proxy-ca-key.pem": cfg.CodeSession.UpstreamProxyCAKeyFile} {
		if path != filepath.Join(layout.SecretsDir, name) {
			t.Errorf("%s points outside the environment: %s", name, path)
		}
	}
	if cfg.Server.Addr != "127.0.0.1:40080" {
		t.Errorf("Server.Addr = %q", cfg.Server.Addr)
	}
	if !strings.Contains(cfg.NATS.URL, "nats://127.0.0.1:44280") || !strings.Contains(cfg.NATS.URL, "nats://127.0.0.1:44282") {
		t.Errorf("NATS.URL = %q, want three seeds", cfg.NATS.URL)
	}
	if cfg.NATS.WebhookStream.Replicas != 3 || cfg.NATS.WorkerEventStream.Replicas != 3 {
		t.Errorf("stream replicas = %d/%d, want 3/3 for the three-node cluster", cfg.NATS.WebhookStream.Replicas, cfg.NATS.WorkerEventStream.Replicas)
	}
	if !strings.Contains(cfg.Database.URL, "/claude_api?") {
		t.Errorf("Database.URL = %q", cfg.Database.URL)
	}
	if cfg.Redis.URL != "redis://localhost:62080" {
		t.Errorf("Redis.URL = %q", cfg.Redis.URL)
	}
	if cfg.Storage.S3.Bucket != "claude-files" {
		t.Errorf("Bucket = %q", cfg.Storage.S3.Bucket)
	}
	if cfg.E2B.APIURL != "http://127.0.0.1:43080" {
		t.Errorf("E2B.APIURL = %q", cfg.E2B.APIURL)
	}
	if cfg.E2B.APIKey == "" || cfg.E2B.Template != defaultImagePrefix+"/managed-agent-sandbox:latest" || !cfg.E2B.LocalPortLookup || cfg.E2B.LocalServiceHost != "127.0.0.1" {
		t.Error("generated config is missing local sandbox settings")
	}
	if cfg.E2B.SandboxTimeout != 120*time.Second {
		t.Errorf("E2B.SandboxTimeout = %s, want 120s", cfg.E2B.SandboxTimeout)
	}
	if cfg.CodeSession.SandboxAPIBaseURL != "http://host.docker.internal:40080" {
		t.Errorf("SandboxAPIBaseURL = %q", cfg.CodeSession.SandboxAPIBaseURL)
	}
	if !cfg.CodeSession.UpstreamProxyMITMEnabled {
		t.Fatal("generated configuration must preserve the default-enabled MITM mode")
	}
	if cfg.Auth.ConsoleURL != "http://oma-feature-x-web.localhost" {
		t.Errorf("ConsoleURL = %q", cfg.Auth.ConsoleURL)
	}
	if cfg.Tunnel.PublicBaseURL != "http://127.0.0.1:40080" {
		t.Errorf("PublicBaseURL = %q", cfg.Tunnel.PublicBaseURL)
	}
	if cfg.Bootstrap.UserEmail != "test@oma.ai" || cfg.Bootstrap.OrganizationName != "OMA Local" {
		t.Errorf("Bootstrap = %+v", cfg.Bootstrap)
	}
	if len(cfg.Bootstrap.SeedAPIKeys) != 0 {
		t.Errorf("SeedAPIKeys = %+v", cfg.Bootstrap.SeedAPIKeys)
	}
	if !filepath.IsAbs(cfg.CodeSession.JWTSigningPrivateKeyFile) || !strings.Contains(cfg.CodeSession.JWTSigningPrivateKeyFile, "code-session-jwt-ed25519.pem") {
		t.Errorf("JWTSigningPrivateKeyFile = %q", cfg.CodeSession.JWTSigningPrivateKeyFile)
	}
	if cfg.CodeSession.BrainClaimTokenFile == "" || !filepath.IsAbs(cfg.CodeSession.BrainClaimTokenFile) {
		t.Errorf("BrainClaimTokenFile = %q", cfg.CodeSession.BrainClaimTokenFile)
	}
	assertGeneratedSandboxCreate(t, cfg)
	if cfg.LLMModelCapabilitiesFile != "" {
		t.Fatalf("expected empty LLMModelCapabilitiesFile without example catalog, got %q", cfg.LLMModelCapabilitiesFile)
	}
	exampleCaps := filepath.Join(repoRoot, "config", "model-capabilities.example.json")
	if err := os.MkdirAll(filepath.Dir(exampleCaps), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exampleCaps, []byte(`{"version":1,"models":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := GenerateConfig(baseConfigPath, layout, base, spec, state, runtime); err != nil {
		t.Fatal(err)
	}
	withDefaultCaps, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if withDefaultCaps.LLMModelCapabilitiesFile != exampleCaps {
		t.Fatalf("LLMModelCapabilitiesFile = %q, want %q", withDefaultCaps.LLMModelCapabilitiesFile, exampleCaps)
	}
	base.E2B.APIKey = "configured-local-key"
	base.E2B.Template = "custom/sandbox:dev"
	if err := GenerateConfig(baseConfigPath, layout, base, spec, state, runtime); err != nil {
		t.Fatal(err)
	}
	custom, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if custom.E2B.APIKey != base.E2B.APIKey || custom.E2B.Template != base.E2B.Template {
		t.Fatal("generated config lost explicit sandbox credentials or template")
	}

	spec.LocalE2BAPIURL = "http://127.0.0.1:43268"
	if err := GenerateConfig(baseConfigPath, layout, base, spec, state, runtime); err != nil {
		t.Fatal(err)
	}
	overridden, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if overridden.E2B.APIURL != spec.LocalE2BAPIURL || overridden.E2B.SandboxURL != spec.LocalE2BAPIURL || overridden.Server.Addr != cfg.Server.Addr {
		t.Fatalf("独立提供方地址必须覆盖两个 E2B 端点并保留后端端口: api=%s sandbox=%s server=%s", overridden.E2B.APIURL, overridden.E2B.SandboxURL, overridden.Server.Addr)
	}

	explicitTimeoutPath := filepath.Join(configDir, "config-timeout.yaml")
	if err := os.WriteFile(explicitTimeoutPath, []byte(contents+"\ne2b:\n  sandbox_timeout: 45s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := GenerateConfig(explicitTimeoutPath, layout, base, spec, state, runtime); err != nil {
		t.Fatal(err)
	}
	explicitCfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if explicitCfg.E2B.SandboxTimeout != 45*time.Second {
		t.Fatalf("explicit E2B.SandboxTimeout = %s, want 45s", explicitCfg.E2B.SandboxTimeout)
	}

	state.Runtime = &runtime
	result, err := finalizeRun(t.Context(), preparedRun{repoRoot: repoRoot, binding: binding, layout: layout, base: base, spec: spec, state: state})
	if err != nil {
		t.Fatal(err)
	}
	if result.State.Runtime.APIPort != runtime.APIPort || result.State.Runtime.WebPort != runtime.WebPort {
		t.Fatal("re-initialization lost listener ports")
	}
	if len(result.State.Runtime.APIServerPorts) != ServerReplicaCount {
		t.Fatalf("APIServerPorts count = %d, want %d", len(result.State.Runtime.APIServerPorts), ServerReplicaCount)
	}
}

func TestGenerateConfigProducesMultiServerConfigs(t *testing.T) {
	repoRoot := t.TempDir()
	configDir := filepath.Join(repoRoot, ".run")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	basePath := filepath.Join(configDir, "config.yaml")
	labelKeyPath := filepath.Join(configDir, "secrets", "session-port-key")
	if err := os.MkdirAll(filepath.Dir(labelKeyPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(labelKeyPath, []byte("rFF/9K42dW9xtX3zvE3rm6HzJshGCVntS62F2884M78="), 0o600); err != nil {
		t.Fatal(err)
	}
	extra := fmt.Sprintf(`
server:
  addr: 127.0.0.1:38080
  diagnostics_addr: 127.0.0.1:38081
session_ports:
  host_pattern: "*.preview.localhost"
  label_key_file: %q
  url_scheme: http
  internal_listen_addr: 127.0.0.1:39100
  internal_advertise_addr: 127.0.0.1:39100
`, labelKeyPath)
	contents := strings.Replace(minimalBaseConfig, "server:\n  addr: 127.0.0.1:38080\n", strings.TrimLeft(extra, "\n"), 1)
	if err := os.WriteFile(basePath, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_FILE", basePath)
	base, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	binding := EnvBinding{Name: "multi", EnvID: "7d5adf3a-9d08-4179-9cc4-8721d3e83964", Worktree: repoRoot, InitFile: "/repo/dev-init.yaml"}
	layout, err := NewLayout(binding, repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	writeTestProxyKey(t, filepath.Join(layout.SecretsDir, "upstream-proxy-ca-key.pem"))
	runtime := RuntimePorts{
		APIPort:        40080,
		APIServerPorts: []int{40301, 40302, 40303},
		WebPort:        61080,
		PGPort:         45480,
		RedisPort:      62080,
		NATSPort:       44280,
		NATSPort2:      44281,
		NATSPort3:      44282,
		MinIOPort:      49080,
		E2BPort:        43080,
	}
	spec := Spec{Version: 1, FixedSecretsDir: "/tmp", OrganizationName: "OMA Local", UserEmail: "test@oma.ai", UserName: "Local Test", UserRole: "admin"}
	state := State{
		EnvID:        binding.EnvID,
		Name:         binding.Name,
		Phase:        phaseComplete,
		Organization: &OrganizationState{UUID: "11111111-1111-1111-1111-111111111111", Name: "OMA Local"},
		User:         &UserState{UUID: "22222222-2222-2222-2222-222222222222", ExternalID: "user_devinit", Email: "test@oma.ai", Name: "Local Test"},
		Workspaces:   []WorkspaceState{{Ref: "default", UUID: "33333333-3333-3333-3333-333333333333", ExternalID: "wrkspc_default", Name: "default", IsDefault: true}},
	}
	if err := GenerateConfig(basePath, layout, base, spec, state, runtime); err != nil {
		t.Fatal(err)
	}
	for idx, wantPort := range runtime.APIServerPorts {
		instance := idx + 1
		t.Setenv("CONFIG_FILE", layout.ServerConfigPath(instance))
		cfg, loadErr := config.Load()
		if loadErr != nil {
			t.Fatalf("load server-%d config: %v", instance, loadErr)
		}
		wantAddr := fmt.Sprintf("127.0.0.1:%d", wantPort)
		if cfg.Server.Addr != wantAddr {
			t.Fatalf("server-%d Addr = %q, want %q", instance, cfg.Server.Addr, wantAddr)
		}
		if cfg.CodeSession.SandboxAPIBaseURL != "http://host.docker.internal:40080" || cfg.Tunnel.PublicBaseURL != "http://127.0.0.1:40080" {
			t.Fatalf("server-%d callbacks must target LB port 40080: sandbox=%q tunnel=%q", instance, cfg.CodeSession.SandboxAPIBaseURL, cfg.Tunnel.PublicBaseURL)
		}
		if cfg.Database.MaxConns != 20 {
			t.Fatalf("server-%d Database.MaxConns = %d, want 20", instance, cfg.Database.MaxConns)
		}
		wantAutoMigrate := instance == 1
		if cfg.Database.AutoMigrate != wantAutoMigrate {
			t.Fatalf("server-%d AutoMigrate = %v, want %v", instance, cfg.Database.AutoMigrate, wantAutoMigrate)
		}
		wantDiag := "127.0.0.1:38081"
		if instance > 1 {
			wantDiag = "127.0.0.1:0"
		}
		if cfg.Server.DiagnosticsAddr != wantDiag {
			t.Fatalf("server-%d DiagnosticsAddr = %q, want %q", instance, cfg.Server.DiagnosticsAddr, wantDiag)
		}
		wantInternal := fmt.Sprintf("127.0.0.1:%d", 39100+idx)
		if cfg.SessionPorts.InternalListenAddr != wantInternal || cfg.SessionPorts.InternalAdvertiseAddr != wantInternal {
			t.Fatalf("server-%d session port forwarding = %q/%q, want %q", instance, cfg.SessionPorts.InternalListenAddr, cfg.SessionPorts.InternalAdvertiseAddr, wantInternal)
		}
	}
}

func assertGeneratedSandboxCreate(t *testing.T, cfg config.Config) {
	t.Helper()
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/health" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/sandboxes" {
			http.NotFound(w, r)
			return
		}
		var request struct {
			TemplateID string `json:"templateID"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.TemplateID != cfg.E2B.Template {
			t.Errorf("sandbox create template = %q: %v", request.TemplateID, err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_generated","templateID":"local","envdVersion":"0.1.0","envdURL":%q}`, server.URL)
	}))
	defer server.Close()
	cfg.E2B.APIURL = server.URL
	cfg.E2B.SandboxURL = server.URL
	provider := e2bruntime.NewProvider(cfg.E2B)
	sandbox, err := provider.Create(t.Context(), db.Environment{}, nil, e2bruntime.Resolution{Template: cfg.E2B.Template})
	if err != nil || sandbox.ID != "sbx_generated" {
		t.Fatalf("generated configuration cannot create through the SDK: %v", err)
	}
}

func writeTestProxyKey(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	key, err := generateProxyKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, key, 0o600); err != nil {
		t.Fatal(err)
	}
}
