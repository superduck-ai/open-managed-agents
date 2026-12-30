package environments

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
)

const packageSourcePersistTimeout = 30 * time.Second

const packageSourceProfile = "/etc/profile.d/zz-oma-package-sources.sh"

const packageSourcePersistHeader = `set -eu
oma_begin='# >>> oma package sources >>>'
oma_end='# <<< oma package sources <<<'
oma_replace_block() {
  oma_file=$1
  oma_tmp=$(mktemp)
  oma_next=$(mktemp)
  if [ -f "$oma_file" ]; then
    awk -v begin="$oma_begin" -v end="$oma_end" '$0 == begin { skip = 1; next } $0 == end { skip = 0; next } !skip' "$oma_file" > "$oma_tmp"
  else
    : > "$oma_tmp"
  fi
  { cat "$oma_tmp"; printf '%s\n' "$oma_begin"; printf '%s' "$2"; printf '%s\n' "$oma_end"; } > "$oma_next"
  if [ -f "$oma_file" ] && cmp -s "$oma_file" "$oma_next" 2>/dev/null; then
    rm -f "$oma_tmp" "$oma_next"
    return 0
  fi
  mkdir -p "$(dirname "$oma_file")"
  oma_stage="${oma_file}.oma-next.$$"
  cp "$oma_next" "$oma_stage"
  mv -f "$oma_stage" "$oma_file"
  rm -f "$oma_tmp" "$oma_next"
}
oma_prepare_file() {
  [ ! -e "$1" ] || return 0
  oma_ancestor=$(dirname "$1")
  while [ ! -d "$oma_ancestor" ]; do oma_ancestor=$(dirname "$oma_ancestor"); done
  oma_owner=
  if [ "$(id -u)" = 0 ]; then oma_owner=$(stat -c %u:%g "$oma_ancestor" 2> /dev/null || true); fi
  mkdir -p "$(dirname "$1")"
  : > "$1"
  [ -n "$oma_owner" ] || return 0
  oma_path=$1
  while [ "$oma_path" != "$oma_ancestor" ]; do
    chown "$oma_owner" "$oma_path"
    oma_path=$(dirname "$oma_path")
  done
}
`

const packageSourcePersistPIP = `if command -v python3 > /dev/null 2>&1; then
  python3 - "${PIP_CONFIG_FILE:-/etc/pip.conf}" %s <<'OMA_PIP'
import configparser, os, sys
path, url = sys.argv[1], sys.argv[2]
parser = configparser.RawConfigParser()
parser.read(path)
if not parser.has_section("global"):
    parser.add_section("global")
parser.set("global", "index-url", url)
os.makedirs(os.path.dirname(path) or ".", exist_ok=True)
with open(path, "w") as handle:
    parser.write(handle)
OMA_PIP
else
  echo "python3 not found; pip index was not persisted" >&2
fi
`

const packageSourcePersistGem = `oma_gemrc=${GEMRC:-$HOME/.gemrc}
oma_gemrc=${oma_gemrc##*:}
oma_bundle_config=${BUNDLE_USER_CONFIG:-$HOME/.bundle/config}
if command -v ruby > /dev/null 2>&1; then
  oma_prepare_file "$oma_gemrc"
  ruby -ryaml -e 'path = ARGV.shift; settings = File.exist?(path) ? (YAML.unsafe_load_file(path) || {}) : {}; settings[:sources] = ARGV; File.write(path, settings.to_yaml)' "$oma_gemrc" %[1]s
  oma_prepare_file "$oma_bundle_config"
  ruby -ryaml -e 'path, mirror = ARGV; settings = YAML.safe_load(File.read(path)) || {}; settings["BUNDLE_MIRROR__HTTPS://RUBYGEMS__ORG/"] = mirror; File.write(path, settings.to_yaml)' "$oma_bundle_config" %[2]s
else
  echo "ruby not found; gem sources were not persisted" >&2
fi
`

const packageSourcePersistMaven = `oma_maven_settings=
set -f
set -- ${MAVEN_ARGS:-}
set +f
while [ $# -gt 0 ]; do
  case $1 in
    -s | --settings) oma_maven_settings=${2:-}; [ $# -gt 1 ] && shift ;;
    --settings=*) oma_maven_settings=${1#--settings=} ;;
    -s?*) oma_maven_settings=${1#-s} ;;
  esac
  shift
done
[ -n "$oma_maven_settings" ] || oma_maven_settings=$HOME/.m2/settings.xml
if command -v python3 > /dev/null 2>&1; then
  oma_prepare_file "$oma_maven_settings"
  python3 - "$oma_maven_settings" %[1]s <<'OMA_MAVEN'
import os, sys
import xml.etree.ElementTree as ET
path, url = sys.argv[1], sys.argv[2]
default_namespace = "http://maven.apache.org/SETTINGS/1.2.0"
if os.path.getsize(path) > 0:
    for _, (prefix, uri) in ET.iterparse(path, events=("start-ns",)):
        ET.register_namespace(prefix, uri)
    root = ET.parse(path, parser=ET.XMLParser(target=ET.TreeBuilder(insert_comments=True))).getroot()
else:
    ET.register_namespace("", default_namespace)
    root = ET.Element("{%%s}settings" %% default_namespace)
namespace = root.tag[1:].split("}", 1)[0] if root.tag.startswith("{") else ""
def name(tag):
    return "{%%s}%%s" %% (namespace, tag) if namespace else tag
mirrors = root.find(name("mirrors"))
if mirrors is None:
    mirrors = ET.SubElement(root, name("mirrors"))
for mirror in mirrors.findall(name("mirror")):
    if (mirror.findtext(name("mirrorOf")) or "").strip() == "*" or (mirror.findtext(name("id")) or "").strip() == "oma-package-sources":
        mirrors.remove(mirror)
mirror = ET.Element(name("mirror"))
for tag, text in (("id", "oma-package-sources"), ("mirrorOf", "*"), ("name", "OMA package sources"), ("url", url)):
    ET.SubElement(mirror, name(tag)).text = text
mirrors.insert(0, mirror)
ET.indent(root, space="  ")
ET.ElementTree(root).write(path, encoding="utf-8", xml_declaration=True)
with open(path, "a") as handle:
    handle.write("\n")
OMA_MAVEN
else
  echo "python3 not found; maven mirror was not persisted" >&2
fi
oma_gradle_init=${GRADLE_USER_HOME:-$HOME/.gradle}/init.d/oma-package-sources.gradle
oma_prepare_file "$oma_gradle_init"
printf '%%s' %[2]s > "$oma_gradle_init"
`

const packageSourcePersistGradle = `def omaPackageSources = { handler ->
    def repository = handler.maven {
        name = 'omaPackageSources'
        url = uri('%s')
    }
    handler.remove(repository)
    handler.addFirst(repository)
}

settingsEvaluated { settings ->
    omaPackageSources(settings.pluginManagement.repositories)
    omaPackageSources(settings.dependencyResolutionManagement.repositories)
}

allprojects {
    omaPackageSources(buildscript.repositories)
    omaPackageSources(repositories)
}
`

const packageSourcePersistComposer = `oma_composer_config=${COMPOSER_HOME:-$HOME/.config/composer}/config.json
if command -v python3 > /dev/null 2>&1; then
  oma_prepare_file "$oma_composer_config"
  python3 - "$oma_composer_config" %s <<'OMA_COMPOSER'
import json, os, sys
path, url = sys.argv[1], sys.argv[2]
settings = {}
if os.path.getsize(path) > 0:
    with open(path) as handle:
        settings = json.load(handle)
repositories = settings.setdefault("repositories", {})
if not isinstance(repositories, dict):
    sys.stderr.write("composer repositories is not an object; composer repository was not persisted\n")
    sys.exit(0)
repositories["packagist.org"] = {"type": "composer", "url": url}
with open(path, "w") as handle:
    json.dump(settings, handle, indent=4)
    handle.write("\n")
OMA_COMPOSER
else
  echo "python3 not found; composer repository was not persisted" >&2
fi
`

type packageSourceVariable struct {
	name  string
	value string
}

func packageSourcePersistScript(sources config.EnvironmentPackageConfig) string {
	sources.APT = config.APTRegistryConfig{}
	if sources.Empty() {
		return ""
	}
	var script strings.Builder
	script.WriteString(packageSourcePersistHeader)
	writeNPMPersist(&script, sources.NPM)
	if sources.PIP.IndexURL != "" {
		fmt.Fprintf(&script, packageSourcePersistPIP, shellQuote(sources.PIP.IndexURL))
	}
	writeCargoPersist(&script, sources.Cargo)
	if len(sources.Gem.Sources) > 0 {
		quoted := make([]string, len(sources.Gem.Sources))
		for i, source := range sources.Gem.Sources {
			quoted[i] = shellQuote(source)
		}
		fmt.Fprintf(&script, packageSourcePersistGem, strings.Join(quoted, " "), quoted[0])
	}
	if sources.Maven.MirrorURL != "" {
		gradle := fmt.Sprintf(packageSourcePersistGradle, strings.ReplaceAll(sources.Maven.MirrorURL, "'", "\\'"))
		fmt.Fprintf(&script, packageSourcePersistMaven, shellQuote(sources.Maven.MirrorURL), shellQuote(gradle))
	}
	if sources.Composer.RepositoryURL != "" {
		fmt.Fprintf(&script, packageSourcePersistComposer, shellQuote(sources.Composer.RepositoryURL))
	}
	writeVariablePersist(&script, packageSourceVariables(sources))
	return script.String()
}

func writeNPMPersist(script *strings.Builder, npm config.NPMRegistryConfig) {
	options := npm.Options()
	if len(options) == 0 {
		return
	}
	var npmConfig strings.Builder
	for _, option := range options {
		key, registry, _ := strings.Cut(strings.TrimPrefix(option, "--"), "=")
		fmt.Fprintf(&npmConfig, "%s=%s\n", key, strconv.Quote(registry))
	}
	script.WriteString(`oma_npmrc=${NPM_CONFIG_USERCONFIG:-${npm_config_userconfig:-}}
if [ -z "$oma_npmrc" ] && command -v npm > /dev/null 2>&1; then oma_npmrc=$(npm config get userconfig 2> /dev/null || true); fi
[ -n "$oma_npmrc" ] || oma_npmrc=$HOME/.npmrc
`)
	fmt.Fprintf(script, "oma_replace_block \"$oma_npmrc\" %s\n", shellQuote(npmConfig.String()))
}

func writeCargoPersist(script *strings.Builder, cargo config.CargoRegistryConfig) {
	if len(cargo.Registries) == 0 {
		return
	}
	var cargoConfig strings.Builder
	for _, name := range slices.Sorted(maps.Keys(cargo.Registries)) {
		fmt.Fprintf(&cargoConfig, "[registries.%s]\nindex = %s\n", name, strconv.Quote(cargo.Registries[name]))
	}
	fmt.Fprintf(script, "oma_replace_block \"${CARGO_HOME:-$HOME/.cargo}/config.toml\" %s\n", shellQuote(cargoConfig.String()))
}

func packageSourceVariables(sources config.EnvironmentPackageConfig) []packageSourceVariable {
	var variables []packageSourceVariable
	if sources.Go.Proxy != "" {
		variables = append(variables, packageSourceVariable{name: "GOPROXY", value: sources.Go.Proxy})
	}
	if sources.PIP.IndexURL != "" {
		variables = append(variables, packageSourceVariable{name: "UV_DEFAULT_INDEX", value: sources.PIP.IndexURL})
	}
	if sources.NPM.Registry != "" {
		variables = append(variables, packageSourceVariable{name: "BUN_CONFIG_REGISTRY", value: sources.NPM.Registry})
	}
	return variables
}

func writeVariablePersist(script *strings.Builder, variables []packageSourceVariable) {
	if len(variables) == 0 {
		return
	}
	var profile, environment strings.Builder
	for _, variable := range variables {
		fmt.Fprintf(&profile, "export %s=%s\n", variable.name, shellQuote(variable.value))
		fmt.Fprintf(&environment, "%s=%s\n", variable.name, variable.value)
	}
	fmt.Fprintf(script, "oma_replace_block %s %s\n", packageSourceProfile, shellQuote(profile.String()))
	fmt.Fprintf(script, "oma_replace_block /etc/environment %s\n", shellQuote(environment.String()))
}

func (r *Runner) persistPackageSources(ctx context.Context, sandboxID string) {
	if mirror := r.cfg.EnvironmentPackages.APT.MirrorURL; mirror != "" {
		if stderr := r.runPackageSourceCommand(ctx, sandboxID, "persist apt mirror failed", aptMirrorCommand(mirror, aptSourcesDir)); stderr != "" {
			r.logger.WarnContext(ctx, "persist apt mirror reported warnings", "sandbox_id", sandboxID, "stderr", stderr)
		}
	}
	if script := packageSourcePersistScript(r.cfg.EnvironmentPackages); script != "" {
		r.runPackageSourceCommand(ctx, sandboxID, "persist package sources failed", "sh -c "+shellQuote(script))
	}
}

func (r *Runner) runPackageSourceCommand(ctx context.Context, sandboxID, failure, command string) string {
	result, err := r.provider.RunCommand(ctx, sandboxID, e2bruntime.CommandRequest{
		Command: command,
		Timeout: packageSourcePersistTimeout,
	})
	if err != nil {
		r.logger.WarnContext(ctx, failure, "sandbox_id", sandboxID, "error", err)
		return ""
	}
	stderr := truncateSandboxCommandOutput(result.Stderr)
	if result.ExitCode == 0 {
		return stderr
	}
	if stderr != "" {
		err = fmt.Errorf("exit code %d: %s", result.ExitCode, stderr)
	} else {
		err = fmt.Errorf("exit code %d", result.ExitCode)
	}
	r.logger.WarnContext(ctx, failure, "sandbox_id", sandboxID, "error", err)
	return ""
}
