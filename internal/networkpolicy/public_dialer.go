package networkpolicy

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"time"
)

var (
	ErrNonPublicAddress   = errors.New("destination resolved to a non-public address")
	alwaysBlockedPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("100.100.100.200/32"),
		netip.MustParsePrefix("::/128"),
		netip.MustParsePrefix("fe80::/10"),
		netip.MustParsePrefix("fd00:ec2::254/128"),
		netip.MustParsePrefix("fd20:ce::254/128"),
	}
)

func isAlwaysBlockedAddress(address netip.Addr) bool {
	address = address.Unmap()
	if !address.IsValid() {
		return true
	}
	for _, prefix := range alwaysBlockedPrefixes {
		if prefix.Contains(address) {
			return true
		}
	}
	return false
}

type PublicDialer struct {
	AllowInsecure bool
	PrivatePolicy PrivateNetworkPolicy
	Lookup        func(context.Context, string) ([]net.IPAddr, error)
	Dial          func(context.Context, string, string) (net.Conn, error)
}

func NewPublicDialer(allowInsecure bool) PublicDialer {
	dialer := &net.Dialer{}
	return PublicDialer{AllowInsecure: allowInsecure, Lookup: net.DefaultResolver.LookupIPAddr, Dial: dialer.DialContext}
}

func NewPublicHTTPClient(timeout time.Duration) *http.Client {
	dialer := NewPublicDialer(false)
	return &http.Client{
		Timeout:   timeout,
		Transport: NewPublicTransport(context.Background(), dialer.DialContext, timeout, 32),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func NewPublicTransport(workerCtx context.Context, dial func(context.Context, string, string) (net.Conn, error), timeout time.Duration, concurrency int) *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = concurrency
	transport.MaxIdleConnsPerHost = concurrency
	transport.MaxConnsPerHost = concurrency
	transport.Proxy = nil
	transport.DialTLSContext = nil
	transport.DialTLS = nil
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		stop := context.AfterFunc(workerCtx, cancel)
		defer stop()
		return dial(ctx, network, address)
	}
	return transport
}

func (d PublicDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if !d.AllowInsecure && port != "443" && !d.PrivatePolicy.AllowsHostPort(host, port) {
		return nil, ErrNonPublicAddress
	}
	lookup := d.Lookup
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}
	var candidates []net.IPAddr
	if ip, err := netip.ParseAddr(host); err == nil {
		candidates = []net.IPAddr{{IP: net.IP(ip.AsSlice()), Zone: ip.Zone()}}
	} else {
		candidates, err = lookup(ctx, host)
		if err != nil {
			return nil, err
		}
	}
	var allowed []netip.Addr
	for _, candidate := range candidates {
		ip, ok := netip.AddrFromSlice(candidate.IP)
		if !ok || candidate.Zone != "" {
			continue
		}
		unmapped := ip.Unmap()
		if isAlwaysBlockedAddress(unmapped) {
			continue
		}
		if d.AllowInsecure || (port == "443" && PublicAddress(unmapped)) || d.PrivatePolicy.Allows(host, port, unmapped) {
			allowed = append(allowed, unmapped)
		}
	}
	var failures []error
	for index, ip := range allowed {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		attemptCtx := ctx
		cancel := func() {}
		if deadline, ok := ctx.Deadline(); ok {
			attemptCtx, cancel = context.WithTimeout(ctx, time.Until(deadline)/time.Duration(len(allowed)-index))
		}
		conn, err := d.Dial(attemptCtx, network, net.JoinHostPort(ip.String(), port))
		cancel()
		if err == nil {
			return conn, nil
		}
		failures = append(failures, err)
	}
	if len(failures) > 0 {
		return nil, errors.Join(failures...)
	}
	return nil, ErrNonPublicAddress
}
