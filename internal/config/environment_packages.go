package config

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/superduck-ai/open-managed-agents/internal/networkpolicy"
)

type EnvironmentPackageConfig struct {
	NPM      NPMRegistryConfig      `yaml:"npm" json:"npm"`
	PIP      PIPRegistryConfig      `yaml:"pip" json:"pip"`
	Go       GoRegistryConfig       `yaml:"go" json:"go"`
	Cargo    CargoRegistryConfig    `yaml:"cargo" json:"cargo"`
	Gem      GemRegistryConfig      `yaml:"gem" json:"gem"`
	Maven    MavenRegistryConfig    `yaml:"maven" json:"maven,omitzero"`
	Composer ComposerRegistryConfig `yaml:"composer" json:"composer,omitzero"`
	APT      APTRegistryConfig      `yaml:"apt" json:"apt,omitzero"`
	Mise     MiseMirrorConfig       `yaml:"mise" json:"mise,omitzero"`
}

type MiseMirrorConfig struct {
	URLReplacements map[string]string `yaml:"url_replacements" json:"url_replacements,omitempty"`
}

type NPMRegistryConfig struct {
	Registry         string            `yaml:"registry" json:"registry,omitempty"`
	ScopedRegistries map[string]string `yaml:"scoped_registries" json:"scoped_registries,omitempty"`
}

type PIPRegistryConfig struct {
	IndexURL string `yaml:"index_url" json:"index_url,omitempty"`
}

type GoRegistryConfig struct {
	Proxy string `yaml:"proxy" json:"proxy,omitempty"`
}

type CargoRegistryConfig struct {
	Registries map[string]string `yaml:"registries" json:"registries,omitempty"`
}

type GemRegistryConfig struct {
	Sources []string `yaml:"sources" json:"sources,omitempty"`
}

type MavenRegistryConfig struct {
	MirrorURL string `yaml:"mirror_url" json:"mirror_url,omitempty"`
}

type ComposerRegistryConfig struct {
	RepositoryURL string `yaml:"repository_url" json:"repository_url,omitempty"`
}

type APTRegistryConfig struct {
	MirrorURL string `yaml:"mirror_url" json:"mirror_url,omitempty"`
}

var npmScopePattern = regexp.MustCompile(`^@[a-z0-9][a-z0-9._-]*$`)
var cargoRegistryPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

func validateEnvironmentPackageConfig(packages EnvironmentPackageConfig) error {
	if strings.ContainsAny(packages.Go.Proxy, ",|") {
		return errors.New("environment_packages.go.proxy must be a single HTTPS URL without proxy list separators")
	}
	for scope := range packages.NPM.ScopedRegistries {
		if !npmScopePattern.MatchString(scope) {
			return errors.New("environment_packages.npm.scoped_registries keys must be npm scopes such as @example")
		}
	}
	for name := range packages.Cargo.Registries {
		if !cargoRegistryPattern.MatchString(name) {
			return errors.New("environment_packages.cargo.registries keys must start with a lowercase letter and contain only lowercase letters, digits, hyphens or underscores")
		}
	}
	if packages.APT.MirrorURL != "" && !strings.HasSuffix(packages.APT.MirrorURL, "/") {
		return errors.New("environment_packages.apt.mirror_url must end with /")
	}
	for _, registry := range packages.registryURLs() {
		if err := validatePackageRegistry(registry); err != nil {
			return fmt.Errorf("environment_packages: %w", err)
		}
	}
	return validateMiseURLReplacements(packages.Mise.URLReplacements)
}

var miseCaptureReference = regexp.MustCompile(`\$(\d+|\{\d+\})`)

func validateMiseURLReplacements(replacements map[string]string) error {
	for _, source := range slices.Sorted(maps.Keys(replacements)) {
		target := replacements[source]
		if pattern, ok := strings.CutPrefix(source, "regex:"); ok {
			if _, err := regexp.Compile(pattern); err != nil {
				return fmt.Errorf("environment_packages.mise.url_replacements key %q must be a valid regular expression", source)
			}
			target = miseCaptureReference.ReplaceAllString(target, "x")
		} else if u, err := url.Parse(source); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return fmt.Errorf("environment_packages.mise.url_replacements key %q must be an HTTP(S) URL prefix or start with regex:", source)
		}
		if err := validatePackageRegistry(target); err != nil {
			return fmt.Errorf("environment_packages.mise.url_replacements[%q]: %w", source, err)
		}
	}
	return nil
}

func validatePackageRegistry(registry string) error {
	u, err := url.Parse(registry)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(registry, "#") || u.Opaque != "" || strings.HasSuffix(u.Host, ":") || (u.Port() != "" && u.Port() != "443") {
		return errors.New("must be an HTTPS registry on port 443 without credentials, query or fragment")
	}
	for _, value := range []string{registry, u.Path} {
		if strings.ContainsAny(value, "$\\") || strings.ContainsFunc(value, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			return errors.New("registry must not contain whitespace, control characters or variable interpolation")
		}
	}
	if _, err := networkpolicy.NormalizeHost(u.Hostname()); err != nil {
		return errors.New("registry must have a valid host")
	}
	return nil
}

func (c EnvironmentPackageConfig) registryURLs() []string {
	var registries []string
	for _, registry := range []string{c.NPM.Registry, c.PIP.IndexURL, c.Go.Proxy, c.Maven.MirrorURL, c.Composer.RepositoryURL, c.APT.MirrorURL} {
		if registry != "" {
			registries = append(registries, registry)
		}
	}
	registries = slices.AppendSeq(registries, maps.Values(c.NPM.ScopedRegistries))
	registries = slices.AppendSeq(registries, maps.Values(c.Cargo.Registries))
	return append(registries, c.Gem.Sources...)
}

func (c EnvironmentPackageConfig) Empty() bool {
	return len(c.registryURLs()) == 0
}

func (c NPMRegistryConfig) Options() []string {
	var options []string
	if c.Registry != "" {
		options = append(options, "--registry="+c.Registry)
	}
	for _, scope := range slices.Sorted(maps.Keys(c.ScopedRegistries)) {
		options = append(options, "--"+scope+":registry="+c.ScopedRegistries[scope])
	}
	return options
}

func (c EnvironmentPackageConfig) RegistryHosts() []string {
	var hosts []string
	for _, registry := range c.registryURLs() {
		u, err := url.Parse(registry)
		if err != nil {
			continue
		}
		host, err := networkpolicy.NormalizeHost(u.Hostname())
		if err == nil {
			hosts = append(hosts, host)
		}
	}
	slices.Sort(hosts)
	return slices.Compact(hosts)
}
