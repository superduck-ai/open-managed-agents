package networkpolicy

import (
	"net/url"
	"strings"
)

func SameTargetURL(left, right string) bool {
	return sameURL(left, right, false)
}

func SameBaseURL(left, right string) bool {
	return sameURL(left, right, true)
}

type normalizedTargetURL struct {
	scheme     string
	userinfo   string
	hasUser    bool
	host       string
	port       string
	path       string
	rawQuery   string
	forceQuery bool
}

func sameURL(left, right string, trimTrailingSlash bool) bool {
	first, okFirst := canonicalTargetURL(left, trimTrailingSlash)
	second, okSecond := canonicalTargetURL(right, trimTrailingSlash)
	return okFirst && okSecond && first == second
}

func canonicalTargetURL(raw string, trimTrailingSlash bool) (normalizedTargetURL, bool) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.Opaque != "" {
		return normalizedTargetURL{}, false
	}
	scheme := strings.ToLower(parsed.Scheme)
	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return normalizedTargetURL{}, false
	}
	port := parsed.Port()
	if port == "" {
		switch scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	path := parsed.EscapedPath()
	if trimTrailingSlash {
		path = strings.TrimRight(path, "/")
	}
	userinfo := ""
	hasUser := parsed.User != nil
	if hasUser {
		userinfo = parsed.User.String()
	}
	return normalizedTargetURL{
		scheme:     scheme,
		userinfo:   userinfo,
		hasUser:    hasUser,
		host:       host,
		port:       port,
		path:       path,
		rawQuery:   parsed.RawQuery,
		forceQuery: parsed.ForceQuery,
	}, true
}
