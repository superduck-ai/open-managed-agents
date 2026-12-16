package environments

import (
	"path"
	"strings"
)

const (
	aptConfDir           = "/etc/apt/apt.conf.d"
	aptCATrustBundleDir  = "/etc/apt/oma-upstream-proxy"
	aptSystemCABundle    = "/etc/ssl/certs/ca-certificates.crt"
	aptCATrustLogName    = "apt-ca.log"
	aptCATrustScriptName = "oma-apt-ca"
)

const aptCATrustScript = `set -u
log=/dev/null
if (true >>"$5") 2>/dev/null; then log=$5; fi
(
set -eu
pem=$1
confdir=$2
bundledir=$3
system=$4
conf=$confdir/zz-oma-upstream-proxy-ca
bundle=$bundledir/ca-bundle.crt
[ -d "$confdir" ] || exit 0
if [ -L "$confdir" ] || [ ! -O "$confdir" ]; then
  printf 'refusing unsafe apt config directory: %s\n' "$confdir" >&2
  exit 1
fi
if [ -z "$pem" ]; then
  rm -f "$conf"
  rm -rf "$bundledir"
  exit 0
fi
tmpbundle=
tmpconf=
cleanup() {
  rc=$?
  if [ -n "$tmpbundle" ]; then rm -f "$tmpbundle"; fi
  if [ -n "$tmpconf" ]; then rm -f "$tmpconf"; fi
  if [ "$rc" -ne 0 ] && [ ! -s "$bundle" ]; then rm -f "$conf"; fi
}
trap cleanup EXIT
if [ ! -s "$system" ]; then
  printf 'system CA bundle missing or empty: %s\n' "$system" >&2
  exit 1
fi
if [ -e "$bundledir" ] || [ -L "$bundledir" ]; then
  if [ -L "$bundledir" ] || [ ! -d "$bundledir" ] || [ ! -O "$bundledir" ]; then
    printf 'refusing unsafe CA bundle directory: %s\n' "$bundledir" >&2
    exit 1
  fi
else
  mkdir "$bundledir"
fi
chmod 0755 "$bundledir"
umask 077
tmpbundle=$(mktemp "$bundledir/.ca-bundle.XXXXXX")
cat "$system" >"$tmpbundle"
printf '\n%s\n' "$pem" >>"$tmpbundle"
chmod 0644 "$tmpbundle"
mv -f "$tmpbundle" "$bundle"
tmpbundle=
tmpconf=$(mktemp "$confdir/.zz-oma-upstream-proxy-ca.XXXXXX")
printf 'Acquire::https::CaInfo "%s";\n' "$bundle" >"$tmpconf"
chmod 0644 "$tmpconf"
mv -f "$tmpconf" "$conf"
tmpconf=
) 2>>"$log"
rc=$?
if [ "$rc" -ne 0 ]; then
  printf 'warning: apt upstream proxy CA trust not configured (exit %s)\n' "$rc" >>"$log" 2>/dev/null || true
fi
exit 0
`

type aptCATrustPaths struct {
	confDir         string
	bundleDir       string
	systemCABundle  string
	logPath         string
	shellExecutable string
}

func productionAptCATrustPaths(baseDir string) aptCATrustPaths {
	return aptCATrustPaths{
		confDir:         aptConfDir,
		bundleDir:       aptCATrustBundleDir,
		systemCABundle:  aptSystemCABundle,
		logPath:         path.Join(baseDir, aptCATrustLogName),
		shellExecutable: "/bin/sh",
	}
}

func aptCATrustCommand(caPEM []byte, paths aptCATrustPaths) string {
	return strings.Join([]string{
		paths.shellExecutable,
		"-c",
		shellQuote(aptCATrustScript),
		aptCATrustScriptName,
		shellQuote(string(caPEM)),
		shellQuote(paths.confDir),
		shellQuote(paths.bundleDir),
		shellQuote(paths.systemCABundle),
		shellQuote(paths.logPath),
		"</dev/null >/dev/null 2>&1 || true",
	}, " ")
}
