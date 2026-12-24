package config

import (
	"reflect"
	"strconv"
	"testing"
)

func TestDeploymentGoProxyRejectsFallbackLists(t *testing.T) {
	prepareLoadTest(t)
	for _, proxy := range []string{
		"https://packages.example.internal/proxy/,https://other.example.internal/",
		"https://packages.example.internal/proxy/|http://other.example.internal:80/",
		"https://packages.example.internal/proxy/|https://user:secret@other.example.internal:8443/",
		"https://packages.example.internal/proxy/,direct",
		"https://packages.example.internal/proxy/|off",
	} {
		t.Run(proxy, func(t *testing.T) {
			if _, err := loadConfigTestYAML(t, "environment_packages:\n  go: {proxy: "+strconv.Quote(proxy)+"}\n"); err == nil {
				t.Fatal("accepted Go proxy fallback list")
			}
		})
	}
}

func TestDeploymentGoProxyPreservesEncodedPathSeparators(t *testing.T) {
	prepareLoadTest(t)
	proxy := "https://packages.example.internal/proxy%2Csegment%7Cname/"
	cfg, err := loadConfigTestYAML(t, "environment_packages:\n  go: {proxy: "+strconv.Quote(proxy)+"}\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.EnvironmentPackages.Go.Proxy != proxy || !reflect.DeepEqual(cfg.EnvironmentPackages.RegistryHosts(), []string{"packages.example.internal"}) {
		t.Fatal("encoded URL path changed proxy or registry hosts")
	}
}

func TestDeploymentPackageSourcesRejectInvalidManagersAndURLs(t *testing.T) {
	prepareLoadTest(t)
	for _, input := range []string{
		`apt: {sources: []}`, `unknown: {}`, `network: {private_endpoints: []}`,
		`pip: {index_url: "http://packages.example.internal/simple/"}`,
		`go: {proxy: "https://user:secret@packages.example.internal/"}`,
		`cargo: {registries: {"bad.name": "https://packages.example.internal/index/"}}`,
		`cargo: {registries: {example: ""}}`,
		`gem: {sources: ["https://packages.example.internal/?token=secret"]}`,
		`npm: {registry: " https://packages.example.internal/npm/"}`,
		`pip: {extra_index_url: "https://packages.example.internal/simple/"}`,
		`go: {sumdb: "https://packages.example.internal/sumdb/"}`,
		`cargo: {registries: {"bad key": "https://packages.example.internal/index/"}}`,
		`gem: {sources: [""]}`,
		`pip: {index_url: "https://packages.example.internal:/simple/"}`,
		`pip: {index_url: "https://packages.example.internal:8443/simple/"}`,
		`go: {proxy: "https://packages.example.internal/%24SECRET"}`,
		`cargo: {registries: {example: "https://packages.example.internal/%5cpath"}}`,
		`gem: {sources: ["https://packages.example.internal/%09path"]}`,
		`gem: {sources: ["https://packages.example.internal/#"]}`,
		`gradle: {repository_url: "https://packages.example.internal/maven/"}`,
		`maven: {url: "https://packages.example.internal/maven/"}`,
		`maven: {mirror_url: "http://packages.example.internal/maven/"}`,
		`maven: {mirror_url: "https://user:secret@packages.example.internal/maven/"}`,
		`maven: {mirror_url: "https://packages.example.internal:8443/maven/"}`,
		`maven: {mirror_url: "https://packages.example.internal/maven/?token=x"}`,
		`composer: {packagist_url: "https://packages.example.internal/composer/"}`,
		`composer: {repository_url: "https://packages.example.internal/%24TOKEN/"}`,
		`composer: {repository_url: "https://packages.example.internal/composer/#x"}`,
		`apt: {ports_mirror_url: "https://mirrors.example.internal/ubuntu-ports/"}`,
		`apt: {mirror_url: "http://mirrors.example.internal/ubuntu/"}`,
		`apt: {mirror_url: "https://user:secret@mirrors.example.internal/ubuntu/"}`,
		`apt: {mirror_url: "https://mirrors.example.internal:8443/ubuntu/"}`,
		`apt: {mirror_url: "https://mirrors.example.internal/ubuntu/?token=x"}`,
		`apt: {mirror_url: "https://mirrors.example.internal/%24TOKEN/"}`,
		`apt: {mirror_url: "https://mirrors.example.internal/ubuntu"}`,
		`apt: {mirror_url: "https://mirrors.example.internal/ubuntu%2F"}`,
	} {
		if _, err := loadConfigTestYAML(t, "environment_packages:\n  "+input+"\n"); err == nil {
			t.Fatalf("accepted invalid package sources: %s", input)
		}
	}
}

func TestDeploymentPackageSourcesOmittedManagersRetainDefaults(t *testing.T) {
	prepareLoadTest(t)
	cfg, err := loadConfigTestYAML(t, `environment_packages:
  npm:
    scoped_registries:
      "@example": "https://packages.example.internal:443/npm/"
`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.EnvironmentPackages.NPM.Registry != "" || cfg.EnvironmentPackages.PIP.IndexURL != "" || cfg.EnvironmentPackages.Go.Proxy != "" || len(cfg.EnvironmentPackages.Cargo.Registries) != 0 || len(cfg.EnvironmentPackages.Gem.Sources) != 0 {
		t.Fatal("scoped source changed an unspecified default")
	}
}

func TestDeploymentPackageSourcesShareRegistryHostCatalog(t *testing.T) {
	prepareLoadTest(t)
	cfg, err := loadConfigTestYAML(t, `environment_packages:
  npm:
    scoped_registries:
      "@example": "https://packages.example.internal/npm/"
  pip:
    index_url: "https://pypi.example.internal/simple/"
  go:
    proxy: "https://go.example.internal/proxy/"
  cargo:
    registries:
      example: "https://cargo.example.internal/index/"
  gem:
    sources: ["https://packages.example.internal/gems/"]
  maven:
    mirror_url: "https://maven.example.internal/maven-public/"
  composer:
    repository_url: "https://packages.example.internal/composer/"
  apt:
    mirror_url: "https://mirrors.example.internal/ubuntu/"
`)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"cargo.example.internal", "go.example.internal", "maven.example.internal", "mirrors.example.internal", "packages.example.internal", "pypi.example.internal"}
	if got := cfg.EnvironmentPackages.RegistryHosts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("registry hosts = %v, want %v", got, want)
	}
}

func TestDeploymentPackageSourcesAcceptMavenAndComposerOnly(t *testing.T) {
	prepareLoadTest(t)
	cfg, err := loadConfigTestYAML(t, `environment_packages:
  maven:
    mirror_url: "https://artifactory.example.internal/artifactory/maven-public/"
  composer:
    repository_url: "https://artifactory.example.internal:443/artifactory/api/composer/php/"
`)
	if err != nil {
		t.Fatal(err)
	}
	packages := cfg.EnvironmentPackages
	if packages.Empty() || packages.Maven.MirrorURL != "https://artifactory.example.internal/artifactory/maven-public/" ||
		packages.Composer.RepositoryURL != "https://artifactory.example.internal:443/artifactory/api/composer/php/" ||
		!reflect.DeepEqual(packages.RegistryHosts(), []string{"artifactory.example.internal"}) {
		t.Fatalf("environment packages = %+v", packages)
	}
	if !(EnvironmentPackageConfig{}).Empty() {
		t.Fatal("empty package sources reported as configured")
	}
}

func TestDeploymentPackageSourcesAcceptAPTMirrorOnly(t *testing.T) {
	prepareLoadTest(t)
	cfg, err := loadConfigTestYAML(t, `environment_packages:
  apt:
    mirror_url: "https://mirrors.tuna.tsinghua.edu.cn:443/ubuntu/"
`)
	if err != nil {
		t.Fatal(err)
	}
	packages := cfg.EnvironmentPackages
	if packages.Empty() || packages.APT.MirrorURL != "https://mirrors.tuna.tsinghua.edu.cn:443/ubuntu/" ||
		!reflect.DeepEqual(packages.RegistryHosts(), []string{"mirrors.tuna.tsinghua.edu.cn"}) {
		t.Fatalf("environment packages = %+v", packages)
	}
}
