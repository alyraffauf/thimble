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
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"pgregory.net/rapid"

	"github.com/alyraffauf/thimble/internal/netpolicy"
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

		case 2: // unknown op=1 type -> (nil, ErrUnknownLogEventType)
			tName := rapid.SampledFrom([]string{"#heartbeat", "#meta", "#status", ""}).Draw(t, "unk_t")
			val := rapid.StringN(0, 20, -1).Draw(t, "unk_v")
			validFrame = encodeUnknownFrame(tName, cborKV{"k", cborEncodeText(val)})

			ev, err := DecodeLogEvent(validFrame)
			if !errors.Is(err, ErrUnknownLogEventType) || ev != nil {
				t.Fatalf("unknown op=1 frame want (nil, ErrUnknownLogEventType), got (%+v, %v)", ev, err)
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
			if ev, err := DecodeLogEvent(validFrame[:cut]); err == nil || errors.Is(err, ErrUnknownLogEventType) {
				t.Fatalf("truncated frame (cut=%d/%d, kind=%d) unexpectedly succeeded: (%+v, %v)", cut, len(validFrame), kind, ev, err)
			}
		}

		// Appending trailing garbage bytes must be cleanly rejected (including unknown op=1 types).
		trailing := rapid.SliceOfN(rapid.Byte(), 1, 8).Draw(t, "trailing")
		withTrailing := append(append([]byte(nil), validFrame...), trailing...)
		if ev, err := DecodeLogEvent(withTrailing); err == nil || errors.Is(err, ErrUnknownLogEventType) {
			t.Fatalf("frame with trailing bytes (kind=%d) unexpectedly succeeded: (%+v, %v)", kind, ev, err)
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
			hdr = append(hdr, cborEncodeMap()...)
			frame = hdr
		case 3: // Indefinite-length body map
			body := cborEncodeIndefMap(cborKV{"content", cborEncodeText("hi")})
			tName := rapid.SampledFrom([]string{"#data", "#control", "#unknown"}).Draw(t, "indef_t")
			frame = append(encodeHeader(1, tName), body...)
		case 4: // Missing op field
			hdr := cborEncodeMap(cborKV{"t", cborEncodeText("#data")})
			hdr = append(hdr, cborEncodeMap()...)
			frame = hdr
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

// Duplicate map keys are ambiguous (last-wins decoding could let {op: 1}
// hide an {op: -1} stream error), so every duplicate must be rejected.
func TestPropDecodeLogEventRejectsDuplicateKeys(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		var frame []byte
		switch rapid.IntRange(0, 2).Draw(t, "dup_where") {
		case 0: // duplicate "op" in the header, in either order
			ops := []int64{1, -1}
			if rapid.Bool().Draw(t, "error_first") {
				ops = []int64{-1, 1}
			}
			hdr := cborEncodeMap(
				cborKV{"op", cborEncodeInt(ops[0])},
				cborKV{"op", cborEncodeInt(ops[1])},
				cborKV{"t", cborEncodeText(rapid.SampledFrom([]string{"#data", "#control"}).Draw(t, "t"))},
			)
			hdr = append(hdr, cborEncodeMap(cborKV{"error", cborEncodeText("PipelineGone")})...)
			frame = hdr
		case 1: // duplicate "t" in the header
			hdr := cborEncodeMap(
				cborKV{"op", cborEncodeInt(1)},
				cborKV{"t", cborEncodeText("#data")},
				cborKV{"t", cborEncodeText("#control")},
			)
			hdr = append(hdr, cborEncodeMap(cborKV{"kind", cborEncodeText("start")})...)
			frame = hdr
		case 2: // duplicate field in a known body
			key := rapid.SampledFrom([]string{"content", "workflow", "step"}).Draw(t, "body_key")
			val := func(i int64) []byte {
				if key == "step" {
					return cborEncodeInt(i)
				}
				return cborEncodeText(fmt.Sprintf("v%d", i))
			}
			typ := rapid.SampledFrom([]string{"#data", "#control"}).Draw(t, "body_t")
			frame = append(encodeHeader(1, typ), cborEncodeMap(cborKV{key, val(1)}, cborKV{"stream", cborEncodeText("stdout")}, cborKV{key, val(2)})...)
		}
		if ev, err := DecodeLogEvent(frame); err == nil {
			t.Fatalf("frame with duplicate map keys decoded: %+v", ev)
		}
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
	// Duplicate header keys must never let {op: 1} shadow a stream error.
	f.Add(append(cborEncodeMap(cborKV{"op", cborEncodeInt(1)}, cborKV{"op", cborEncodeInt(-1)}), cborEncodeMap(cborKV{"error", cborEncodeText("Gone")})...))
	f.Add(append(cborEncodeMap(cborKV{"op", cborEncodeInt(-1)}, cborKV{"op", cborEncodeInt(1)}, cborKV{"t", cborEncodeText("#data")}), cborEncodeMap()...))

	f.Fuzz(func(t *testing.T, data []byte) {
		ev, err := DecodeLogEvent(data)
		if err != nil {
			if ev != nil {
				t.Fatalf("DecodeLogEvent returned both event %+v and error %v", ev, err)
			}
			return
		}
		if ev == nil {
			t.Fatalf("DecodeLogEvent returned (nil, nil)")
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

// --- Host and transport policy (address classification itself is covered by internal/netpolicy) ---

func TestPolicyHostRejections(t *testing.T) {
	t.Parallel()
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
	// Non-public literals from the IANA special-purpose registries are blocked.
	for _, host := range []string{"https://[3fff::1]", "https://[5f00::1]", "https://[fec0::1]", "https://192.88.99.1", "https://[::ffff:10.0.0.1]", "https://[64:ff9b::a00:1]"} {
		if _, err := normalizeSpindleHost(host, false); !errors.Is(err, ErrDestinationBlocked) {
			t.Fatalf("normalizeSpindleHost(%q, false) want ErrDestinationBlocked, got %v", host, err)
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

func TestPropBuildHTTPClientPolicy(t *testing.T) {
	t.Parallel()

	// Strict transport invariant: Proxy == nil, DialTLS == nil, DialTLSContext == nil, redirects blocked, caller untouched.
	rapid.Check(t, func(t *rapid.T) {
		origProxy := func(*http.Request) (*url.URL, error) {
			return url.Parse("http://127.0.0.1:8888")
		}
		origDialTLSCtx := func(ctx context.Context, network, addr string) (net.Conn, error) {
			return nil, errors.New("custom dialTLSContext")
		}
		origTransport := &http.Transport{
			Proxy:          origProxy,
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

		tr, ok := built.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("expected *http.Transport, got %T", built.Transport)
		}
		if tr == origTransport || tr.Proxy != nil ||
			tr.DialTLS != nil || //nolint:staticcheck // verify deprecated DialTLS hook is cleared
			tr.DialTLSContext != nil || tr.DialContext == nil {
			t.Fatalf("strict transport must be a clone with Proxy/DialTLS cleared and DialContext set")
		}
		if origTransport.Proxy == nil || origTransport.DialTLSContext == nil {
			t.Fatalf("buildHTTPClient mutated caller's http.Transport")
		}
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://example.com", http.NoBody)
		if err != nil {
			t.Fatalf("NewRequestWithContext failed: %v", err)
		}
		if err := built.CheckRedirect(req, nil); !errors.Is(err, ErrDestinationBlocked) {
			t.Fatalf("CheckRedirect want ErrDestinationBlocked, got %v", err)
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
			if addr, aerr := netip.ParseAddr(lower); aerr == nil && !netpolicy.IsPublicAddr(addr) {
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
			// The client reads at most one byte past the budget.
			out.bytesRead = maxReadBytes + 1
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
		enc, err := json.Marshal(f.decoded)
		if err != nil {
			panic(err)
		}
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
	newScriptedWS := func(tb testing.TB) (*Client, *atomic.Pointer[wsPlan], <-chan struct{}) {
		tb.Helper()
		var currentPlan atomic.Pointer[wsPlan]
		currentPlan.Store(&wsPlan{closeStatus: websocket.StatusNormalClosure})

		// done is owned by the fixture so hanging handlers exit at cleanup even
		// though hijacked WebSocket connections never cancel r.Context().
		done := make(chan struct{})
		upgraded := make(chan struct{}, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.CloseNow() }()
			select {
			case upgraded <- struct{}{}:
			default:
			}

			plan := currentPlan.Load()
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
				select {
				case <-done:
				case <-ctx.Done():
				}
				return
			}
			_ = conn.Close(plan.closeStatus, "done")
		}))
		tb.Cleanup(srv.Close)
		tb.Cleanup(func() { close(done) }) // runs before srv.Close (LIFO)

		client, err := New(srv.URL, Options{AllowPrivateDestinations: true})
		if err != nil {
			tb.Fatalf("spindle.New: %v", err)
		}
		return client, &currentPlan, upgraded
	}

	// Main differential property across head & tail modes, unknown frames, byte/event/read budgets, EOF & GoingAway.
	t.Run("DifferentialModel", func(t *testing.T) {
		t.Parallel()
		client, currentPlan, _ := newScriptedWS(t)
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

			currentPlan.Store(&wsPlan{frames: frames, closeStatus: closeStatus})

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
	})

	// Timeout stop reason invariant. The short Timeout bounds only the
	// streaming phase, which starts after the upgrade completes.
	t.Run("Timeout", func(t *testing.T) {
		t.Parallel()
		client, currentPlan, upgraded := newScriptedWS(t)
		d := PipelineLogData{Step: 1, Stream: "stdout", Content: "partial", Workflow: "ci"}
		currentPlan.Store(&wsPlan{
			frames: []wsScriptFrame{{raw: encodeDataFrame(d)}},
			hang:   true,
		})
		res, err := client.CollectLogs(context.Background(), "did:plc:repo", "pipe-timeout", LogCollectionOptions{
			Timeout: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("CollectLogs timeout returned error: %v", err)
		}
		select {
		case <-upgraded:
		default:
			t.Fatalf("timeout result returned without a completed WebSocket upgrade")
		}
		if !res.Truncated || res.StopReason != "timeout" || res.EventCount != 1 {
			t.Fatalf("timeout result mismatch: %+v", res)
		}
	})

	// Non-binary WebSocket frame must return an error.
	t.Run("TextFrameError", func(t *testing.T) {
		t.Parallel()
		client, currentPlan, _ := newScriptedWS(t)
		currentPlan.Store(&wsPlan{sendText: true})
		if _, err := client.CollectLogs(context.Background(), "did:plc:repo", "pipe-text", LogCollectionOptions{
			Timeout: time.Second,
		}); err == nil {
			t.Fatalf("expected error on text WebSocket frame")
		}
	})

	// Protocol error frame (op=-1) must return an error.
	t.Run("StreamErrorFrame", func(t *testing.T) {
		t.Parallel()
		client, currentPlan, _ := newScriptedWS(t)
		currentPlan.Store(&wsPlan{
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
