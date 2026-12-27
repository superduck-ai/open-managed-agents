package environments

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
)

const terminalSummaryTimeout = 10 * time.Second

var terminalDefaultSummaryRuntimes = []string{"java", "python", "node", "go", "rust", "bun"}

const terminalSummaryProbeScript = `set -u
oma_tmp=$(mktemp -d)
trap 'rm -rf "$oma_tmp"' EXIT

oma_probe() {
  oma_name="$1"
  oma_ver=""
  oma_bin=""
  oma_extra=""
  case "$oma_name" in
    java)
      oma_bin=$(command -v java 2>/dev/null || true)
      [ -n "$oma_bin" ] && oma_ver=$(java -version 2>&1 | sed -n 's/.*version "\([^"]*\)".*/\1/p' | head -n 1)
      [ -n "${JAVA_HOME:-}" ] && oma_extra="JAVA_HOME=$JAVA_HOME"
      ;;
    python)
      oma_bin=$(command -v python3 2>/dev/null || true)
      [ -n "$oma_bin" ] && oma_ver=$(python3 --version 2>&1 | awk '{print $2}' | head -n 1)
      [ -n "${VIRTUAL_ENV:-}" ] && oma_extra="VIRTUAL_ENV=$VIRTUAL_ENV"
      ;;
    node)
      oma_bin=$(command -v node 2>/dev/null || true)
      [ -n "$oma_bin" ] && oma_ver=$(node -v 2>&1 | head -n 1)
      ;;
    go)
      oma_bin=$(command -v go 2>/dev/null || true)
      [ -n "$oma_bin" ] && oma_ver=$(go version 2>&1 | awk '{print $3}' | head -n 1)
      [ -n "${GOROOT:-}" ] && oma_extra="GOROOT=$GOROOT"
      ;;
    rust)
      oma_bin=$(command -v rustc 2>/dev/null || true)
      [ -n "$oma_bin" ] && oma_ver=$(rustc --version 2>&1 | awk '{print $2}' | head -n 1)
      ;;
    bun)
      oma_bin=$(command -v bun 2>/dev/null || true)
      [ -n "$oma_bin" ] && oma_ver=$(bun --version 2>&1 | head -n 1)
      ;;
    maven)
      oma_bin=$(command -v mvn 2>/dev/null || true)
      [ -n "$oma_bin" ] && oma_ver=$(mvn -v 2>&1 | awk '/^Apache Maven / {print $3; exit}')
      [ -n "${MAVEN_HOME:-}" ] && oma_extra="MAVEN_HOME=$MAVEN_HOME"
      ;;
    gradle)
      oma_bin=$(command -v gradle 2>/dev/null || true)
      [ -n "$oma_bin" ] && oma_ver=$(gradle --version 2>&1 | awk '/^Gradle / {print $2; exit}')
      [ -n "${GRADLE_HOME:-}" ] && oma_extra="GRADLE_HOME=$GRADLE_HOME"
      ;;
    pnpm)
      oma_bin=$(command -v pnpm 2>/dev/null || true)
      [ -n "$oma_bin" ] && oma_ver=$(pnpm -v 2>&1 | head -n 1)
      ;;
  esac
  printf '%s\t%s\t%s\t%s\n' "$oma_name" "${oma_ver:-not found}" "$oma_bin" "$oma_extra" > "$oma_tmp/$oma_name"
}

oma_selected="$1"
oma_defaults="$2"
for oma_item in $oma_selected $oma_defaults; do
  oma_probe "$oma_item" &
done
wait

for oma_item in $oma_selected; do
  [ -f "$oma_tmp/$oma_item" ] || continue
  IFS=$(printf '\t') read -r oma_n oma_v oma_b oma_e < "$oma_tmp/$oma_item"
  if [ -n "$oma_b" ] && [ -n "$oma_e" ]; then
    printf '  %-8s %-14s (%s)  %s\n' "$oma_n" "$oma_v" "$oma_b" "$oma_e"
  elif [ -n "$oma_b" ]; then
    printf '  %-8s %-14s (%s)\n' "$oma_n" "$oma_v" "$oma_b"
  else
    printf '  %-8s %s\n' "$oma_n" "$oma_v"
  fi
done

oma_line=""
for oma_item in $oma_defaults; do
  [ -f "$oma_tmp/$oma_item" ] || continue
  IFS=$(printf '\t') read -r oma_n oma_v oma_b oma_e < "$oma_tmp/$oma_item"
  [ -n "$oma_b" ] || continue
  oma_line="${oma_line}${oma_line:+  }${oma_n} ${oma_v}"
done
if [ -n "$oma_line" ]; then
  printf '  \033[2mdefaults  %s\033[0m\n' "$oma_line"
fi
`

func terminalSummaryTargets(runtimes map[string]string) ([]string, []string) {
	selected := slices.Sorted(maps.Keys(runtimes))
	var defaults []string
	for _, name := range terminalDefaultSummaryRuntimes {
		if _, ok := runtimes[name]; !ok {
			defaults = append(defaults, name)
		}
	}
	return selected, defaults
}

func terminalSummaryMetadataLines(raw json.RawMessage) []string {
	var lines []string
	if spec, err := decodeEnvironmentBuildSpec(raw); err == nil && spec != nil && spec.Packages != nil {
		var counts []string
		for _, item := range []struct {
			name string
			list []string
		}{
			{"apt", spec.Packages.APT},
			{"cargo", spec.Packages.Cargo},
			{"gem", spec.Packages.Gem},
			{"go", spec.Packages.Go},
			{"npm", spec.Packages.NPM},
			{"pip", spec.Packages.PIP},
		} {
			if len(item.list) > 0 {
				counts = append(counts, fmt.Sprintf("%s(%d)", item.name, len(item.list)))
			}
		}
		if len(counts) > 0 {
			lines = append(lines, "  \x1b[2mpackages  "+strings.Join(counts, " ")+"\x1b[0m")
		}
	}
	if fields, err := decodeTemplateConfigFields(raw); err == nil && len(fields.Environment) > 0 {
		keys := slices.Sorted(maps.Keys(fields.Environment))
		lines = append(lines, "  \x1b[2menv       "+strings.Join(keys, ", ")+"\x1b[0m")
	}
	return lines
}

func terminalSummaryCommand(runtimes map[string]string) string {
	selected, defaults := terminalSummaryTargets(runtimes)
	return quoteArgs([]string{
		"bash", "-lc", terminalSummaryProbeScript, "oma-summary",
		strings.Join(selected, " "),
		strings.Join(defaults, " "),
	})
}

func (t *Terminals) printEnvironmentSummary(ctx context.Context, sandboxID string, env db.Environment, out *terminalConnection) {
	if ctx.Err() != nil || sandboxID == "" {
		return
	}
	var runtimes map[string]string
	if fields, err := decodeTemplateConfigFields(env.Config); err == nil {
		runtimes = fields.Runtimes
	}
	result, err := t.runner.provider.RunCommand(ctx, sandboxID, e2bruntime.CommandRequest{
		Command: terminalSummaryCommand(runtimes),
		Timeout: terminalSummaryTimeout,
	})
	if ctx.Err() != nil {
		return
	}
	metaLines := terminalSummaryMetadataLines(env.Config)
	body := strings.TrimRight(string(result.Stdout), "\r\n")
	if (err != nil || body == "") && len(metaLines) == 0 {
		return
	}
	out.print("\r\n\x1b[36m▸ Environment summary\x1b[0m")
	if err == nil && body != "" {
		out.send(websocket.BinaryMessage, normalizeTerminalNewlines([]byte(body+"\n")))
	}
	for _, line := range metaLines {
		out.print("%s", line)
	}
}
