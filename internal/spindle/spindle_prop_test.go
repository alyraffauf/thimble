package spindle

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"pgregory.net/rapid"
)

// --- Independent minimal RFC 8949 CBOR encoder (zero shared code with spindle/cbor.go) ---

func cborEncodeHead(major byte, n uint64) []byte {
	mt := major << 5
	switch {
	case n < 24:
		return []byte{mt | byte(n)}
	case n <= 0xff:
		return []byte{mt | 24, byte(n)}
	case n <= 0xffff:
		var b [3]byte
		b[0] = mt | 25
		binary.BigEndian.PutUint16(b[1:], uint16(n))
		return b[:]
	case n <= 0xffffffff:
		var b [5]byte
		b[0] = mt | 26
		binary.BigEndian.PutUint32(b[1:], uint32(n))
		return b[:]
	default:
		var b [9]byte
		b[0] = mt | 27
		binary.BigEndian.PutUint64(b[1:], n)
		return b[:]
	}
}

func cborEncodeInt(v int64) []byte {
	if v >= 0 {
		return cborEncodeHead(0, uint64(v))
	}
	return cborEncodeHead(1, uint64(-1-v))
}

func cborEncodeText(s string) []byte {
	out := cborEncodeHead(3, uint64(len(s)))
	return append(out, s...)
}

type cborKV struct {
	k string
	v []byte
}

func cborEncodeMap(entries ...cborKV) []byte {
	out := cborEncodeHead(5, uint64(len(entries)))
	for _, e := range entries {
		out = append(out, cborEncodeText(e.k)...)
		out = append(out, e.v...)
	}
	return out
}

func cborEncodeIndefMap(entries ...cborKV) []byte {
	out := []byte{0xbf}
	for _, e := range entries {
		out = append(out, cborEncodeText(e.k)...)
		out = append(out, e.v...)
	}
	return append(out, 0xff)
}

func encodeHeader(op int64, typ string) []byte {
	if typ == "" {
		return cborEncodeMap(cborKV{"op", cborEncodeInt(op)})
	}
	return cborEncodeMap(
		cborKV{"op", cborEncodeInt(op)},
		cborKV{"t", cborEncodeText(typ)},
	)
}

func encodeControlFrame(ctrl PipelineLogControl) []byte {
	kvs := []cborKV{
		{"kind", cborEncodeText(ctrl.Kind)},
		{"step", cborEncodeInt(ctrl.Step)},
		{"time", cborEncodeText(ctrl.Time)},
		{"content", cborEncodeText(ctrl.Content)},
		{"workflow", cborEncodeText(ctrl.Workflow)},
	}
	if ctrl.Outcome != "" {
		kvs = append(kvs, cborKV{"outcome", cborEncodeText(ctrl.Outcome)})
	}
	if ctrl.Status != "" {
		kvs = append(kvs, cborKV{"status", cborEncodeText(ctrl.Status)})
	}
	if ctrl.Command != nil {
		kvs = append(kvs, cborKV{"command", cborEncodeText(*ctrl.Command)})
	}
	return append(encodeHeader(1, "#control"), cborEncodeMap(kvs...)...)
}

func encodeDataFrame(d PipelineLogData) []byte {
	body := cborEncodeMap(
		cborKV{"step", cborEncodeInt(d.Step)},
		cborKV{"time", cborEncodeText(d.Time)},
		cborKV{"stream", cborEncodeText(d.Stream)},
		cborKV{"content", cborEncodeText(d.Content)},
		cborKV{"workflow", cborEncodeText(d.Workflow)},
	)
	return append(encodeHeader(1, "#data"), body...)
}

func encodeErrorFrame(errName, msg string) []byte {
	var kvs []cborKV
	if errName != "" {
		kvs = append(kvs, cborKV{"error", cborEncodeText(errName)})
	}
	if msg != "" {
		kvs = append(kvs, cborKV{"message", cborEncodeText(msg)})
	}
	return append(encodeHeader(-1, ""), cborEncodeMap(kvs...)...)
}

func encodeUnknownFrame(tName string, kvs ...cborKV) []byte {
	return append(encodeHeader(1, tName), cborEncodeMap(kvs...)...)
}

func genControlEvent(t *rapid.T) PipelineLogControl {
	var cmd *string
	switch rapid.IntRange(0, 2).Draw(t, "cmd_kind") {
	case 0:
		cmd = nil
	case 1:
		s := ""
		cmd = &s
	case 2:
		s := rapid.StringN(1, 40, -1).Draw(t, "cmd")
		cmd = &s
	}
	return PipelineLogControl{
		Outcome:  rapid.SampledFrom([]string{"", "success", "failure", "skipped"}).Draw(t, "outcome"),
		Kind:     rapid.SampledFrom([]string{"start", "end", "step_start", "step_end"}).Draw(t, "kind"),
		Step:     rapid.Int64Range(-10, 1000).Draw(t, "step"),
		Time:     rapid.SampledFrom([]string{"", "2026-01-02T03:04:05Z", "2026-12-06T12:00:00Z"}).Draw(t, "time"),
		Status:   rapid.SampledFrom([]string{"", "running", "ok", "error"}).Draw(t, "status"),
		Content:  rapid.StringN(0, 64, -1).Draw(t, "content"),
		Workflow: rapid.SampledFrom([]string{"ci", "lint", "test", "build"}).Draw(t, "wf"),
		Command:  cmd,
	}
}

func genDataEvent(t *rapid.T) PipelineLogData {
	return PipelineLogData{
		Step:     rapid.Int64Range(0, 1000).Draw(t, "d_step"),
		Time:     rapid.SampledFrom([]string{"", "2026-01-02T03:04:05Z"}).Draw(t, "d_time"),
		Stream:   rapid.SampledFrom([]string{"stdout", "stderr"}).Draw(t, "stream"),
		Content:  rapid.StringN(0, 80, -1).Draw(t, "d_content"),
		Workflow: rapid.SampledFrom([]string{"ci", "lint", "test", "build"}).Draw(t, "d_wf"),
	}
}

// --- CBOR differential & mutation property suite ---

func TestPropDecodeLogEventRoundTripAndMutations(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		kind := rapid.IntRange(0, 3).Draw(t, "frame_kind")
		var validFrame []byte

		switch kind {
		case 0: // #control
			ctrl := genControlEvent(t)
			validFrame = encodeControlFrame(ctrl)

			ev, err := DecodeLogEvent(validFrame)
			if err != nil {
				t.Fatalf("DecodeLogEvent(#control) failed: %v", err)
			}
			want := ctrl
			if want.Command != nil && *want.Command == "" {
				want.Command = nil
			}
			if ev == nil || ev.Type != "control" || ev.Data != nil || ev.Control == nil {
				t.Fatalf("unexpected decoded control event: %+v", ev)
			}
			if !reflect.DeepEqual(*ev.Control, want) {
				t.Fatalf("control round-trip mismatch:\n got: %+v\nwant: %+v", *ev.Control, want)
			}

		case 1: // #data
			d := genDataEvent(t)
			validFrame = encodeDataFrame(d)

			ev, err := DecodeLogEvent(validFrame)
			if err != nil {
				t.Fatalf("DecodeLogEvent(#data) failed: %v", err)
			}
			if ev == nil || ev.Type != "data" || ev.Control != nil || ev.Data == nil {
				t.Fatalf("unexpected decoded data event: %+v", ev)
			}
			if !reflect.DeepEqual(*ev.Data, d) {
				t.Fatalf("data round-trip mismatch:\n got: %+v\nwant: %+v", *ev.Data, d)
			}

		case 2: // unknown op=1 type -> (nil, nil)
			tName := rapid.SampledFrom([]string{"#heartbeat", "#meta", "#status", ""}).Draw(t, "unk_t")
			val := rapid.StringN(0, 20, -1).Draw(t, "unk_v")
			validFrame = encodeUnknownFrame(tName, cborKV{"k", cborEncodeText(val)})

			ev, err := DecodeLogEvent(validFrame)
			if err != nil || ev != nil {
				t.Fatalf("unknown op=1 frame want (nil, nil), got (%+v, %v)", ev, err)
			}

		case 3: // op=-1 error frame -> error mentioning error name & message
			errName := rapid.SampledFrom([]string{"", "FutureCursor", "PipelineNotFound", "Internal"}).Draw(t, "err_name")
			errMsg := rapid.StringN(0, 32, -1).Draw(t, "err_msg")
			validFrame = encodeErrorFrame(errName, errMsg)

			ev, err := DecodeLogEvent(validFrame)
			if err == nil || ev != nil {
				t.Fatalf("op=-1 error frame want (nil, err), got (%+v, %v)", ev, err)
			}
			wantName := errName
			if wantName == "" {
				wantName = "StreamError"
			}
			if !strings.Contains(err.Error(), wantName) {
				t.Fatalf("op=-1 error %q missing expected name %q", err.Error(), wantName)
			}
			if errMsg != "" && !strings.Contains(err.Error(), errMsg) {
				t.Fatalf("op=-1 error %q missing expected message %q", err.Error(), errMsg)
			}
		}

		// Truncation at any strict prefix must be cleanly rejected and never panic.
		if len(validFrame) > 1 {
			cut := rapid.IntRange(0, len(validFrame)-1).Draw(t, "cut")
			if ev, err := DecodeLogEvent(validFrame[:cut]); err == nil {
				t.Fatalf("truncated frame (cut=%d/%d, kind=%d) unexpectedly succeeded: %+v", cut, len(validFrame), kind, ev)
			}
		}

		// Appending trailing garbage bytes must be cleanly rejected (including unknown op=1 types).
		trailing := rapid.SliceOfN(rapid.Byte(), 1, 8).Draw(t, "trailing")
		withTrailing := append(append([]byte(nil), validFrame...), trailing...)
		if ev, err := DecodeLogEvent(withTrailing); err == nil {
			t.Fatalf("frame with trailing bytes (kind=%d) unexpectedly succeeded: %+v", kind, ev)
		}
	})
}

func TestPropDecodeLogEventRejectionInvariants(t *testing.T) {
	t.Parallel()

	// Oversized frame must be rejected cleanly without decoding.
	oversized := make([]byte, maxPipelineLogMessageBytes+1)
	oversized[0] = 0xa0 // empty map
	if _, err := DecodeLogEvent(oversized); err == nil {
		t.Fatalf("oversized frame (%d bytes) should be rejected", len(oversized))
	}

	// Empty frame must be rejected.
	if _, err := DecodeLogEvent(nil); err == nil {
		t.Fatalf("empty frame should be rejected")
	}

	rapid.Check(t, func(t *rapid.T) {
		badKind := rapid.IntRange(0, 7).Draw(t, "bad_kind")
		var frame []byte
		switch badKind {
		case 0: // Non-map header (major types 0,1,2,3,4,6,7)
			mt := rapid.SampledFrom([]byte{0, 1, 2, 3, 4, 6, 7}).Draw(t, "hdr_mt")
			frame = append(cborEncodeHead(mt, 0), cborEncodeMap()...)
		case 1: // Non-map body
			mt := rapid.SampledFrom([]byte{0, 1, 2, 3, 4, 6, 7}).Draw(t, "body_mt")
			frame = append(encodeHeader(1, "#data"), cborEncodeHead(mt, 0)...)
		case 2: // Indefinite-length header map
			hdr := cborEncodeIndefMap(cborKV{"op", cborEncodeInt(1)}, cborKV{"t", cborEncodeText("#data")})
			frame = append(hdr, cborEncodeMap()...)
		case 3: // Indefinite-length body map
			body := cborEncodeIndefMap(cborKV{"content", cborEncodeText("hi")})
			tName := rapid.SampledFrom([]string{"#data", "#control", "#unknown"}).Draw(t, "indef_t")
			frame = append(encodeHeader(1, tName), body...)
		case 4: // Missing op field
			hdr := cborEncodeMap(cborKV{"t", cborEncodeText("#data")})
			frame = append(hdr, cborEncodeMap()...)
		case 5: // Unsupported op value
			op := rapid.Int64Range(-100, 100).Filter(func(v int64) bool { return v != 1 && v != -1 }).Draw(t, "bad_op")
			frame = append(encodeHeader(op, "#data"), cborEncodeMap()...)
		case 6: // Deeply nested body exceeding maxCBORNestedLevels (8)
			depth := rapid.IntRange(maxCBORNestedLevels+2, maxCBORNestedLevels+8).Draw(t, "depth")
			nested := cborEncodeInt(1)
			for range depth {
				nested = append(cborEncodeHead(4, 1), nested...)
			}
			body := cborEncodeMap(cborKV{"deep", nested})
			tName := rapid.SampledFrom([]string{"#data", "#control", "#unknown"}).Draw(t, "deep_t")
			frame = append(encodeHeader(1, tName), body...)
		case 7: // Map exceeding maxCBORMapEntries (256)
			n := rapid.IntRange(maxCBORMapEntries+1, maxCBORMapEntries+20).Draw(t, "wide_n")
			kvs := make([]cborKV, n)
			for i := range n {
				kvs[i] = cborKV{fmt.Sprintf("k%d", i), cborEncodeInt(int64(i))}
			}
			tName := rapid.SampledFrom([]string{"#data", "#control", "#unknown"}).Draw(t, "wide_t")
			frame = append(encodeHeader(1, tName), cborEncodeMap(kvs...)...)
		}

		if ev, err := DecodeLogEvent(frame); err == nil {
			t.Fatalf("badKind=%d frame unexpectedly decoded: %+v", badKind, ev)
		}
	})

	// Arbitrary random byte streams must never panic.
	rapid.Check(t, func(t *rapid.T) {
		raw := rapid.SliceOfN(rapid.Byte(), 0, 256).Draw(t, "fuzz_bytes")
		_, _ = DecodeLogEvent(raw)
	})
}

func FuzzDecodeSpindleCBOR(f *testing.F) {
	cmd := "go test ./..."
	emptyCmd := ""
	f.Add(encodeControlFrame(PipelineLogControl{Kind: "start", Step: 1, Workflow: "ci", Command: &cmd}))
	f.Add(encodeControlFrame(PipelineLogControl{Kind: "end", Step: 1, Workflow: "ci", Command: &emptyCmd}))
	f.Add(encodeDataFrame(PipelineLogData{Step: 1, Stream: "stdout", Content: "ok\n", Workflow: "ci"}))
	f.Add(encodeErrorFrame("StreamError", "pipeline vanished"))
	f.Add(encodeUnknownFrame("#ping", cborKV{"seq", cborEncodeInt(1)}))
	f.Add([]byte{})
	f.Add([]byte{0xbf, 0xff, 0xa0})
	f.Add([]byte{0xa0})

	f.Fuzz(func(t *testing.T, data []byte) {
		ev, err := DecodeLogEvent(data)
		if err != nil {
			if ev != nil {
				t.Fatalf("DecodeLogEvent returned both event %+v and error %v", ev, err)
			}
			return
		}
		if ev == nil {
			return // unknown well-formed op=1 frame
		}
		switch ev.Type {
		case "control":
			if ev.Control == nil || ev.Data != nil {
				t.Fatalf("control event invariant violated: %+v", ev)
			}
			if ev.Control.Command != nil && *ev.Control.Command == "" {
				t.Fatalf("control event preserved empty Command pointer")
			}
		case "data":
			if ev.Data == nil || ev.Control != nil {
				t.Fatalf("data event invariant violated: %+v", ev)
			}
		default:
			t.Fatalf("unexpected decoded event type %q", ev.Type)
		}
	})
}

// --- Independent IP / CIDR / host policy reference model ---

var refNonPublicV4 = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

var refNonPublicV6 = []netip.Prefix{
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("ff00::/8"),
}

func refIsPublicAddr(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	if addr.Is4In6() {
		addr = addr.Unmap()
	}
	if addr.Is4() {
		for _, p := range refNonPublicV4 {
			if p.Contains(addr) {
				return false
			}
		}
		return true
	}
	for _, p := range refNonPublicV6 {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}

func genAddrInPrefix(t *rapid.T, p netip.Prefix) netip.Addr {
	base := p.Addr()
	bits := p.Bits()
	if base.Is4() {
		b := base.As4()
		raw := binary.BigEndian.Uint32(b[:])
		var hostMask uint32
		if bits < 32 {
			hostMask = (uint32(1) << (32 - bits)) - 1
		}
		rnd := rapid.Uint32().Draw(t, "v4_host")
		val := (raw &^ hostMask) | (rnd & hostMask)
		var out [4]byte
		binary.BigEndian.PutUint32(out[:], val)
		return netip.AddrFrom4(out)
	}
	b := base.As16()
	hi := binary.BigEndian.Uint64(b[:8])
	lo := binary.BigEndian.Uint64(b[8:])
	rHi := rapid.Uint64().Draw(t, "v6_hi")
	rLo := rapid.Uint64().Draw(t, "v6_lo")
	switch {
	case bits == 0:
		hi, lo = rHi, rLo
	case bits < 64:
		mask := (uint64(1) << (64 - bits)) - 1
		hi = (hi &^ mask) | (rHi & mask)
		lo = rLo
	case bits == 64:
		lo = rLo
	case bits < 128:
		mask := (uint64(1) << (128 - bits)) - 1
		lo = (lo &^ mask) | (rLo & mask)
	}
	var out [16]byte
	binary.BigEndian.PutUint64(out[:8], hi)
	binary.BigEndian.PutUint64(out[8:], lo)
	return netip.AddrFrom16(out)
}

func TestPropPolicyIPClassification(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		mode := rapid.IntRange(0, 5).Draw(t, "ip_mode")
		var addr netip.Addr
		var asMapped bool

		switch mode {
		case 0: // Non-public IPv4 prefix
			p := rapid.SampledFrom(refNonPublicV4).Draw(t, "np_v4")
			addr = genAddrInPrefix(t, p)
			asMapped = rapid.Bool().Draw(t, "mapped")
		case 1: // Random IPv4 (covers public + all special ranges)
			var b [4]byte
			binary.BigEndian.PutUint32(b[:], rapid.Uint32().Draw(t, "any_v4"))
			addr = netip.AddrFrom4(b)
			asMapped = rapid.Bool().Draw(t, "mapped_any")
		case 2: // Non-public IPv6 prefix
			p := rapid.SampledFrom(refNonPublicV6).Draw(t, "np_v6")
			addr = genAddrInPrefix(t, p)
		case 3: // Random IPv6
			var b [16]byte
			binary.BigEndian.PutUint64(b[:8], rapid.Uint64().Draw(t, "any_v6_hi"))
			binary.BigEndian.PutUint64(b[8:], rapid.Uint64().Draw(t, "any_v6_lo"))
			addr = netip.AddrFrom16(b)
		case 4: // Known public IPv4/IPv6
			addr = netip.MustParseAddr(rapid.SampledFrom([]string{
				"1.1.1.1", "8.8.8.8", "93.184.216.34", "172.32.0.1", "100.128.0.1", "192.169.0.1",
				"2606:4700:4700::1111", "2001:4860:4860::8888", "2600::1",
			}).Draw(t, "pub_ip"))
			asMapped = addr.Is4() && rapid.Bool().Draw(t, "mapped_pub")
		case 5: // IPv4-mapped IPv6 explicitly constructed from IPv4
			p := rapid.SampledFrom(refNonPublicV4).Draw(t, "mapped_np_v4")
			addr = genAddrInPrefix(t, p)
			asMapped = true
		}

		var ip net.IP
		if asMapped && addr.Is4() {
			v4 := addr.As4()
			ip = net.IPv4(v4[0], v4[1], v4[2], v4[3]) // 16-byte ::ffff:a.b.c.d
		} else {
			ip = net.IP(addr.AsSlice())
		}

		got := isPublicIP(ip)
		want := refIsPublicAddr(addr)
		if got != want {
			t.Fatalf("isPublicIP(%s, len=%d) = %v, want %v", addr.String(), len(ip), got, want)
		}

		// Hostname policy agreement for literal IPs (including IPv4-mapped IPv6).
		hostStr := addr.String()
		if asMapped && addr.Is4() {
			hostStr = "::ffff:" + addr.String()
		}
		if gotDisallowed := isDisallowedHostname(hostStr); gotDisallowed != !want {
			t.Fatalf("isDisallowedHostname(%q) = %v, want %v", hostStr, gotDisallowed, !want)
		}
	})

	// Zoned IPv6 literals (link-local and loopback with RFC 6874 zone) must always be disallowed.
	for _, zoned := range []string{
		"https://[fe80::1%25eth0]",
		"https://[::1%25lo]",
		"https://[fe80::1%25lo0]:8443",
		"https://[2606:4700:4700::1111%25eth0]",
	} {
		if _, err := normalizeSpindleHost(zoned, false); !errors.Is(err, ErrDestinationBlocked) {
			t.Fatalf("normalizeSpindleHost(%q, false) want ErrDestinationBlocked, got %v", zoned, err)
		}
	}
	// Bare scheme-only URLs must always be rejected.
	for _, bare := range []string{"https://", "http://", "https:///", "http:///"} {
		for _, allow := range []bool{false, true} {
			if got, err := normalizeSpindleHost(bare, allow); err == nil {
				t.Fatalf("normalizeSpindleHost(%q, %v) expected error, got %q", bare, allow, got)
			}
		}
	}
}

type fakeResolver struct {
	mu      sync.Mutex
	calls   int
	results []net.IPAddr
	err     error
}

func (r *fakeResolver) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	return r.results, r.err
}

func TestPropPolicyTransportAndSafeDial(t *testing.T) {
	t.Parallel()

	// Strict transport invariant: Proxy == nil, DialTLS == nil, DialTLSContext == nil, redirects blocked, caller untouched.
	rapid.Check(t, func(t *rapid.T) {
		origProxy := func(*http.Request) (*url.URL, error) {
			return url.Parse("http://127.0.0.1:8888")
		}
		origDialTLS := func(network, addr string) (net.Conn, error) {
			return nil, errors.New("custom dialTLS")
		}
		origDialTLSCtx := func(ctx context.Context, network, addr string) (net.Conn, error) {
			return nil, errors.New("custom dialTLSContext")
		}
		origTransport := &http.Transport{
			Proxy:          origProxy,
			DialTLS:        origDialTLS,
			DialTLSContext: origDialTLSCtx,
		}
		customClient := &http.Client{
			Transport: origTransport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return nil // caller tried to allow redirects
			},
		}

		built := buildHTTPClient(Options{
			HTTPClient:               customClient,
			AllowPrivateDestinations: false,
			MaxResponseBytes:         rapid.Int64Range(0, 1<<20).Draw(t, "max_bytes"),
		})

		lbt, ok := built.Transport.(*limitBodyTransport)
		if !ok {
			t.Fatalf("expected *limitBodyTransport, got %T", built.Transport)
		}
		tr, ok := lbt.base.(*http.Transport)
		if !ok {
			t.Fatalf("expected wrapped *http.Transport, got %T", lbt.base)
		}
		if tr.Proxy != nil {
			t.Fatalf("strict transport must have Proxy == nil")
		}
		if tr.DialTLS != nil {
			t.Fatalf("strict transport must have DialTLS == nil")
		}
		if tr.DialTLSContext != nil {
			t.Fatalf("strict transport must have DialTLSContext == nil")
		}
		if tr.DialContext == nil {
			t.Fatalf("strict transport must have DialContext != nil")
		}
		// Original transport must not be mutated.
		if origTransport.Proxy == nil || origTransport.DialTLS == nil || origTransport.DialTLSContext == nil {
			t.Fatalf("buildHTTPClient mutated caller's http.Transport")
		}
		// Redirects must be blocked with ErrDestinationBlocked.
		req, _ := http.NewRequest(http.MethodGet, "https://example.com", nil)
		if err := built.CheckRedirect(req, nil); !errors.Is(err, ErrDestinationBlocked) {
			t.Fatalf("CheckRedirect want ErrDestinationBlocked, got %v", err)
		}
	})

	// safeDialContext invariant: if ANY resolved IP is non-public (DNS rebinding / mixed A+AAAA), reject before dialing.
	rapid.Check(t, func(t *rapid.T) {
		pubCount := rapid.IntRange(0, 3).Draw(t, "pub_count")
		privIdx := rapid.IntRange(0, pubCount).Draw(t, "priv_idx")
		privPrefix := rapid.SampledFrom(refNonPublicV4).Draw(t, "priv_pref")
		privAddr := genAddrInPrefix(t, privPrefix)

		ips := make([]net.IPAddr, 0, pubCount+1)
		for i := range pubCount + 1 {
			if i == privIdx {
				if rapid.Bool().Draw(t, "use_v4in6") {
					v4 := privAddr.As4()
					ips = append(ips, net.IPAddr{IP: net.IPv4(v4[0], v4[1], v4[2], v4[3])})
				} else {
					ips = append(ips, net.IPAddr{IP: net.IP(privAddr.AsSlice())})
				}
			} else {
				ips = append(ips, net.IPAddr{IP: net.ParseIP("93.184.216.34")})
			}
		}

		res := &fakeResolver{results: ips}
		dialFn := safeDialContext(&net.Dialer{Timeout: 50 * time.Millisecond}, res)
		_, err := dialFn(context.Background(), "tcp", "spindle.example.com:443")
		if !errors.Is(err, ErrDestinationBlocked) {
			t.Fatalf("mixed DNS result %v should return ErrDestinationBlocked, got %v", ips, err)
		}
	})

	// Disallowed hostnames are rejected BEFORE calling resolver.
	rapid.Check(t, func(t *rapid.T) {
		host := rapid.SampledFrom([]string{
			"localhost", "LOCALHOST.", "sub.localhost", "printer.local",
			"metadata.internal", "127.0.0.1", "169.254.169.254", "10.0.0.1",
			"::1", "fe80::1", "fe80::1%eth0", "::ffff:127.0.0.1",
		}).Draw(t, "disallowed_host")
		res := &fakeResolver{results: []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}}
		dialFn := safeDialContext(&net.Dialer{Timeout: 50 * time.Millisecond}, res)
		_, err := dialFn(context.Background(), "tcp", net.JoinHostPort(host, "443"))
		if !errors.Is(err, ErrDestinationBlocked) {
			t.Fatalf("disallowed host %q want ErrDestinationBlocked, got %v", host, err)
		}
		if res.calls != 0 {
			t.Fatalf("disallowed host %q invoked DNS resolver %d times", host, res.calls)
		}
	})
}

func FuzzNormalizeSpindleHost(f *testing.F) {
	f.Add("spindle.example.com", false)
	f.Add("https://spindle.example.com/", false)
	f.Add("http://127.0.0.1:8080", true)
	f.Add("http://127.0.0.1:8080", false)
	f.Add("https://[::ffff:127.0.0.1]", false)
	f.Add("https://[fe80::1%25eth0]", false)
	f.Add("https://[::1%25lo]", false)
	f.Add("https://", false)
	f.Add("http://", true)
	f.Add("https://user:pass@spindle.example.com", false)
	f.Add("https://spindle.example.com?a=1", false)
	f.Add("https://spindle.example.com#frag", false)
	f.Add("ftp://spindle.example.com", false)
	f.Add("localhost.local", false)
	f.Add("169.254.169.254", false)

	f.Fuzz(func(t *testing.T, raw string, allowPrivate bool) {
		got, err := normalizeSpindleHost(raw, allowPrivate)
		if err != nil {
			return
		}
		if strings.HasSuffix(got, "/") {
			t.Fatalf("normalizeSpindleHost(%q, %v) returned trailing slash: %q", raw, allowPrivate, got)
		}
		u, perr := url.Parse(got)
		if perr != nil {
			t.Fatalf("normalizeSpindleHost(%q, %v) returned unparseable URL %q: %v", raw, allowPrivate, got, perr)
		}
		if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			t.Fatalf("normalizeSpindleHost(%q, %v) leaked user/query/fragment: %q", raw, allowPrivate, got)
		}
		host := u.Hostname()
		if u.Host == "" || host == "" {
			t.Fatalf("normalizeSpindleHost(%q, %v) missing host in %q", raw, allowPrivate, got)
		}
		scheme := strings.ToLower(u.Scheme)
		if !allowPrivate {
			if scheme != "https" {
				t.Fatalf("normalizeSpindleHost(%q, false) allowed non-https scheme %q -> %q", raw, scheme, got)
			}
			lower := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
			if lower == "localhost" || strings.HasSuffix(lower, ".localhost") || strings.HasSuffix(lower, ".local") || strings.HasSuffix(lower, ".internal") {
				t.Fatalf("normalizeSpindleHost(%q, false) allowed private domain %q -> %q", raw, host, got)
			}
			if addr, aerr := netip.ParseAddr(lower); aerr == nil && !refIsPublicAddr(addr) {
				t.Fatalf("normalizeSpindleHost(%q, false) allowed non-public IP %q -> %q", raw, host, got)
			}
		} else if scheme != "https" && scheme != "http" {
			t.Fatalf("normalizeSpindleHost(%q, true) allowed invalid scheme %q -> %q", raw, scheme, got)
		}
	})
}

// --- Stateful CollectLogs property suite against local WebSocket server ---

type wsScriptFrame struct {
	raw     []byte
	decoded *PipelineLogEvent // nil for unknown op=1 frame
}

type refCollectOut struct {
	events     []PipelineLogEvent
	truncated  bool
	stopReason string
	bytesRead  int
}

// Independent reference model for CollectLogs stream budgeting.
func refCollectLogs(frames []wsScriptFrame, closeStatus websocket.StatusCode, opts LogCollectionOptions) refCollectOut {
	maxEvents := opts.MaxEvents
	if maxEvents <= 0 {
		maxEvents = 500
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = 262144
	}
	maxReadEvents := opts.MaxReadEvents
	if maxReadEvents <= 0 {
		maxReadEvents = max(maxEvents*20, 5000)
	}
	maxReadBytes := opts.MaxReadBytes
	if maxReadBytes <= 0 {
		maxReadBytes = max(maxBytes*64, 2<<20)
	}

	out := refCollectOut{
		events:     make([]PipelineLogEvent, 0),
		stopReason: "eof",
	}
	var sizes []int
	retainedBytes := 0
	totalFrames := 0
	totalWire := 0

	for _, f := range frames {
		totalFrames++
		totalWire += len(f.raw)
		out.bytesRead = totalWire
		if totalWire > maxReadBytes {
			out.truncated = true
			out.stopReason = "max_read_bytes"
			return out
		}
		if totalFrames > maxReadEvents {
			out.truncated = true
			out.stopReason = "max_read_events"
			return out
		}
		if f.decoded == nil {
			if totalWire >= maxReadBytes {
				out.truncated = true
				out.stopReason = "max_read_bytes"
				return out
			}
			if totalFrames >= maxReadEvents {
				out.truncated = true
				out.stopReason = "max_read_events"
				return out
			}
			continue
		}
		enc, _ := json.Marshal(f.decoded)
		evBytes := len(enc)

		if opts.Tail {
			if evBytes <= maxBytes {
				for len(out.events) > 0 && (len(out.events) >= maxEvents || retainedBytes+evBytes > maxBytes) {
					out.events = out.events[1:]
					retainedBytes -= sizes[0]
					sizes = sizes[1:]
					out.truncated = true
				}
				out.events = append(out.events, *f.decoded)
				sizes = append(sizes, evBytes)
				retainedBytes += evBytes
			} else {
				out.truncated = true
			}
			if totalWire >= maxReadBytes {
				out.truncated = true
				out.stopReason = "max_read_bytes"
				return out
			}
			if totalFrames >= maxReadEvents {
				out.truncated = true
				out.stopReason = "max_read_events"
				return out
			}
			continue
		}

		// Head mode
		if retainedBytes+evBytes > maxBytes {
			out.truncated = true
			out.stopReason = "max_bytes"
			return out
		}
		out.events = append(out.events, *f.decoded)
		retainedBytes += evBytes
		if len(out.events) >= maxEvents {
			out.truncated = true
			out.stopReason = "max_events"
			return out
		}
		if totalWire >= maxReadBytes {
			out.truncated = true
			out.stopReason = "max_read_bytes"
			return out
		}
		if totalFrames >= maxReadEvents {
			out.truncated = true
			out.stopReason = "max_read_events"
			return out
		}
	}

	if closeStatus == websocket.StatusGoingAway {
		out.truncated = true
		out.stopReason = "closed"
	}
	return out
}

func TestPropCollectLogsBudgetsAndStopReasons(t *testing.T) {
	t.Parallel()

	type wsPlan struct {
		frames      []wsScriptFrame
		closeStatus websocket.StatusCode
		hang        bool
		sendText    bool
	}
	var currentPlan atomic.Value
	currentPlan.Store(wsPlan{closeStatus: websocket.StatusNormalClosure})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()

		plan := currentPlan.Load().(wsPlan)
		ctx := r.Context()
		for _, f := range plan.frames {
			if err := conn.Write(ctx, websocket.MessageBinary, f.raw); err != nil {
				return
			}
		}
		if plan.sendText {
			_ = conn.Write(ctx, websocket.MessageText, []byte("not-binary"))
			return
		}
		if plan.hang {
			<-ctx.Done()
			return
		}
		_ = conn.Close(plan.closeStatus, "done")
	}))
	defer srv.Close()

	client, err := New(srv.URL, Options{AllowPrivateDestinations: true})
	if err != nil {
		t.Fatalf("spindle.New: %v", err)
	}

	// Main differential property across head & tail modes, unknown frames, byte/event/read budgets, EOF & GoingAway.
	rapid.Check(t, func(t *rapid.T) {
		nFrames := rapid.IntRange(0, 18).Draw(t, "n_frames")
		frames := make([]wsScriptFrame, nFrames)
		for i := range nFrames {
			switch rapid.IntRange(0, 3).Draw(t, "f_kind") {
			case 0:
				ctrl := genControlEvent(t)
				norm := ctrl
				if norm.Command != nil && *norm.Command == "" {
					norm.Command = nil
				}
				frames[i] = wsScriptFrame{
					raw:     encodeControlFrame(ctrl),
					decoded: &PipelineLogEvent{Type: "control", Control: &norm},
				}
			case 1, 2:
				d := genDataEvent(t)
				frames[i] = wsScriptFrame{
					raw:     encodeDataFrame(d),
					decoded: &PipelineLogEvent{Type: "data", Data: &d},
				}
			case 3: // unknown op=1 frame (skipped from Events, still counted in wire/frame budgets)
				frames[i] = wsScriptFrame{
					raw:     encodeUnknownFrame("#keepalive", cborKV{"n", cborEncodeInt(int64(i))}),
					decoded: nil,
				}
			}
		}

		closeStatus := rapid.SampledFrom([]websocket.StatusCode{
			websocket.StatusNormalClosure,
			websocket.StatusGoingAway,
		}).Draw(t, "close_status")

		opts := LogCollectionOptions{
			Tail:          rapid.Bool().Draw(t, "tail"),
			MaxEvents:     rapid.IntRange(1, 12).Draw(t, "max_events"),
			MaxBytes:      rapid.IntRange(60, 1500).Draw(t, "max_bytes"),
			MaxReadEvents: rapid.IntRange(1, 22).Draw(t, "max_read_events"),
			MaxReadBytes:  rapid.IntRange(40, 3000).Draw(t, "max_read_bytes"),
			Timeout:       2 * time.Second,
		}

		currentPlan.Store(wsPlan{frames: frames, closeStatus: closeStatus})

		got, err := client.CollectLogs(context.Background(), "did:plc:repo12345678901234567890", "pipe-1", opts)
		if err != nil {
			t.Fatalf("CollectLogs failed: %v", err)
		}

		want := refCollectLogs(frames, closeStatus, opts)

		if got.EventCount != len(got.Events) {
			t.Fatalf("EventCount=%d != len(Events)=%d", got.EventCount, len(got.Events))
		}
		if got.StopReason != want.stopReason {
			t.Fatalf("StopReason=%q want %q (tail=%v opts=%+v)", got.StopReason, want.stopReason, opts.Tail, opts)
		}
		if got.Truncated != want.truncated {
			t.Fatalf("Truncated=%v want %v (stop=%q tail=%v)", got.Truncated, want.truncated, got.StopReason, opts.Tail)
		}
		if got.BytesRead != want.bytesRead {
			t.Fatalf("BytesRead=%d want %d", got.BytesRead, want.bytesRead)
		}
		if !reflect.DeepEqual(got.Events, want.events) {
			t.Fatalf("Events mismatch:\n got (%d): %+v\nwant (%d): %+v", len(got.Events), got.Events, len(want.events), want.events)
		}
		// Budget invariants independent of model.
		if len(got.Events) > opts.MaxEvents {
			t.Fatalf("retained %d events > MaxEvents %d", len(got.Events), opts.MaxEvents)
		}
		totalJSON := 0
		for _, ev := range got.Events {
			b, _ := json.Marshal(ev)
			totalJSON += len(b)
		}
		if totalJSON > opts.MaxBytes {
			t.Fatalf("retained JSON bytes %d > MaxBytes %d", totalJSON, opts.MaxBytes)
		}
	})

	// Timeout stop reason invariant (fast 25ms timeout).
	t.Run("Timeout", func(t *testing.T) {
		d := PipelineLogData{Step: 1, Stream: "stdout", Content: "partial", Workflow: "ci"}
		currentPlan.Store(wsPlan{
			frames: []wsScriptFrame{{raw: encodeDataFrame(d)}},
			hang:   true,
		})
		res, err := client.CollectLogs(context.Background(), "did:plc:repo", "pipe-timeout", LogCollectionOptions{
			Timeout: 25 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("CollectLogs timeout returned error: %v", err)
		}
		if !res.Truncated || res.StopReason != "timeout" || res.EventCount != 1 {
			t.Fatalf("timeout result mismatch: %+v", res)
		}
	})

	// Non-binary WebSocket frame must return an error.
	t.Run("TextFrameError", func(t *testing.T) {
		currentPlan.Store(wsPlan{sendText: true})
		if _, err := client.CollectLogs(context.Background(), "did:plc:repo", "pipe-text", LogCollectionOptions{
			Timeout: time.Second,
		}); err == nil {
			t.Fatalf("expected error on text WebSocket frame")
		}
	})

	// Protocol error frame (op=-1) must return an error.
	t.Run("StreamErrorFrame", func(t *testing.T) {
		currentPlan.Store(wsPlan{
			frames:      []wsScriptFrame{{raw: encodeErrorFrame("PipelineGone", "deleted")}},
			closeStatus: websocket.StatusNormalClosure,
		})
		_, err := client.CollectLogs(context.Background(), "did:plc:repo", "pipe-err", LogCollectionOptions{
			Timeout: time.Second,
		})
		if err == nil || !strings.Contains(err.Error(), "PipelineGone") {
			t.Fatalf("expected PipelineGone stream error, got: %v", err)
		}
	})
}
