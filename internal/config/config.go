package config

import (
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/mail"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const DefaultAPIKey = "sk-ant-local-default"

func Load() (Config, error) {
	configPath, found, err := findConfigFile()
	if err != nil {
		return Config{}, err
	}
	if !found {
		return Config{}, fmt.Errorf("%s is required; create it in the repository or set CONFIG_FILE", defaultConfigFilePath)
	}

	cfg, err := loadYAMLConfig(configPath)
	if err != nil {
		return Config{}, err
	}
	for i, domain := range cfg.Auth.AllowedEmailDomains {
		cfg.Auth.AllowedEmailDomains[i] = strings.ToLower(strings.TrimSpace(domain))
	}
	cfg.Auth.Feishu.AppID = strings.TrimSpace(cfg.Auth.Feishu.AppID)
	cfg.Auth.SMTP.Addr = strings.TrimSpace(cfg.Auth.SMTP.Addr)
	cfg.Auth.SMTP.Username = strings.TrimSpace(cfg.Auth.SMTP.Username)
	cfg.Auth.ConsoleURL = strings.TrimSpace(cfg.Auth.ConsoleURL)
	cfg.E2B.APIKey = strings.TrimSpace(cfg.E2B.APIKey)
	cfg.E2B.AccessToken = strings.TrimSpace(cfg.E2B.AccessToken)
	cfg.E2B.Domain = strings.TrimSpace(cfg.E2B.Domain)
	cfg.E2B.APIURL = strings.TrimSpace(cfg.E2B.APIURL)
	cfg.E2B.SandboxURL = strings.TrimSpace(cfg.E2B.SandboxURL)
	cfg.E2B.Template = strings.TrimSpace(cfg.E2B.Template)
	cfg.RuntimeCost.USDPerHour = strings.TrimSpace(cfg.RuntimeCost.USDPerHour)

	cfg.Telemetry.OTLP.BaseURL = strings.TrimSpace(cfg.Telemetry.OTLP.BaseURL)
	cfg.Telemetry.OTLP.Organization = strings.TrimSpace(cfg.Telemetry.OTLP.Organization)
	cfg.Telemetry.OTLP.Username = strings.TrimSpace(cfg.Telemetry.OTLP.Username)
	cfg.Telemetry.ServiceName = strings.TrimSpace(cfg.Telemetry.ServiceName)
	cfg.Telemetry.Logs.Level = strings.TrimSpace(cfg.Telemetry.Logs.Level)
	cfg.Telemetry.OTLP.TracesStream = strings.TrimSpace(cfg.Telemetry.OTLP.TracesStream)
	cfg.Telemetry.OTLP.LogsStream = strings.TrimSpace(cfg.Telemetry.OTLP.LogsStream)

	normalizeEnvironmentPrebuildConfig(&cfg.EnvironmentPrebuilds)
	normalizeEnvironmentManagerArtifact(&cfg.EnvironmentRunner.ManagerArtifact)

	if err := resolveConfigPaths(&cfg, configFileDirectory(configPath)); err != nil {
		return Config{}, err
	}
	if err := resolveSessionPortsAddresses(&cfg); err != nil {
		return Config{}, err
	}
	_, err = ReadLLMProviderPresetCatalog(cfg.LLMProviderPresetsFile)
	if err != nil {
		return Config{}, err
	}
	if err := validate(cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func validateDatabaseConfig(cfg DatabaseConfig) error {
	if cfg.MaxConns < 0 {
		return errors.New("database.max_conns must be >= 0")
	}
	if cfg.MinConns != nil {
		if *cfg.MinConns < 0 {
			return errors.New("database.min_conns must be >= 0")
		}
		if cfg.MaxConns > 0 && *cfg.MinConns > cfg.MaxConns {
			return fmt.Errorf("database.min_conns (%d) exceeds database.max_conns (%d)", *cfg.MinConns, cfg.MaxConns)
		}
	}
	if cfg.RiverMaxConns < 0 {
		return errors.New("database.river_max_conns must be >= 0")
	}
	if cfg.RiverMinConns != nil {
		if *cfg.RiverMinConns < 0 {
			return errors.New("database.river_min_conns must be >= 0")
		}
		if cfg.RiverMaxConns > 0 && *cfg.RiverMinConns > cfg.RiverMaxConns {
			return fmt.Errorf("database.river_min_conns (%d) exceeds database.river_max_conns (%d)", *cfg.RiverMinConns, cfg.RiverMaxConns)
		}
	}
	if cfg.ListenerMaxConns < 0 {
		return errors.New("database.listener_max_conns must be >= 0")
	}
	for _, field := range []struct {
		name  string
		value time.Duration
	}{
		{name: "database.statement_timeout", value: cfg.StatementTimeout},
		{name: "database.lock_timeout", value: cfg.LockTimeout},
		{name: "database.idle_in_transaction_session_timeout", value: cfg.IdleInTransactionSessionTimeout},
	} {
		if field.value < 0 {
			return fmt.Errorf("%s must be >= 0", field.name)
		}
		if field.value > 0 && field.value < time.Millisecond {
			return fmt.Errorf("%s must be at least 1ms when set", field.name)
		}
	}
	return nil
}

func validateStorageConfig(storage StorageConfig) error {
	if strings.TrimSpace(storage.Type) == "" {
		return errors.New("storage.type is required")
	}
	if storage.Type != StorageTypeS3 {
		return fmt.Errorf("storage.type must be %q", StorageTypeS3)
	}
	if strings.TrimSpace(storage.S3.Endpoint) == "" {
		return errors.New("storage.s3.endpoint is required")
	}
	if strings.TrimSpace(storage.S3.Bucket) == "" {
		return errors.New("storage.s3.bucket is required")
	}
	if strings.TrimSpace(storage.S3.Region) == "" {
		return errors.New("storage.s3.region is required")
	}
	if strings.TrimSpace(storage.S3.AccessKeyID) == "" || strings.TrimSpace(storage.S3.SecretAccessKey) == "" {
		return errors.New("storage.s3.access_key_id and storage.s3.secret_access_key are required")
	}
	return nil
}

func validate(cfg Config) error {
	if strings.TrimSpace(cfg.Env) == "" {
		return errors.New("env is required")
	}
	if cfg.Env != EnvironmentDev && cfg.Env != EnvironmentProd {
		return fmt.Errorf("env must be %q or %q", EnvironmentDev, EnvironmentProd)
	}
	if strings.TrimSpace(cfg.Server.Addr) == "" {
		return errors.New("server.addr is required")
	}
	if strings.TrimSpace(cfg.Database.URL) == "" {
		return errors.New("database.url is required")
	}
	if err := validateDatabaseConfig(cfg.Database); err != nil {
		return err
	}
	if strings.TrimSpace(cfg.Redis.URL) == "" {
		return errors.New("redis.url is required")
	}
	if strings.TrimSpace(cfg.NATS.URL) == "" {
		return errors.New("nats.url is required")
	}
	if err := validateBrainRuntimeConfig(cfg.EnvironmentRunner, cfg.CodeSession); err != nil {
		return err
	}
	if err := validateNATSStreams(cfg.NATS); err != nil {
		return err
	}
	if err := validateBootstrapConfig(cfg.Bootstrap); err != nil {
		return err
	}
	if err := validateAuthConfig(cfg.Env, cfg.Auth); err != nil {
		return err
	}
	if err := validateEnvironmentPrebuildConfig(cfg.EnvironmentPrebuilds, cfg.E2B); err != nil {
		return err
	}
	if err := validateEnvironmentPackageConfig(cfg.EnvironmentPackages); err != nil {
		return err
	}
	if err := validateStorageConfig(cfg.Storage); err != nil {
		return err
	}
	if err := validatePositiveValues(cfg); err != nil {
		return err
	}
	if err := validatePricing(cfg.Pricing); err != nil {
		return err
	}
	if err := ValidateTranscriptArchive(cfg.TranscriptArchive); err != nil {
		return err
	}
	if err := validateTunnelDomainSuffix(cfg.Tunnel.DomainSuffix); err != nil {
		return err
	}
	if err := validateTunnelPublicBaseURL(cfg.Tunnel.PublicBaseURL); err != nil {
		return err
	}
	if err := ValidateMasterKey(cfg.Vault.MasterKey); err != nil {
		return err
	}
	if err := validateTelemetryConfig(cfg.Telemetry); err != nil {
		return err
	}
	if err := validateSessionPorts(cfg.Env, cfg.SessionPorts); err != nil {
		return err
	}
	if err := validateCodeSessionSandboxAPIBaseURL(cfg.Env, cfg.CodeSession); err != nil {
		return err
	}
	if err := validateOAuthServiceBindings(cfg.Vault.OAuthServiceBindings); err != nil {
		return err
	}
	if err := validatePlatformOAuthClients(cfg.Vault.PlatformOAuthClients); err != nil {
		return err
	}
	if err := validateGitSSHtoHTTPSHosts(cfg.EnvironmentRunner.GitSSHtoHTTPSHosts); err != nil {
		return err
	}
	if err := validateEnvironmentManagerArtifact(cfg.EnvironmentRunner.ManagerArtifact); err != nil {
		return err
	}
	return validateCodeSessionUpstreamProxyMITMConfig(cfg.CodeSession)
}

func (cfg RuntimeCostConfig) HourlyUSD() (*big.Rat, error) {
	if cfg.USDPerHour == "" {
		return nil, nil
	}
	rate, ok := new(big.Rat).SetString(cfg.USDPerHour)
	if !ok || rate.Sign() <= 0 {
		return nil, errors.New("runtime_cost.usd_per_hour must be a positive decimal")
	}
	return rate, nil
}

func validateNATSStreams(cfg NATSConfig) error {
	if err := validateStreamLimits("nats.webhook_stream", cfg.WebhookStream); err != nil {
		return err
	}
	if err := validateStreamLimits("nats.telemetry_export_stream", cfg.TelemetryExportStream); err != nil {
		return err
	}
	return validateWorkerEventStream(cfg.WorkerEventStream)
}

func validateBootstrapConfig(cfg BootstrapConfig) error {
	required := []struct {
		name  string
		value string
	}{
		{name: "bootstrap.workspace_name", value: cfg.WorkspaceName},
		{name: "bootstrap.organization_name", value: cfg.OrganizationName},
		{name: "bootstrap.workspace_external_id", value: cfg.WorkspaceExternalID},
		{name: "bootstrap.user_external_id", value: cfg.UserExternalID},
		{name: "bootstrap.user_email", value: cfg.UserEmail},
		{name: "bootstrap.user_name", value: cfg.UserName},
		{name: "bootstrap.api_key_external_id", value: cfg.APIKeyExternalID},
	}
	for _, field := range required {
		if strings.TrimSpace(field.value) == "" {
			return fmt.Errorf("%s is required", field.name)
		}
	}
	address, err := mail.ParseAddress(cfg.UserEmail)
	if err != nil || address.Address != cfg.UserEmail {
		return errors.New("bootstrap.user_email must be a valid email address")
	}
	return nil
}

func validateAuthConfig(environment string, cfg AuthConfig) error {
	for _, domain := range cfg.AllowedEmailDomains {
		valid, _ := regexp.MatchString(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`, domain)
		if !valid || len(domain) > 253 {
			return errors.New("auth.allowed_email_domains must contain exact email domains without @ or wildcards")
		}
	}

	if cfg.ConsoleURL != "" {
		u, err := url.Parse(cfg.ConsoleURL)
		if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
			return errors.New("auth.console_url must be an HTTP(S) origin without userinfo, path, query or fragment")
		}
		switch u.Scheme {
		case "https":
		case "http":
			if environment != EnvironmentDev {
				return errors.New("auth.console_url must use HTTPS outside env dev")
			}
		default:
			return errors.New("auth.console_url must be an HTTP(S) origin without userinfo, path, query or fragment")
		}
	}
	if (cfg.Feishu.AppID != "" || cfg.Feishu.AppSecret != "") && (cfg.Feishu.AppID == "" || strings.TrimSpace(cfg.Feishu.AppSecret) == "") {
		return errors.New("auth.feishu.app_id and auth.feishu.app_secret must be configured together")
	}
	if cfg.SMTP.Addr == "" && cfg.SMTP.Username == "" && cfg.SMTP.Password == "" {
		return nil
	}
	host, port, err := net.SplitHostPort(cfg.SMTP.Addr)
	if err != nil || host == "" || port == "" {
		return errors.New("auth.smtp.addr must include a host and port")
	}
	address, err := mail.ParseAddress(cfg.SMTP.Username)
	if err != nil || address.Address != cfg.SMTP.Username {
		return errors.New("auth.smtp.username must be a valid email address")
	}
	if strings.TrimSpace(cfg.SMTP.Password) == "" {
		return errors.New("auth.smtp.password is required")
	}
	return nil
}

// FindPlatformOAuthClient returns the registry entry whose mcp_server_url
// exactly matches (after TrimSpace) the given MCP server URL.
func FindPlatformOAuthClient(clients []PlatformOAuthClientConfig, mcpServerURL string) (PlatformOAuthClientConfig, bool) {
	want := strings.TrimSpace(mcpServerURL)
	if want == "" {
		return PlatformOAuthClientConfig{}, false
	}
	for _, client := range clients {
		if strings.TrimSpace(client.MCPServerURL) == want {
			client.MCPServerURL = want
			client.ClientID = strings.TrimSpace(client.ClientID)
			client.ClientSecret = strings.TrimSpace(client.ClientSecret)
			return client, true
		}
	}
	return PlatformOAuthClientConfig{}, false
}

func validatePlatformOAuthClients(clients []PlatformOAuthClientConfig) error {
	seen := make(map[string]struct{}, len(clients))
	for i, client := range clients {
		prefix := fmt.Sprintf("vault.platform_oauth_clients[%d]", i)
		mcpURL := strings.TrimSpace(client.MCPServerURL)
		clientID := strings.TrimSpace(client.ClientID)
		if mcpURL == "" {
			return fmt.Errorf("%s.mcp_server_url is required", prefix)
		}
		if clientID == "" {
			return fmt.Errorf("%s.client_id is required", prefix)
		}
		if _, ok := seen[mcpURL]; ok {
			return fmt.Errorf("%s.mcp_server_url %q is duplicated", prefix, mcpURL)
		}
		seen[mcpURL] = struct{}{}
	}
	return nil
}

// validateGitSSHtoHTTPSHosts validates and normalizes hosts in place (trim + lower-case).
// The slice header is shared with Config after YAML load, so Load observes the rewrite.
func validateGitSSHtoHTTPSHosts(hosts []string) error {
	seen := make(map[string]struct{}, len(hosts))
	for i, raw := range hosts {
		prefix := fmt.Sprintf("environment_runner.git_ssh_to_https_hosts[%d]", i)
		host := strings.ToLower(strings.TrimSpace(raw))
		if host == "" {
			return fmt.Errorf("%s is empty", prefix)
		}
		if err := validateGitSSHtoHTTPSHost(host); err != nil {
			return fmt.Errorf("%s: %w", prefix, err)
		}
		if _, ok := seen[host]; ok {
			return fmt.Errorf("%s %q is duplicated", prefix, host)
		}
		seen[host] = struct{}{}
		hosts[i] = host
	}
	return nil
}

// validateGitSSHtoHTTPSHost accepts only bare DNS hostnames: dot-separated
// labels of [a-z0-9-], each starting and ending with an alphanumeric.
// Callers must pass already lower-cased hostnames.
func validateGitSSHtoHTTPSHost(host string) error {
	if host == "" {
		return errors.New("must be a bare hostname")
	}
	for _, label := range strings.Split(host, ".") {
		if err := validateGitSSHtoHTTPSHostLabel(label); err != nil {
			return err
		}
	}
	return nil
}

func validateGitSSHtoHTTPSHostLabel(label string) error {
	if label == "" {
		return errors.New("must be a bare hostname")
	}
	for i := 0; i < len(label); i++ {
		c := label[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '-' && i > 0 && i < len(label)-1:
		default:
			return errors.New("must be a bare hostname")
		}
	}
	return nil
}

func validateTunnelPublicBaseURL(value string) error {
	if value == "" {
		return nil
	}
	if strings.TrimSpace(value) != value {
		return errors.New("tunnel.public_base_url must not contain surrounding whitespace")
	}
	parsed, err := url.Parse(value)
	if err != nil || !parsed.IsAbs() || parsed.Host == "" || parsed.Hostname() == "" {
		return errors.New("tunnel.public_base_url must be an absolute HTTP(S) origin")
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || strings.Contains(value, "#") || (parsed.Path != "" && parsed.Path != "/") {
		return errors.New("tunnel.public_base_url must be an absolute HTTP(S) origin")
	}
	if port := parsed.Port(); port != "" {
		portNumber, err := strconv.Atoi(port)
		if err != nil || portNumber < 1 || portNumber > 65535 {
			return errors.New("tunnel.public_base_url port must be between 1 and 65535")
		}
	}
	return nil
}

func validateTunnelDomainSuffix(value string) error {
	if value == "" {
		return errors.New("tunnel.domain_suffix is required")
	}
	return validateLowercaseDNSName("tunnel.domain_suffix", value)
}

func validateLowercaseDNSName(field, value string) error {
	invalid := fmt.Errorf("%s must be a lowercase DNS name", field)
	if value != strings.ToLower(value) || strings.TrimSpace(value) != value || len(value) > 253 {
		return invalid
	}
	for _, label := range strings.Split(value, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return invalid
		}
		for _, char := range label {
			if (char < 'a' || char > 'z') && (char < '0' || char > '9') && char != '-' {
				return invalid
			}
		}
	}
	return nil
}

func (m LocalKeyConfig) inlineKEKSet() bool {
	return strings.TrimSpace(m.Kek) != ""
}

func (m LocalKeyConfig) fileKEKSet() bool {
	return strings.TrimSpace(m.KekFile) != ""
}

// KEKConfigured reports whether either inline kek or kek_file is set.
func (m LocalKeyConfig) KEKConfigured() bool {
	return m.inlineKEKSet() || m.fileKEKSet()
}

// EffectiveVersion returns the current wrap key version. Unset/0 defaults to 1
// so single-key deployments need not declare version explicitly.
func (m LocalKeyConfig) EffectiveVersion() int64 {
	if m.Version == 0 {
		return 1
	}
	return m.Version
}

func ValidateMasterKey(mk MasterKeyConfig) error {
	selected := mk.EffectiveProvider()
	switch selected {
	case "local", "aliyun_kms", "hashicorp_vault":
	default:
		return errors.New("unsupported vault.master_key.provider")
	}
	for _, provider := range []struct {
		name       string
		configured bool
		validate   func(MasterKeyConfig) error
	}{
		{"local", mk.Local != nil, validateLocalMasterKey},
		{"aliyun_kms", mk.AliyunKMS != nil, validateAliyunKMSMasterKey},
		{"hashicorp_vault", mk.HashicorpVault != nil, validateHashicorpVaultMasterKey},
	} {
		if provider.configured || provider.name == selected {
			if err := provider.validate(mk); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateLocalMasterKey requires one KEK source per key and unique positive
// decrypt-only versions that do not collide with the current wrap version.
func validateLocalMasterKey(mk MasterKeyConfig) error {
	local := mk.Local
	if local == nil {
		return errors.New("vault.master_key.local is required")
	}
	switch {
	case local.inlineKEKSet() && local.fileKEKSet():
		return errors.New("configure at most one of vault.master_key.local.kek or kek_file")
	case !local.KEKConfigured():
		return errors.New("vault.master_key.local.kek or kek_file is required")
	}
	if local.Version < 0 {
		return errors.New("vault.master_key.local.version must be >= 0")
	}
	currentVersion := local.EffectiveVersion()
	seen := map[int64]struct{}{currentVersion: {}}
	for i, entry := range local.DecryptOnly {
		prefix := fmt.Sprintf("vault.master_key.local.decrypt_only[%d]", i)
		if entry.Version <= 0 {
			return fmt.Errorf("%s.version must be a positive integer", prefix)
		}
		if _, ok := seen[entry.Version]; ok {
			if entry.Version == currentVersion {
				return fmt.Errorf("%s.version %d collides with vault.master_key.local.version", prefix, entry.Version)
			}
			return fmt.Errorf("%s.version %d is duplicated", prefix, entry.Version)
		}
		seen[entry.Version] = struct{}{}
		inline := strings.TrimSpace(entry.Kek) != ""
		file := strings.TrimSpace(entry.KekFile) != ""
		switch {
		case inline && file:
			return fmt.Errorf("%s: configure at most one of kek or kek_file", prefix)
		case !inline && !file:
			return fmt.Errorf("%s: kek or kek_file is required", prefix)
		}
	}
	return nil
}

func validateAliyunKMSMasterKey(mk MasterKeyConfig) error {
	if mk.AliyunKMS == nil || mk.AliyunKMS.Endpoint == "" || mk.AliyunKMS.KeyID == "" {
		return errors.New("vault.master_key.aliyun_kms.endpoint and key_id are required")
	}
	if (mk.AliyunKMS.AccessKeyID == "") != (mk.AliyunKMS.AccessKeySecret == "") || (mk.AliyunKMS.SecurityToken != "" && mk.AliyunKMS.AccessKeyID == "") {
		return errors.New("vault.master_key.aliyun_kms: access_key_id and access_key_secret must be configured together; security_token requires both")
	}
	return nil
}

func validateHashicorpVaultMasterKey(mk MasterKeyConfig) error {
	v := mk.HashicorpVault
	if v == nil || strings.TrimSpace(v.Address) == "" || strings.TrimSpace(v.KeyName) == "" {
		return errors.New("vault.master_key.hashicorp_vault: address and key_name are required")
	}
	if (strings.TrimSpace(v.Token) == "") == (strings.TrimSpace(v.TokenFile) == "") {
		return errors.New("vault.master_key.hashicorp_vault: configure exactly one of token or token_file")
	}
	return nil
}

func validateCodeSessionSandboxAPIBaseURL(environment string, cfg CodeSessionConfig) error {
	baseURL := strings.TrimSpace(cfg.SandboxAPIBaseURL)
	if baseURL == "" {
		return nil
	}
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return errors.New("code_session.sandbox_api_base_url must be an absolute HTTP(S) URL")
	}
	if environment == EnvironmentProd && parsed.Scheme != "https" {
		return errors.New("code_session.sandbox_api_base_url must use HTTPS in production")
	}
	return nil
}

func validatePositiveValues(cfg Config) error {
	checks := []struct {
		name  string
		valid bool
	}{
		{name: "brain_image_attachments.max_object_bytes", valid: cfg.BrainImageAttachments.MaxObjectBytes > 0 && cfg.BrainImageAttachments.MaxObjectBytes <= 4<<20},
		{name: "storage.max_file_bytes", valid: cfg.Storage.MaxFileBytes > 0},
		{name: "nats.connect_timeout", valid: cfg.NATS.ConnectTimeout > 0},
		{name: "nats.drain_timeout", valid: cfg.NATS.DrainTimeout > 0},
		{name: "storage.workspace_limit_bytes", valid: cfg.Storage.WorkspaceLimitBytes > 0},
		{name: "tunnel.poll_timeout", valid: cfg.Tunnel.PollTimeout > 0 && cfg.Tunnel.PollTimeout <= 30*time.Second},
		{name: "tunnel.request_timeout", valid: cfg.Tunnel.RequestTimeout >= time.Second && cfg.Tunnel.RequestTimeout <= 10*time.Minute},
		{name: "tunnel.presence_ttl", valid: cfg.Tunnel.PresenceTTL > 0},
		{name: "tunnel.tombstone_ttl", valid: cfg.Tunnel.TombstoneTTL > 0},
		{name: "tunnel.command_stream.max_bytes", valid: cfg.Tunnel.CommandStream.MaxBytes > 0},
		{name: "tunnel.max_body_bytes", valid: cfg.Tunnel.MaxBodyBytes > 0},
		{name: "tunnel.max_header_bytes", valid: cfg.Tunnel.MaxHeaderBytes > 0},
		{name: "tunnel.max_header_value_bytes", valid: cfg.Tunnel.MaxHeaderValueBytes > 0},
		{name: "batch.worker_concurrency", valid: cfg.Batch.WorkerConcurrency > 0},
		{name: "batch.max_requests", valid: cfg.Batch.MaxRequests > 0},
		{name: "batch.max_body_bytes", valid: cfg.Batch.MaxBodyBytes > 0},
		{name: "batch.result_retention_days", valid: cfg.Batch.ResultRetentionDays > 0},
		{name: "batch.upstream_timeout", valid: cfg.Batch.UpstreamTimeout > 0},
		{name: "batch.job_lease_duration", valid: cfg.Batch.JobLeaseDuration > 0},
		{name: "batch.job_lease_heartbeat_interval", valid: cfg.Batch.JobLeaseHeartbeatInterval > 0},
		{name: "batch.expiry_sweep_interval", valid: cfg.Batch.ExpirySweepInterval > 0},
		{name: "e2b.request_timeout", valid: cfg.E2B.RequestTimeout > 0},
		{name: "sandbox_lifecycle.idle_timeout", valid: cfg.SandboxLifecycle.IdleTimeout > 0},
		{name: "e2b.sandbox_timeout", valid: cfg.E2B.SandboxTimeout > 0},
		{name: "environment_runner.concurrency", valid: cfg.EnvironmentRunner.Concurrency > 0},
		{name: "environment_runner.package_provision_timeout", valid: cfg.EnvironmentRunner.PackageProvisionTimeout > 0},
		{name: "webhook.concurrency", valid: cfg.Webhook.Concurrency > 0},
		{name: "webhook.timeout", valid: cfg.Webhook.Timeout > 0},
		{name: "webhook.max_attempts", valid: cfg.Webhook.MaxAttempts > 0},
		{name: "webhook.failure_disable_after", valid: cfg.Webhook.FailureDisableAfter > 0},
		{name: "telemetry_export.concurrency", valid: cfg.TelemetryExport.Concurrency > 0},
		{name: "telemetry_export.timeout", valid: cfg.TelemetryExport.Timeout > 0},
		{name: "telemetry_export.max_attempts", valid: cfg.TelemetryExport.MaxAttempts > 0},
		{name: "telemetry_export.failure_disable_after", valid: cfg.TelemetryExport.FailureDisableAfter > 0},
	}
	for _, check := range checks {
		if !check.valid {
			return fmt.Errorf("%s must be greater than zero", check.name)
		}
	}
	if cfg.Tunnel.CommandStream.MaxMsgs != -1 && cfg.Tunnel.CommandStream.MaxMsgs <= 0 {
		return errors.New("tunnel.command_stream.max_msgs must be -1 or greater than zero")
	}
	if _, err := cfg.RuntimeCost.HourlyUSD(); err != nil {
		return err
	}
	return nil
}

func ValidateObservabilityConfig(cfg ObservabilityConfig) error {
	if !cfg.Enabled {
		return nil
	}
	if cfg.OTLP.MaxRequestBytes <= 0 {
		return errors.New("observability.otlp.max_request_bytes must be greater than zero")
	}
	if cfg.OTLP.ForwardTimeout <= 0 {
		return errors.New("observability.otlp.forward_timeout must be greater than zero")
	}
	switch strings.TrimSpace(cfg.Backend) {
	case ObservabilityBackendOpenObserve:
		return validateOpenObserveConfig(cfg.OpenObserve)
	default:
		return fmt.Errorf("observability.backend must be %q when observability.enabled is true", ObservabilityBackendOpenObserve)
	}
}

func validateOpenObserveConfig(cfg OpenObserveConfig) error {
	required := []struct {
		name  string
		value string
	}{
		{name: "observability.openobserve.base_url", value: cfg.BaseURL},
		{name: "observability.openobserve.organization", value: cfg.Organization},
		{name: "observability.openobserve.logs_stream", value: cfg.LogsStream},
		{name: "observability.openobserve.ingestion.username", value: cfg.Ingestion.Username},
		{name: "observability.openobserve.ingestion.password", value: cfg.Ingestion.Password},
		{name: "observability.openobserve.query.username", value: cfg.Query.Username},
		{name: "observability.openobserve.query.password", value: cfg.Query.Password},
	}
	for _, field := range required {
		if strings.TrimSpace(field.value) == "" {
			return fmt.Errorf("%s is required when observability.enabled is true", field.name)
		}
	}
	if cfg.Query.Timeout <= 0 {
		return errors.New("observability.openobserve.query.timeout must be greater than zero")
	}
	baseURL, err := url.Parse(strings.TrimSpace(cfg.BaseURL))
	if err != nil || baseURL.Host == "" || (baseURL.Scheme != "http" && baseURL.Scheme != "https") ||
		baseURL.User != nil || baseURL.RawQuery != "" || baseURL.Fragment != "" {
		return errors.New("observability.openobserve.base_url must be an absolute HTTP(S) URL without userinfo, query, or fragment")
	}
	return nil
}

// validateCodeSessionUpstreamProxyMITMConfig 只在 MITM 开启时校验稳定私钥输入合同：
// 私钥必须配置为已存在的普通文件，且不会被本服务改写；MITM 关闭时该配置保持休眠。
func validateCodeSessionUpstreamProxyMITMConfig(cfg CodeSessionConfig) error {
	if !cfg.UpstreamProxyMITMEnabled {
		return nil
	}
	keyFile := strings.TrimSpace(cfg.UpstreamProxyCAKeyFile)
	if keyFile == "" {
		return errors.New("CCR upstream proxy MITM requires a stable CA private key")
	}

	keyInfo, err := os.Stat(keyFile)
	if err != nil {
		return fmt.Errorf("CCR upstream proxy stable CA private key must be an existing regular file: %w", err)
	}
	if !keyInfo.Mode().IsRegular() {
		return errors.New("CCR upstream proxy stable CA private key must be an existing regular file")
	}
	return nil
}
