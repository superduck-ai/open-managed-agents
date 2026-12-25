package config

import (
	"reflect"
	"strings"
	"testing"
)

func TestLoadEnvironmentPackagesRejectsInvalidConfiguration(t *testing.T) {
	prepareLoadTest(t)
	for _, test := range []struct{ name, yaml string }{
		{"HTTP registry", `npm: {registry: "http://registry.example.com/"}`},
		{"URL credentials", `npm: {registry: "https://user:secret@registry.example.com/"}`},
		{"query", `npm: {registry: "https://registry.example.com/?token=secret"}`},
		{"fragment", `npm: {registry: "https://registry.example.com/#secret"}`},
		{"wrong port", `npm: {registry: "https://registry.example.com:8443/"}`},
		{"interpolation", `npm: {registry: "https://registry.example.com/${SECRET}"}`},
		{"newline", `npm: {registry: "https://registry.example.com/\nregistry=secret"}`},
		{"invalid scope", `npm: {scoped_registries: {"--secret": "https://registry.example.com/"}}`},
		{"empty scoped registry", `npm: {scoped_registries: {"@example": ""}}`},
		{"mise replacement source", `mise: {url_replacements: {"github.com/": "https://mirror.example.com/"}}`},
		{"mise replacement regex", `mise: {url_replacements: {"regex:^https://(": "https://mirror.example.com/"}}`},
		{"mise replacement target", `mise: {url_replacements: {"https://github.com/": "http://mirror.example.com/"}}`},
		{"mise replacement credentials", `mise: {url_replacements: {"https://github.com/": "https://user:secret@mirror.example.com/"}}`},
		{"duplicate normalized scopes", `npm: {scoped_registries: {" @example ": "https://a.example.com/", "@example": "https://b.example.com/"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := loadConfigTestYAML(t, "environment_packages:\n  "+test.yaml+"\n")
			if err == nil || !strings.Contains(err.Error(), "environment_packages") {
				t.Fatalf("error = %v, want configuration rejection", err)
			}
			if strings.Contains(err.Error(), "secret@") || strings.Contains(err.Error(), "token=secret") {
				t.Fatalf("error disclosed URL credentials: %v", err)
			}
		})
	}
}

func TestLoadEnvironmentPackagesUsesDeclaredRegistries(t *testing.T) {
	prepareLoadTest(t)
	cfg, err := loadConfigTestYAML(t, `
environment_packages:
  npm:
    registry: "https://registry.npmjs.org/"
    scoped_registries:
      "@example": "https://registry.example.internal/npm/"
      "@another": "https://registry.example.internal/other/"
`)
	if err != nil {
		t.Fatal(err)
	}
	options := cfg.EnvironmentPackages.NPM.Options()
	want := []string{"--registry=https://registry.npmjs.org/", "--@another:registry=https://registry.example.internal/other/", "--@example:registry=https://registry.example.internal/npm/"}
	if !reflect.DeepEqual(options, want) {
		t.Fatalf("npm options = %v, want %v", options, want)
	}
	if hosts := cfg.EnvironmentPackages.RegistryHosts(); !reflect.DeepEqual(hosts, []string{"registry.example.internal", "registry.npmjs.org"}) {
		t.Fatalf("registry hosts = %v", hosts)
	}
	defaults, err := loadConfigTestYAML(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if !defaults.EnvironmentPackages.Empty() {
		t.Fatal("default configuration must not grant private access or change registries")
	}
}

func TestLoadEnvironmentPackagesAcceptsMiseReplacements(t *testing.T) {
	prepareLoadTest(t)
	replacements := map[string]string{
		"https://mise-java.jdx.dev/":                "https://mirror.example.com/mise-java/",
		`regex:^https://github\.com/adoptium/(.+)$`: "https://mirror.example.com/adoptium/$1",
	}
	cfg, err := loadConfigTestYAML(t, "environment_packages:\n  mise:\n    url_replacements:\n      \"https://mise-java.jdx.dev/\": \"https://mirror.example.com/mise-java/\"\n      'regex:^https://github\\.com/adoptium/(.+)$': \"https://mirror.example.com/adoptium/$1\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.EnvironmentPackages.Mise.URLReplacements, replacements) {
		t.Fatalf("replacements = %#v", cfg.EnvironmentPackages.Mise.URLReplacements)
	}
}

func TestLoadEnvironmentPackagesTreatsEmptyMiseReplacementsAsUnset(t *testing.T) {
	prepareLoadTest(t)
	cfg, err := loadConfigTestYAML(t, "environment_packages:\n  npm: {registry: \"https://registry.example.com/\"}\n  mise:\n    url_replacements: {}\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.EnvironmentPackages.Mise.URLReplacements != nil {
		t.Fatalf("replacements = %#v", cfg.EnvironmentPackages.Mise.URLReplacements)
	}
}
