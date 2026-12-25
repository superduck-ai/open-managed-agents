package config

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
)

// EnvironmentPrebuildConfig applies to newly configured environments and explicit retries.
type EnvironmentPrebuildConfig struct {
	Enabled    bool                `yaml:"enabled"`
	Timeout    time.Duration       `yaml:"timeout"`
	Image      ImageBuildConfig    `yaml:"image"`
	Template   TemplateBuildConfig `yaml:"template"`
	TemplateGC TemplateGCConfig    `yaml:"template_gc"`
}

const MinTemplateGCRetentionPeriod = 10 * time.Minute

type TemplateGCConfig struct {
	Enabled              bool          `yaml:"enabled"`
	DryRun               bool          `yaml:"dry_run"`
	RetentionPeriod      time.Duration `yaml:"retention_period"`
	RetryBaseBackoff     time.Duration `yaml:"retry_base_backoff"`
	RetryMaxBackoff      time.Duration `yaml:"retry_max_backoff"`
	BatchSize            int           `yaml:"batch_size"`
	AdoptLegacyTemplates bool          `yaml:"adopt_legacy_templates"`
	AdoptedAPIURLs       []string      `yaml:"adopted_api_urls"`
}

type ImageBuildConfig struct {
	BaseImage string           `yaml:"base_image"`
	Flow      AliyunFlowConfig `yaml:"flow"`
}

type AliyunFlowConfig struct {
	PipelineURL string `yaml:"pipeline_url"`
	Token       string `yaml:"token"`
}

type TemplateBuildConfig struct {
	DiskSize     string                `yaml:"disk_size"`
	CPU          uint32                `yaml:"cpu"`
	Memory       uint32                `yaml:"memory"`
	Network      TemplateNetworkConfig `yaml:"network"`
	RegistryAuth RegistryAuthConfig    `yaml:"registry_auth"`
	MaxResources TemplateResourceLimit `yaml:"max_resources"`
	ExposedPorts []int                 `yaml:"exposed_ports"`
	ProbePort    int                   `yaml:"probe_port"`
}

type TemplateResourceLimit struct {
	CPU    uint32 `yaml:"cpu"`
	Memory uint32 `yaml:"memory"`
	Disk   uint32 `yaml:"disk"`
}

type TemplateNetworkConfig struct {
	DNSServers         []string `yaml:"dns_servers"`
	AllowOutboundCIDRs []string `yaml:"allow_outbound_cidrs"`
	DenyOutboundCIDRs  []string `yaml:"deny_outbound_cidrs"`
	AllowInternet      bool     `yaml:"allow_internet"`
	InjectEgressCA     bool     `yaml:"inject_egress_ca"`
}

type RegistryAuthConfig struct {
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

func normalizeEnvironmentPrebuildConfig(prebuild *EnvironmentPrebuildConfig) {
	image := &prebuild.Image
	template := &prebuild.Template
	image.BaseImage = strings.TrimSpace(image.BaseImage)
	image.Flow.PipelineURL = strings.TrimRight(strings.TrimSpace(image.Flow.PipelineURL), "/")
	image.Flow.Token = strings.TrimSpace(image.Flow.Token)
	template.DiskSize = strings.TrimSpace(template.DiskSize)
	slices.Sort(template.ExposedPorts)
	template.ExposedPorts = slices.Compact(template.ExposedPorts)
	template.RegistryAuth.Username = strings.TrimSpace(template.RegistryAuth.Username)
	for _, values := range [][]string{template.Network.DNSServers, template.Network.AllowOutboundCIDRs, template.Network.DenyOutboundCIDRs} {
		for i := range values {
			values[i] = strings.TrimSpace(values[i])
		}
	}
	prebuild.TemplateGC.AdoptedAPIURLs = normalizeEndpointURLs(prebuild.TemplateGC.AdoptedAPIURLs)
}

func normalizeEndpointURLs(values []string) []string {
	if len(values) == 0 {
		return values
	}
	normalized := make([]string, 0, len(values))
	for _, value := range values {
		value = NormalizeEndpointURL(value)
		if !slices.Contains(normalized, value) {
			normalized = append(normalized, value)
		}
	}
	return normalized
}

func NormalizeEndpointURL(raw string) string {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	if port := u.Port(); (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		u.Host = u.Hostname()
		if strings.Contains(u.Host, ":") {
			u.Host = "[" + u.Host + "]"
		}
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	return u.String()
}

func validateEnvironmentPrebuildConfig(prebuild EnvironmentPrebuildConfig, e2b E2BConfig) error {
	if err := validateTemplateGCConfig(prebuild.TemplateGC, e2b); err != nil {
		return err
	}
	if !prebuild.Enabled {
		return nil
	}
	if prebuild.Timeout <= 0 {
		return errors.New("environment_prebuilds.timeout must be positive")
	}
	if prebuild.Template.DiskSize == "" {
		return errors.New("environment_prebuilds.template.disk_size is required")
	}
	if err := validateImageBaseImage(prebuild.Image); err != nil {
		return err
	}
	if err := validateTemplatePorts(prebuild.Template); err != nil {
		return err
	}
	auth := prebuild.Template.RegistryAuth
	if (auth.Username == "") != (auth.Password == "") {
		return errors.New("environment_prebuilds.template.registry_auth username and password must be configured together")
	}
	if prebuild.Image.Flow.Token == "" {
		return errors.New("environment_prebuilds.image.flow.token is required")
	}
	if e2b.APIKey == "" {
		return errors.New("e2b.api_key is required when environment_prebuilds is enabled")
	}
	if err := validateHTTPSEndpoint("environment_prebuilds.image.flow.pipeline_url", prebuild.Image.Flow.PipelineURL); err != nil {
		return err
	}
	return validateHTTPSEndpoint("e2b.api_url", e2b.APIURL)
}

func validateHTTPSEndpoint(field, value string) error {
	u, err := url.Parse(value)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Scheme != "https" {
		return fmt.Errorf("%s must be an HTTPS URL without credentials, query or fragment", field)
	}
	return nil
}

func validateTemplateGCConfig(gc TemplateGCConfig, e2b E2BConfig) error {
	switch {
	case gc.RetentionPeriod < MinTemplateGCRetentionPeriod:
		return fmt.Errorf("environment_prebuilds.template_gc.retention_period must be at least %s", MinTemplateGCRetentionPeriod)
	case gc.RetryBaseBackoff <= 0:
		return errors.New("environment_prebuilds.template_gc.retry_base_backoff must be positive")
	case gc.RetryMaxBackoff < gc.RetryBaseBackoff:
		return errors.New("environment_prebuilds.template_gc.retry_max_backoff must not be less than retry_base_backoff")
	case gc.BatchSize < 1 || gc.BatchSize > 500:
		return errors.New("environment_prebuilds.template_gc.batch_size must be between 1 and 500")
	}
	for _, endpoint := range gc.AdoptedAPIURLs {
		if err := validateHTTPSEndpoint("environment_prebuilds.template_gc.adopted_api_urls", endpoint); err != nil {
			return err
		}
	}
	if !gc.Enabled {
		return nil
	}
	if e2b.APIKey == "" {
		return errors.New("e2b.api_key is required when environment_prebuilds.template_gc is enabled")
	}
	return validateHTTPSEndpoint("e2b.api_url", e2b.APIURL)
}

func validateTemplatePorts(template TemplateBuildConfig) error {
	for _, port := range template.ExposedPorts {
		if port < 1 || port > 65535 {
			return fmt.Errorf("environment_prebuilds.template.exposed_ports must contain TCP ports between 1 and 65535, got %d", port)
		}
	}
	if !slices.Contains(template.ExposedPorts, template.ProbePort) {
		return fmt.Errorf("environment_prebuilds.template.probe_port %d must be listed in exposed_ports", template.ProbePort)
	}
	return nil
}

// validateImageBaseImage requires the base image to name its registry host
// explicitly. Without one, Docker resolves the first path component as a
// namespace on the implicit default registry (docker.io), so the prebuild would
// push to and pull from a repository the operator never configured.
func validateImageBaseImage(image ImageBuildConfig) error {
	host, repository, found := strings.Cut(image.Repository(), "/")
	if !found || host == "" || repository == "" {
		return fmt.Errorf("environment_prebuilds.image.base_image must include a registry and repository, got %q", image.BaseImage)
	}
	if !isExplicitImageRegistry(host) {
		return fmt.Errorf("environment_prebuilds.image.base_image must start with an explicit registry host such as registry.example.com/team/base, got %q in %q", host, image.BaseImage)
	}
	return nil
}

// isExplicitImageRegistry reports whether Docker treats the first component of an
// image reference as the registry host instead of a namespace on the default
// registry. It mirrors distribution/reference's splitDockerDomain rule: the
// component is a host when it contains "." or ":", is "localhost", or is not all
// lowercase. A component ending in ":" is a URL scheme such as "https:", not a
// host with a port.
func isExplicitImageRegistry(host string) bool {
	if strings.HasSuffix(host, ":") {
		return false
	}
	return strings.ContainsAny(host, ".:") ||
		strings.EqualFold(host, "localhost") ||
		strings.ToLower(host) != host
}

// Repository returns the base image's registry/repository without its tag or digest.
func (c ImageBuildConfig) Repository() string {
	repository, _, _ := strings.Cut(c.BaseImage, "@")
	// Preserve the registry's port when removing an optional tag.
	if colon := strings.LastIndex(repository, ":"); colon > strings.LastIndex(repository, "/") {
		repository = repository[:colon]
	}
	return repository
}
