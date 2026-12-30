package vaults

import (
	"net/url"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/networkpolicy"
)

// listInjectableMatches returns vault_ids-ordered injectable credentials that
// match requestURL. hostCovered is true when any credential covers the host
// (including non-injectable types), for reject-vs-passthrough.
func listInjectableMatches(requestURL *url.URL, credentials []db.VaultCredential) ([]*db.VaultCredential, bool, error) {
	return listCredentialMatches(requestURL, credentials, false)
}

func listMCPInjectableMatches(requestURL *url.URL, credentials []db.VaultCredential) ([]*db.VaultCredential, bool, error) {
	return listCredentialMatches(requestURL, credentials, true)
}

func listCredentialMatches(requestURL *url.URL, credentials []db.VaultCredential, exactMCPPath bool) ([]*db.VaultCredential, bool, error) {
	if requestURL == nil {
		return nil, false, nil
	}
	reqPath, reqPathOK := safeCredentialURLPath(requestURL)
	hostCovered := false
	matches := make([]*db.VaultCredential, 0)
	for i := range credentials {
		cred := &credentials[i]
		auth, err := decodeCredentialAuth(cred.Auth)
		if err != nil {
			return nil, false, err
		}
		var rawServerURL string
		var authType credentialAuthType
		switch value := auth.value.(type) {
		case *mcpOAuthCredentialAuth:
			rawServerURL = value.MCPServerURL
			authType = value.Type
		case *staticBearerCredentialAuth:
			rawServerURL = value.MCPServerURL
			authType = value.Type
		default:
			continue
		}
		if rawServerURL == "" {
			continue
		}
		serverURL, err := url.Parse(rawServerURL)
		if err != nil || serverURL.Host == "" {
			continue
		}
		matchingHost := hostsEqual(serverURL, requestURL)
		if exactMCPPath {
			matchingHost = mcpHostsEqual(serverURL, requestURL)
		}
		if !matchingHost {
			continue
		}
		hostCovered = true
		if !reqPathOK {
			continue
		}
		serverPath, serverPathOK := safeCredentialURLPath(serverURL)
		if !serverPathOK {
			continue
		}
		matchesPath := pathPrefixMatch(serverPath, reqPath)
		if exactMCPPath {
			matchesPath = serverPath == reqPath && serverURL.RawQuery == requestURL.RawQuery
		}
		if !matchesPath {
			continue
		}
		if !isInjectableAuthType(authType) {
			continue
		}
		matches = append(matches, cred)
	}
	return matches, hostCovered, nil
}

func hostsEqual(serverURL, requestURL *url.URL) bool {
	return strings.EqualFold(serverURL.Scheme, requestURL.Scheme) &&
		strings.EqualFold(serverURL.Hostname(), requestURL.Hostname()) &&
		effectivePort(serverURL) == effectivePort(requestURL)
}

func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

func pathPrefixMatch(serverPath, requestPath string) bool {
	if serverPath == "/" {
		return true
	}
	return requestPath == serverPath || strings.HasPrefix(requestPath, serverPath+"/")
}

func safeCredentialURLPath(u *url.URL) (string, bool) {
	if u == nil || u.Opaque != "" {
		return "", false
	}
	if u.Path != "" && !strings.HasPrefix(u.Path, "/") {
		return "", false
	}
	if hasUnsafeDecodedChars(u.Path) {
		return "", false
	}
	raw := u.EscapedPath()
	if hasUnsafeEscapedChars(raw) {
		return "", false
	}
	if u.RawPath != "" && hasUnsafeEscapedChars(u.RawPath) {
		return "", false
	}
	if isRootURLPath(u.Path) && isRootURLPath(raw) && isRootURLPath(u.RawPath) {
		return "/", true
	}
	trimmed, ok := validateSafePathSegments(raw, true)
	if !ok {
		return "", false
	}
	if _, ok := validateSafePathSegments(u.Path, false); !ok {
		return "", false
	}
	if u.RawPath != "" {
		if _, ok := validateSafePathSegments(u.RawPath, true); !ok {
			return "", false
		}
	}
	return trimmed, true
}

func isRootURLPath(path string) bool {
	return path == "" || path == "/"
}

func hasUnsafeDecodedChars(value string) bool {
	for _, r := range value {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return true
		}
	}
	return false
}

func hasUnsafeEscapedChars(raw string) bool {
	if strings.Contains(raw, "\\") {
		return true
	}
	lower := strings.ToLower(raw)
	return strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") || strings.Contains(lower, "%00")
}

func validateSafePathSegments(path string, escaped bool) (string, bool) {
	if isRootURLPath(path) {
		return "/", true
	}
	trimmed := strings.TrimSuffix(path, "/")
	if !strings.HasPrefix(trimmed, "/") {
		return "", false
	}
	for seg := range strings.SplitSeq(trimmed[1:], "/") {
		if seg == "" || hasUnsafePathSegment(seg, escaped) {
			return "", false
		}
	}
	return trimmed, true
}

func hasUnsafePathSegment(seg string, escaped bool) bool {
	if isUnsafeSegmentValue(seg) {
		return true
	}
	candidate := seg
	if escaped {
		decoded, err := url.PathUnescape(seg)
		if err != nil {
			return true
		}
		if isUnsafeSegmentValue(decoded) {
			return true
		}
		candidate = decoded
	}
	if strings.Contains(candidate, "%") {
		if nested, err := url.PathUnescape(candidate); err == nil && isUnsafeSegmentValue(nested) {
			return true
		}
	}
	return false
}

func isUnsafeSegmentValue(value string) bool {
	if hasUnsafeDecodedChars(value) || strings.Contains(value, "/") {
		return true
	}
	base, _, _ := strings.Cut(value, ";")
	return value == "." || value == ".." || base == "." || base == ".."
}

func isInjectableAuthType(typ credentialAuthType) bool {
	return typ == credentialAuthTypeStaticBearer || typ == credentialAuthTypeMCPOAuth
}

func mcpHostsEqual(serverURL, requestURL *url.URL) bool {
	serverHost, err := networkpolicy.MCPHostKey(serverURL.Hostname())
	if err != nil {
		return false
	}
	requestHost, err := networkpolicy.MCPHostKey(requestURL.Hostname())
	return err == nil && serverHost == requestHost && strings.EqualFold(serverURL.Scheme, requestURL.Scheme) && effectivePort(serverURL) == effectivePort(requestURL)
}
