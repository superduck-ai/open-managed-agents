package devinit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/config"
)

func TestLoadWebSearchConfigRejectsInvalidInput(t *testing.T) {
	for _, data := range []string{
		"search_provider: null\n",
		"providers: null\n",
		"search_provider: deepseek\nproviders:\n  deepseek: null\n",
		"search_provider: deepseek\nproviders:\n  deepseek:\n    api_key: null\n",
		"unknown: value\n",
		"search_provider: deepseek\nproviders:\n  deepseek:\n    api_key: valid-key\n    api_kye: typo\n",
		"search_provider: deepseek\n---\nsearch_provider: deepseek\n",
		"search_provider: unsupported\nproviders:\n  unsupported:\n    api_key: valid-key\n",
		"search_provider: deepseek\nproviders: {}\n",
		"search_provider: deepseek\nproviders:\n  deepseek:\n    api_key: \"bad key\"\n",
		"search_provider: \"\"\nproviders:\n  deepseek:\n    api_key: valid-key\n",
	} {
		path := filepath.Join(t.TempDir(), "web-search.yaml")
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadWebSearchConfigFile(path); err == nil {
			t.Fatalf("invalid web search configuration accepted: %q", data)
		}
	}
}

func TestLoadWebSearchConfigRejectsSymlinks(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target.yaml")
	if err := os.WriteFile(target, []byte("search_provider: \"\"\nproviders: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "web-search.yaml")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, err := loadWebSearchConfigFile(path); err == nil {
		t.Fatal("symlink web search configuration accepted")
	}
}

func TestLoadWebSearchConfigLoadsValidAndEmpty(t *testing.T) {
	missingPath := filepath.Join(t.TempDir(), "web-search.yaml")
	emptyCfg, err := loadWebSearchConfigFile(missingPath)
	if err != nil {
		t.Fatal(err)
	}
	if emptyCfg.SearchProvider != "" || len(emptyCfg.Providers) != 0 {
		t.Fatalf("expected empty config for missing file, got %+v", emptyCfg)
	}

	templatePath := filepath.Join(t.TempDir(), "web-search.yaml")
	if err := os.WriteFile(templatePath, []byte("search_provider: \"\"\nproviders: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	templateCfg, err := loadWebSearchConfigFile(templatePath)
	if err != nil {
		t.Fatal(err)
	}
	if templateCfg.SearchProvider != "" || len(templateCfg.Providers) != 0 {
		t.Fatalf("expected empty config for template, got %+v", templateCfg)
	}

	validPath := filepath.Join(t.TempDir(), "web-search.yaml")
	if err := os.WriteFile(validPath, []byte("search_provider: ' deepseek '\nproviders:\n  deepseek:\n    api_key: ' test-search-key '\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	validCfg, err := loadWebSearchConfigFile(validPath)
	if err != nil {
		t.Fatal(err)
	}
	if validCfg.SearchProvider != "deepseek" || validCfg.Providers["deepseek"].APIKey != "test-search-key" {
		t.Fatalf("unexpected web search config: %+v", validCfg)
	}
}

func TestBaseConfigUsesSharedWebSearchAndRespectsOverride(t *testing.T) {
	root := sandboxConfigTestRepo(t)
	shared := config.WebToolsConfig{
		SearchProvider: "deepseek",
		Providers: map[string]config.WebToolProviderConfig{
			"deepseek": {APIKey: "shared-search-key"},
		},
	}
	base, err := loadBaseConfigWithShared(root, imagesConfig{}, shared)
	if err != nil {
		t.Fatal(err)
	}
	if base.WebTools.SearchProvider != "deepseek" || base.WebTools.Providers["deepseek"].APIKey != "shared-search-key" {
		t.Fatalf("expected shared web tools, got %+v", base.WebTools)
	}
	data, err := os.ReadFile(baseConfigPath(root))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "shared-search-key") {
		t.Fatal("shared web search key leaked into manual base config")
	}

	withOverride := string(data) + "\nweb_tools:\n  search_provider: deepseek\n  providers:\n    deepseek:\n      api_key: local-override-key\n"
	if err := os.WriteFile(baseConfigPath(root), []byte(withOverride), 0o600); err != nil {
		t.Fatal(err)
	}
	overridden, err := loadBaseConfigWithShared(root, imagesConfig{}, shared)
	if err != nil {
		t.Fatal(err)
	}
	if overridden.WebTools.Providers["deepseek"].APIKey != "local-override-key" {
		t.Fatalf("expected local override to win, got %+v", overridden.WebTools)
	}
}

func TestGenerateConfigIncludesSharedWebTools(t *testing.T) {
	root := sandboxConfigTestRepo(t)
	shared := config.WebToolsConfig{
		SearchProvider: "deepseek",
		Providers: map[string]config.WebToolProviderConfig{
			"deepseek": {APIKey: "shared-search-key"},
		},
	}
	base, err := loadBaseConfigWithShared(root, imagesConfig{}, shared)
	if err != nil {
		t.Fatal(err)
	}
	layout, err := NewLayout(EnvBinding{Name: "websearch", EnvID: "env-websearch"}, root)
	if err != nil {
		t.Fatal(err)
	}
	state := State{
		User: &UserState{ExternalID: "usr-1", Email: "dev@example.com", Name: "Dev"},
		Workspaces: []WorkspaceState{
			{Name: "default", ExternalID: "ws-1", IsDefault: true},
		},
	}
	runtime := RuntimePorts{
		APIPort: 38100, WebPort: 35100, PGPort: 5432, RedisPort: 6379,
		NATSPort: 4222, NATSPort2: 4223, NATSPort3: 4224, MinIOPort: 9000, E2BPort: 38090,
	}
	if err := GenerateConfig(baseConfigPath(root), layout, base, Spec{OrganizationName: "Dev Org"}, state, runtime); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadConfigAtPath(layout.GeneratedConfig)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.WebTools.SearchProvider != "deepseek" || loaded.WebTools.Providers["deepseek"].APIKey != "shared-search-key" {
		t.Fatalf("generated config missing web_tools: %+v", loaded.WebTools)
	}
}
