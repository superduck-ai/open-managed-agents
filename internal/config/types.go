package config

import (
	"time"
)

const (
	EnvironmentDev                  = "dev"
	EnvironmentProd                 = "prod"
	StorageTypeS3                   = "s3"
	ObservabilityBackendOpenObserve = "openobserve"
)

type ChannelsConfig struct {
	OMAURL string `yaml:"oma_url"`
}

type Config struct {
	BrainImageAttachments    BrainImageAttachmentConfig `yaml:"brain_image_attachments"`
	Channels                 ChannelsConfig             `yaml:"channels"`
	LLMProviderPresetsFile   string                     `yaml:"llm_provider_presets_file"`
	LLMModelCapabilitiesFile string                     `yaml:"llm_model_capabilities_file"`
	OptionalConfigFile       string                     `yaml:"optional_config_file,omitempty"`
	WebTools                 WebToolsConfig             `yaml:"web_tools"`
	EnvironmentPackages      EnvironmentPackageConfig   `yaml:"environment_packages"`
	EnvironmentPrebuilds     EnvironmentPrebuildConfig  `yaml:"environment_prebuilds"`
	TranscriptArchive        TranscriptArchiveConfig    `yaml:"transcript_archive"`
	HarnessTranscript        HarnessTranscriptConfig    `yaml:"harness_transcript"`
	Env                      string                     `yaml:"env"`
	Server                   ServerConfig               `yaml:"server"`
	Database                 DatabaseConfig             `yaml:"database"`
	Redis                    RedisConfig                `yaml:"redis"`
	NATS                     NATSConfig                 `yaml:"nats"`
	Auth                     AuthConfig                 `yaml:"auth"`
	Tunnel                   TunnelConfig               `yaml:"tunnel"`
	Storage                  StorageConfig              `yaml:"storage"`
	Batch                    BatchConfig                `yaml:"batch"`
	SandboxLifecycle         SandboxLifecycleConfig     `yaml:"sandbox_lifecycle"`
	SessionPorts             SessionPortsConfig         `yaml:"session_ports"`
	E2B                      E2BConfig                  `yaml:"e2b"`
	EnvironmentRunner        EnvironmentRunnerConfig    `yaml:"environment_runner"`
	CodeSession              CodeSessionConfig          `yaml:"code_session"`
	Observability            ObservabilityConfig        `yaml:"observability"`
	Telemetry                TelemetryConfig            `yaml:"telemetry"`
	Webhook                  WebhookConfig              `yaml:"webhook"`
	TelemetryExport          TelemetryExportConfig      `yaml:"telemetry_export"`
	Vault                    VaultConfig                `yaml:"vault"`
	Bootstrap                BootstrapConfig            `yaml:"bootstrap"`
	Pricing                  PricingConfig              `yaml:"pricing"`
	RuntimeCost              RuntimeCostConfig          `yaml:"runtime_cost"`

	defaultOptionalConfigFile string `yaml:"-"`
}

type WebToolsConfig struct {
	SearchProvider string                           `yaml:"search_provider"`
	Providers      map[string]WebToolProviderConfig `yaml:"providers"`
}

type WebToolProviderConfig struct {
	APIKey string `yaml:"api_key"`
}

// VaultConfig configures at-rest encryption for vault credential secrets and
// optional Platform OAuth Clients used during vault MCP OAuth enrollment.
type VaultConfig struct {
	OAuthServiceBindings []OAuthServiceBindingConfig `yaml:"oauth_service_bindings"`
	MasterKey            MasterKeyConfig             `yaml:"master_key"`
	PlatformOAuthClients []PlatformOAuthClientConfig `yaml:"platform_oauth_clients"`
}

type OAuthServiceBindingConfig struct {
	ServiceURL          string `yaml:"service_url"`
	CredentialTargetURL string `yaml:"credential_target_url"`
}

// PlatformOAuthClientConfig is one deployment-owned OAuth client bound to an
// exact mcp_server_url. When vault-auth/start has no BYO client_id, a matching
// entry supplies client_id/client_secret before falling back to DCR.
type PlatformOAuthClientConfig struct {
	MCPServerURL string `yaml:"mcp_server_url"`
	ClientID     string `yaml:"client_id"`
	ClientSecret string `yaml:"client_secret"`
}

// MasterKeyConfig selects the provider that wraps per-secret DEKs. An omitted
// provider preserves the local KEK configuration and rotation contract.
type MasterKeyConfig struct {
	Provider       string                `yaml:"provider"`
	Local          *LocalKeyConfig       `yaml:"local,omitempty"`
	AliyunKMS      *AliyunKMSConfig      `yaml:"aliyun_kms,omitempty"`
	HashicorpVault *HashicorpVaultConfig `yaml:"hashicorp_vault,omitempty"`
}

// LocalKeyConfig holds the current KEK and keys retained for decrypting old envelopes.
type LocalKeyConfig struct {
	Kek         string                 `yaml:"kek"`
	KekFile     string                 `yaml:"kek_file"`
	Version     int64                  `yaml:"version"`
	DecryptOnly []DecryptOnlyKeyConfig `yaml:"decrypt_only"`
}

type HashicorpVaultConfig struct {
	Address      string `yaml:"address"`
	TransitMount string `yaml:"transit_mount"`
	KeyName      string `yaml:"key_name"`
	TokenFile    string `yaml:"token_file"`
	Token        string `yaml:"token,omitempty"`
	CAFile       string `yaml:"ca_file,omitempty"`
}

// AliyunKMSConfig contains deployment inputs, never key material. Empty access
// keys select the official SDK workload identity providers (ACK RRSA first, then ECS RAM).
type AliyunKMSConfig struct {
	Endpoint        string `yaml:"endpoint"`
	KeyID           string `yaml:"key_id"`
	AccessKeyID     string `yaml:"access_key_id"`
	AccessKeySecret string `yaml:"access_key_secret"`
	SecurityToken   string `yaml:"security_token"`
}

// EffectiveProvider preserves existing local deployments when provider is unset.
func (m MasterKeyConfig) EffectiveProvider() string {
	if m.Provider == "" {
		return "local"
	}
	return m.Provider
}

// DecryptOnlyKeyConfig is a prior KEK retained only for Open. Version is
// required and must not collide with the current master_key.local.version.
type DecryptOnlyKeyConfig struct {
	Version int64  `yaml:"version"`
	Kek     string `yaml:"kek"`
	KekFile string `yaml:"kek_file"`
}

type RuntimeCostConfig struct {
	USDPerHour string `yaml:"usd_per_hour"`
}

type ServerConfig struct {
	Addr            string `yaml:"addr"`
	DiagnosticsAddr string `yaml:"diagnostics_addr"`
}

type DatabaseConfig struct {
	URL         string `yaml:"url"`
	AutoMigrate bool   `yaml:"auto_migrate"`
	MaxConns    int    `yaml:"max_conns"`
}

type RedisConfig struct {
	URL string `yaml:"url"`
}

type WorkerEventStreamConfig struct {
	ConsumerInactiveThreshold time.Duration `yaml:"consumer_inactive_threshold"`
	MaxBytes                  int64         `yaml:"max_bytes"`
	MaxAge                    time.Duration `yaml:"max_age"`
	Replicas                  int           `yaml:"replicas"`
	MaxMsgSize                int32         `yaml:"max_msg_size"`
}

type WebhookStreamConfig struct {
	MaxBytes int64         `yaml:"max_bytes"`
	MaxAge   time.Duration `yaml:"max_age"`
	Replicas int           `yaml:"replicas"`
}

type NATSConfig struct {
	WebhookStream         WebhookStreamConfig     `yaml:"webhook_stream"`
	TelemetryExportStream WebhookStreamConfig     `yaml:"telemetry_export_stream"`
	WorkerEventStream     WorkerEventStreamConfig `yaml:"worker_event_stream"`
	URL                   string                  `yaml:"url"`
	ConnectTimeout        time.Duration           `yaml:"connect_timeout"`
	DrainTimeout          time.Duration           `yaml:"drain_timeout"`
}

type AuthConfig struct {
	AllowedEmailDomains []string        `yaml:"allowed_email_domains"`
	SMTP                EmailSMTPConfig `yaml:"smtp"`
	Feishu              FeishuConfig    `yaml:"feishu"`
	ConsoleURL          string          `yaml:"console_url"`
}

type FeishuConfig struct {
	AppID     string `yaml:"app_id"`
	AppSecret string `yaml:"app_secret"`
}

type EmailSMTPConfig struct {
	Addr     string `yaml:"addr"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

type TunnelConfig struct {
	PublicBaseURL       string                    `yaml:"public_base_url"`
	DomainSuffix        string                    `yaml:"domain_suffix"`
	PollTimeout         time.Duration             `yaml:"poll_timeout"`
	RequestTimeout      time.Duration             `yaml:"request_timeout"`
	PresenceTTL         time.Duration             `yaml:"presence_ttl"`
	TombstoneTTL        time.Duration             `yaml:"tombstone_ttl"`
	CommandStream       TunnelCommandStreamConfig `yaml:"command_stream"`
	MaxBodyBytes        int64                     `yaml:"max_body_bytes"`
	MaxHeaderBytes      int64                     `yaml:"max_header_bytes"`
	MaxHeaderValueBytes int64                     `yaml:"max_header_value_bytes"`
}

type TunnelCommandStreamConfig struct {
	MaxBytes int64 `yaml:"max_bytes"`
	MaxMsgs  int64 `yaml:"max_msgs"`
}

type StorageConfig struct {
	Type                string   `yaml:"type"`
	S3                  S3Config `yaml:"s3"`
	MaxFileBytes        int64    `yaml:"max_file_bytes"`
	WorkspaceLimitBytes int64    `yaml:"workspace_limit_bytes"`
}

type S3Config struct {
	Endpoint        string `yaml:"endpoint"`
	Bucket          string `yaml:"bucket"`
	Region          string `yaml:"region"`
	AccessKeyID     string `yaml:"access_key_id"`
	SecretAccessKey string `yaml:"secret_access_key"`
	ForcePathStyle  bool   `yaml:"force_path_style"`
}

type BatchConfig struct {
	WorkerEnabled             bool          `yaml:"worker_enabled"`
	WorkerConcurrency         int           `yaml:"worker_concurrency"`
	MaxRequests               int           `yaml:"max_requests"`
	MaxBodyBytes              int64         `yaml:"max_body_bytes"`
	ResultRetentionDays       int           `yaml:"result_retention_days"`
	UpstreamTimeout           time.Duration `yaml:"upstream_timeout"`
	JobLeaseDuration          time.Duration `yaml:"job_lease_duration"`
	JobLeaseHeartbeatInterval time.Duration `yaml:"job_lease_heartbeat_interval"`
	ExpirySweepInterval       time.Duration `yaml:"expiry_sweep_interval"`
}

type E2BConfig struct {
	LocalPortLookup  bool          `yaml:"local_port_lookup"`
	LocalServiceHost string        `yaml:"local_service_host"`
	APIKey           string        `yaml:"api_key"`
	AccessToken      string        `yaml:"access_token"`
	Domain           string        `yaml:"domain"`
	APIURL           string        `yaml:"api_url"`
	SandboxURL       string        `yaml:"sandbox_url"`
	Debug            bool          `yaml:"debug"`
	Template         string        `yaml:"template"`
	RequestTimeout   time.Duration `yaml:"request_timeout"`
	SandboxTimeout   time.Duration `yaml:"sandbox_timeout"`
}

type EnvironmentRunnerConfig struct {
	HarnessLLMShadow              bool                             `yaml:"harness_llm_shadow"`
	BrainSandboxPrewarm           bool                             `yaml:"brain_sandbox_prewarm"`
	AgentMode                     string                           `yaml:"agent_mode"`
	CloudHarness                  bool                             `yaml:"cloud_harness"`
	SandboxProvisionConcurrency   int                              `yaml:"sandbox_provision_concurrency"`
	SandboxProvisionTimeout       time.Duration                    `yaml:"sandbox_provision_timeout"`
	SandboxToolExecuteConcurrency int                              `yaml:"sandbox_tool_execute_concurrency"`
	SandboxMCPPort                int                              `yaml:"sandbox_mcp_port"`
	SandboxMCPPath                string                           `yaml:"sandbox_mcp_path"`
	Enabled                       bool                             `yaml:"enabled"`
	Concurrency                   int                              `yaml:"concurrency"`
	PackageProvisionTimeout       time.Duration                    `yaml:"package_provision_timeout"`
	ManagerArtifact               EnvironmentManagerArtifactConfig `yaml:"manager_artifact"`
	ClaudePath                    string                           `yaml:"claude_path"`
	// GitSSHtoHTTPSHosts lists extra hosts whose SSH remotes are rewritten to
	// HTTPS via GIT_CONFIG insteadOf (scp-like git@host: and ssh://git@host/).
	// github.com is always included by the environment-manager launcher.
	// After config Load/validate, entries are trimmed and lower-cased in place.
	GitSSHtoHTTPSHosts []string `yaml:"git_ssh_to_https_hosts"`
}

type EnvironmentManagerArtifactConfig struct {
	Path    string `yaml:"path"`
	URL     string `yaml:"url"`
	SHA256  string `yaml:"sha256"`
	Version string `yaml:"version"`
}

func (c EnvironmentManagerArtifactConfig) Enabled() bool {
	return c.Path != "" || c.URL != ""
}

type CodeSessionConfig struct {
	SandboxAPIBaseURL        string `yaml:"sandbox_api_base_url"`
	JWTSigningPrivateKeyFile string `yaml:"jwt_signing_private_key_file"`
	// UpstreamProxyMITMEnabled 开启后，CCR CONNECT 会在服务端终止客户端 TLS，按 HTTP 转发，再独立验证真实上游 TLS。
	UpstreamProxyMITMEnabled bool `yaml:"upstream_proxy_mitm_enabled"`
	// UpstreamProxyCAKeyFile 是外部提供的稳定 CA 私钥，仅在 MITM 开启时校验和读取，且只能挂载到 API server。
	// MITM 开启后，服务启动时读取私钥并在内存中签发根证书；私钥绝不能进入 sandbox。
	UpstreamProxyCAKeyFile string `yaml:"upstream_proxy_ca_key_file"`
	// UpstreamProxyDisableSSRFProtection 是仅供本地 fake-IP/TUN 排障使用的危险开关；生产环境必须保持 false。
	UpstreamProxyDisableSSRFProtection bool   `yaml:"upstream_proxy_disable_ssrf_protection"`
	BrainClaimTokenFile                string `yaml:"brain_claim_token_file"`
}

type ObservabilityConfig struct {
	Enabled               bool                    `yaml:"enabled"`
	ContentCaptureEnabled bool                    `yaml:"content_capture_enabled"`
	OTLP                  ObservabilityOTLPConfig `yaml:"otlp"`
	Backend               string                  `yaml:"backend"`
	OpenObserve           OpenObserveConfig       `yaml:"openobserve"`
}

type OpenObserveConfig struct {
	BaseURL      string                   `yaml:"base_url"`
	Organization string                   `yaml:"organization"`
	LogsStream   string                   `yaml:"logs_stream"`
	SpansStream  string                   `yaml:"spans_stream"`
	Ingestion    BackendCredentialsConfig `yaml:"ingestion"`
	Query        BackendQueryConfig       `yaml:"query"`
}

type BackendCredentialsConfig struct {
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

type BackendQueryConfig struct {
	Username string        `yaml:"username"`
	Password string        `yaml:"password"`
	Timeout  time.Duration `yaml:"timeout"`
}

type ObservabilityOTLPConfig struct {
	MaxRequestBytes int64         `yaml:"max_request_bytes"`
	ForwardTimeout  time.Duration `yaml:"forward_timeout"`
}

type WebhookConfig struct {
	Concurrency         int           `yaml:"concurrency"`
	WorkerEnabled       bool          `yaml:"worker_enabled"`
	Timeout             time.Duration `yaml:"timeout"`
	FailureDisableAfter time.Duration `yaml:"failure_disable_after"`
	MaxAttempts         int           `yaml:"max_attempts"`
	AllowInsecure       bool          `yaml:"allow_insecure"`
}

type TelemetryExportConfig struct {
	WorkerEnabled       bool          `yaml:"worker_enabled"`
	Concurrency         int           `yaml:"concurrency"`
	Timeout             time.Duration `yaml:"timeout"`
	MaxAttempts         int           `yaml:"max_attempts"`
	FailureDisableAfter time.Duration `yaml:"failure_disable_after"`
	AllowInsecure       bool          `yaml:"allow_insecure"`
}

type BootstrapConfig struct {
	SeedAPIKeys         []SeedAPIKey `yaml:"seed_api_keys"`
	WorkspaceName       string       `yaml:"workspace_name"`
	OrganizationName    string       `yaml:"organization_name"`
	WorkspaceExternalID string       `yaml:"workspace_external_id"`
	UserExternalID      string       `yaml:"user_external_id"`
	UserEmail           string       `yaml:"user_email"`
	UserName            string       `yaml:"user_name"`
	APIKeyExternalID    string       `yaml:"api_key_external_id"`
}

type SeedAPIKey struct {
	ExternalID string `yaml:"external_id"`
	Key        string `yaml:"key"`
}

// SandboxLifecycleConfig controls long-idle managed sandbox reclamation.
type SandboxLifecycleConfig struct {
	Enabled     bool          `yaml:"enabled"`
	DryRun      bool          `yaml:"dry_run"`
	IdleTimeout time.Duration `yaml:"idle_timeout"`
}

type TranscriptArchiveConfig struct {
	Enabled               bool          `yaml:"enabled"`
	DryRun                bool          `yaml:"dry_run"`
	TerminalSweepEnabled  bool          `yaml:"terminal_sweep_enabled"`
	BoundarySweepEnabled  bool          `yaml:"boundary_sweep_enabled"`
	HardDeleteEnabled     bool          `yaml:"hard_delete_enabled"`
	TerminalDwell         time.Duration `yaml:"terminal_dwell"`
	ArchiveMinAge         time.Duration `yaml:"archive_min_age"`
	SoftDeleteWindow      time.Duration `yaml:"soft_delete_window"`
	TargetSegmentRawBytes int           `yaml:"target_segment_raw_bytes"`
	DeleteBatchRows       int           `yaml:"delete_batch_rows"`
	MaxRowsPerJob         int           `yaml:"max_rows_per_job"`
}

type HarnessTranscriptConfig struct {
	Enabled               bool          `yaml:"enabled"`
	DryRun                bool          `yaml:"dry_run"`
	TargetSegmentEntries  int           `yaml:"target_segment_entries"`
	TargetSegmentRawBytes int           `yaml:"target_segment_raw_bytes"`
	IdleSealAfter         time.Duration `yaml:"idle_seal_after"`
	OwnerTTL              time.Duration `yaml:"owner_ttl"`
	MaxSegmentsPerJob     int           `yaml:"max_segments_per_job"`
	PruneEnabled          bool          `yaml:"prune_enabled"`
	PruneMinAge           time.Duration `yaml:"prune_min_age"`
	PruneBatchRows        int           `yaml:"prune_batch_rows"`
	PruneMaxRowsPerJob    int           `yaml:"prune_max_rows_per_job"`
}

type BrainImageAttachmentConfig struct {
	MaxObjectBytes int64 `yaml:"max_object_bytes"`
}
type TelemetryConfig struct {
	Enabled      bool                        `yaml:"enabled"`
	ServiceName  string                      `yaml:"service_name"`
	OTLP         TelemetryOTLPConfig         `yaml:"otlp"`
	Traces       TelemetryTracesConfig       `yaml:"traces"`
	Metrics      TelemetryMetricsConfig      `yaml:"metrics"`
	Logs         TelemetryLogsConfig         `yaml:"logs"`
	StateMetrics TelemetryStateMetricsConfig `yaml:"state_metrics"`
}

type TelemetryOTLPConfig struct {
	BaseURL      string        `yaml:"base_url"`
	Organization string        `yaml:"organization"`
	Username     string        `yaml:"username"`
	Password     string        `yaml:"password"`
	TracesStream string        `yaml:"traces_stream"`
	LogsStream   string        `yaml:"logs_stream"`
	Timeout      time.Duration `yaml:"timeout"`
}

type TelemetryTracesConfig struct {
	Enabled bool `yaml:"enabled"`
}

type TelemetryMetricsConfig struct {
	Enabled        bool          `yaml:"enabled"`
	ExportInterval time.Duration `yaml:"export_interval"`
}

type TelemetryLogsConfig struct {
	Enabled bool   `yaml:"enabled"`
	Level   string `yaml:"level"`
}

type TelemetryStateMetricsConfig struct {
	Interval           time.Duration `yaml:"interval"`
	StaleRunningAfter  time.Duration `yaml:"stale_running_after"`
	StuckStartingAfter time.Duration `yaml:"stuck_starting_after"`
}
