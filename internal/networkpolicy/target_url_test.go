package networkpolicy

import "testing"

func TestAllowedHostsSubset(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		allowed   []string
		candidate []string
		want      bool
		wantErr   bool
	}{
		{
			name:      "case and trailing dot equivalence",
			allowed:   []string{"api.example.com"},
			candidate: []string{"API.EXAMPLE.COM."},
			want:      true,
		},
		{
			name:      "idna equivalence",
			allowed:   []string{"例子.测试"},
			candidate: []string{"xn--fsqu00a.xn--0zwm56d"},
			want:      true,
		},
		{
			name:      "narrowing host list",
			allowed:   []string{"a.example.com", "b.example.com"},
			candidate: []string{"a.example.com"},
			want:      true,
		},
		{
			name:      "wildcard narrowed to subdomain",
			allowed:   []string{"*.example.com"},
			candidate: []string{"api.example.com"},
			want:      true,
		},
		{
			name:      "broad wildcard narrowed to nested wildcard",
			allowed:   []string{"*.example.com"},
			candidate: []string{"*.sub.example.com"},
			want:      true,
		},
		{
			name:      "any port narrowed to specific port",
			allowed:   []string{"api.example.com"},
			candidate: []string{"api.example.com:443"},
			want:      true,
		},
		{
			name:      "wildcard any port narrowed to specific port subdomain",
			allowed:   []string{"*.example.com"},
			candidate: []string{"api.example.com:443"},
			want:      true,
		},
		{
			name:      "ipv6 any port narrowed to specific port",
			allowed:   []string{"2001:db8::1"},
			candidate: []string{"[2001:db8::1]:443"},
			want:      true,
		},
		{
			name:      "different host widens",
			allowed:   []string{"api.example.com"},
			candidate: []string{"evil.example.net"},
			want:      false,
		},
		{
			name:      "added host widens",
			allowed:   []string{"api.example.com"},
			candidate: []string{"api.example.com", "evil.example.net"},
			want:      false,
		},
		{
			name:      "wildcard does not cover apex",
			allowed:   []string{"*.example.com"},
			candidate: []string{"example.com"},
			want:      false,
		},
		{
			name:      "exact host does not cover wildcard",
			allowed:   []string{"example.com"},
			candidate: []string{"*.example.com"},
			want:      false,
		},
		{
			name:      "specific port widened to any port",
			allowed:   []string{"api.example.com:443"},
			candidate: []string{"api.example.com"},
			want:      false,
		},
		{
			name:      "specific port changed to another port",
			allowed:   []string{"api.example.com:443"},
			candidate: []string{"api.example.com:8443"},
			want:      false,
		},
		{
			name:      "wildcard specific port does not cover different port",
			allowed:   []string{"*.example.com:443"},
			candidate: []string{"*.sub.example.com:8443"},
			want:      false,
		},
		{
			name:      "different ipv4 widens",
			allowed:   []string{"1.2.3.4"},
			candidate: []string{"1.2.3.5"},
			want:      false,
		},
		{
			name:      "empty allowed does not cover non-empty candidate",
			allowed:   nil,
			candidate: []string{"api.example.com"},
			want:      false,
		},
		{
			name:      "invalid allowed fails closed",
			allowed:   []string{"https://api.example.com"},
			candidate: []string{"api.example.com"},
			wantErr:   true,
		},
		{
			name:      "invalid candidate fails closed",
			allowed:   []string{"api.example.com"},
			candidate: []string{"https://api.example.com"},
			wantErr:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := AllowedHostsSubset(tc.allowed, tc.candidate)
			if tc.wantErr {
				if err == nil || got {
					t.Fatalf("AllowedHostsSubset(%v, %v) = (%t, %v), want (false, err)", tc.allowed, tc.candidate, got, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("AllowedHostsSubset(%v, %v) unexpected error: %v", tc.allowed, tc.candidate, err)
			}
			if got != tc.want {
				t.Fatalf("AllowedHostsSubset(%v, %v) = %t, want %t", tc.allowed, tc.candidate, got, tc.want)
			}
		})
	}
}

func TestSameTargetURLAndSameBaseURL(t *testing.T) {
	t.Parallel()

	targetCases := []struct {
		name  string
		left  string
		right string
		want  bool
	}{
		{name: "identical", left: "https://auth.example.com/token", right: "https://auth.example.com/token", want: true},
		{name: "case and default https port", left: "HTTPS://AUTH.EXAMPLE.COM:443/token", right: "https://auth.example.com/token", want: true},
		{name: "default http port", left: "http://auth.example.com:80/token", right: "http://auth.example.com/token", want: true},
		{name: "ipv6 case and default port", left: "https://[2001:DB8::1]:443/token", right: "https://[2001:db8::1]/token", want: true},
		{name: "different port", left: "https://auth.example.com:8443/token", right: "https://auth.example.com/token", want: false},
		{name: "different host", left: "https://auth.example.com/token", right: "https://evil.example.net/token", want: false},
		{name: "different path", left: "https://gateway.example.com/a/token", right: "https://gateway.example.com/b/token", want: false},
		{name: "trailing slash differs on target url", left: "https://auth.example.com/token", right: "https://auth.example.com/token/", want: false},
		{name: "escaped slash differs", left: "https://auth.example.com/a%2Fb", right: "https://auth.example.com/a/b", want: false},
		{name: "query differs", left: "https://auth.example.com/token?a=1", right: "https://auth.example.com/token?a=2", want: false},
		{name: "force query differs", left: "https://auth.example.com/token?", right: "https://auth.example.com/token", want: false},
		{name: "invalid url fails closed", left: "not-a-url", right: "not-a-url", want: false},
	}

	for _, tc := range targetCases {
		t.Run("target/"+tc.name, func(t *testing.T) {
			t.Parallel()
			if got := SameTargetURL(tc.left, tc.right); got != tc.want {
				t.Fatalf("SameTargetURL(%q, %q) = %t, want %t", tc.left, tc.right, got, tc.want)
			}
		})
	}

	baseCases := []struct {
		name  string
		left  string
		right string
		want  bool
	}{
		{name: "trailing slash ignored", left: "https://api.example.com/", right: "https://api.example.com", want: true},
		{name: "path trailing slash ignored", left: "https://api.example.com/otlp/", right: "https://API.EXAMPLE.COM:443/otlp", want: true},
		{name: "v1 path not stripped", left: "https://api.example.com/v1", right: "https://api.example.com", want: false},
		{name: "different path", left: "https://api.example.com/a", right: "https://api.example.com/b", want: false},
	}

	for _, tc := range baseCases {
		t.Run("base/"+tc.name, func(t *testing.T) {
			t.Parallel()
			if got := SameBaseURL(tc.left, tc.right); got != tc.want {
				t.Fatalf("SameBaseURL(%q, %q) = %t, want %t", tc.left, tc.right, got, tc.want)
			}
		})
	}
}
