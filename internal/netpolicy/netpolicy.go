// Package netpolicy enforces outbound destination policy for HTTP clients that
// connect to hosts chosen by untrusted data (DID documents, AppView metadata):
// HTTPS only, globally reachable IP addresses only, no proxies, and no
// redirects.
package netpolicy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// ErrDestinationBlocked indicates an outbound request targeted a non-public
// address, a disallowed hostname, an insecure scheme, or a redirect.
var ErrDestinationBlocked = errors.New("destination blocked by outbound network policy")

// nonPublicV4 lists IPv4 ranges that are not globally reachable unicast
// destinations. Sources: the IANA IPv4 Special-Purpose Address Registry
// (entries with Globally Reachable = False or N/A) plus multicast.
//
// 192.0.0.0/24 is blocked whole, including the globally reachable anycast
// entries 192.0.0.9/32 and 192.0.0.10/32, because no thimble peer lives there.
var nonPublicV4 = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),          // "This network" (RFC 791)
	netip.MustParsePrefix("10.0.0.0/8"),         // Private-Use (RFC 1918)
	netip.MustParsePrefix("100.64.0.0/10"),      // Shared Address Space (RFC 6598)
	netip.MustParsePrefix("127.0.0.0/8"),        // Loopback (RFC 1122)
	netip.MustParsePrefix("169.254.0.0/16"),     // Link Local (RFC 3927)
	netip.MustParsePrefix("172.16.0.0/12"),      // Private-Use (RFC 1918)
	netip.MustParsePrefix("192.0.0.0/24"),       // IETF Protocol Assignments (RFC 6890)
	netip.MustParsePrefix("192.0.2.0/24"),       // Documentation TEST-NET-1 (RFC 5737)
	netip.MustParsePrefix("192.88.99.0/24"),     // Deprecated 6to4 Relay Anycast (RFC 7526)
	netip.MustParsePrefix("192.168.0.0/16"),     // Private-Use (RFC 1918)
	netip.MustParsePrefix("198.18.0.0/15"),      // Benchmarking (RFC 2544)
	netip.MustParsePrefix("198.51.100.0/24"),    // Documentation TEST-NET-2 (RFC 5737)
	netip.MustParsePrefix("203.0.113.0/24"),     // Documentation TEST-NET-3 (RFC 5737)
	netip.MustParsePrefix("224.0.0.0/4"),        // Multicast (RFC 5771)
	netip.MustParsePrefix("240.0.0.0/4"),        // Reserved (RFC 1112)
	netip.MustParsePrefix("255.255.255.255/32"), // Limited Broadcast (RFC 919), inside 240.0.0.0/4
}

// nonPublicV6 lists IPv6 ranges that are not globally reachable unicast
// destinations. Sources: the IANA IPv6 Special-Purpose Address Registry
// (entries with Globally Reachable = False or N/A), deprecated ranges, and
// multicast.
//
// Both NAT64 prefixes are blocked whole because their embedded IPv4 address
// may be private. 2001::/23 is blocked whole, including its globally reachable
// anycast sub-allocations, because no thimble peer lives there.
var nonPublicV6 = []netip.Prefix{
	netip.MustParsePrefix("::/96"),          // Unspecified, loopback, and deprecated IPv4-compatible (RFC 4291)
	netip.MustParsePrefix("::ffff:0:0/96"),  // IPv4-mapped (RFC 4291); unmapped and re-checked as IPv4 first
	netip.MustParsePrefix("64:ff9b::/96"),   // IPv4-IPv6 Translation (RFC 6052)
	netip.MustParsePrefix("64:ff9b:1::/48"), // IPv4-IPv6 Local-Use Translation (RFC 8215)
	netip.MustParsePrefix("100::/64"),       // Discard-Only (RFC 6666)
	netip.MustParsePrefix("100:0:0:1::/64"), // Dummy IPv6 Prefix (RFC 9780)
	netip.MustParsePrefix("2001::/23"),      // IETF Protocol Assignments incl. Teredo 2001::/32 (RFC 2928, RFC 4380)
	netip.MustParsePrefix("2001:db8::/32"),  // Documentation (RFC 3849)
	netip.MustParsePrefix("2002::/16"),      // 6to4 (RFC 3056)
	netip.MustParsePrefix("3fff::/20"),      // Documentation (RFC 9637)
	netip.MustParsePrefix("5f00::/16"),      // Segment Routing SIDs (RFC 9602)
	netip.MustParsePrefix("fc00::/7"),       // Unique-Local (RFC 4193)
	netip.MustParsePrefix("fe80::/10"),      // Link-Local Unicast (RFC 4291)
	netip.MustParsePrefix("fec0::/10"),      // Deprecated Site-Local (RFC 3879)
	netip.MustParsePrefix("ff00::/8"),       // Multicast (RFC 4291)
}

// IsPublicAddr reports whether addr is a globally reachable unicast address.
// Zoned addresses are never public; IPv4-mapped IPv6 addresses are judged by
// their embedded IPv4 address.
func IsPublicAddr(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	table := nonPublicV6
	if addr.Is4() {
		table = nonPublicV4
	}
	for _, prefix := range table {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

// IsPublicIP reports whether ip is a globally reachable unicast address.
func IsPublicIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	return IsPublicAddr(addr)
}

// IsDisallowedHostname reports whether host is empty, a local-only name
// (localhost, *.localhost, *.local, *.internal), or a literal non-public IP.
func IsDisallowedHostname(host string) bool {
	lower := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if lower == "" || lower == "localhost" || strings.HasSuffix(lower, ".localhost") || strings.HasSuffix(lower, ".local") || strings.HasSuffix(lower, ".internal") {
		return true
	}
	if addr, err := netip.ParseAddr(lower); err == nil {
		return !IsPublicAddr(addr)
	}
	return false
}

// RefuseRedirect is an http.Client CheckRedirect hook that refuses every
// redirect with an error wrapping ErrDestinationBlocked, so credentials and
// request bodies are never forwarded to a second host.
func RefuseRedirect(req *http.Request, _ []*http.Request) error {
	target := ""
	if req != nil && req.URL != nil {
		target = " to " + req.URL.Redacted()
	}
	return fmt.Errorf("%w: HTTP redirect%s refused", ErrDestinationBlocked, target)
}

// Resolver resolves hostnames to IP addresses. *net.Resolver implements it.
type Resolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

// SafeDialContext returns a DialContext that resolves the target host and
// refuses to connect unless every resolved address is public. It dials the
// vetted IP literals directly so DNS rebinding cannot swap in a private
// address between the check and the connection.
func SafeDialContext(dialer *net.Dialer, resolver Resolver) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid dial address %q: %w", addr, err)
		}
		if IsDisallowedHostname(host) {
			return nil, fmt.Errorf("%w: %q is not a public host", ErrDestinationBlocked, host)
		}
		var ips []net.IPAddr
		if parsed := net.ParseIP(host); parsed != nil {
			ips = []net.IPAddr{{IP: parsed}}
		} else {
			ips, err = resolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, fmt.Errorf("resolve host %q: %w", host, err)
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("resolve host %q: no addresses returned", host)
			}
		}

		// Reject the connection if ANY resolved address is non-public so DNS
		// round-robin or rebinding cannot sneak a private IP past the check.
		for _, ipAddr := range ips {
			if ipAddr.Zone != "" || !IsPublicIP(ipAddr.IP) {
				return nil, fmt.Errorf("%w: host %q resolved to non-public address %s", ErrDestinationBlocked, host, ipAddr.String())
			}
		}

		var lastErr error
		for _, ipAddr := range ips {
			conn, derr := dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
			if derr == nil {
				return conn, nil
			}
			lastErr = derr
		}
		return nil, lastErr
	}
}

// NewHTTPClient returns a shallow copy of base (or a 30-second-timeout client
// when base is nil) that refuses redirects. Unless allowPrivate is set, the
// copy also dials only public addresses through SafeDialContext with proxies
// and custom TLS dialers cleared. base is never mutated.
//
// allowPrivate exists for tests and local development against loopback
// fakes; production callers must leave it false for untrusted destinations.
func NewHTTPClient(base *http.Client, allowPrivate bool) *http.Client {
	var client http.Client
	if base != nil {
		client = *base
	} else {
		client = http.Client{Timeout: 30 * time.Second}
	}
	client.CheckRedirect = RefuseRedirect
	if allowPrivate {
		return &client
	}

	var tr *http.Transport
	if existing, ok := client.Transport.(*http.Transport); ok && existing != nil {
		tr = existing.Clone()
	} else if def, ok := http.DefaultTransport.(*http.Transport); ok && def != nil {
		tr = def.Clone()
	} else {
		tr = &http.Transport{}
	}
	dialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	tr.DialContext = SafeDialContext(dialer, net.DefaultResolver)
	tr.Proxy = nil
	tr.DialTLSContext = nil
	tr.DialTLS = nil //nolint:staticcheck // clear deprecated hook so it cannot bypass DialContext
	client.Transport = tr
	return &client
}

// CheckEndpoint validates an absolute endpoint URL taken from untrusted data
// (such as a DID document service entry) and returns it without a trailing
// slash. It requires https, rejects credentials, queries, and fragments, and
// rejects local-only hostnames and non-public IP literals with
// ErrDestinationBlocked. When allowInsecureLoopback is set (tests and local
// development only), private hosts are accepted and http is accepted for
// loopback hosts.
func CheckEndpoint(raw string, allowInsecureLoopback bool) (string, error) {
	trimmed := strings.TrimSpace(raw)
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("parse endpoint %q: %w", raw, err)
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return "", fmt.Errorf("%w: endpoint %q must not contain credentials, query, or fragment", ErrDestinationBlocked, raw)
	}
	if parsed.Host == "" || parsed.Hostname() == "" {
		return "", fmt.Errorf("endpoint %q is missing hostname", raw)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
	case "http":
		if !allowInsecureLoopback || !IsLoopbackHost(parsed.Hostname()) {
			return "", fmt.Errorf("%w: endpoint %q must use https", ErrDestinationBlocked, raw)
		}
	default:
		return "", fmt.Errorf("%w: endpoint %q must use https, got %q", ErrDestinationBlocked, raw, parsed.Scheme)
	}
	if !allowInsecureLoopback && IsDisallowedHostname(parsed.Hostname()) {
		return "", fmt.Errorf("%w: endpoint host %q is not a public host", ErrDestinationBlocked, parsed.Hostname())
	}
	return strings.TrimRight(parsed.String(), "/"), nil
}

// IsLoopbackHost reports whether host is "localhost" or a loopback IP literal.
func IsLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Unmap().IsLoopback()
}
