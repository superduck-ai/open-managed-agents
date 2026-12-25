package environments

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/config"
)

const (
	maxRuntimeVersionLength = 24
	runtimeInstallRoot      = "/opt/oma-runtimes"
	runtimePythonVenv       = "/opt/oma-runtimes/python-venv"
	runtimeProfile          = "/etc/profile.d/zz-oma-runtimes.sh"
	runtimeMissingMise      = "base image is missing mise; upgrade managed-agent-sandbox"
	runtimeAPTJavaScript    = `set -eu
DEBIAN_FRONTEND=noninteractive apt-get update
DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "openjdk-${1}-jdk-headless"
oma_jvm=""
for oma_dir in "/usr/lib/jvm/java-${1}-openjdk-"*; do
  if [ -x "$oma_dir/bin/java" ] && [ -x "$oma_dir/bin/javac" ]; then
    oma_jvm="$oma_dir"
    break
  fi
done
[ -n "$oma_jvm" ] || { echo "openjdk-${1}-jdk-headless install directory not found" >&2; exit 1; }
mkdir -p ` + runtimeInstallRoot + `
rm -rf ` + runtimeInstallRoot + `/java
ln -sfn "$oma_jvm" ` + runtimeInstallRoot + `/java
`
	runtimeNPMPnpmScript = `set -eu
oma_ver="$1"; shift
mkdir -p ` + runtimeInstallRoot + `/pnpm
npm install --prefix ` + runtimeInstallRoot + `/pnpm --no-audit --no-fund "$@" -- "pnpm@${oma_ver}"
ln -sfn ` + runtimeInstallRoot + `/pnpm/node_modules/.bin ` + runtimeInstallRoot + `/pnpm/bin
chmod -R a+rX ` + runtimeInstallRoot + `/pnpm
`
	runtimeMavenMirrorScript = `set -eu
oma_ver="$1"
oma_base="${2%/}/org/apache/maven/apache-maven/${oma_ver}/apache-maven-${oma_ver}-bin.tar.gz"
oma_tmp=$(mktemp -d)
trap 'rm -rf "$oma_tmp"' EXIT
curl -fsSL --retry 3 --connect-timeout 15 "$oma_base" -o "$oma_tmp/maven.tar.gz"
curl -fsSL --retry 3 --connect-timeout 15 "${oma_base}.sha1" -o "$oma_tmp/maven.sha1"
printf '%s  %s\n' "$(awk '{print $1}' "$oma_tmp/maven.sha1")" "$oma_tmp/maven.tar.gz" | sha1sum --check --strict
rm -rf ` + runtimeInstallRoot + `/maven
mkdir -p ` + runtimeInstallRoot + `/maven
tar -xzf "$oma_tmp/maven.tar.gz" -C ` + runtimeInstallRoot + `/maven --strip-components=1
chmod -R a+rX ` + runtimeInstallRoot + `/maven
`
	runtimeInstallScript = `set -eu
command -v mise > /dev/null 2>&1 || { echo "` + runtimeMissingMise + `" >&2; exit 1; }
mkdir -p ` + runtimeInstallRoot + `
for oma_runtime in "$@"; do
  oma_name=${oma_runtime%%=*}
  oma_tool=${oma_runtime#*=}
  mise install "$oma_tool"
  oma_where=$(mise where "$oma_tool")
  [ -d "$oma_where" ] || { echo "mise where $oma_tool returned no install directory" >&2; exit 1; }
  if [ -d "$oma_where/bin" ]; then
    rm -rf "` + runtimeInstallRoot + `/$oma_name"
    ln -sfn "$oma_where" "` + runtimeInstallRoot + `/$oma_name"
  else
    rm -rf "` + runtimeInstallRoot + `/$oma_name"
    mkdir -p "` + runtimeInstallRoot + `/$oma_name"
    ln -sfn "$oma_where" "` + runtimeInstallRoot + `/$oma_name/bin"
  fi
  if [ "$oma_name" = "python" ]; then
    "` + runtimeInstallRoot + `/python/bin/python3" -m venv --clear "` + runtimePythonVenv + `"
    chmod -R a+rwX "` + runtimePythonVenv + `"
  fi
done
mise cache clear > /dev/null 2>&1 || true
chmod -R a+rX "${MISE_DATA_DIR:?base image must set MISE_DATA_DIR}" ` + runtimeInstallRoot + `
`
)

type runtimeVersion struct {
	Name string `json:"name"`
	tool string
}

type runtimeLanguage struct {
	Name               string           `json:"name"`
	Label              string           `json:"label"`
	Category           string           `json:"category"`
	DefaultVersion     string           `json:"default_version"`
	AllowCustomVersion bool             `json:"allow_custom_version,omitempty"`
	Versions           []runtimeVersion `json:"versions"`
	homeVariable       string
}

var customRuntimeVersionPattern = regexp.MustCompile(`^[0-9]+(\.[0-9]+){0,2}$`)

var runtimeCatalog = []runtimeLanguage{
	{
		Name:           "java",
		Label:          "Java",
		Category:       "language",
		DefaultVersion: "25.0.3+9",
		homeVariable:   "JAVA_HOME",
		Versions: []runtimeVersion{
			{Name: "8", tool: "java@temurin-8"},
			{Name: "11", tool: "java@temurin-11"},
			{Name: "17", tool: "java@temurin-17"},
			{Name: "21", tool: "java@temurin-21"},
		},
	},
	{
		Name:               "python",
		Label:              "Python",
		Category:           "language",
		DefaultVersion:     "3.13.14",
		AllowCustomVersion: true,
		Versions: []runtimeVersion{
			{Name: "3.10", tool: "python@3.10"},
			{Name: "3.11", tool: "python@3.11"},
			{Name: "3.12", tool: "python@3.12"},
		},
	},
	{
		Name:               "node",
		Label:              "Node.js",
		Category:           "language",
		DefaultVersion:     "24.18.0",
		AllowCustomVersion: true,
		Versions: []runtimeVersion{
			{Name: "18", tool: "node@18"},
			{Name: "20", tool: "node@20"},
			{Name: "22", tool: "node@22"},
		},
	},
	{
		Name:               "go",
		Label:              "Go",
		Category:           "language",
		DefaultVersion:     "1.26.5",
		AllowCustomVersion: true,
		homeVariable:       "GOROOT",
		Versions: []runtimeVersion{
			{Name: "1.22", tool: "go@1.22"},
			{Name: "1.23", tool: "go@1.23"},
			{Name: "1.24", tool: "go@1.24"},
			{Name: "1.25", tool: "go@1.25"},
		},
	},
	{
		Name:               "rust",
		Label:              "Rust",
		Category:           "language",
		DefaultVersion:     "1.97.0",
		AllowCustomVersion: true,
		Versions: []runtimeVersion{
			{Name: "1.80", tool: "rust@1.80"},
			{Name: "1.85", tool: "rust@1.85"},
			{Name: "1.88", tool: "rust@1.88"},
			{Name: "1.90", tool: "rust@1.90"},
		},
	},
	{
		Name:               "bun",
		Label:              "Bun",
		Category:           "language",
		DefaultVersion:     "1.3.14",
		AllowCustomVersion: true,
		Versions: []runtimeVersion{
			{Name: "1.1", tool: "bun@1.1"},
			{Name: "1.2", tool: "bun@1.2"},
		},
	},
	{
		Name:           "ruby",
		Label:          "Ruby",
		Category:       "language",
		DefaultVersion: "3.4.10",
		Versions:       []runtimeVersion{},
	},
	{
		Name:           "php",
		Label:          "PHP",
		Category:       "language",
		DefaultVersion: "8.5.8",
		Versions:       []runtimeVersion{},
	},
	{
		Name:           "gcc",
		Label:          "GCC",
		Category:       "language",
		DefaultVersion: "14.2.0",
		Versions:       []runtimeVersion{},
	},
	{
		Name:               "maven",
		Label:              "Maven",
		Category:           "tool",
		DefaultVersion:     "3.9.11",
		AllowCustomVersion: true,
		homeVariable:       "MAVEN_HOME",
		Versions: []runtimeVersion{
			{Name: "3.6", tool: "maven@3.6"},
			{Name: "3.8", tool: "maven@3.8"},
		},
	},
	{
		Name:               "gradle",
		Label:              "Gradle",
		Category:           "tool",
		DefaultVersion:     "9.2.1",
		AllowCustomVersion: true,
		homeVariable:       "GRADLE_HOME",
		Versions: []runtimeVersion{
			{Name: "7", tool: "gradle@7"},
			{Name: "8", tool: "gradle@8"},
		},
	},
	{
		Name:               "pnpm",
		Label:              "pnpm",
		Category:           "tool",
		DefaultVersion:     "10.12.1",
		AllowCustomVersion: true,
		Versions: []runtimeVersion{
			{Name: "8", tool: "pnpm@8"},
			{Name: "9", tool: "pnpm@9"},
		},
	},
}

func isValidCustomRuntimeVersion(version string) bool {
	return len(version) <= maxRuntimeVersionLength && customRuntimeVersionPattern.MatchString(version)
}

func findRuntimeLanguage(name string) (runtimeLanguage, bool) {
	index := slices.IndexFunc(runtimeCatalog, func(language runtimeLanguage) bool { return language.Name == name })
	if index < 0 {
		return runtimeLanguage{}, false
	}
	return runtimeCatalog[index], true
}

func (language runtimeLanguage) tool(version string) (string, bool) {
	index := slices.IndexFunc(language.Versions, func(candidate runtimeVersion) bool { return candidate.Name == version })
	if index >= 0 {
		return language.Versions[index].tool, true
	}
	if language.AllowCustomVersion && isValidCustomRuntimeVersion(version) {
		return language.Name + "@" + version, true
	}
	return "", false
}

func (language runtimeLanguage) versionNames() string {
	names := make([]string, len(language.Versions))
	for i, version := range language.Versions {
		names[i] = version.Name
	}
	return strings.Join(names, ", ")
}

func validateRuntimes(runtimes map[string]string) error {
	for _, name := range slices.Sorted(maps.Keys(runtimes)) {
		language, ok := findRuntimeLanguage(name)
		if !ok || len(language.Versions) == 0 {
			return fmt.Errorf("config.runtimes.%s is not a supported language", name)
		}
		if _, ok := language.tool(runtimes[name]); !ok {
			if language.AllowCustomVersion {
				return fmt.Errorf("config.runtimes.%s must be one of %s or a numeric version such as 1.2.3", name, language.versionNames())
			}
			return fmt.Errorf("config.runtimes.%s must be one of %s", name, language.versionNames())
		}
	}
	return nil
}

func normalizeRuntimes(raw json.RawMessage) (map[string]string, error) {
	if len(raw) == 0 || isJSONNull(raw) {
		return nil, nil
	}
	var runtimes map[string]string
	if err := json.Unmarshal(raw, &runtimes); err != nil {
		return nil, fmt.Errorf("config.runtimes must be an object of string versions or null")
	}
	return runtimes, validateRuntimes(runtimes)
}

type runtimeBuildPlan struct {
	commands      [][]string
	profileScript string
	envVars       string
	pathPrefix    string
}

var mavenMirrorVersions = map[string]string{
	"3.6": "3.6.3",
	"3.8": "3.8.9",
}

func ensureTrailingSlash(raw string) string {
	return strings.TrimRight(raw, "/") + "/"
}

func runtimeMiseEnv(sources config.EnvironmentPackageConfig) []string {
	env := []string{"MISE_YES=1"}
	replacements := map[string]string{}
	if sources.NPM.NodeMirrorURL != "" {
		replacements["https://nodejs.org/dist/"] = ensureTrailingSlash(sources.NPM.NodeMirrorURL)
	}
	if sources.NPM.BunMirrorURL != "" {
		replacements["https://github.com/oven-sh/bun/releases/download/"] = ensureTrailingSlash(sources.NPM.BunMirrorURL)
	}
	if sources.PIP.PythonMirrorURL != "" {
		replacements["https://github.com/astral-sh/python-build-standalone/releases/download/"] = ensureTrailingSlash(sources.PIP.PythonMirrorURL)
		env = append(env, "MISE_PYTHON_GITHUB_ATTESTATIONS=false")
	}
	if sources.Go.DownloadMirrorURL != "" {
		base := strings.TrimRight(sources.Go.DownloadMirrorURL, "/")
		env = append(env, "MISE_GO_DOWNLOAD_MIRROR="+base)
		replacements["https://dl.google.com/go/"] = base + "/"
	}
	if sources.Cargo.RustMirrorURL != "" {
		base := strings.TrimRight(sources.Cargo.RustMirrorURL, "/")
		env = append(env, "RUSTUP_DIST_SERVER="+base, "RUSTUP_UPDATE_ROOT="+base+"/rustup")
		replacements["https://static.rust-lang.org/"] = base + "/"
	}
	if sources.Maven.GradleMirrorURL != "" {
		mirror := ensureTrailingSlash(sources.Maven.GradleMirrorURL)
		replacements["https://services.gradle.org/distributions/"] = mirror
		replacements[`regex:^https://github\.com/gradle/gradle-distributions/releases/download/[^/]+/`] = mirror
	}
	if len(replacements) > 0 {
		encoded, _ := json.Marshal(replacements)
		env = append(env, "MISE_URL_REPLACEMENTS="+string(encoded))
	}
	return env
}

func useAPTJava(sources config.EnvironmentPackageConfig) bool {
	return sources.APT.MirrorURL != ""
}

func useNPMPnpm(sources config.EnvironmentPackageConfig) bool {
	return sources.NPM.Registry != ""
}

func useMavenMirror(sources config.EnvironmentPackageConfig, version string) (string, bool) {
	if sources.Maven.MirrorURL == "" {
		return "", false
	}
	if full, ok := mavenMirrorVersions[version]; ok {
		return full, true
	}
	if strings.Count(version, ".") == 2 {
		return version, true
	}
	return "", false
}

func buildRuntimePlan(runtimes map[string]string, sources config.EnvironmentPackageConfig) runtimeBuildPlan {
	names := slices.Sorted(maps.Keys(runtimes))
	var commands [][]string
	var miseTools []string
	var profile, environment strings.Builder
	var path []string
	for _, name := range names {
		language, _ := findRuntimeLanguage(name)
		version := runtimes[name]
		switch {
		case name == "java" && useAPTJava(sources):
			commands = append(commands, []string{"sh", "-c", runtimeAPTJavaScript, "oma-java", version})
		case name == "maven":
			if full, ok := useMavenMirror(sources, version); ok {
				commands = append(commands, []string{"sh", "-c", runtimeMavenMirrorScript, "oma-maven", full, sources.Maven.MirrorURL})
			} else {
				tool, _ := language.tool(version)
				miseTools = append(miseTools, name+"="+tool)
			}
		case name == "pnpm" && useNPMPnpm(sources):
			cmd := append([]string{"sh", "-c", runtimeNPMPnpmScript, "oma-pnpm", version}, sources.NPM.Options()...)
			commands = append(commands, cmd)
		default:
			tool, _ := language.tool(version)
			miseTools = append(miseTools, name+"="+tool)
		}
		home := runtimeInstallRoot + "/" + name
		if language.homeVariable != "" {
			fmt.Fprintf(&profile, "export %s=%s\n", language.homeVariable, home)
			fmt.Fprintf(&environment, "%s=%s ", language.homeVariable, home)
		}
		if name == "python" {
			fmt.Fprintf(&profile, "export VIRTUAL_ENV=%s\n", runtimePythonVenv)
			fmt.Fprintf(&environment, "VIRTUAL_ENV=%s ", runtimePythonVenv)
			path = append(path, runtimePythonVenv+"/bin")
		}
		path = append(path, home+"/bin")
	}
	if len(miseTools) > 0 {
		install := append([]string{"env"}, runtimeMiseEnv(sources)...)
		install = append(install, "sh", "-c", runtimeInstallScript, "oma-runtimes")
		install = append(install, miseTools...)
		commands = append(commands, install)
	}
	pathPrefix := strings.Join(path, ":")
	fmt.Fprintf(&profile, "export PATH=\"%s:$PATH\"\n", pathPrefix)
	return runtimeBuildPlan{
		commands:      commands,
		profileScript: profile.String(),
		envVars:       environment.String(),
		pathPrefix:    pathPrefix,
	}
}

func runtimeDockerfile(runtimes map[string]string, sources config.EnvironmentPackageConfig) string {
	if len(runtimes) == 0 {
		return ""
	}
	plan := buildRuntimePlan(runtimes, sources)
	var output strings.Builder
	for _, cmd := range plan.commands {
		output.WriteString(dockerfileRun(cmd))
	}
	writeProfile := []string{"sh", "-c", `printf '%s' "$1" > ` + runtimeProfile + ` && chmod 0644 ` + runtimeProfile, "oma-runtimes", plan.profileScript}
	output.WriteString(dockerfileRun(writeProfile))
	output.WriteString("ENV " + plan.envVars + "PATH=" + plan.pathPrefix + ":$PATH\n")
	return output.String()
}

func runtimeLiveCommand(runtimes map[string]string, sources config.EnvironmentPackageConfig) string {
	plan := buildRuntimePlan(runtimes, sources)
	steps := make([]string, 0, len(plan.commands)+1)
	for _, cmd := range plan.commands {
		steps = append(steps, quoteArgs(cmd))
	}
	writeProfile := fmt.Sprintf("printf '%%s' %s > %s && chmod 0644 %s", shellQuote(plan.profileScript), runtimeProfile, runtimeProfile)
	steps = append(steps, writeProfile)
	return strings.Join(steps, " && ")
}

func dockerfileRun(command []string) string {
	encoded, _ := json.Marshal(command)
	return "RUN " + string(encoded) + "\n"
}
