package spindle

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

const defaultMaxResponseBytes int64 = 8 << 20

// ErrDestinationBlocked indicates a Spindle target resolved to a disallowed
// non-public network address or insecure scheme.
var ErrDestinationBlocked = errors.New("spindle destination blocked by outbound policy")

// ErrResponseTooLarge indicates a Spindle HTTP response exceeded the configured byte ceiling.
var ErrResponseTooLarge = errors.New("spindle response exceeded size limit")

// nonPublicPrefixes covers reserved IPv4/IPv6 ranges not already flagged by
// netip.Addr.IsLoopback/IsPrivate/IsLinkLocal*/IsMulticast/IsUnspecified.
var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // "This" network (RFC 1122)
	netip.MustParsePrefix("100.64.0.0/10"),   // Shared Address Space / CGNAT (RFC 6598)
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF Protocol Assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
	netip.MustParsePrefix("198.18.0.0/15"),   // Benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
	netip.MustParsePrefix("240.0.0.0/4"),     // Reserved / Broadcast
	netip.MustParsePrefix("64:ff9b::/96"),    // NAT64 well-known prefix
	netip.MustParsePrefix("64:ff9b:1::/48"),  // NAT64 local-use
	netip.MustParsePrefix("100::/64"),        // Discard-only
	netip.MustParsePrefix("2001:db8::/32"),   // Documentation
	netip.MustParsePrefix("2001::/32"),       // Teredo
	netip.MustParsePrefix("2002::/16"),       // 6to4
}

func isPublicAddr(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	if !addr.IsValid() ||
		addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		addr.IsInterfaceLocalMulticast() {
		return false
	}
	for _, prefix := range nonPublicPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

func isPublicIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	return isPublicAddr(addr)
}

func isDisallowedHostname(host string) bool {
	lower := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if lower == "" || lower == "localhost" || strings.HasSuffix(lower, ".localhost") || strings.HasSuffix(lower, ".local") || strings.HasSuffix(lower, ".internal") {
		return true
	}
	if addr, err := netip.ParseAddr(lower); err == nil {
		return !isPublicAddr(addr)
	}
	return false
}

func buildHTTPClient(opts Options) *http.Client {
	maxBytes := opts.MaxResponseBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxResponseBytes
	}

	var client http.Client
	if opts.HTTPClient != nil {
		client = *opts.HTTPClient
	} else {
		client = http.Client{Timeout: 30 * time.Second}
	}

	var baseRT http.RoundTripper
	if opts.AllowPrivateDestinations {
		baseRT = client.Transport
		if baseRT == nil {
			baseRT = http.DefaultTransport
		}
	} else {
		var tr *http.Transport
		if existing, ok := client.Transport.(*http.Transport); ok && existing != nil {
			tr = existing.Clone()
		} else {
			tr = http.DefaultTransport.(*http.Transport).Clone()
		}
		dialer := &net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}
		tr.DialContext = safeDialContext(dialer, net.DefaultResolver)
		// Clear proxy and custom TLS dialers so connections always go through safeDialContext.
		tr.Proxy = nil
		tr.DialTLSContext = nil
		tr.DialTLS = nil
		baseRT = tr
	}

	client.Transport = &limitBodyTransport{
		base:     baseRT,
		maxBytes: maxBytes,
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return fmt.Errorf("%w: HTTP redirects are disabled", ErrDestinationBlocked)
	}
	return &client
}

type ipResolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

func safeDialContext(dialer *net.Dialer, resolver ipResolver) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid spindle dial address %q: %w", addr, err)
		}
		if isDisallowedHostname(host) {
			return nil, fmt.Errorf("%w: %q is not a public host", ErrDestinationBlocked, host)
		}
		var ips []net.IPAddr
		if parsed := net.ParseIP(host); parsed != nil {
			ips = []net.IPAddr{{IP: parsed}}
		} else {
			ips, err = resolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, fmt.Errorf("resolve spindle host %q: %w", host, err)
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("resolve spindle host %q: no addresses returned", host)
			}
		}

		// Reject the connection if ANY resolved address is non-public so DNS
		// round-robin or rebinding cannot sneak a private IP past the check.
		for _, ipAddr := range ips {
			if !isPublicIP(ipAddr.IP) {
				return nil, fmt.Errorf("%w: host %q resolved to non-public address %s", ErrDestinationBlocked, host, ipAddr.IP.String())
			}
		}

		var lastErr error
		for _, ipAddr := range ips {
			target := net.JoinHostPort(ipAddr.IP.String(), port)
			conn, derr := dialer.DialContext(ctx, network, target)
			if derr == nil {
				return conn, nil
			}
			lastErr = derr
		}
		return nil, lastErr
	}
}

type limitBodyTransport struct {
	base     http.RoundTripper
	maxBytes int64
}

func (t *limitBodyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	// Do not wrap hijacked WebSocket upgrade streams; websocket.Conn enforces its
	// own per-message and stream read limits.
	if resp.StatusCode == http.StatusSwitchingProtocols {
		return resp, nil
	}
	resp.Body = &boundedReadCloser{
		rc:        resp.Body,
		remaining: t.maxBytes,
	}
	return resp, nil
}

type boundedReadCloser struct {
	rc        io.ReadCloser
	remaining int64
}

func (b *boundedReadCloser) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		var probe [1]byte
		n, err := b.rc.Read(probe[:])
		if n > 0 {
			return 0, ErrResponseTooLarge
		}
		if err != nil {
			return 0, err
		}
		return 0, io.EOF
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.rc.Read(p)
	b.remaining -= int64(n)
	return n, err
}

func (b *boundedReadCloser) Close() error {
	return b.rc.Close()
}
