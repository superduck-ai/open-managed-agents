package config

import "time"

const (
	DefaultE2BTemplate                   = "managed-agent-sandbox"
	DefaultDatabaseMaxConns              = 30
	DefaultSandboxToolExecuteConcurrency = 128
	DefaultSandboxProvisionConcurrency   = 16
	DefaultSandboxProvisionTimeout       = 4 * time.Minute
)

func defaultConfig() Config {
	cfg := Config{
		Database:              DatabaseConfig{MaxConns: DefaultDatabaseMaxConns},
		BrainImageAttachments: BrainImageAttachmentConfig{MaxObjectBytes: 4 << 20},
		CodeSession:           CodeSessionConfig{UpstreamProxyMITMEnabled: true},
		EnvironmentPrebuilds: EnvironmentPrebuildConfig{
			Timeout: time.Hour,
			Template: TemplateBuildConfig{
				DiskSize:     "20G",
				Network:      TemplateNetworkConfig{AllowInternet: true, InjectEgressCA: true},
				ExposedPorts: []int{3001, 49983},
				ProbePort:    49983,
			},
		},
		NATS: NATSConfig{
			WebhookStream:         WebhookStreamConfig{MaxBytes: 256 << 20, MaxAge: 24 * time.Hour, Replicas: 3},
			TelemetryExportStream: WebhookStreamConfig{MaxBytes: 256 << 20, MaxAge: time.Hour, Replicas: 3},
			WorkerEventStream:     WorkerEventStreamConfig{ConsumerInactiveThreshold: 5 * time.Minute, MaxBytes: 1 << 28, MaxMsgSize: 1 << 20, Replicas: 3},
			ConnectTimeout:        5 * time.Second,
			DrainTimeout:          10 * time.Second,
		},
		Storage: StorageConfig{
			MaxFileBytes:        500 * 1024 * 1024,
			WorkspaceLimitBytes: 500 * 1024 * 1024 * 1024,
			S3: S3Config{
				ForcePathStyle: true,
			},
		},
		Tunnel: TunnelConfig{
			DomainSuffix:        "tunnel.invalid",
			PollTimeout:         30 * time.Second,
			RequestTimeout:      2 * time.Minute,
			PresenceTTL:         60 * time.Second,
			TombstoneTTL:        5 * time.Minute,
			CommandStream:       TunnelCommandStreamConfig{MaxBytes: 513 << 20, MaxMsgs: -1},
			MaxBodyBytes:        16 * 1024 * 1024,
			MaxHeaderBytes:      32 * 1024,
			MaxHeaderValueBytes: 8 * 1024,
		},
		Batch: BatchConfig{
			WorkerEnabled:             true,
			WorkerConcurrency:         2,
			MaxRequests:               100000,
			MaxBodyBytes:              256 * 1024 * 1024,
			ResultRetentionDays:       29,
			UpstreamTimeout:           10 * time.Minute,
			JobLeaseDuration:          2 * time.Minute,
			JobLeaseHeartbeatInterval: 30 * time.Second,
			ExpirySweepInterval:       5 * time.Minute,
		},
		Pricing:           PricingConfig{SnapshotFile: "./data/model-prices.json", RefreshInterval: 6 * time.Hour, ReloadInterval: 30 * time.Second},
		TranscriptArchive: TranscriptArchiveConfig{DryRun: true, TerminalSweepEnabled: true, TerminalDwell: 24 * time.Hour, ArchiveMinAge: 168 * time.Hour, SoftDeleteWindow: 336 * time.Hour, TargetSegmentRawBytes: 8388608, DeleteBatchRows: 500, MaxRowsPerJob: 50000},
		HarnessTranscript: HarnessTranscriptConfig{Enabled: true, TargetSegmentEntries: 1000, TargetSegmentRawBytes: 4194304, IdleSealAfter: 24 * time.Hour, OwnerTTL: 10 * time.Minute, MaxSegmentsPerJob: 20, PruneMinAge: 168 * time.Hour, PruneBatchRows: 500, PruneMaxRowsPerJob: 50000},
		SandboxLifecycle:  SandboxLifecycleConfig{Enabled: true, DryRun: true, IdleTimeout: 24 * time.Hour},
		SessionPorts:      defaultSessionPortsConfig(),
		E2B: E2BConfig{
			Template:       DefaultE2BTemplate,
			RequestTimeout: 60 * time.Second,
			SandboxTimeout: 30 * time.Second,
		},
		EnvironmentRunner: EnvironmentRunnerConfig{
			Enabled:                       true,
			Concurrency:                   4,
			SandboxProvisionConcurrency:   DefaultSandboxProvisionConcurrency,
			SandboxProvisionTimeout:       DefaultSandboxProvisionTimeout,
			SandboxToolExecuteConcurrency: DefaultSandboxToolExecuteConcurrency,
			PackageProvisionTimeout:       2 * time.Minute,
			ClaudePath:                    "/opt/claude-code/bin/claude",
		},
		Observability: ObservabilityConfig{
			ContentCaptureEnabled: true,
			OTLP: ObservabilityOTLPConfig{
				MaxRequestBytes: 16 << 20,
				ForwardTimeout:  8 * time.Second,
			},
			Backend: ObservabilityBackendOpenObserve,
			OpenObserve: OpenObserveConfig{
				BaseURL:      "http://openobserve:5080",
				Organization: "oma",
				LogsStream:   "oma_dsh",
				SpansStream:  "oma_agent_spans",
				Query: BackendQueryConfig{
					Timeout: 15 * time.Second,
				},
			},
		},
		Telemetry: TelemetryConfig{
			ServiceName:  "oma-server",
			OTLP:         TelemetryOTLPConfig{BaseURL: "http://openobserve:5080", Organization: "oma", TracesStream: "oma_server", LogsStream: "oma_server", Timeout: 10 * time.Second},
			Traces:       TelemetryTracesConfig{Enabled: true},
			Metrics:      TelemetryMetricsConfig{Enabled: true, ExportInterval: 30 * time.Second},
			Logs:         TelemetryLogsConfig{Enabled: true, Level: "info"},
			StateMetrics: TelemetryStateMetricsConfig{Interval: time.Minute, StaleRunningAfter: 10 * time.Minute, StuckStartingAfter: 10 * time.Minute},
		},
		Webhook: WebhookConfig{
			Concurrency:         10,
			WorkerEnabled:       true,
			Timeout:             10 * time.Second,
			MaxAttempts:         3,
			FailureDisableAfter: 24 * time.Hour,
		},
		TelemetryExport: TelemetryExportConfig{
			WorkerEnabled:       true,
			Concurrency:         10,
			Timeout:             10 * time.Second,
			MaxAttempts:         3,
			FailureDisableAfter: 24 * time.Hour,
		},
		Bootstrap: BootstrapConfig{
			WorkspaceName:       "default",
			OrganizationName:    "default",
			WorkspaceExternalID: "workspace_default",
			UserExternalID:      "user_default",
			UserEmail:           "admin@example.local",
			UserName:            "Local Admin",
			APIKeyExternalID:    "api_key_default",
		},
	}
	setDefaultSeedAPIKeys(&cfg)
	return cfg
}

func defaultDatabaseAutoMigrate(appEnv string) bool {
	return appEnv != EnvironmentProd
}

func setDefaultSeedAPIKeys(cfg *Config) {
	cfg.Bootstrap.SeedAPIKeys = []SeedAPIKey{
		{ExternalID: cfg.Bootstrap.APIKeyExternalID, Key: DefaultAPIKey},
	}
}
