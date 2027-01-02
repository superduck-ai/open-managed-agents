package tunnels

import (
	"errors"
	"fmt"
	"net/url"
	"path"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/config"
)

var ErrInvalidTarget = errors.New("invalid tunnel MCP URL")

// TargetReference is the lookup key and channel encoded by a canonical Tunnel
// MCP URL. Domain is set only for hostname-alias targets; otherwise TunnelID is
// set for the canonical /v1/mcp/{tunnel_id} form.
type TargetReference struct {
	TunnelID string
	Domain   string
	Channel  string
}

// RecognizeTarget classifies only URLs owned by the configured Tunnel data
// plane. A third-party URL with a matching path remains an ordinary MCP target.
// The recognized result is true for malformed URLs that claim a configured
// Tunnel origin so callers can fail closed instead of forwarding them elsewhere.
func RecognizeTarget(target *url.URL, cfg config.TunnelConfig) (TargetReference, bool, error) {
	if target == nil {
		return TargetReference{}, false, nil
	}
	segments := splitTunnelPath(target.Path)
	if isCanonicalTunnelPrefix(segments) {
		return recognizeCanonicalTarget(target, cfg, segments)
	}
	if tunnelTargetUsesPublicOrigin(target, cfg) && isCanonicalTunnelPrefix(splitTunnelPath(path.Clean(target.Path))) {
		return TargetReference{}, true, fmt.Errorf("%w: tunnel MCP URL path is invalid", ErrInvalidTarget)
	}
	return recognizeHostnameTarget(target, cfg, segments)
}

func recognizeCanonicalTarget(
	target *url.URL,
	cfg config.TunnelConfig,
	segments []string,
) (TargetReference, bool, error) {
	if !tunnelTargetUsesPublicOrigin(target, cfg) {
		return TargetReference{}, false, nil
	}
	if hasQueryOrFragment(target) {
		return TargetReference{}, true, fmt.Errorf("%w: tunnel MCP URL must not include a query or fragment", ErrInvalidTarget)
	}
	if hasEncodedTunnelPath(target) || strings.Contains(target.Path, "//") {
		return TargetReference{}, true, fmt.Errorf("%w: tunnel MCP URL path is invalid", ErrInvalidTarget)
	}
	if len(segments) < 3 || len(segments) > 4 {
		return TargetReference{}, true, fmt.Errorf("%w: tunnel MCP URL path is invalid", ErrInvalidTarget)
	}
	if !tunnelIDPattern.MatchString(segments[2]) {
		return TargetReference{}, true, fmt.Errorf("%w: tunnel MCP URL tunnel ID is invalid", ErrInvalidTarget)
	}
	channel := "main"
	if len(segments) == 4 {
		channel = segments[3]
	}
	if !channelNamePattern.MatchString(channel) {
		return TargetReference{}, true, fmt.Errorf("%w: tunnel MCP URL channel is invalid", ErrInvalidTarget)
	}
	return TargetReference{TunnelID: segments[2], Channel: channel}, true, nil
}

func recognizeHostnameTarget(
	target *url.URL,
	cfg config.TunnelConfig,
	segments []string,
) (TargetReference, bool, error) {
	host := strings.ToLower(target.Hostname())
	if cfg.DomainSuffix == "" || host == "" || !strings.HasSuffix(host, "."+cfg.DomainSuffix) {
		return TargetReference{}, false, nil
	}
	if hasEncodedTunnelPath(target) || strings.Contains(target.Path, "//") {
		return TargetReference{}, true, fmt.Errorf("%w: tunnel hostname URL path is invalid", ErrInvalidTarget)
	}
	if len(segments) > 1 {
		return TargetReference{}, true, fmt.Errorf("%w: tunnel hostname URL path is invalid", ErrInvalidTarget)
	}
	if hasQueryOrFragment(target) {
		return TargetReference{}, true, fmt.Errorf("%w: tunnel hostname URL must not include a query or fragment", ErrInvalidTarget)
	}
	channel := "main"
	if len(segments) == 1 {
		channel = segments[0]
	}
	if !channelNamePattern.MatchString(channel) {
		return TargetReference{}, true, fmt.Errorf("%w: tunnel hostname URL channel is invalid", ErrInvalidTarget)
	}
	return TargetReference{Domain: host, Channel: channel}, true, nil
}

func isCanonicalTunnelPrefix(segments []string) bool {
	return len(segments) >= 2 && segments[0] == "v1" && segments[1] == "mcp"
}

func hasQueryOrFragment(target *url.URL) bool {
	return target.ForceQuery || target.RawQuery != "" || target.Fragment != "" || target.RawFragment != ""
}

func hasEncodedTunnelPath(target *url.URL) bool {
	return target.RawPath != "" || strings.Contains(target.EscapedPath(), "%")
}

func splitTunnelPath(path string) []string {
	trimmed := strings.Trim(path, "/")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "/")
}
