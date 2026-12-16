package devinit

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/webtools"
)

func loadWebSearchConfig() (config.WebToolsConfig, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return config.WebToolsConfig{}, err
	}
	return loadWebSearchConfigFile(filepath.Join(homeDir, ".oma-dev", "web-search.yaml"))
}

func loadWebSearchConfigFile(path string) (config.WebToolsConfig, error) {
	var cfg config.WebToolsConfig
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return cfg, nil
	}
	if err != nil {
		return config.WebToolsConfig{}, err
	}
	if !info.Mode().IsRegular() {
		return config.WebToolsConfig{}, fmt.Errorf("web search configuration must be a regular file")
	}
	if err := loadStrictYAML(path, &cfg); err != nil {
		return config.WebToolsConfig{}, err
	}
	cfg.SearchProvider = strings.TrimSpace(cfg.SearchProvider)
	if len(cfg.Providers) > 0 {
		normalized := make(map[string]config.WebToolProviderConfig, len(cfg.Providers))
		for name, provider := range cfg.Providers {
			normalized[name] = config.WebToolProviderConfig{APIKey: strings.TrimSpace(provider.APIKey)}
		}
		cfg.Providers = normalized
	}
	if _, err := webtools.Load(cfg); err != nil {
		return config.WebToolsConfig{}, err
	}
	return cfg, nil
}

func mergeWebToolsConfig(base, shared config.WebToolsConfig) config.WebToolsConfig {
	if base.SearchProvider != "" || len(base.Providers) > 0 {
		return base
	}
	return shared
}

func prepareWebSearchConfig(repoRoot, sharedDir string) error {
	if err := os.MkdirAll(sharedDir, 0o700); err != nil {
		return err
	}
	return prepareYAMLTemplate(repoRoot, "web-search.example.yaml", filepath.Join(sharedDir, "web-search.yaml"), nil)
}

func applyWebToolsConfig(root *yaml.Node, cfg config.WebToolsConfig) {
	if cfg.SearchProvider == "" && len(cfg.Providers) == 0 {
		return
	}
	webTools := getOrCreateMapping(root, "web_tools")
	setScalar(webTools, "search_provider", cfg.SearchProvider)
	providersNode := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	names := make([]string, 0, len(cfg.Providers))
	for name := range cfg.Providers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		providerNode := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		setScalar(providerNode, "api_key", cfg.Providers[name].APIKey)
		providersNode.Content = append(providersNode.Content, scalarKey(name), providerNode)
	}
	setNode(webTools, "providers", providersNode)
}
