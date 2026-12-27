package environments

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/riverqueue/river/rivertype"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
)

func TestTemplateConfigRejectsInvalidFields(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config string
		want   string
	}{
		{"script type", `{"init_script":1}`, "config.init_script must be a string"},
		{"script size", `{"init_script":"` + strings.Repeat("a", maxInitScriptBytes+1) + `"}`, "64 KiB"},
		{"script NUL", `{"init_script":"echo \u0000"}`, "NUL"},
		{"script credentials", `{"init_script":"git clone https://user:token@git.example.com/repo"}`, "URL credentials"},
		{"environment type", `{"environment":{"A":1}}`, "config.environment must be an object"},
		{"environment name", `{"environment":{"1A":"x"}}`, "valid environment variable names"},
		{"resources unknown", `{"resources":{"gpu":1}}`, "config.resources must be an object"},
		{"resources negative", `{"resources":{"cpu":-1}}`, "config.resources must be an object"},
		{"resources zero CPU", `{"resources":{"cpu":0}}`, "config.resources must be an object"},
		{"resources zero memory", `{"resources":{"memory":0}}`, "config.resources must be an object"},
		{"resources zero disk", `{"resources":{"disk":0}}`, "config.resources must be an object"},
		{"resources mixed zero", `{"resources":{"cpu":0,"memory":1024}}`, "config.resources must be an object"},
		{"runtimes type", `{"runtimes":["java"]}`, "config.runtimes must be an object"},
		{"runtimes language", `{"runtimes":{"cobol":"85"}}`, "config.runtimes.cobol is not a supported language"},
		{"runtimes version", `{"runtimes":{"java":"latest"}}`, "config.runtimes.java must be one of 8, 11, 17, 21"},
		{"runtimes default version", `{"runtimes":{"java":"25"}}`, "config.runtimes.java must be one of"},
		{"runtimes java custom rejected", `{"runtimes":{"java":"17.0.8"}}`, "config.runtimes.java must be one of 8, 11, 17, 21"},
		{"runtimes custom shell metachar", `{"runtimes":{"node":"20;rm -rf /"}}`, "numeric version"},
		{"runtimes custom non-numeric", `{"runtimes":{"python":"latest"}}`, "numeric version"},
		{"runtimes custom four segments", `{"runtimes":{"go":"1.23.4.5"}}`, "numeric version"},
		{"runtimes custom empty", `{"runtimes":{"pnpm":""}}`, "numeric version"},
		{"runtimes custom too long", `{"runtimes":{"node":"1234567890.1234567890.12345"}}`, "numeric version"},
		{"runtimes on self hosted", `{"type":"self_hosted","runtimes":{"java":"17"}}`, "only supported for cloud environments"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := normalizeConfigForCreate(json.RawMessage(tc.config))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestTemplateConfigRejectsTooManyEnvironmentVariables(t *testing.T) {
	variables := map[string]string{}
	for i := range maxEnvironmentVariables + 1 {
		variables["V"+strings.Repeat("X", i)] = "1"
	}
	raw, _ := json.Marshal(map[string]any{"environment": variables})
	if _, err := normalizeConfigForCreate(raw); err == nil {
		t.Fatal("too many environment variables accepted")
	}
}

func TestTemplateResourcesEmptyObjectAndNullClearOverrides(t *testing.T) {
	for _, raw := range []string{`{"resources":{}}`, `{"resources":null}`} {
		current := json.RawMessage(`{"type":"cloud","resources":{"cpu":1000},"environment":{"MODE":"keep"}}`)
		updated, err := normalizeConfigForUpdate(current, json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		fields, err := decodeTemplateConfigFields(updated)
		if err != nil || fields.Resources != nil || fields.Environment["MODE"] != "keep" {
			t.Fatalf("cleared resources = %+v, %v", fields, err)
		}
	}
}

func TestTemplateConfigNormalizesAndClearsFields(t *testing.T) {
	created, err := normalizeConfigForCreate(json.RawMessage(`{"init_script":"  apt-get update \n","environment":{"MODE":"test"},"resources":{"cpu":2000,"disk":40}}`))
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]any
	if err := json.Unmarshal(created, &stored); err != nil {
		t.Fatal(err)
	}
	if stored["init_script"] != "apt-get update" {
		t.Fatalf("init_script = %#v", stored["init_script"])
	}
	if got := stored["resources"].(map[string]any); got["cpu"] != float64(2000) || got["disk"] != float64(40) || got["memory"] != nil {
		t.Fatalf("resources = %#v", got)
	}
	unchanged, err := normalizeConfigForUpdate(created, json.RawMessage(`{"packages":{"npm":["typescript"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	fields, err := decodeTemplateConfigFields(unchanged)
	if err != nil || fields.InitScript != "apt-get update" || fields.Environment["MODE"] != "test" || fields.Resources.CPU != 2000 {
		t.Fatalf("partial update dropped template fields: %+v %v", fields, err)
	}
	cleared, err := normalizeConfigForUpdate(created, json.RawMessage(`{"init_script":null,"environment":{},"resources":null}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"init_script", "environment", "resources"} {
		if strings.Contains(string(cleared), `"`+key+`"`) {
			t.Fatalf("%s not cleared: %s", key, cleared)
		}
	}
}

func TestTemplateSpecPolicy(t *testing.T) {
	enabled := config.EnvironmentPrebuildConfig{Enabled: true, Template: config.TemplateBuildConfig{MaxResources: config.TemplateResourceLimit{CPU: 4000, Memory: 8192}}}
	for _, tc := range []struct {
		name     string
		config   string
		prebuild config.EnvironmentPrebuildConfig
		want     string
	}{
		{"script requires prebuild", `{"type":"cloud","init_script":"make"}`, config.EnvironmentPrebuildConfig{}, "require environment prebuilds"},
		{"resources require prebuild", `{"type":"cloud","resources":{"cpu":1000}}`, config.EnvironmentPrebuildConfig{}, "require environment prebuilds"},
		{"runtimes require prebuild", `{"type":"cloud","runtimes":{"java":"17"}}`, config.EnvironmentPrebuildConfig{}, "require environment prebuilds"},
		{"runtimes with prebuild", `{"type":"cloud","runtimes":{"java":"17"}}`, enabled, ""},
		{"disabled dimension", `{"type":"cloud","resources":{"disk":40}}`, enabled, "disk cannot be customized"},
		{"over limit", `{"type":"cloud","resources":{"memory":16384}}`, enabled, "memory must not exceed 8192"},
		{"within limits", `{"type":"cloud","init_script":"make","resources":{"cpu":4000,"memory":2048}}`, enabled, ""},
		{"environment only", `{"type":"cloud","environment":{"A":"b"}}`, config.EnvironmentPrebuildConfig{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateTemplateSpecPolicy(json.RawMessage(tc.config), tc.prebuild)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestTemplateBuildSpecEquality(t *testing.T) {
	decode := func(raw string) *environmentBuildSpec {
		spec, err := decodeEnvironmentBuildSpec(json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		return spec
	}
	base := decode(`{"type":"cloud","packages":{"npm":["a"]},"init_script":"make","resources":{"cpu":1000}}`)
	for _, tc := range []struct {
		name   string
		config string
		same   bool
	}{
		{"script changed", `{"type":"cloud","packages":{"npm":["a"]},"init_script":"make all","resources":{"cpu":1000}}`, false},
		{"resources changed", `{"type":"cloud","packages":{"npm":["a"]},"init_script":"make","resources":{"cpu":2000}}`, false},
		{"packages changed", `{"type":"cloud","packages":{"npm":["b"]},"init_script":"make","resources":{"cpu":1000}}`, false},
		{"runtimes added", `{"type":"cloud","packages":{"npm":["a"]},"init_script":"make","resources":{"cpu":1000},"runtimes":{"java":"17"}}`, false},
		{"environment ignored", `{"type":"cloud","packages":{"npm":["a"]},"init_script":"make","resources":{"cpu":1000},"environment":{"A":"b"}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if sameBuildSpec(base, decode(tc.config)) != tc.same {
				t.Fatalf("same = %v, want %v", !tc.same, tc.same)
			}
		})
	}
	if decode(`{"type":"cloud","environment":{"A":"b"}}`) != nil {
		t.Fatal("environment variables alone must not require a build")
	}
}

func TestTemplateDockerfileAppendsInitScriptAfterPackages(t *testing.T) {
	spec, err := decodeEnvironmentBuildSpec(json.RawMessage(`{"type":"cloud","packages":{"npm":["@example/demo-cli"]},"init_script":"echo \"$HOME\" && make"}`))
	if err != nil {
		t.Fatal(err)
	}
	file := templateDockerfile("registry.example.com/base:1", "nonce", spec, config.EnvironmentPackageConfig{})
	npm := strings.Index(file, `RUN ["npm","install","--global","--","@example/demo-cli"]`)
	encoded, _ := json.Marshal([]string{"bash", "-eo", "pipefail", "-c", `echo "$HOME" && make`})
	script := strings.Index(file, "RUN "+string(encoded))
	if npm < 0 || script < npm {
		t.Fatalf("unexpected Dockerfile:\n%s", file)
	}
	scriptOnly, err := decodeEnvironmentBuildSpec(json.RawMessage(`{"type":"cloud","init_script":"make"}`))
	if err != nil || !scriptOnly.needsImage() || !strings.HasSuffix(templateDockerfile("registry.example.com/base:1", "nonce", scriptOnly, config.EnvironmentPackageConfig{}), `RUN ["bash","-eo","pipefail","-c","make"]`+"\n") {
		t.Fatalf("script-only spec = %+v, %v", scriptOnly, err)
	}
}

func TestTemplateInputUsesEnvironmentResources(t *testing.T) {
	svc := &Prebuilds{cfg: config.EnvironmentPrebuildConfig{Template: config.TemplateBuildConfig{CPU: 1000, Memory: 2048, DiskSize: "20G"}}}
	if got := svc.templateInput(templateResources{}); got != (templateBuildInput{CPU: 1000, Memory: 2048, DiskSize: "20G"}) {
		t.Fatalf("default input = %+v", got)
	}
	if got := svc.templateInput(templateResources{CPU: 4000, Disk: 60}); got != (templateBuildInput{CPU: 4000, Memory: 2048, DiskSize: "60G"}) {
		t.Fatalf("custom input = %+v", got)
	}
}

func TestResourceOnlyPrebuildStartsAtTemplateStage(t *testing.T) {
	args, _ := json.Marshal(prebuildJobArgs{EnvironmentUUID: "env", BaseImage: "registry.example.com/base:1", Template: &templateBuildInput{CPU: 4000, DiskSize: "20G"}})
	task, err := decodePrebuildTask(&rivertype.JobRow{EncodedArgs: args, Metadata: []byte(`{}`), State: rivertype.JobStateAvailable})
	if err != nil {
		t.Fatal(err)
	}
	if task.stage() != "template" || task.output.ImageRef != "registry.example.com/base:1" || task.state() != "queued" {
		t.Fatalf("stage=%s image=%q state=%s", task.stage(), task.output.ImageRef, task.state())
	}
	if response := (&Prebuilds{}).currentPrebuildResponse(db.Environment{}, task); !response.ImageSkipped || response.HasImageLogs {
		t.Fatalf("response = %+v", response)
	}
}

func TestResolveEnvironmentSandboxTemplateSource(t *testing.T) {
	previous, latest := int64(7), int64(8)
	runner := &Runner{provider: e2bruntime.NewProvider(config.E2BConfig{Template: "base"})}
	script := json.RawMessage(`{"type":"cloud","init_script":"make","environment":{"MODE":"test","CLAUDE_FLAG":"on","ANTHROPIC_ENVIRONMENT_ID":"spoofed"}}`)
	scriptWithPackages := json.RawMessage(`{"type":"cloud","init_script":"make all","packages":{"type":"packages","pip":["b","a"]}}`)
	resources := json.RawMessage(`{"type":"cloud","resources":{"cpu":2000}}`)
	builtWithoutPackages := json.RawMessage(`{"type":"packages","apt":[],"cargo":[],"gem":[],"go":[],"npm":[],"pip":[]}`)
	builtWithPackages := json.RawMessage(`{"type":"packages","apt":[],"cargo":[],"gem":[],"go":[],"npm":[],"pip":["a","b"]}`)
	builtWithOtherPackages := json.RawMessage(`{"type":"packages","apt":[],"cargo":[],"gem":[],"go":[],"npm":[],"pip":["a"]}`)
	for _, tc := range []struct {
		name         string
		env          db.Environment
		wantTemplate string
		want         templateChoice
	}{
		{"unbuilt environment keeps its stored base", db.Environment{Config: script, ResolvedTemplate: "old-base"}, "old-base", templateChoice{source: templateSourceDefault}},
		{"first build pending follows configured default", db.Environment{Config: script, BuildJobID: &latest}, "base", templateChoice{source: templateSourceDefault, fallback: templateFallbackNotBuilt}},
		{"resources first build failed uses configured default", db.Environment{Config: resources, BuildJobID: &latest}, "base", templateChoice{source: templateSourceDefault, fallback: templateFallbackNotBuilt}},
		{"completed build serves current template", db.Environment{Config: script, BuildJobID: &previous, ResolvedBuildJobID: &previous, ResolvedTemplate: "tpl-old"}, "tpl-old", templateChoice{source: templateSourceCurrent}},
		{"template written back by an older instance is current", db.Environment{Config: script, BuildJobID: &latest, ResolvedTemplate: "tpl-legacy"}, "tpl-legacy", templateChoice{source: templateSourceCurrent}},
		{"rebuild with unchanged packages serves previous template", db.Environment{Config: script, BuildJobID: &latest, ResolvedBuildJobID: &previous, ResolvedTemplate: "tpl-old", ResolvedPackages: builtWithoutPackages}, "tpl-old", templateChoice{source: templateSourcePrevious}},
		{"reordered packages still match the previous template", db.Environment{Config: scriptWithPackages, BuildJobID: &latest, ResolvedBuildJobID: &previous, ResolvedTemplate: "tpl-old", ResolvedPackages: builtWithPackages}, "tpl-old", templateChoice{source: templateSourcePrevious}},
		{"changed packages fall back to the default template", db.Environment{Config: scriptWithPackages, BuildJobID: &latest, ResolvedBuildJobID: &previous, ResolvedTemplate: "tpl-old", ResolvedPackages: builtWithOtherPackages}, "base", templateChoice{source: templateSourceDefault, fallback: templateFallbackPackagesChanged}},
		{"removed packages fall back to the default template", db.Environment{Config: script, BuildJobID: &latest, ResolvedBuildJobID: &previous, ResolvedTemplate: "tpl-old", ResolvedPackages: builtWithPackages}, "base", templateChoice{source: templateSourceDefault, fallback: templateFallbackPackagesChanged}},
		{"previous template without a build spec falls back", db.Environment{Config: script, BuildJobID: &latest, ResolvedBuildJobID: &previous, ResolvedTemplate: "tpl-old"}, "base", templateChoice{source: templateSourceDefault, fallback: templateFallbackPackagesUnknown}},
		{"template cleared by an older instance uses the default", db.Environment{Config: script, BuildJobID: &latest, ResolvedBuildJobID: &previous, ResolvedPackages: builtWithoutPackages}, "base", templateChoice{source: templateSourceDefault, fallback: templateFallbackNotBuilt}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolution, choice, err := runner.resolveEnvironmentSandbox(tc.env, nil)
			if err != nil || choice.source != tc.want.source || choice.fallback != tc.want.fallback || resolution.Template != tc.wantTemplate {
				t.Fatalf("resolution = %+v choice=%+v err=%v", resolution, choice, err)
			}
		})
	}
	resolution, _, err := runner.resolveEnvironmentSandbox(db.Environment{ExternalID: "env_1", Config: script}, nil)
	if err != nil || resolution.Envs["MODE"] != "test" || resolution.Envs["CLAUDE_FLAG"] != "on" || resolution.Envs["ANTHROPIC_ENVIRONMENT_ID"] != "env_1" {
		t.Fatalf("envs = %+v err=%v", resolution.Envs, err)
	}
}

func TestPlatformResponseIncludesTemplateFields(t *testing.T) {
	var response map[string]any
	raw := platformEnvironmentConfigForResponse(json.RawMessage(`{"type":"cloud","init_script":"make","environment":{"A":"b"},"resources":{"memory":4096}}`))
	if err := json.Unmarshal(raw, &response); err != nil {
		t.Fatal(err)
	}
	if response["init_script"] != "make" || response["environment"].(map[string]any)["A"] != "b" || response["resources"].(map[string]any)["memory"] != float64(4096) {
		t.Fatalf("response = %s", raw)
	}
	if err := json.Unmarshal(platformEnvironmentConfigForResponse(json.RawMessage(`{"type":"cloud"}`)), &response); err != nil || response["resources"] != nil {
		t.Fatalf("empty resources = %#v, %v", response["resources"], err)
	}
}

func TestTemplateRuntimesUpdateReplacesAndClears(t *testing.T) {
	current := json.RawMessage(`{"type":"cloud","runtimes":{"java":"17"},"environment":{"MODE":"keep"}}`)
	for _, tc := range []struct{ update, want string }{
		{`{"environment":{"MODE":"keep"}}`, `{"java":"17"}`},
		{`{"runtimes":{"java":"21"}}`, `{"java":"21"}`},
		{`{"runtimes":{}}`, ``},
		{`{"runtimes":null}`, ``},
	} {
		updated, err := normalizeConfigForUpdate(current, json.RawMessage(tc.update))
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(updated, &fields); err != nil || string(fields["runtimes"]) != tc.want {
			t.Fatalf("update %s stored runtimes %s", tc.update, fields["runtimes"])
		}
	}
	if _, err := normalizeConfigForUpdate(current, json.RawMessage(`{"type":"self_hosted","runtimes":null}`)); err != nil {
		t.Fatalf("clearing runtimes while switching to self hosted = %v", err)
	}
}

func TestPlatformResponseOmitsUnsetRuntimes(t *testing.T) {
	var response map[string]any
	if err := json.Unmarshal(platformEnvironmentConfigForResponse(json.RawMessage(`{"type":"cloud"}`)), &response); err != nil {
		t.Fatal(err)
	}
	if _, ok := response["runtimes"]; ok {
		t.Fatalf("unset runtimes must not appear: %v", response)
	}
	raw := platformEnvironmentConfigForResponse(json.RawMessage(`{"type":"cloud","runtimes":{"java":"11"}}`))
	if err := json.Unmarshal(raw, &response); err != nil || response["runtimes"].(map[string]any)["java"] != "11" {
		t.Fatalf("response = %s", raw)
	}
}

func TestTemplateDockerfileInstallsRuntimesBeforePackages(t *testing.T) {
	spec, err := decodeEnvironmentBuildSpec(json.RawMessage(`{"type":"cloud","runtimes":{"java":"17","node":"22","python":"3.11","go":"1.24","rust":"1.85","bun":"1.2","gradle":"8"},"packages":{"npm":["a"]},"init_script":"mvn -v"}`))
	if err != nil {
		t.Fatal(err)
	}
	sources := config.EnvironmentPackageConfig{
		NPM:   config.NPMRegistryConfig{NodeMirrorURL: "https://mirror.example.com/node", BunMirrorURL: "https://mirror.example.com/bun/"},
		PIP:   config.PIPRegistryConfig{PythonMirrorURL: "https://mirror.example.com/python/"},
		Go:    config.GoRegistryConfig{DownloadMirrorURL: "https://mirror.example.com/go/"},
		Cargo: config.CargoRegistryConfig{RustMirrorURL: "https://mirror.example.com/rustup/"},
		Maven: config.MavenRegistryConfig{GradleMirrorURL: "https://mirror.example.com/gradle/"},
	}
	file := templateDockerfile("registry.example.com/base:1", "nonce", spec, sources)
	install := strings.Index(file, `RUN ["env","MISE_YES=1","MISE_PYTHON_GITHUB_ATTESTATIONS=false","MISE_GO_DOWNLOAD_MIRROR=https://mirror.example.com/go","RUSTUP_DIST_SERVER=https://mirror.example.com/rustup","RUSTUP_UPDATE_ROOT=https://mirror.example.com/rustup/rustup","MISE_URL_REPLACEMENTS=`)
	environment := strings.Index(file, "ENV GOROOT=/opt/oma-runtimes/go GRADLE_HOME=/opt/oma-runtimes/gradle JAVA_HOME=/opt/oma-runtimes/java VIRTUAL_ENV=/opt/oma-runtimes/python-venv PATH=")
	npm := strings.Index(file, `RUN ["npm"`)
	script := strings.Index(file, `RUN ["bash"`)
	if install < 0 || environment < install || npm < environment || script < npm {
		t.Fatalf("unexpected Dockerfile:\n%s", file)
	}
	for _, want := range []string{
		`\"https://nodejs.org/dist/\":\"https://mirror.example.com/node/\"`,
		`\"https://github.com/oven-sh/bun/releases/download/\":\"https://mirror.example.com/bun/\"`,
		`\"https://github.com/astral-sh/python-build-standalone/releases/download/\":\"https://mirror.example.com/python/\"`,
		`\"https://dl.google.com/go/\":\"https://mirror.example.com/go/\"`,
		`\"https://static.rust-lang.org/\":\"https://mirror.example.com/rustup/\"`,
		`\"https://services.gradle.org/distributions/\":\"https://mirror.example.com/gradle/\"`,
		`"java=java@temurin-17"`,
		`export JAVA_HOME=/opt/oma-runtimes/java\n`,
	} {
		if !strings.Contains(file, want) {
			t.Fatalf("Dockerfile missing %q:\n%s", want, file)
		}
	}
	if !strings.Contains(runtimeInstallScript, runtimeMissingMise) {
		t.Fatal("missing mise must fail with an explicit upgrade message")
	}
	plain := templateDockerfile("registry.example.com/base:1", "nonce", spec, config.EnvironmentPackageConfig{})
	if strings.Contains(plain, "MISE_URL_REPLACEMENTS") || strings.Contains(plain, "RUSTUP_DIST_SERVER") {
		t.Fatal("runtime mirrors must only be injected when configured")
	}
	runtimeOnly, err := decodeEnvironmentBuildSpec(json.RawMessage(`{"type":"cloud","runtimes":{"java":"8"}}`))
	if err != nil || runtimeOnly == nil || !runtimeOnly.needsImage() || !runtimeOnly.requiresTemplate() {
		t.Fatalf("runtime-only spec = %+v, %v", runtimeOnly, err)
	}
	multi, err := decodeEnvironmentBuildSpec(json.RawMessage(`{"type":"cloud","runtimes":{"python":"3.11","maven":"3.8","node":"20","pnpm":"9"}}`))
	if err != nil {
		t.Fatal(err)
	}
	multiFile := templateDockerfile("registry.example.com/base:1", "", multi, config.EnvironmentPackageConfig{})
	for _, want := range []string{
		`"maven=maven@3.8"`,
		`"node=node@20"`,
		`"pnpm=pnpm@9"`,
		`"python=python@3.11"`,
		"MAVEN_HOME=/opt/oma-runtimes/maven",
		"VIRTUAL_ENV=/opt/oma-runtimes/python-venv",
		"/opt/oma-runtimes/python-venv/bin:/opt/oma-runtimes/python/bin",
	} {
		if !strings.Contains(multiFile, want) {
			t.Fatalf("multi-runtime Dockerfile missing %q:\n%s", want, multiFile)
		}
	}
	if _, err := normalizeConfigForCreate(json.RawMessage(`{"runtimes":{"gcc":"14"}}`)); err == nil || !strings.Contains(err.Error(), "not a supported language") {
		t.Fatalf("read-only runtime gcc should be rejected, got %v", err)
	}
}

func TestTemplateRuntimesReuseDeploymentPackageSources(t *testing.T) {
	sources := config.EnvironmentPackageConfig{
		APT:   config.APTRegistryConfig{MirrorURL: "https://artifactory.example.internal/ubuntu/"},
		NPM:   config.NPMRegistryConfig{Registry: "https://artifactory.example.internal/npm/"},
		Maven: config.MavenRegistryConfig{MirrorURL: "https://artifactory.example.internal/maven/"},
	}
	spec, err := decodeEnvironmentBuildSpec(json.RawMessage(`{"type":"cloud","runtimes":{"java":"8","maven":"3.8","node":"22","pnpm":"9"}}`))
	if err != nil {
		t.Fatal(err)
	}
	file := templateDockerfile("registry.example.com/base:1", "", spec, sources)
	aptMirror := strings.Index(file, aptMirrorScriptName)
	aptJava := strings.Index(file, `"oma-java","8"`)
	mavenMirror := strings.Index(file, `"oma-maven","3.8.9","https://artifactory.example.internal/maven/"`)
	npmPnpm := strings.Index(file, `"oma-pnpm","9","--registry=https://artifactory.example.internal/npm/"`)
	miseNode := strings.Index(file, `"oma-runtimes","node=node@22"`)
	if aptMirror < 0 || aptJava < aptMirror || mavenMirror < aptJava || npmPnpm < mavenMirror || miseNode < npmPnpm {
		t.Fatalf("unexpected source-reusing Dockerfile:\n%s", file)
	}
	if strings.Contains(file, "java@temurin-8") || strings.Contains(file, "maven@3.8") || strings.Contains(file, "pnpm@9\"\\]") {
		t.Fatalf("java, maven, and pnpm must reuse apt/maven/npm mirrors instead of mise:\n%s", file)
	}
	javaOnly, err := decodeEnvironmentBuildSpec(json.RawMessage(`{"type":"cloud","runtimes":{"java":"8"}}`))
	if err != nil {
		t.Fatal(err)
	}
	javaLive := runtimeLiveCommand(javaOnly.Runtimes, sources)
	if strings.Contains(javaLive, "mise install") || !strings.Contains(javaLive, "openjdk-${1}-jdk-headless") {
		t.Fatalf("java live command with apt mirror = %s", javaLive)
	}
}

func TestTemplateRuntimesCustomVersions(t *testing.T) {
	created, err := normalizeConfigForCreate(json.RawMessage(`{"runtimes":{"node":"20.18.1","python":"3.11.9","maven":"3.8.6","pnpm":"9.15.0"}}`))
	if err != nil {
		t.Fatalf("custom runtimes rejected: %v", err)
	}
	spec, err := decodeEnvironmentBuildSpec(created)
	if err != nil || spec == nil {
		t.Fatalf("decode custom runtimes = %+v, %v", spec, err)
	}
	sources := config.EnvironmentPackageConfig{
		NPM:   config.NPMRegistryConfig{Registry: "https://artifactory.example.internal/npm/"},
		Maven: config.MavenRegistryConfig{MirrorURL: "https://artifactory.example.internal/maven/"},
	}
	file := templateDockerfile("registry.example.com/base:1", "", spec, sources)
	for _, want := range []string{
		`"oma-maven","3.8.6","https://artifactory.example.internal/maven/"`,
		`"oma-pnpm","9.15.0","--registry=https://artifactory.example.internal/npm/"`,
		`"node=node@20.18.1"`,
		`"python=python@3.11.9"`,
	} {
		if !strings.Contains(file, want) {
			t.Fatalf("custom runtime Dockerfile missing %q:\n%s", want, file)
		}
	}
	minorMaven, err := decodeEnvironmentBuildSpec(json.RawMessage(`{"type":"cloud","runtimes":{"maven":"3.9"}}`))
	if err != nil {
		t.Fatalf("custom minor maven rejected: %v", err)
	}
	minorFile := templateDockerfile("registry.example.com/base:1", "", minorMaven, sources)
	if !strings.Contains(minorFile, `"maven=maven@3.9"`) {
		t.Fatalf("unmapped 2-part maven version should fall back to mise:\n%s", minorFile)
	}
}

func TestConsoleResourcesForConfig(t *testing.T) {
	cfg := config.EnvironmentPrebuildConfig{
		Enabled: true,
		Template: config.TemplateBuildConfig{
			CPU:          2000,
			Memory:       2048,
			DiskSize:     "10G",
			MaxResources: config.TemplateResourceLimit{CPU: 6000, Memory: 8192, Disk: 20},
		},
	}
	got := consoleResourcesForConfig(cfg)
	want := consoleResourceOptions{
		Defaults: consoleResourceSpec{CPU: 2000, Memory: 2048, Disk: 10},
		Limits:   consoleResourceSpec{CPU: 6000, Memory: 8192, Disk: 20},
	}
	if got != want {
		t.Fatalf("consoleResourcesForConfig = %+v, want %+v", got, want)
	}
	if parseDiskSizeGiB("40Gi") != 40 || parseDiskSizeGiB("invalid") != 0 {
		t.Fatalf("parseDiskSizeGiB mismatch")
	}
}

func TestPlatformResponseNetworkingDefaultsToUnrestricted(t *testing.T) {
	for raw, want := range map[string]string{
		`not json`:         "unrestricted",
		`{"type":"cloud"}`: "unrestricted",
		`{"type":"cloud","networking":{"type":"limited"}}`: "limited",
	} {
		var response struct {
			Networking struct {
				Type string `json:"type"`
			} `json:"networking"`
		}
		if err := json.Unmarshal(platformEnvironmentConfigForResponse(json.RawMessage(raw)), &response); err != nil || response.Networking.Type != want {
			t.Fatalf("networking type for %s = %q, %v, want %q", raw, response.Networking.Type, err, want)
		}
	}
}

func TestReportTemplateSourceWarnsWhenSpecNotApplied(t *testing.T) {
	work := &db.EnvironmentWork{ExternalID: "work_1", SessionExternalID: "sesn_1"}
	for _, tc := range []struct {
		name   string
		config string
		choice templateChoice
		warns  bool
	}{
		{"default with init script warns", `{"type":"cloud","init_script":"make"}`, templateChoice{source: templateSourceDefault, fallback: templateFallbackNotBuilt}, true},
		{"package change fallback with resources warns", `{"type":"cloud","resources":{"cpu":2000}}`, templateChoice{source: templateSourceDefault, fallback: templateFallbackPackagesChanged}, true},
		{"default with packages only is silent", `{"type":"cloud","packages":{"pip":["a"]}}`, templateChoice{source: templateSourceDefault, fallback: templateFallbackPackagesChanged}, false},
		{"previous template is silent", `{"type":"cloud","init_script":"make"}`, templateChoice{source: templateSourcePrevious}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &prebuildLogRecorder{}
			runner := &Runner{logger: slog.New(recorder)}
			env := db.Environment{ExternalID: "env_1", Config: json.RawMessage(tc.config)}
			ctx, run := startSandboxRun(context.Background(), *work, runnerTriggerLazyMCP)
			runner.reportTemplateSource(ctx, run, env, work, "base", tc.choice)
			run.end(ctx, nil)
			if warned := len(recorder.records) == 1 && recorder.records[0].level == slog.LevelWarn; warned != tc.warns || len(recorder.records) > 1 {
				t.Fatalf("log records = %+v, want warning=%v", recorder.records, tc.warns)
			}
			if tc.warns && (recorder.records[0].attrs["environment_id"] != "env_1" || recorder.records[0].attrs["template_fallback"] != string(tc.choice.fallback)) {
				t.Fatalf("warning attrs = %+v", recorder.records[0].attrs)
			}
		})
	}
}
