package networkpolicy

import (
	"errors"
	"net"
	"net/netip"
	"strings"
)

type PrivateNetworkPolicy struct {
	portsByHost map[string]map[string]struct{}
}

var privateAddressNetworks = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("fc00::/7"),
}

func NormalizePrivateEndpoint(raw string) (string, string, string, error) {
	if raw == "" || raw != strings.TrimSpace(raw) || strings.Contains(raw, "://") || strings.Contains(raw, "/") || strings.Contains(raw, "*") {
		return "", "", "", errors.New("invalid private host")
	}
	rawHost, port, err := splitAllowedHost(raw)
	if err != nil || !validAllowedPort(port) {
		return "", "", "", errors.New("invalid private host")
	}
	host, err := NormalizeHost(rawHost)
	if err != nil {
		return "", "", "", err
	}
	if addr, parseErr := netip.ParseAddr(host); parseErr == nil && !isAllowedPrivateAddress(addr) {
		return "", "", "", errors.New("private host IP literal must be a non-metadata private address")
	}
	if port == "" {
		port = "443"
	}
	if port == "443" {
		return host, port, host, nil
	}
	return host, port, net.JoinHostPort(host, port), nil
}

func NewPrivateNetworkPolicy(hosts []string) (PrivateNetworkPolicy, error) {
	policy := PrivateNetworkPolicy{portsByHost: make(map[string]map[string]struct{}, len(hosts))}
	for _, raw := range hosts {
		host, port, _, err := NormalizePrivateEndpoint(raw)
		if err != nil {
			return PrivateNetworkPolicy{}, err
		}
		ports := policy.portsByHost[host]
		if ports == nil {
			ports = make(map[string]struct{}, 1)
			policy.portsByHost[host] = ports
		}
		ports[port] = struct{}{}
	}
	return policy, nil
}

func (p PrivateNetworkPolicy) AllowsHostPort(host, port string) bool {
	if len(p.portsByHost) == 0 || port == "" {
		return false
	}
	normalized, err := NormalizeHost(host)
	if err != nil {
		return false
	}
	ports, ok := p.portsByHost[normalized]
	if !ok {
		return false
	}
	_, ok = ports[port]
	return ok
}

func isAllowedPrivateAddress(address netip.Addr) bool {
	address = address.Unmap()
	if !address.IsValid() || !address.IsGlobalUnicast() || address.Zone() != "" || isAlwaysBlockedAddress(address) {
		return false
	}
	for _, network := range privateAddressNetworks {
		if network.Contains(address) {
			return true
		}
	}
	return false
}

func (p PrivateNetworkPolicy) Allows(host, port string, address netip.Addr) bool {
	return p.AllowsHostPort(host, port) && isAllowedPrivateAddress(address)
}
