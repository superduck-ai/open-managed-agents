package networkpolicy

import (
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"

	"golang.org/x/net/idna"
)

var errAllowedHost = errors.New("config.networking.allowed_hosts entries must be bare hostnames, wildcard patterns, or IPv4 addresses without URL scheme, port, path, or IPv6")

// lookupProfile 使用与浏览器兼容的 IDNA lookup 映射；后续再由 vendored 的
// Kubernetes RFC 1123 validator（dns1123.go）检查 DNS 语法与长度。
var lookupProfile = idna.New(idna.MapForLookup(), idna.BidiRule(), idna.CheckHyphens(false))

// allowedHost 是已经校验并归一化的 Environment allowlist 条目。
type allowedHost struct {
	host     string
	wildcard bool
}

// pattern 返回 Sandbox provider 使用的 canonical host pattern。
func (h allowedHost) pattern() string {
	if h.wildcard {
		return "*." + h.host
	}
	return h.host
}

// ValidateAllowedHost 校验公开的 allowed_hosts 合同。
func ValidateAllowedHost(entry string) error {
	_, err := parseAllowedHost(entry)
	return err
}

// ValidateBareHostPattern reuses the public allowlist grammar at provider
// boundaries so internal package/MCP host expansion cannot smuggle ports or
// IPv6 literals into E2B AllowOut.
func ValidateBareHostPattern(entry string) error {
	_, err := parseAllowedHost(entry)
	return err
}

// AllowsHost reports whether host:port matches any allowed_hosts entry using
// Environment networking hostname/wildcard semantics. An empty list never matches.
// Invalid entries fail closed.
func AllowsHost(allowedHosts []string, host string, port string) (bool, error) {
	entries, err := parseConfigAllowedHosts(allowedHosts)
	if err != nil {
		return false, err
	}
	normalized, err := NormalizeHost(host)
	if err != nil {
		return false, nil
	}
	if !validAllowedPort(port) {
		return false, nil
	}
	return newHostMatcher(entries).match(normalized), nil
}

func parseAllowedHost(entry string) (allowedHost, error) {
	if entry == "" || entry != strings.TrimSpace(entry) ||
		strings.Contains(entry, "://") || strings.Contains(entry, "/") {
		return allowedHost{}, errAllowedHost
	}
	if addr, err := netip.ParseAddr(entry); err == nil {
		if addr.Zone() != "" || addr.Is6() {
			return allowedHost{}, errAllowedHost
		}
		return allowedHost{host: addr.Unmap().String()}, nil
	}
	if strings.HasPrefix(entry, "[") || strings.Contains(entry, ":") {
		return allowedHost{}, errAllowedHost
	}
	wildcard := strings.HasPrefix(entry, "*.")
	host := strings.TrimPrefix(entry, "*.")
	if strings.Contains(host, "*") {
		return allowedHost{}, errAllowedHost
	}
	normalized, err := NormalizeHost(host)
	if err != nil {
		return allowedHost{}, errAllowedHost
	}
	if wildcard && net.ParseIP(normalized) != nil {
		return allowedHost{}, errAllowedHost
	}
	if wildcard && len(isWildcardDNS1123Subdomain("*."+normalized)) != 0 {
		return allowedHost{}, errAllowedHost
	}
	return allowedHost{host: normalized, wildcard: wildcard}, nil
}

func validAllowedPort(port string) bool {
	if port == "" {
		return true
	}
	value, err := strconv.Atoi(port)
	return err == nil && value >= 1 && value <= 65535
}

// NormalizeHost 对网络 allowlist、metadata 与 CONNECT target 使用同一套
// canonicalization 规则。
func NormalizeHost(raw string) (string, error) {
	host := strings.ToLower(strings.TrimSpace(raw))
	host = strings.TrimSuffix(host, ".")
	if host == "" {
		return "", errors.New("empty host")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Zone() != "" {
			return "", errors.New("zoned IP literals are not supported")
		}
		return addr.Unmap().String(), nil
	}
	ascii, err := lookupProfile.ToASCII(host)
	if err != nil {
		return "", err
	}
	if problems := isDNS1123Subdomain(ascii); len(problems) != 0 {
		return "", errors.New(strings.Join(problems, "; "))
	}
	return ascii, nil
}

// hostMatcher 是按 DNS label 倒序存储的 trie。allowlist 只表达 host 和
// wildcard，不保存端口维度；端口合法性由调用方目标校验负责。
type hostMatcher struct {
	root *hostMatcherNode
}

type hostMatcherNode struct {
	children map[string]*hostMatcherNode
	exact    bool
	wildcard bool
}

func newHostMatcher(entries []allowedHost) hostMatcher {
	matcher := hostMatcher{root: newHostMatcherNode()}
	for _, entry := range entries {
		matcher.add(entry)
	}
	return matcher
}

func (m hostMatcher) match(host string) bool {
	node := m.root
	if node == nil {
		return false
	}
	labels := strings.Split(host, ".")
	for index := len(labels) - 1; index >= 0; index-- {
		next, ok := node.children[labels[index]]
		if !ok {
			return false
		}
		node = next
		if index > 0 && node.wildcard {
			return true
		}
	}
	return node.exact
}

func newHostMatcherNode() *hostMatcherNode {
	return &hostMatcherNode{children: map[string]*hostMatcherNode{}}
}

func (m hostMatcher) add(entry allowedHost) {
	node := m.root
	labels := strings.Split(entry.host, ".")
	for index := len(labels) - 1; index >= 0; index-- {
		label := labels[index]
		next, ok := node.children[label]
		if !ok {
			next = newHostMatcherNode()
			node.children[label] = next
		}
		node = next
	}
	if entry.wildcard {
		node.wildcard = true
	} else {
		node.exact = true
	}
}

func MCPHostKey(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	normalized, err := NormalizeHost(raw)
	if err != nil {
		return "", err
	}
	if _, err := netip.ParseAddr(raw); err == nil {
		return strings.ToLower(raw), nil
	}
	if strings.HasSuffix(raw, ".") {
		normalized += "."
	}
	return normalized, nil
}
