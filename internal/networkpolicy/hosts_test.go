package networkpolicy

import (
	"sync"
	"testing"
)

// ---- 失败场景 ----

func TestValidateAllowedHostRejectsInvalidEntries(t *testing.T) {
	for _, host := range []string{
		"https://example.com",
		"example.com/path",
		"",
		".",
		"..",
		"example..com",
		"-example.com",
		"example-.com",
		"example.com:443",
		"example.com:0",
		"example.com:65536",
		"2606:4700:4700::1111",
		"[2606:4700:4700::1111]",
		"[2606:4700:4700::1111]:443",
		"::ffff:192.0.2.1",
		"exa mple.com",
		" example.com",
		"example.com ",
		"a-b.c_d.com",
	} {
		if err := ValidateAllowedHost(host); err == nil {
			t.Fatalf("host %q: expected error", host)
		}
	}
	long := make([]byte, 254)
	for i := range long {
		long[i] = 'a'
	}
	if err := ValidateAllowedHost(string(long)); err == nil {
		t.Fatal("expected error for host longer than 253 characters")
	}
}

func TestHostMatcherZeroValueDoesNotMatch(t *testing.T) {
	if (hostMatcher{}).match("api.example.com") {
		t.Fatal("zero hostMatcher must not match")
	}
}

func TestHostMatcherMatchesHostWithoutPortDimension(t *testing.T) {
	entries, err := parseConfigAllowedHosts([]string{"api.example.com", "*.example.org", "public.example.net"})
	if err != nil {
		t.Fatalf("parseConfigAllowedHosts() error = %v", err)
	}
	matcher := newHostMatcher(entries)
	if !matcher.match("api.example.com") || !matcher.match("service.example.org") || !matcher.match("public.example.net") {
		t.Fatal("host entries must match independent of target port")
	}
	if matcher.match("other.net") {
		t.Fatal("unlisted host matched")
	}
}

func TestHostMatcherSeparatesExactAndWildcardRulesAtSameNode(t *testing.T) {
	entries, err := parseConfigAllowedHosts([]string{"example.com", "*.example.com"})
	if err != nil {
		t.Fatalf("parseConfigAllowedHosts() error = %v", err)
	}
	matcher := newHostMatcher(entries)
	if !matcher.match("example.com") || !matcher.match("api.example.com") {
		t.Fatal("exact and wildcard rules must match their intended hosts")
	}
	if matcher.match("other.net") {
		t.Fatal("wildcard borrowed an unrelated suffix")
	}
}

// ---- 成功场景 ----

func TestValidateAllowedHostAcceptsCanonicalizableEntries(t *testing.T) {
	for _, host := range []string{
		"example.com",
		"*.example.com",
		"例子.测试",
		"*.例子.测试",
		"8.8.8.8",
	} {
		if err := ValidateAllowedHost(host); err != nil {
			t.Fatalf("host %q: unexpected error %v", host, err)
		}
	}
}

func TestHostMatcherSupportsConcurrentReads(t *testing.T) {
	entries, err := parseConfigAllowedHosts([]string{"api.example.com", "*.googleapis.com"})
	if err != nil {
		t.Fatalf("parseConfigAllowedHosts() error = %v", err)
	}
	matcher := newHostMatcher(entries)

	const workers = 32
	results := make(chan bool, workers)
	var group sync.WaitGroup
	for range workers {
		group.Add(1)
		go func() {
			defer group.Done()
			results <- matcher.match("api.example.com") &&
				matcher.match("storage.googleapis.com") &&
				!matcher.match("example.org")
		}()
	}
	group.Wait()
	close(results)

	for matched := range results {
		if !matched {
			t.Fatal("concurrent hostMatcher read returned an unexpected result")
		}
	}
}
