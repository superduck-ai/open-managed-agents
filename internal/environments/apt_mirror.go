package environments

import "strings"

const (
	aptMirrorScriptName = "oma-apt-mirror"
	aptSourcesDir       = "/etc/apt"
)

const aptMirrorScript = `set -eu
OMA_APT_MIRROR=$1
export OMA_APT_MIRROR
oma_apt_dir=$2
oma_apt_program='
function trim(s) { sub(/^[ \t]+/, "", s); sub(/[ \t]+$/, "", s); return s }
function official_uri(u) {
  u = tolower(u)
  if (!sub(/^https?:\/\//, "", u)) return 0
  sub(/\/+$/, "", u)
  return u == "archive.ubuntu.com/ubuntu" || u ~ /^[a-z][a-z]\.archive\.ubuntu\.com\/ubuntu$/ || u == "security.ubuntu.com/ubuntu" || u == "ports.ubuntu.com/ubuntu-ports" || u == "old-releases.ubuntu.com/ubuntu" || u == "mirrors.aliyun.com/ubuntu" || u == "mirrors.tuna.tsinghua.edu.cn/ubuntu-ports"
}
function official(uris, components, signed, trusted,   n, parts, i) {
  if (tolower(trusted) ~ /^(yes|true|with|on|enable)$/) return 0
  n = split(components, parts, " ")
  if (n == 0) return 0
  for (i = 1; i <= n; i++) if (parts[i] !~ /^(main|restricted|universe|multiverse)$/) return 0
  if (signed != "") return signed == keyring
  n = split(uris, parts, " ")
  if (n == 0) return 0
  for (i = 1; i <= n; i++) if (!official_uri(parts[i])) return 0
  return 1
}
function reset_stanza() { count = 0; marked = 0; fields = 0; field = ""; split("", value) }
function flush_stanza(   owned, i, line, skip) {
  if (count == 0) return
  owned = marked || (fields && official(value["uris"], value["components"], value["signed-by"], value["trusted"]))
  if (owned && !marked) print marker
  if (owned) changed = 1
  skip = 0
  for (i = 1; i <= count; i++) {
    line = lines[i]
    if (owned && skip && (line ~ /^[ \t]/ || line ~ /^#/)) {
      if (line ~ /^#/) print line
      continue
    }
    skip = 0
    if (owned && tolower(line) ~ /^uris[ \t]*:/) { print "URIs: " mirror; skip = 1; continue }
    print line
  }
  reset_stanza()
}
BEGIN { mirror = ENVIRON["OMA_APT_MIRROR"]; marker = "# oma-apt-mirror"; keyring = "/usr/share/keyrings/ubuntu-archive-keyring.gpg"; held = 0; changed = 0; reset_stanza() }
mode == "deb822" {
  if ($0 ~ /^[ \t]*$/) { flush_stanza(); print; next }
  lines[++count] = $0
  if ($0 == marker) { marked = 1; next }
  if ($0 ~ /^#/) next
  if ($0 ~ /^[ \t]/) { if (field != "") value[field] = value[field] " " trim($0); next }
  if (match($0, /^[^:]+:/)) {
    field = tolower(trim(substr($0, 1, RLENGTH - 1)))
    value[field] = trim(substr($0, RLENGTH + 1))
    fields = 1
  }
  next
}
mode == "list" {
  if ($0 == marker) { print; held = 1; next }
  owned = held
  held = 0
  if ($1 != "deb" && $1 != "deb-src") { print; next }
  uri = 2
  options = ""
  if (substr($2, 1, 1) == "[") {
    for (uri = 2; uri <= NF; uri++) {
      options = options " " $uri
      if ($uri ~ /\]$/) break
    }
    uri++
  }
  if (uri + 1 > NF) { print; next }
  gsub(/\[/, " ", options)
  gsub(/\]/, " ", options)
  signed = ""
  trusted = ""
  n = split(options, parts, " ")
  for (i = 1; i <= n; i++) {
    if (tolower(parts[i]) ~ /^signed-by=/) signed = substr(parts[i], 11)
    else if (tolower(parts[i]) ~ /^trusted=/) trusted = substr(parts[i], 9)
  }
  components = ""
  for (i = uri + 2; i <= NF && substr($i, 1, 1) != "#"; i++) components = components " " $i
  if (!owned && !official($uri, components, signed, trusted)) { print; next }
  if (!owned) print marker
  changed = 1
  $uri = mirror
  print
  next
}
END {
  if (mode == "deb822") flush_stanza()
  exit changed ? 0 : 3
}
'
oma_apt_tmp=
trap 'if [ -n "$oma_apt_tmp" ]; then rm -f "$oma_apt_tmp"; fi' EXIT
oma_apt_rewrite() {
  if [ -L "$1" ]; then
    printf 'skipping symlinked apt source: %s\n' "$1" >&2
    return 0
  fi
  [ -f "$1" ] || return 0
  oma_apt_tmp=$(mktemp "${1%/*}/.oma-apt-mirror.XXXXXX")
  cp -p "$1" "$oma_apt_tmp"
  oma_apt_status=0
  awk -v mode="$2" "$oma_apt_program" "$1" > "$oma_apt_tmp" || oma_apt_status=$?
  if [ "$oma_apt_status" -ne 0 ] && [ "$oma_apt_status" -ne 3 ]; then
    exit "$oma_apt_status"
  fi
  if [ "$oma_apt_status" -eq 3 ] || cmp -s "$1" "$oma_apt_tmp"; then
    rm -f "$oma_apt_tmp"
  else
    mv -f "$oma_apt_tmp" "$1"
  fi
  oma_apt_tmp=
}
oma_apt_rewrite "$oma_apt_dir/sources.list" list
for oma_apt_file in "$oma_apt_dir"/sources.list.d/*.list; do oma_apt_rewrite "$oma_apt_file" list; done
for oma_apt_file in "$oma_apt_dir"/sources.list.d/*.sources; do oma_apt_rewrite "$oma_apt_file" deb822; done
`

func aptMirrorCommand(mirror, aptDir string) string {
	return strings.Join([]string{"sh", "-c", shellQuote(aptMirrorScript), aptMirrorScriptName, shellQuote(mirror), shellQuote(aptDir)}, " ")
}

func aptMirrorBuildCommand(mirror string) []string {
	return []string{
		"sh", "-c",
		`sh -c "$1" ` + aptMirrorScriptName + ` "$2" ` + aptSourcesDir + ` || echo 'warning: apt mirror was not applied' >&2`,
		aptMirrorScriptName + "-build", aptMirrorScript, mirror,
	}
}
