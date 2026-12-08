package netpolicy

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// refBlockedRanges is an independent oracle for non-public addresses, written
// as inclusive first/last bounds straight from the IANA IPv4 and IPv6
// Special-Purpose Address Registries (plus multicast and deprecated ranges).
// It intentionally shares no data with the production prefix tables.
var refBlockedRanges = []struct{ first, last string }{
	// IPv4
	{"0.0.0.0", "0.255.255.255"},       // this network
	{"10.0.0.0", "10.255.255.255"},     // private
	{"100.64.0.0", "100.127.255.255"},  // shared / CGNAT
	{"127.0.0.0", "127.255.255.255"},   // loopback
	{"169.254.0.0", "169.254.255.255"}, // link local
	{"172.16.0.0", "172.31.255.255"},   // private
	{"192.0.0.0", "192.0.0.255"},       // IETF protocol assignments
	{"192.0.2.0", "192.0.2.255"},       // TEST-NET-1
	{"192.88.99.0", "192.88.99.255"},   // deprecated 6to4 relay anycast
	{"192.168.0.0", "192.168.255.255"}, // private
	{"198.18.0.0", "198.19.255.255"},   // benchmarking
	{"198.51.100.0", "198.51.100.255"}, // TEST-NET-2
	{"203.0.113.0", "203.0.113.255"},   // TEST-NET-3
	{"224.0.0.0", "255.255.255.255"},   // multicast, reserved, broadcast
	// IPv6 (IPv4-mapped addresses are unmapped and judged as IPv4)
	{"::", "::ffff:ffff"},                                    // unspecified, loopback, IPv4-compatible
	{"64:ff9b::", "64:ff9b::ffff:ffff"},                      // NAT64 well-known
	{"64:ff9b:1::", "64:ff9b:1:ffff:ffff:ffff:ffff:ffff"},    // NAT64 local-use
	{"100::", "100::ffff:ffff:ffff:ffff"},                    // discard-only
	{"100:0:0:1::", "100:0:0:1:ffff:ffff:ffff:ffff"},         // dummy prefix
	{"2001::", "2001:1ff:ffff:ffff:ffff:ffff:ffff:ffff"},     // IETF protocol assignments
	{"2001:db8::", "2001:db8:ffff:ffff:ffff:ffff:ffff:ffff"}, // documentation
	{"2002::", "2002:ffff:ffff:ffff:ffff:ffff:ffff:ffff"},    // 6to4
	{"3fff::", "3fff:fff:ffff:ffff:ffff:ffff:ffff:ffff"},     // documentation (RFC 9637)
	{"5f00::", "5f00:ffff:ffff:ffff:ffff:ffff:ffff:ffff"},    // SRv6 SIDs
	{"fc00::", "fdff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"},    // unique local
	{"fe80::", "febf:ffff:ffff:ffff:ffff:ffff:ffff:ffff"},    // link local
	{"fec0::", "feff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"},    // site local (deprecated)
	{"ff00::", "ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"},    // multicast
}

func refIsPublic(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	if addr.Is4In6() {
		addr = addr.Unmap()
	}
	for _, r := range refBlockedRanges {
		first, last := netip.MustParseAddr(r.first), netip.MustParseAddr(r.last)
		if first.Is4() != addr.Is4() {
			continue
		}
		if addr.Compare(first) >= 0 && addr.Compare(last) <= 0 {
			return false
		}
	}
	return true
}

func mapped(v4 netip.Addr) netip.Addr {
	return netip.AddrFrom16(v4.As16())
}

func nat64(prefix string, v4 netip.Addr) netip.Addr {
	b := netip.MustParseAddr(prefix).As16()
	a := v4.As4()
	copy(b[12:], a[:])
	return netip.AddrFrom16(b)
}

func TestIsPublicAddrRangeBoundaries(t *testing.T) {
	t.Parallel()
	check := func(addr netip.Addr) {
		t.Helper()
		if !addr.IsValid() {
			return
		}
		if got, want := IsPublicAddr(addr), refIsPublic(addr); got != want {
			t.Fatalf("IsPublicAddr(%s) = %v, want %v", addr, got, want)
		}
		if addr.Is4() {
			m := mapped(addr)
			if got, want := IsPublicAddr(m), refIsPublic(addr); got != want {
				t.Fatalf("IsPublicAddr(mapped %s) = %v, want %v", m, got, want)
			}
			for _, pfx := range []string{"64:ff9b::", "64:ff9b:1::"} {
				if n := nat64(pfx, addr); IsPublicAddr(n) {
					t.Fatalf("NAT64 embedding %s of %s must never be public", n, addr)
				}
			}
		}
	}
	for _, r := range refBlockedRanges {
		first, last := netip.MustParseAddr(r.first), netip.MustParseAddr(r.last)
		if IsPublicAddr(first) || IsPublicAddr(last) {
			t.Fatalf("range %s-%s boundary reported public", r.first, r.last)
		}
		for _, a := range []netip.Addr{first, last, first.Prev(), first.Next(), last.Prev(), last.Next()} {
			check(a)
		}
	}
	for _, s := range []string{
		"1.1.1.1", "8.8.8.8", "9.255.255.255", "11.0.0.0", "100.63.255.255", "100.128.0.0",
		"172.15.255.255", "172.32.0.0", "192.0.1.255", "192.88.98.255", "192.88.100.0", "223.255.255.255",
		"2606:4700:4700::1111", "2001:4860:4860::8888", "2001:200::1", "2003::1", "3fff:1000::1", "5eff::1",
	} {
		addr := netip.MustParseAddr(s)
		if !IsPublicAddr(addr) || !refIsPublic(addr) {
			t.Fatalf("expected %s to be public (prod=%v ref=%v)", s, IsPublicAddr(addr), refIsPublic(addr))
		}
	}
	if IsPublicAddr(netip.MustParseAddr("fe80::1%eth0")) || IsPublicAddr(netip.MustParseAddr("2606:4700::1%eth0")) {
		t.Fatal("zoned addresses must never be public")
	}
	if IsPublicAddr(netip.Addr{}) || IsPublicIP(nil) || IsPublicIP(net.IP{1, 2, 3}) {
		t.Fatal("invalid addresses must never be public")
	}
}

// genAddrIn draws an address inside the CIDR-aligned block [first, last] by
// randomizing exactly the bits that differ between the bounds.
func genAddrIn(t *rapid.T, first, last netip.Addr) netip.Addr {
	fb, lb := first.As16(), last.As16()
	var out [16]byte
	for i := range 16 {
		mask := fb[i] ^ lb[i]
		out[i] = fb[i] | (rapid.Byte().Draw(t, "host_byte") & mask)
	}
	addr := netip.AddrFrom16(out)
	if first.Is4() {
		addr = addr.Unmap()
	}
	return addr
}

func TestPropIsPublicAddrMatchesIANAOracle(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		var addr netip.Addr
		switch rapid.IntRange(0, 3).Draw(t, "mode") {
		case 0:
			r := rapid.SampledFrom(refBlockedRanges).Draw(t, "range")
			addr = genAddrIn(t, netip.MustParseAddr(r.first), netip.MustParseAddr(r.last))
		case 1:
			var b [4]byte
			binary.BigEndian.PutUint32(b[:], rapid.Uint32().Draw(t, "v4"))
			addr = netip.AddrFrom4(b)
		case 2:
			var b [16]byte
			binary.BigEndian.PutUint64(b[:8], rapid.Uint64().Draw(t, "hi"))
			binary.BigEndian.PutUint64(b[8:], rapid.Uint64().Draw(t, "lo"))
			addr = netip.AddrFrom16(b)
		case 3:
			var b [4]byte
			binary.BigEndian.PutUint32(b[:], rapid.Uint32().Draw(t, "v4m"))
			addr = mapped(netip.AddrFrom4(b))
		}
		want := refIsPublic(addr)
		if got := IsPublicAddr(addr); got != want {
			t.Fatalf("IsPublicAddr(%s) = %v, want %v", addr, got, want)
		}
		if got := IsPublicIP(net.IP(addr.AsSlice())); got != want {
			t.Fatalf("IsPublicIP(%s) = %v, want %v", addr, got, want)
		}
		if got := IsDisallowedHostname(addr.String()); got != !want {
			t.Fatalf("IsDisallowedHostname(%s) = %v, want %v", addr, got, !want)
		}
	})
}

func FuzzIsPublicAddr(f *testing.F) {
	f.Add([]byte{127, 0, 0, 1})
	f.Add([]byte{8, 8, 8, 8})
	f.Add(netip.MustParseAddr("::ffff:10.0.0.1").AsSlice())
	f.Add(netip.MustParseAddr("64:ff9b::8.8.8.8").AsSlice())
	f.Add(netip.MustParseAddr("3fff::1").AsSlice())
	f.Fuzz(func(t *testing.T, raw []byte) {
		addr, ok := netip.AddrFromSlice(raw)
		if !ok {
			if IsPublicIP(net.IP(raw)) {
				t.Fatalf("IsPublicIP accepted invalid slice %x", raw)
			}
			return
		}
		if got, want := IsPublicAddr(addr), refIsPublic(addr); got != want {
			t.Fatalf("IsPublicAddr(%s) = %v, want %v", addr, got, want)
		}
	})
}

type fakeResolver struct {
	mu      sync.Mutex
	calls   int
	results []net.IPAddr
}

func (r *fakeResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	return r.results, nil
}

func TestPropSafeDialContext(t *testing.T) {
	t.Parallel()

	// Any non-public resolved address (DNS rebinding / mixed answers) blocks the dial.
	rapid.Check(t, func(t *rapid.T) {
		pubCount := rapid.IntRange(0, 3).Draw(t, "pub_count")
		privIdx := rapid.IntRange(0, pubCount).Draw(t, "priv_idx")
		r := rapid.SampledFrom(refBlockedRanges).Draw(t, "priv_range")
		priv := genAddrIn(t, netip.MustParseAddr(r.first), netip.MustParseAddr(r.last))
		ips := make([]net.IPAddr, 0, pubCount+1)
		for i := range pubCount + 1 {
			if i == privIdx {
				ip := net.IP(priv.AsSlice())
				if priv.Is4() && rapid.Bool().Draw(t, "as_v4in6") {
					ip = ip.To16()
				}
				ips = append(ips, net.IPAddr{IP: ip})
			} else {
				ips = append(ips, net.IPAddr{IP: net.ParseIP("93.184.216.34")})
			}
		}
		res := &fakeResolver{results: ips}
		_, err := SafeDialContext(&net.Dialer{Timeout: 50 * time.Millisecond}, res)(context.Background(), "tcp", "pds.example.com:443")
		if !errors.Is(err, ErrDestinationBlocked) {
			t.Fatalf("mixed DNS answer %v should be blocked, got %v", ips, err)
		}
	})

	// Disallowed hostnames and literals are rejected before any DNS lookup.
	rapid.Check(t, func(t *rapid.T) {
		host := rapid.SampledFrom([]string{
			"localhost", "LOCALHOST.", "sub.localhost", "printer.local", "metadata.internal",
			"127.0.0.1", "169.254.169.254", "10.0.0.1", "::1", "fe80::1", "fe80::1%eth0",
			"::ffff:127.0.0.1", "64:ff9b::a00:1", "3fff::1", "",
		}).Draw(t, "host")
		res := &fakeResolver{results: []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}}
		_, err := SafeDialContext(&net.Dialer{Timeout: 50 * time.Millisecond}, res)(context.Background(), "tcp", net.JoinHostPort(host, "443"))
		if !errors.Is(err, ErrDestinationBlocked) || res.calls != 0 {
			t.Fatalf("host %q: err=%v resolverCalls=%d", host, err, res.calls)
		}
	})
}

func TestPropNewHTTPClientPolicy(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		allowPrivate := rapid.Bool().Draw(t, "allow_private")
		origTransport := &http.Transport{
			Proxy:          func(*http.Request) (*url.URL, error) { return url.Parse("http://127.0.0.1:8888") },
			DialTLSContext: func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("custom") },
		}
		base := &http.Client{
			Transport:     origTransport,
			Timeout:       time.Duration(rapid.IntRange(0, 60).Draw(t, "timeout_s")) * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return nil },
		}
		built := NewHTTPClient(base, allowPrivate)
		if built == base || built.Timeout != base.Timeout {
			t.Fatalf("NewHTTPClient must return a copy preserving Timeout")
		}
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://example.com", http.NoBody)
		if err != nil {
			t.Fatalf("NewRequestWithContext failed: %v", err)
		}
		if err := built.CheckRedirect(req, nil); !errors.Is(err, ErrDestinationBlocked) {
			t.Fatalf("redirects must be refused with ErrDestinationBlocked, got %v", err)
		}
		if base.CheckRedirect(req, nil) != nil || origTransport.Proxy == nil || origTransport.DialTLSContext == nil {
			t.Fatalf("NewHTTPClient mutated the caller's client or transport")
		}
		if allowPrivate {
			if built.Transport != origTransport {
				t.Fatalf("allowPrivate must keep the caller transport")
			}
			return
		}
		tr, ok := built.Transport.(*http.Transport)
		if !ok || tr == origTransport || tr.Proxy != nil || tr.DialTLSContext != nil ||
			tr.DialTLS != nil || //nolint:staticcheck // verify deprecated DialTLS hook is cleared
			tr.DialContext == nil {
			t.Fatalf("strict transport must be a clone with Proxy/DialTLS cleared and DialContext set: %+v", tr)
		}
	})
}

// TestNewHTTPClientBlocksLoopbackAndRedirects exercises the real transport:
// strict clients never reach a loopback server, and permissive clients still
// refuse redirects without contacting the target.
func TestNewHTTPClientBlocksLoopbackAndRedirects(t *testing.T) {
	t.Parallel()
	var targetHits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
	}))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirector.Close()

	strict := NewHTTPClient(nil, false)
	for _, u := range []string{target.URL, strings.Replace(target.URL, "127.0.0.1", "[::ffff:127.0.0.1]", 1), strings.Replace(target.URL, "127.0.0.1", "localhost", 1)} {
		req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodGet, u, http.NoBody)
		if reqErr != nil {
			t.Fatalf("NewRequestWithContext %s: %v", u, reqErr)
		}
		resp, err := strict.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, ErrDestinationBlocked) {
			t.Fatalf("strict GET %s: want ErrDestinationBlocked, got %v", u, err)
		}
	}
	permissive := NewHTTPClient(nil, true)
	req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodGet, redirector.URL, http.NoBody)
	if reqErr != nil {
		t.Fatalf("NewRequestWithContext %s: %v", redirector.URL, reqErr)
	}
	resp, err := permissive.Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrDestinationBlocked) {
		t.Fatalf("redirect: want ErrDestinationBlocked, got %v", err)
	}
	if n := targetHits.Load(); n != 0 {
		t.Fatalf("target server received %d requests", n)
	}
}

func TestPropCheckEndpoint(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		allow := rapid.Bool().Draw(t, "allow_insecure_loopback")
		kind := rapid.IntRange(0, 6).Draw(t, "kind")
		var raw string
		var wantOK bool
		switch kind {
		case 0:
			raw = "https://pds.example.com" + rapid.SampledFrom([]string{"", "/", ":8443"}).Draw(t, "suffix")
			wantOK = true
		case 1: // non-public literal or local name over https
			host := rapid.SampledFrom([]string{"127.0.0.1", "[::1]", "[::ffff:127.0.0.1]", "10.1.2.3", "[fd00::1]", "localhost", "knot.internal", "169.254.169.254", "[64:ff9b::a00:1]"}).Draw(t, "host")
			raw = "https://" + host + ":8443"
			wantOK = allow
		case 2: // http loopback
			raw = rapid.SampledFrom([]string{"http://127.0.0.1:9000", "http://[::1]:9000", "http://localhost:9000"}).Draw(t, "lo")
			wantOK = allow
		case 3: // http non-loopback
			raw = rapid.SampledFrom([]string{"http://pds.example.com", "http://10.0.0.1", "http://8.8.8.8"}).Draw(t, "http")
		case 4:
			raw = rapid.SampledFrom([]string{"ftp://pds.example.com", "wss://pds.example.com", "pds.example.com", "//pds.example.com"}).Draw(t, "scheme")
		case 5:
			raw = rapid.SampledFrom([]string{"https://u:p@pds.example.com", "https://pds.example.com?x=1", "https://pds.example.com?", "https://pds.example.com#f"}).Draw(t, "parts")
		case 6:
			raw = rapid.SampledFrom([]string{"", "https://", "https:///x"}).Draw(t, "empty")
		}
		got, err := CheckEndpoint(raw, allow)
		if wantOK != (err == nil) {
			t.Fatalf("CheckEndpoint(%q, %v) = %q, %v; wantOK=%v", raw, allow, got, err, wantOK)
		}
		if err == nil && strings.HasSuffix(got, "/") {
			t.Fatalf("CheckEndpoint(%q) kept trailing slash: %q", raw, got)
		}
		if (kind == 1 || kind == 3 || kind == 5) && err != nil && !errors.Is(err, ErrDestinationBlocked) {
			t.Fatalf("CheckEndpoint(%q) policy rejection must wrap ErrDestinationBlocked: %v", raw, err)
		}
	})
}

func FuzzCheckEndpoint(f *testing.F) {
	for _, s := range []string{"https://pds.example.com", "http://127.0.0.1:80", "https://[::ffff:10.0.0.1]", "https://x.local", "https://a@b", "https://[fe80::1%25eth0]"} {
		f.Add(s, false)
		f.Add(s, true)
	}
	f.Fuzz(func(t *testing.T, raw string, allow bool) {
		got, err := CheckEndpoint(raw, allow)
		if err != nil {
			return
		}
		u, perr := url.Parse(got)
		if perr != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Hostname() == "" {
			t.Fatalf("CheckEndpoint(%q, %v) returned unsafe URL %q", raw, allow, got)
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "https" && (!allow || scheme != "http" || !IsLoopbackHost(u.Hostname())) {
			t.Fatalf("CheckEndpoint(%q, %v) allowed scheme %q", raw, allow, scheme)
		}
		if !allow && IsDisallowedHostname(u.Hostname()) {
			t.Fatalf("CheckEndpoint(%q, false) allowed non-public host %q", raw, u.Hostname())
		}
	})
}
