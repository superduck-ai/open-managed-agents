package config

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestImageBuildConfigRepository(t *testing.T) {
	for _, tc := range []struct{ name, baseImage, want string }{
		{"registry and repository", "registry.example.com/team/base", "registry.example.com/team/base"},
		{"tag", "registry.example.com/team/base:stable", "registry.example.com/team/base"},
		{"digest", "registry.example.com/team/base@sha256:" + strings.Repeat("a", 64), "registry.example.com/team/base"},
		{"tag and digest", "registry.example.com/team/base:stable@sha256:" + strings.Repeat("a", 64), "registry.example.com/team/base"},
		{"registry port", "registry:5000/team/base:stable", "registry:5000/team/base"},
		{"registry port without namespace", "registry:5000/base", "registry:5000/base"},
		{"implicit default registry", "team/base:stable", "team/base"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := (ImageBuildConfig{BaseImage: tc.baseImage}).Repository(); got != tc.want {
				t.Fatalf("Repository() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLoadEnvironmentPrebuildBaseImageRegistry(t *testing.T) {
	prepareLoadTest(t)
	for _, tc := range []struct {
		name      string
		baseImage string
		wantErr   bool
	}{
		{"registry host", "registry.example.com/team/base", false},
		{"registry host with tag", "registry.example.com/team/base:stable", false},
		{"registry host with digest", "registry.example.com/team/base@sha256:" + strings.Repeat("a", 64), false},
		{"registry host with port", "registry:5000/team/base:stable", false},
		{"localhost with port", "localhost:5000/team/base", false},
		{"localhost without port", "localhost/team/base", false},
		{"explicit default registry", "docker.io/team/base", false},
		{"namespace without registry", "team/base:stable", true},
		{"library namespace without registry", "library/ubuntu", true},
		{"repository without slash", "team", true},
		{"empty repository", "registry.example.com/", true},
		{"empty base image", "", true},
		{"url scheme", "https://registry.example.com/team/base", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadConfigTestYAML(t, environmentPrebuildRegistryYAML(tc.baseImage))
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("Load() error = %v", err)
				}
				return
			}
			if err == nil || !strings.HasPrefix(err.Error(), "environment_prebuilds.image.base_image ") {
				t.Fatalf("error = %v, want environment_prebuilds.image.base_image validation error", err)
			}
		})
	}
}

func environmentPrebuildRegistryYAML(baseImage string) string {
	return fmt.Sprintf(`
e2b:
  api_url: https://cubesandbox.example
  api_key: key
environment_prebuilds:
  enabled: true
  image:
    base_image: %q
    flow:
      pipeline_url: https://aliyun-flow.example/pipelines/1
      token: token
`, baseImage)
}

func TestLoadEnvironmentPrebuildTemplatePorts(t *testing.T) {
	prepareLoadTest(t)
	for _, tc := range []struct {
		name      string
		template  string
		wantErr   string
		wantPorts []int
		wantProbe int
	}{
		{name: "zero port", template: "exposed_ports: [0, 49983]", wantErr: "environment_prebuilds.template.exposed_ports "},
		{name: "port above range", template: "exposed_ports: [65536, 49983]", wantErr: "environment_prebuilds.template.exposed_ports "},
		{name: "empty ports", template: "exposed_ports: []", wantErr: "environment_prebuilds.template.probe_port "},
		{name: "probe port not exposed", template: "probe_port: 8080", wantErr: "environment_prebuilds.template.probe_port "},
		{name: "defaults", template: "disk_size: 20G", wantPorts: []int{3001, 49983}, wantProbe: 49983},
		{name: "configured ports", template: "exposed_ports: [9000, 3002, 9000]\n    probe_port: 9000", wantPorts: []int{3002, 9000}, wantProbe: 9000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadConfigTestYAML(t, environmentPrebuildRegistryYAML("registry.example.com/team/base")+"  template:\n    "+tc.template+"\n")
			if tc.wantErr != "" {
				if err == nil || !strings.HasPrefix(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want prefix %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			template := cfg.EnvironmentPrebuilds.Template
			if !slices.Equal(template.ExposedPorts, tc.wantPorts) || template.ProbePort != tc.wantProbe {
				t.Fatalf("ports = %v probe %d, want %v probe %d", template.ExposedPorts, template.ProbePort, tc.wantPorts, tc.wantProbe)
			}
		})
	}
}

func TestLoadTemplateGCConfig(t *testing.T) {
	prepareLoadTest(t)
	t.Run("omitted block keeps safe defaults", func(t *testing.T) {
		cfg, err := loadConfigTestYAML(t, "")
		if err != nil {
			t.Fatal(err)
		}
		want := TemplateGCConfig{DryRun: true, RetentionPeriod: time.Hour, RetryBaseBackoff: 2 * time.Minute, RetryMaxBackoff: time.Hour, BatchSize: 20}
		if got := cfg.EnvironmentPrebuilds.TemplateGC; got.Enabled || !reflect.DeepEqual(got, want) {
			t.Fatalf("defaults = %+v, want %+v", got, want)
		}
	})
	for _, tc := range []struct {
		name, yaml, wantErr string
	}{
		{"retention zero", "retention_period: 0s", "retention_period must be at least 10m0s"},
		{"retention negative", "retention_period: -1s", "retention_period must be at least 10m0s"},
		{"retention below minimum", "retention_period: 9m59s", "retention_period must be at least 10m0s"},
		{"base backoff", "retry_base_backoff: 0s", "retry_base_backoff must be positive"},
		{"max backoff", "retry_base_backoff: 10m\n    retry_max_backoff: 5m", "retry_max_backoff must not be less than retry_base_backoff"},
		{"batch zero", "batch_size: 0", "batch_size must be between 1 and 500"},
		{"batch large", "batch_size: 501", "batch_size must be between 1 and 500"},
		{"adopted http", "adopted_api_urls: [\"http://old.example\"]", "adopted_api_urls must be an HTTPS URL"},
		{"adopted empty", "adopted_api_urls: [\"\"]", "adopted_api_urls must be an HTTPS URL"},
		{"adopted credentials", "adopted_api_urls: [\"https://user:pass@old.example\"]", "adopted_api_urls must be an HTTPS URL"},
		{"adopted query", "adopted_api_urls: [\"https://old.example?x=1\"]", "adopted_api_urls must be an HTTPS URL"},
		{"enabled without key", "enabled: true", "e2b.api_key is required when environment_prebuilds.template_gc is enabled"},
		{"unknown field", "retention: 1h", "field retention not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadConfigTestYAML(t, "environment_prebuilds:\n  template_gc:\n    "+tc.yaml+"\n")
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Load() error = %v, want %q", err, tc.wantErr)
			}
		})
	}
	t.Run("enabled requires https e2b endpoint", func(t *testing.T) {
		_, err := loadConfigTestYAML(t, "e2b:\n  api_key: key\n  api_url: http://127.0.0.1:3000\nenvironment_prebuilds:\n  template_gc:\n    enabled: true\n")
		if err == nil || !strings.Contains(err.Error(), "e2b.api_url must be an HTTPS URL") {
			t.Fatalf("Load() error = %v", err)
		}
	})
	t.Run("drain only mode with normalized adopted endpoints", func(t *testing.T) {
		cfg, err := loadConfigTestYAML(t, `
e2b:
  api_key: key
  api_url: https://cube.example
environment_prebuilds:
  enabled: false
  template_gc:
    enabled: true
    dry_run: false
    retention_period: 10m
    batch_size: 500
    adopt_legacy_templates: true
    adopted_api_urls: [" https://OLD.example:443/ ", "https://old.example", "https://other.example/v1/"]
`)
		if err != nil {
			t.Fatal(err)
		}
		gc := cfg.EnvironmentPrebuilds.TemplateGC
		if !gc.Enabled || gc.DryRun || gc.RetentionPeriod != 10*time.Minute || !gc.AdoptLegacyTemplates ||
			!slices.Equal(gc.AdoptedAPIURLs, []string{"https://old.example", "https://other.example/v1"}) {
			t.Fatalf("template_gc = %+v", gc)
		}
	})
}

func TestNormalizeEndpointURL(t *testing.T) {
	for raw, want := range map[string]string{
		"https://API.Cube.Example:443/":  "https://api.cube.example",
		"HTTPS://api.cube.example":       "https://api.cube.example",
		"http://127.0.0.1:80":            "http://127.0.0.1",
		"https://api.cube.example:8443/": "https://api.cube.example:8443",
		"https://api.cube.example/v1//":  "https://api.cube.example/v1",
		" https://api.cube.example ":     "https://api.cube.example",
		"https://[::1]:443/":             "https://[::1]",
		"https://[2001:DB8::1]:8443/":    "https://[2001:db8::1]:8443",
		"http://[fe80::1]:80":            "http://[fe80::1]",
		"":                               "",
		"not a url":                      "not a url",
	} {
		if got := NormalizeEndpointURL(raw); got != want {
			t.Fatalf("NormalizeEndpointURL(%q) = %q, want %q", raw, got, want)
		}
		if want != "" && want != "not a url" && validateHTTPSEndpoint("e2b.api_url", strings.Replace(want, "http://", "https://", 1)) != nil {
			t.Fatalf("normalized %q is not a valid endpoint", want)
		}
	}
}
