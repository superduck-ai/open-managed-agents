package environments

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/config"
)

const persistTestMavenSettings = `<settings xmlns="http://maven.apache.org/SETTINGS/1.2.0"
          xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"
          xsi:schemaLocation="http://maven.apache.org/SETTINGS/1.2.0 https://maven.apache.org/xsd/settings-1.2.0.xsd">
  <!-- keep this comment -->
  <servers>
    <server>
      <id>internal</id>
      <username>deploy</username>
    </server>
  </servers>
  <mirrors>
    <mirror>
      <id>aliyun-public</id>
      <mirrorOf>*</mirrorOf>
      <url>https://maven.aliyun.com/repository/public</url>
    </mirror>
    <mirror>
      <id>snapshots</id>
      <mirrorOf>external:*</mirrorOf>
      <url>https://snapshots.example.internal/</url>
    </mirror>
  </mirrors>
</settings>
`

func requirePersistPython(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is required to rewrite Maven and Composer configuration")
	}
}

func TestPackageSourcePersistScriptSkipsComposerRepositoryList(t *testing.T) {
	requirePersistPython(t)
	dir := t.TempDir()
	composerHome := filepath.Join(dir, "composer")
	original := "{\"repositories\": [{\"type\": \"vcs\", \"url\": \"https://git.example.internal/pkg.git\"}]}\n"
	writeTestFile(t, filepath.Join(composerHome, "config.json"), original)
	script := packageSourcePersistScript(config.EnvironmentPackageConfig{
		Composer: config.ComposerRegistryConfig{RepositoryURL: "https://packages.example.internal/composer/"},
	})
	runPersistScriptTwice(t, script, dir, "COMPOSER_HOME="+composerHome)
	if got := readTestFile(t, filepath.Join(composerHome, "config.json")); got != original {
		t.Fatalf("composer config =\n%s", got)
	}
}

func TestPackageSourcePersistScriptCreatesMissingMavenAndComposerConfig(t *testing.T) {
	requirePersistPython(t)
	dir := t.TempDir()
	script := packageSourcePersistScript(config.EnvironmentPackageConfig{
		Maven:    config.MavenRegistryConfig{MirrorURL: "https://packages.example.internal/maven/"},
		Composer: config.ComposerRegistryConfig{RepositoryURL: "https://packages.example.internal/composer/"},
	})
	runPersistScriptTwice(t, script, dir, "MAVEN_ARGS=", "GRADLE_USER_HOME=", "COMPOSER_HOME=")
	settings := readTestFile(t, filepath.Join(dir, ".m2", "settings.xml"))
	if !strings.Contains(settings, `<settings xmlns="http://maven.apache.org/SETTINGS/1.2.0">`) || !strings.Contains(settings, "<url>https://packages.example.internal/maven/</url>") {
		t.Fatalf("settings.xml =\n%s", settings)
	}
	if init := readTestFile(t, filepath.Join(dir, ".gradle", "init.d", "oma-package-sources.gradle")); !strings.Contains(init, "uri('https://packages.example.internal/maven/')") {
		t.Fatalf("gradle init =\n%s", init)
	}
	composer := readTestFile(t, filepath.Join(dir, ".config", "composer", "config.json"))
	if !strings.Contains(composer, `"url": "https://packages.example.internal/composer/"`) {
		t.Fatalf("composer config =\n%s", composer)
	}
}

func TestPackageSourcePersistScriptRewritesDerivedManagerConfig(t *testing.T) {
	requirePersistPython(t)
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "maven", "settings.xml")
	gradleHome := filepath.Join(dir, "gradle")
	composerHome := filepath.Join(dir, "composer")
	writeTestFile(t, settingsPath, persistTestMavenSettings)
	writeTestFile(t, filepath.Join(composerHome, "config.json"), `{"config": {"process-timeout": 600}, "repositories": {"packagist.org": {"type": "composer", "url": "https://mirrors.aliyun.com/composer/"}, "private": {"type": "vcs", "url": "https://git.example.internal/pkg.git"}}}`)
	writeTestFile(t, filepath.Join(dir, "etc", "profile.d", "oma-sandbox.sh"), "export UV_DEFAULT_INDEX=https://mirrors.aliyun.com/pypi/simple/\n")
	writeTestFile(t, filepath.Join(dir, "etc", "environment"), "UV_DEFAULT_INDEX=https://mirrors.aliyun.com/pypi/simple/\nBUN_CONFIG_REGISTRY=https://registry.npmmirror.com\n")
	writeTestFile(t, filepath.Join(dir, "pip.conf"), "[global]\n")
	writeTestFile(t, filepath.Join(dir, "npmrc"), "")
	script := packageSourcePersistScript(config.EnvironmentPackageConfig{
		NPM:      config.NPMRegistryConfig{Registry: "https://packages.example.internal/npm/"},
		PIP:      config.PIPRegistryConfig{IndexURL: "https://packages.example.internal/pypi/simple/"},
		Go:       config.GoRegistryConfig{Proxy: "https://packages.example.internal/goproxy/"},
		Maven:    config.MavenRegistryConfig{MirrorURL: "https://packages.example.internal/maven/"},
		Composer: config.ComposerRegistryConfig{RepositoryURL: "https://packages.example.internal/composer/"},
	})
	runPersistScriptTwice(t, script, dir,
		"MAVEN_ARGS=-B --settings "+settingsPath, "GRADLE_USER_HOME="+gradleHome, "COMPOSER_HOME="+composerHome,
		"PIP_CONFIG_FILE="+filepath.Join(dir, "pip.conf"), "NPM_CONFIG_USERCONFIG="+filepath.Join(dir, "npmrc"))

	settings := readTestFile(t, settingsPath)
	oma := strings.Index(settings, "<id>oma-package-sources</id>")
	external := strings.Index(settings, "<id>snapshots</id>")
	if strings.Contains(settings, "aliyun") || strings.Contains(settings, "ns0:") || oma < 0 || external < oma ||
		!strings.Contains(settings, "<!-- keep this comment -->") || !strings.Contains(settings, "<username>deploy</username>") ||
		!strings.Contains(settings, `xsi:schemaLocation=`) || !strings.Contains(settings, `<settings xmlns="http://maven.apache.org/SETTINGS/1.2.0"`) {
		t.Fatalf("settings.xml =\n%s", settings)
	}
	gradle := readTestFile(t, filepath.Join(gradleHome, "init.d", "oma-package-sources.gradle"))
	if !strings.Contains(gradle, "handler.addFirst(repository)") || !strings.Contains(gradle, "uri('https://packages.example.internal/maven/')") {
		t.Fatalf("gradle init =\n%s", gradle)
	}
	var composer struct {
		Config       map[string]any               `json:"config"`
		Repositories map[string]map[string]string `json:"repositories"`
	}
	if err := json.Unmarshal([]byte(readTestFile(t, filepath.Join(composerHome, "config.json"))), &composer); err != nil {
		t.Fatal(err)
	}
	if composer.Config["process-timeout"] != float64(600) || composer.Repositories["packagist.org"]["url"] != "https://packages.example.internal/composer/" || composer.Repositories["private"]["type"] != "vcs" {
		t.Fatalf("composer config = %+v", composer)
	}
	profile := readTestFile(t, filepath.Join(dir, "etc", "profile.d", "zz-oma-package-sources.sh"))
	for _, want := range []string{"export GOPROXY='https://packages.example.internal/goproxy/'", "export UV_DEFAULT_INDEX='https://packages.example.internal/pypi/simple/'", "export BUN_CONFIG_REGISTRY='https://packages.example.internal/npm/'"} {
		if !strings.Contains(profile, want) {
			t.Fatalf("profile missing %q:\n%s", want, profile)
		}
	}
	environment := readTestFile(t, filepath.Join(dir, "etc", "environment"))
	if !strings.HasPrefix(environment, "UV_DEFAULT_INDEX=https://mirrors.aliyun.com/pypi/simple/\n") ||
		!strings.HasSuffix(environment, "UV_DEFAULT_INDEX=https://packages.example.internal/pypi/simple/\nBUN_CONFIG_REGISTRY=https://packages.example.internal/npm/\n# <<< oma package sources <<<\n") {
		t.Fatalf("/etc/environment =\n%s", environment)
	}
	command := exec.Command("sh", "-c", ". ./oma-sandbox.sh; . ./zz-oma-package-sources.sh; printf '%s %s' \"$UV_DEFAULT_INDEX\" \"$BUN_CONFIG_REGISTRY\"")
	command.Dir = filepath.Join(dir, "etc", "profile.d")
	if output, err := command.Output(); err != nil || string(output) != "https://packages.example.internal/pypi/simple/ https://packages.example.internal/npm/" {
		t.Fatalf("profile order = %q, %v", output, err)
	}
}

func TestPackageSourcePersistScriptSetsBundlerMirror(t *testing.T) {
	if err := exec.Command("ruby", "-ryaml", "-e", "exit YAML.respond_to?(:unsafe_load_file)").Run(); err != nil {
		t.Skip("ruby with Psych 4 is required to rewrite gemrc and bundler config")
	}
	dir := t.TempDir()
	gemrc := filepath.Join(dir, "gemrc")
	bundleConfig := filepath.Join(dir, "bundle", "config")
	writeTestFile(t, gemrc, "---\n:sources:\n- https://mirrors.cloud.tencent.com/rubygems/\ngem: --no-document\n")
	writeTestFile(t, bundleConfig, "---\nBUNDLE_MIRROR__HTTPS://RUBYGEMS__ORG/: \"https://mirrors.cloud.tencent.com/rubygems/\"\nBUNDLE_JOBS: \"4\"\n")
	script := packageSourcePersistScript(config.EnvironmentPackageConfig{
		Gem: config.GemRegistryConfig{Sources: []string{"https://packages.example.internal/gems/", "https://other.example.internal/gems/"}},
	})
	runPersistScriptTwice(t, script, dir, "GEMRC="+gemrc, "BUNDLE_USER_CONFIG="+bundleConfig)
	bundle := readTestFile(t, bundleConfig)
	if !strings.Contains(bundle, "BUNDLE_MIRROR__HTTPS://RUBYGEMS__ORG/: https://packages.example.internal/gems/") || strings.Contains(bundle, "tencent") || !strings.Contains(bundle, "BUNDLE_JOBS") {
		t.Fatalf("bundle config =\n%s", bundle)
	}
	if gem := readTestFile(t, gemrc); !strings.Contains(gem, "- https://other.example.internal/gems/") || !regexp.MustCompile(`(?m)^gem: "?--no-document"?$`).MatchString(gem) {
		t.Fatalf("gemrc =\n%s", gem)
	}
}

func TestPackageSourcePersistScriptGivesNewPathsToNearestExistingOwner(t *testing.T) {
	requirePersistPython(t)
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	existing := filepath.Join(home, ".config")
	writeTestFile(t, filepath.Join(existing, "keep"), "")
	shims := filepath.Join(dir, "shims")
	log := filepath.Join(dir, "owner.log")
	for name, body := range map[string]string{
		"id":    "#!/bin/sh\necho 0\n",
		"stat":  "#!/bin/sh\nprintf 'stat %s\\n' \"$3\" >> \"$OMA_OWNER_LOG\"\necho 1000:1000\n",
		"chown": "#!/bin/sh\nprintf 'chown %s %s\\n' \"$1\" \"$2\" >> \"$OMA_OWNER_LOG\"\n",
	} {
		writeTestFile(t, filepath.Join(shims, name), body)
		if err := os.Chmod(filepath.Join(shims, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := packageSourcePersistScript(config.EnvironmentPackageConfig{
		Maven:    config.MavenRegistryConfig{MirrorURL: "https://packages.example.internal/maven/"},
		Composer: config.ComposerRegistryConfig{RepositoryURL: "https://packages.example.internal/composer/"},
	})
	command := exec.Command("sh", "-c", script)
	command.Env = append(os.Environ(), "PATH="+shims+":"+os.Getenv("PATH"), "OMA_OWNER_LOG="+log, "HOME="+home,
		"MAVEN_ARGS=", "GRADLE_USER_HOME="+filepath.Join(home, "gradle"), "COMPOSER_HOME="+filepath.Join(existing, "composer"))
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("persist script failed: %v\n%s", err, output)
	}
	want := strings.Join([]string{
		"stat " + home,
		"chown 1000:1000 " + filepath.Join(home, ".m2", "settings.xml"),
		"chown 1000:1000 " + filepath.Join(home, ".m2"),
		"stat " + home,
		"chown 1000:1000 " + filepath.Join(home, "gradle", "init.d", "oma-package-sources.gradle"),
		"chown 1000:1000 " + filepath.Join(home, "gradle", "init.d"),
		"chown 1000:1000 " + filepath.Join(home, "gradle"),
		"stat " + existing,
		"chown 1000:1000 " + filepath.Join(existing, "composer", "config.json"),
		"chown 1000:1000 " + filepath.Join(existing, "composer"),
	}, "\n") + "\n"
	if got := readTestFile(t, log); got != want {
		t.Fatalf("owner calls =\n%s\nwant\n%s", got, want)
	}
}
