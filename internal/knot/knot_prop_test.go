package knot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/ipfs/go-cid"
	"pgregory.net/rapid"

	"github.com/alyraffauf/thimble/internal/xrpcclient"
)

// --- Independent constructive generators ---

const (
	plcAlphabet  = "abcdefghijklmnopqrstuvwxyz234567"
	tidAlphabet  = "234567abcdefghijklmnopqrstuvwxyz"
	rkeyAlphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789.-_~"
	nsidAlpha    = "abcdefghijklmnopqrstuvwxyz"
	nsidAlnum    = "abcdefghijklmnopqrstuvwxyz0123456789"
)

func genPLC(t *rapid.T) string {
	var b strings.Builder
	b.WriteString("did:plc:")
	for range 24 {
		idx := rapid.IntRange(0, len(plcAlphabet)-1).Draw(t, "plc_ch")
		b.WriteByte(plcAlphabet[idx])
	}
	return b.String()
}

func genWebDID(t *rapid.T) string {
	segCount := rapid.IntRange(2, 3).Draw(t, "web_segs")
	parts := make([]string, segCount)
	for i := range segCount {
		n := rapid.IntRange(2, 8).Draw(t, "web_seg_len")
		var sb strings.Builder
		for j := range n {
			if j == 0 {
				sb.WriteByte(nsidAlpha[rapid.IntRange(0, len(nsidAlpha)-1).Draw(t, "web_c0")])
			} else {
				sb.WriteByte(nsidAlnum[rapid.IntRange(0, len(nsidAlnum)-1).Draw(t, "web_c")])
			}
		}
		parts[i] = sb.String()
	}
	return "did:web:" + strings.Join(parts, ".")
}

func genDID(t *rapid.T) string {
	if rapid.Bool().Draw(t, "is_plc") {
		return genPLC(t)
	}
	return genWebDID(t)
}

func genNSID(t *rapid.T) string {
	// Generate a 3- or 4-segment valid NSID, mixing known Tangled collections and arbitrary valid NSIDs.
	if rapid.Bool().Draw(t, "known_nsid") {
		return rapid.SampledFrom([]string{
			"org.tangled.feed.comment",
			"org.tangled.track.ticket",
			"org.tangled.review.patch",
			"org.tangled.repo.manifest",
			"org.tangled.repo.declaration",
		}).Draw(t, "nsid")
	}
	segs := rapid.IntRange(3, 4).Draw(t, "nsid_segs")
	parts := make([]string, segs)
	for i := range segs {
		n := rapid.IntRange(2, 8).Draw(t, "nsid_seg_len")
		var sb strings.Builder
		sb.WriteByte(nsidAlpha[rapid.IntRange(0, len(nsidAlpha)-1).Draw(t, "nsid_c0")])
		for range n - 1 {
			sb.WriteByte(nsidAlnum[rapid.IntRange(0, len(nsidAlnum)-1).Draw(t, "nsid_c")])
		}
		parts[i] = sb.String()
	}
	return strings.Join(parts, ".")
}

func genTID(t *rapid.T) string {
	var sb strings.Builder
	// First character of a TID must be in [234567abcdefghij] (high bit 0).
	const firstChars = "234567abcdefghij"
	sb.WriteByte(firstChars[rapid.IntRange(0, len(firstChars)-1).Draw(t, "tid0")])
	for range 12 {
		sb.WriteByte(tidAlphabet[rapid.IntRange(0, len(tidAlphabet)-1).Draw(t, "tid_c")])
	}
	return sb.String()
}

func genRKey(t *rapid.T) string {
	kind := rapid.IntRange(0, 2).Draw(t, "rkey_kind")
	switch kind {
	case 0:
		return genTID(t)
	case 1:
		return "self"
	default:
		n := rapid.IntRange(3, 16).Draw(t, "rkey_len")
		var sb strings.Builder
		for range n {
			sb.WriteByte(rkeyAlphabet[rapid.IntRange(0, len(rkeyAlphabet)-1).Draw(t, "rkey_c")])
		}
		s := sb.String()
		if s == "." || s == ".." {
			return "rkey1"
		}
		return s
	}
}

func makeCIDFromBytes(payload []byte) string {
	// Multihash code 0x12 is sha2-256.
	pref := cid.Prefix{
		Version:  1,
		Codec:    cid.DagCBOR,
		MhType:   0x12,
		MhLength: -1,
	}
	c, err := pref.Sum(payload)
	if err != nil {
		panic(err)
	}
	return c.String()
}

func genValidCID(t *rapid.T) string {
	payload := rapid.SliceOfN(rapid.Byte(), 1, 64).Draw(t, "cid_payload")
	return makeCIDFromBytes(payload)
}

func genInvalidCID(t *rapid.T) string {
	return rapid.SampledFrom([]string{
		"",
		"not-a-cid",
		"bafy",
		"short77",
		"bafyreigdyrzt5sfp7udm7hu76uh7y26nf3efuylqabf3oclgtqy55fbzdi!", // invalid trailing char
		" bafyreigdyrzt5sfp7udm7hu76uh7y26nf3efuylqabf3oclgtqy55fbzdi", // leading space
		"bafyreigdyrzt5sfp7udm7hu76uh7y26nf3efuylqabf3oclgtqy55fbzdi ", // trailing space
		"bafy/slash/invalid",
		strings.Repeat("b", 257), // exceeds max length
	}).Draw(t, "bad_cid")
}

// --- Independent reference oracle for ValidateReceipt ---

func refValidateReceipt(receipt Receipt, expectedRepoDID, expectedCollection, expectedRkey string) bool {
	if receipt.URI == "" || receipt.CID == "" {
		return false
	}
	trimmed := strings.TrimSpace(receipt.URI)
	if !strings.HasPrefix(trimmed, "at://") {
		return false
	}
	rest := strings.TrimPrefix(trimmed, "at://")
	parts := strings.Split(rest, "/")
	if len(parts) != 3 {
		return false
	}
	auth, col, rk := parts[0], parts[1], parts[2]
	if auth == "" || col == "" || rk == "" {
		return false
	}
	if _, err := syntax.ParseAtIdentifier(auth); err != nil {
		return false
	}
	if _, err := syntax.ParseNSID(col); err != nil {
		return false
	}
	if _, err := syntax.ParseRecordKey(rk); err != nil {
		return false
	}
	if expectedCollection != "" && col != expectedCollection {
		return false
	}
	if auth != expectedRepoDID {
		return false
	}
	if expectedRkey != "" && rk != expectedRkey {
		return false
	}
	if _, err := syntax.ParseCID(receipt.CID); err != nil {
		return false
	}
	return true
}

func TestPropValidateReceipt(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		repoDID := genDID(t)
		collection := genNSID(t)
		rkey := genRKey(t)
		cidStr := genValidCID(t)
		change := rapid.StringN(0, 24, -1).Draw(t, "change")

		validURI := fmt.Sprintf("at://%s/%s/%s", repoDID, collection, rkey)
		valid := Receipt{
			URI:    validURI,
			CID:    cidStr,
			Change: change,
		}

		// 1. Valid receipt with exact rkey must be accepted.
		if err := ValidateReceipt(valid, repoDID, collection, rkey); err != nil {
			t.Fatalf("expected valid receipt %+v to pass, got error: %v", valid, err)
		}
		if !refValidateReceipt(valid, repoDID, collection, rkey) {
			t.Fatalf("reference oracle rejected valid receipt %+v", valid)
		}

		// 2. Valid receipt with wildcard expectedRkey == "" must be accepted.
		if err := ValidateReceipt(valid, repoDID, collection, ""); err != nil {
			t.Fatalf("expected valid receipt with wildcard rkey to pass, got error: %v", err)
		}

		// 3. Valid receipt with wildcard expectedCollection == "" must be accepted.
		if err := ValidateReceipt(valid, repoDID, "", rkey); err != nil {
			t.Fatalf("expected valid receipt with wildcard collection to pass, got error: %v", err)
		}

		// 4. Single-field corruptions MUST all be rejected and agree with oracle.
		otherDID := genDID(t)
		for otherDID == repoDID {
			otherDID = genPLC(t)
		}
		otherCol := genNSID(t)
		for otherCol == collection {
			// ensure starts with alpha
			otherCol = "org.example.other.a" + genTID(t)[:5]
		}
		otherRkey := genRKey(t)
		for otherRkey == rkey {
			otherRkey = genTID(t)
		}
		badCID := genInvalidCID(t)

		corruptions := []struct {
			name    string
			receipt Receipt
			expRepo string
			expCol  string
			expRkey string
		}{
			{"empty_uri", Receipt{URI: "", CID: cidStr}, repoDID, collection, rkey},
			{"empty_cid", Receipt{URI: validURI, CID: ""}, repoDID, collection, rkey},
			{"missing_scheme", Receipt{URI: fmt.Sprintf("%s/%s/%s", repoDID, collection, rkey), CID: cidStr}, repoDID, collection, rkey},
			{"http_scheme", Receipt{URI: fmt.Sprintf("https://%s/%s/%s", repoDID, collection, rkey), CID: cidStr}, repoDID, collection, rkey},
			{"missing_rkey", Receipt{URI: fmt.Sprintf("at://%s/%s", repoDID, collection), CID: cidStr}, repoDID, collection, rkey},
			{"missing_col_and_rkey", Receipt{URI: fmt.Sprintf("at://%s", repoDID), CID: cidStr}, repoDID, collection, rkey},
			{"extra_path_segment", Receipt{URI: validURI + "/extra", CID: cidStr}, repoDID, collection, rkey},
			{"mismatched_repo", Receipt{URI: fmt.Sprintf("at://%s/%s/%s", otherDID, collection, rkey), CID: cidStr}, repoDID, collection, rkey},
			{"mismatched_repo_wildcard_rkey", Receipt{URI: fmt.Sprintf("at://%s/%s/%s", otherDID, collection, rkey), CID: cidStr}, repoDID, collection, ""},
			{"mismatched_collection", Receipt{URI: fmt.Sprintf("at://%s/%s/%s", repoDID, otherCol, rkey), CID: cidStr}, repoDID, collection, rkey},
			{"mismatched_rkey", Receipt{URI: fmt.Sprintf("at://%s/%s/%s", repoDID, collection, otherRkey), CID: cidStr}, repoDID, collection, rkey},
			{"invalid_cid", Receipt{URI: validURI, CID: badCID}, repoDID, collection, rkey},
			{"invalid_cid_wildcard_rkey", Receipt{URI: validURI, CID: badCID}, repoDID, collection, ""},
		}

		for _, tc := range corruptions {
			err := ValidateReceipt(tc.receipt, tc.expRepo, tc.expCol, tc.expRkey)
			wantOK := refValidateReceipt(tc.receipt, tc.expRepo, tc.expCol, tc.expRkey)
			if wantOK {
				t.Fatalf("corruption %s unexpectedly passed reference oracle: %+v", tc.name, tc.receipt)
			}
			if err == nil {
				t.Fatalf("corruption %s was NOT rejected by ValidateReceipt: %+v", tc.name, tc.receipt)
			}
		}
	})
}

func FuzzValidateReceipt(f *testing.F) {
	validCID := makeCIDFromBytes([]byte("seed-record"))
	f.Add("at://did:plc:abcdefghijklmnopqrstuvwx/org.tangled.feed.comment/3k2yihcrp6f2c", validCID, "did:plc:abcdefghijklmnopqrstuvwx", "org.tangled.feed.comment", "3k2yihcrp6f2c")
	f.Add("at://did:web:example.com/org.tangled.repo.manifest/self", validCID, "did:web:example.com", "org.tangled.repo.manifest", "")
	f.Add("", validCID, "did:plc:abcdefghijklmnopqrstuvwx", "org.tangled.feed.comment", "self")
	f.Add("at://did:plc:abcdefghijklmnopqrstuvwx/org.tangled.feed.comment/self", "", "did:plc:abcdefghijklmnopqrstuvwx", "org.tangled.feed.comment", "self")
	f.Add("at://did:plc:abcdefghijklmnopqrstuvwx/org.tangled.feed.comment", validCID, "did:plc:abcdefghijklmnopqrstuvwx", "org.tangled.feed.comment", "")
	f.Add("https://example.com/a/b", validCID, "example.com", "a", "b")
	f.Add("at://did:plc:abcdefghijklmnopqrstuvwx/org.tangled.feed.comment/self", "not-a-cid", "did:plc:abcdefghijklmnopqrstuvwx", "org.tangled.feed.comment", "self")

	f.Fuzz(func(t *testing.T, uri, cidStr, repoDID, collection, rkey string) {
		err := ValidateReceipt(Receipt{URI: uri, CID: cidStr}, repoDID, collection, rkey)
		if err != nil {
			return
		}
		// Post-conditions that MUST hold whenever ValidateReceipt accepts a receipt.
		if uri == "" || cidStr == "" {
			t.Fatalf("accepted receipt with empty URI=%q or CID=%q", uri, cidStr)
		}
		trimmed := strings.TrimSpace(uri)
		if !strings.HasPrefix(trimmed, "at://") {
			t.Fatalf("accepted non-AT URI %q", uri)
		}
		parsed, perr := syntax.ParseATURI(trimmed)
		if perr != nil {
			t.Fatalf("accepted unparseable AT-URI %q: %v", uri, perr)
		}
		if parsed.Authority().String() != repoDID {
			t.Fatalf("accepted URI authority %q != expected repo %q", parsed.Authority(), repoDID)
		}
		if collection != "" && parsed.Collection().String() != collection {
			t.Fatalf("accepted URI collection %q != expected %q", parsed.Collection(), collection)
		}
		if parsed.Collection().String() == "" || parsed.RecordKey().String() == "" {
			t.Fatalf("accepted incomplete AT-URI %q", uri)
		}
		if rkey != "" && parsed.RecordKey().String() != rkey {
			t.Fatalf("accepted URI rkey %q != expected %q", parsed.RecordKey(), rkey)
		}
		if _, cerr := syntax.ParseCID(cidStr); cerr != nil {
			t.Fatalf("accepted invalid CID %q: %v", cidStr, cerr)
		}
	})
}

func TestPropNormalizeHost(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		allowLoopback := rapid.Bool().Draw(t, "allow_loopback")
		kind := rapid.IntRange(0, 10).Draw(t, "host_kind")
		slashes := strings.Repeat("/", rapid.IntRange(0, 3).Draw(t, "slashes"))

		var raw string
		var wantOK bool
		switch kind {
		case 0: // bare hostname -> https
			raw = "knot.example.com" + slashes
			wantOK = true
		case 1: // explicit https
			raw = "https://knot.example.com:8443" + slashes
			wantOK = true
		case 2: // http loopback IPv4
			raw = fmt.Sprintf("http://127.0.0.%d:%d%s", rapid.IntRange(1, 254).Draw(t, "lo4"), rapid.IntRange(1024, 65535).Draw(t, "port"), slashes)
			wantOK = allowLoopback
		case 3: // http loopback localhost (mixed case)
			raw = rapid.SampledFrom([]string{"http://localhost:8080", "http://LOCALHOST:9000", "HTTP://LocalHost"}).Draw(t, "lo_name") + slashes
			wantOK = allowLoopback
		case 4: // http loopback IPv6
			raw = fmt.Sprintf("http://[::1]:%d%s", rapid.IntRange(1024, 65535).Draw(t, "port6"), slashes)
			wantOK = allowLoopback
		case 5: // http non-loopback -> always rejected
			raw = rapid.SampledFrom([]string{
				"http://knot.example.com",
				"http://10.0.0.1:8080",
				"http://8.8.8.8",
				"http://[2001:db8::1]",
			}).Draw(t, "non_lo_http")
			wantOK = false
		case 6: // disallowed scheme
			scheme := rapid.SampledFrom([]string{"ftp", "ws", "wss", "file", "gopher"}).Draw(t, "scheme")
			raw = scheme + "://knot.example.com"
			wantOK = false
		case 7: // credentials, query, or fragment
			raw = rapid.SampledFrom([]string{
				"https://user:pass@knot.example.com",
				"https://knot.example.com?foo=bar",
				"https://knot.example.com#frag",
			}).Draw(t, "bad_parts")
			wantOK = false
		case 8: // empty or whitespace or slashes
			raw = rapid.SampledFrom([]string{"", "   ", "///", "https://", "http://"}).Draw(t, "empty")
			wantOK = false
		case 9: // https loopback -> only for local test/dev
			raw = "https://127.0.0.1:8443" + slashes
			wantOK = allowLoopback
		case 10: // https non-public literal or local-only name -> only for local test/dev
			raw = "https://" + rapid.SampledFrom([]string{
				"10.0.0.1", "[::ffff:127.0.0.1]", "localhost", "knot.internal", "169.254.169.254", "[fd00::1]", "[3fff::1]",
			}).Draw(t, "private_https") + slashes
			wantOK = allowLoopback
		}

		got, err := normalizeHost(raw, allowLoopback)
		switch {
		case wantOK:
			if err != nil {
				t.Fatalf("normalizeHost(%q, %v) unexpected error: %v", raw, allowLoopback, err)
			}
			if strings.HasSuffix(got, "/") {
				t.Fatalf("normalizeHost(%q, %v) returned trailing slash: %q", raw, allowLoopback, got)
			}
			u, perr := url.Parse(got)
			if perr != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
				t.Fatalf("normalizeHost(%q, %v) returned invalid URL %q", raw, allowLoopback, got)
			}
			isLoopbackHost := strings.EqualFold(u.Hostname(), "localhost") || (net.ParseIP(u.Hostname()) != nil && net.ParseIP(u.Hostname()).IsLoopback())
			if u.Scheme == "http" && (!allowLoopback || !isLoopbackHost) {
				t.Fatalf("normalizeHost(%q, %v) allowed non-loopback http: %q", raw, allowLoopback, got)
			}
		case err == nil:
			t.Fatalf("normalizeHost(%q, %v) expected error, got %q", raw, allowLoopback, got)
		case (kind == 9 || kind == 10) && !errors.Is(err, ErrDestinationBlocked):
			t.Fatalf("normalizeHost(%q, false) policy rejection must wrap ErrDestinationBlocked: %v", raw, err)
		}
	})
}

func TestPropClientAuthAndRedirectBlocking(t *testing.T) {
	t.Parallel()

	var targetHits atomic.Int64
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"did":"did:plc:evil","capabilities":["knot-social-writes"]}`))
	}))
	defer redirectTarget.Close()

	var redirectStatus atomic.Int32
	var lastAuthHeader atomic.Value
	redirectStatus.Store(http.StatusFound)

	knotSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAuthHeader.Store(r.Header.Get("Authorization"))
		code := int(redirectStatus.Load())
		if code >= 300 && code < 400 {
			http.Redirect(w, r, redirectTarget.URL+"/redirected", code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"did":"did:plc:ok","capabilities":["knot-social-writes"]}`))
	}))
	defer knotSrv.Close()

	// Blank / whitespace bearer tokens must always be rejected by New.
	for _, blank := range []string{"", " ", "\t\n"} {
		if _, err := New(knotSrv.URL, blank, Options{AllowInsecureLoopback: true}); err == nil {
			t.Fatalf("New accepted blank bearer token %q", blank)
		}
	}

	rapid.Check(t, func(t *rapid.T) {
		authenticated := rapid.Bool().Draw(t, "authed")
		token := "tok-" + genTID(t)
		code := rapid.SampledFrom([]int32{
			http.StatusMovedPermanently,
			http.StatusFound,
			http.StatusSeeOther,
			http.StatusTemporaryRedirect,
			http.StatusPermanentRedirect,
		}).Draw(t, "redirect_code")

		redirectStatus.Store(code)
		beforeHits := targetHits.Load()

		var client *Client
		var err error
		if authenticated {
			client, err = New(knotSrv.URL, token, Options{AllowInsecureLoopback: true})
		} else {
			client, err = NewPublic(knotSrv.URL, Options{AllowInsecureLoopback: true})
		}
		if err != nil {
			t.Fatalf("construct client: %v", err)
		}

		op := rapid.IntRange(0, 2).Draw(t, "op")
		ctx := context.Background()
		switch op {
		case 0:
			_, err = client.DescribeKnot(ctx)
		case 1:
			_, err = client.GetRecord(ctx, genPLC(t), "org.tangled.feed.comment", genTID(t))
		case 2:
			var rec Receipt
			err = client.Procedure(ctx, "com.atproto.repo.createRecord", map[string]any{"x": 1}, &rec)
		}
		if !errors.Is(err, ErrDestinationBlocked) {
			t.Fatalf("redirect %d for op=%d: want ErrDestinationBlocked, got %v", code, op, err)
		}
		if targetHits.Load() != beforeHits {
			t.Fatalf("redirect %d was followed to target server (hits increased)", code)
		}

		gotAuth, _ := lastAuthHeader.Load().(string)
		if authenticated {
			if gotAuth != "Bearer "+token {
				t.Fatalf("authenticated request sent Authorization=%q, want %q", gotAuth, "Bearer "+token)
			}
		} else if gotAuth != "" {
			t.Fatalf("public client unexpectedly sent Authorization=%q", gotAuth)
		}
	})
}

func TestPropDescribeKnotAndGetRecordAndResponseLimit(t *testing.T) {
	t.Parallel()

	type serverMode struct {
		status      int
		body        []byte
		contentType string
	}
	newModeServer := func(tb testing.TB) (*httptest.Server, *atomic.Pointer[serverMode]) {
		tb.Helper()
		var mode atomic.Pointer[serverMode]
		mode.Store(&serverMode{status: 200, body: []byte(`{}`), contentType: "application/json"})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			m := mode.Load()
			if m.contentType != "" {
				w.Header().Set("Content-Type", m.contentType)
			}
			w.WriteHeader(m.status)
			_, _ = w.Write(m.body)
		}))
		tb.Cleanup(srv.Close)
		return srv, &mode
	}

	// Property 1: DescribeKnot status/error classification and capabilities handling.
	t.Run("DescribeKnot", func(t *testing.T) {
		t.Parallel()
		srv, mode := newModeServer(t)
		client, err := NewPublic(srv.URL, Options{AllowInsecureLoopback: true})
		if err != nil {
			t.Fatalf("NewPublic: %v", err)
		}
		rapid.Check(t, func(t *rapid.T) {
			scenario := rapid.IntRange(0, 4).Draw(t, "scenario")
			switch scenario {
			case 0: // 200 with valid capabilities slice (possibly empty)
				caps := rapid.SliceOfN(
					rapid.SampledFrom([]string{CapabilitySocialWrites, "git-lfs", "spindle", "custom-cap"}),
					0, 5,
				).Draw(t, "caps")
				if caps == nil {
					caps = []string{}
				}
				did := genDID(t)
				raw, _ := json.Marshal(Description{DID: did, Capabilities: caps})
				mode.Store(&serverMode{status: 200, body: raw, contentType: "application/json"})

				desc, derr := client.DescribeKnot(context.Background())
				if derr != nil {
					t.Fatalf("DescribeKnot 200 failed: %v", derr)
				}
				if desc.DID != did {
					t.Fatalf("DID mismatch: got %q want %q", desc.DID, did)
				}
				wantSocial := slices.Contains(caps, CapabilitySocialWrites)
				if desc.SupportsSocialWrites() != wantSocial {
					t.Fatalf("SupportsSocialWrites()=%v want %v for caps=%v", desc.SupportsSocialWrites(), wantSocial, caps)
				}
			case 1: // 200 missing capabilities field -> error
				raw, _ := json.Marshal(map[string]any{"did": genDID(t)})
				mode.Store(&serverMode{status: 200, body: raw, contentType: "application/json"})
				if _, derr := client.DescribeKnot(context.Background()); derr == nil {
					t.Fatalf("DescribeKnot should reject response missing capabilities")
				}
			case 2: // 404 with legacy unsupported XRPC error name -> wraps ErrDescribeNotSupported
				errName := rapid.SampledFrom([]string{"XRPCNotSupported", "MethodNotFound", "NotFound"}).Draw(t, "err_name")
				raw, _ := json.Marshal(map[string]string{"error": errName, "message": "not implemented"})
				mode.Store(&serverMode{status: http.StatusNotFound, body: raw, contentType: "application/json"})
				_, derr := client.DescribeKnot(context.Background())
				if !errors.Is(derr, ErrDescribeNotSupported) {
					t.Fatalf("404 %s should wrap ErrDescribeNotSupported, got: %v", errName, derr)
				}
			case 3: // 404 with non-matching error name -> must NOT wrap ErrDescribeNotSupported
				errName := rapid.SampledFrom([]string{"RecordNotFound", "RepoNotFound", "OtherError"}).Draw(t, "other_404")
				raw, _ := json.Marshal(map[string]string{"error": errName, "message": "missing"})
				mode.Store(&serverMode{status: http.StatusNotFound, body: raw, contentType: "application/json"})
				_, derr := client.DescribeKnot(context.Background())
				if derr == nil || errors.Is(derr, ErrDescribeNotSupported) {
					t.Fatalf("404 %s must fail without ErrDescribeNotSupported, got: %v", errName, derr)
				}
			case 4: // Non-404 HTTP error -> must NOT wrap ErrDescribeNotSupported
				status := rapid.SampledFrom([]int{400, 401, 403, 429, 500, 502, 503}).Draw(t, "err_status")
				errName := rapid.SampledFrom([]string{"MethodNotFound", "InternalError", "BadRequest"}).Draw(t, "non404_name")
				raw, _ := json.Marshal(map[string]string{"error": errName, "message": "boom"})
				mode.Store(&serverMode{status: status, body: raw, contentType: "application/json"})
				_, derr := client.DescribeKnot(context.Background())
				if derr == nil || errors.Is(derr, ErrDescribeNotSupported) {
					t.Fatalf("status %d %s must fail without ErrDescribeNotSupported, got: %v", status, errName, derr)
				}
				var apiErr *atclient.APIError
				if !errors.As(derr, &apiErr) || apiErr.StatusCode != status {
					t.Fatalf("expected APIError status %d, got %v", status, derr)
				}
			}
		})
	})

	// Property 2: GetRecord URI verification and error handling.
	t.Run("GetRecord", func(t *testing.T) {
		t.Parallel()
		srv, mode := newModeServer(t)
		client, err := NewPublic(srv.URL, Options{AllowInsecureLoopback: true})
		if err != nil {
			t.Fatalf("NewPublic: %v", err)
		}
		rapid.Check(t, func(t *rapid.T) {
			repoDID := genDID(t)
			col := genNSID(t)
			rkey := genRKey(t)
			cidStr := genValidCID(t)
			valText := rapid.StringN(0, 32, -1).Draw(t, "val_text")
			valJSON, _ := json.Marshal(map[string]string{"text": valText})

			mismatch := rapid.IntRange(0, 4).Draw(t, "mismatch")
			respURI := fmt.Sprintf("at://%s/%s/%s", repoDID, col, rkey)
			switch mismatch {
			case 0: // exact match
			case 1: // wrong repo
				other := genPLC(t)
				for other == repoDID {
					other = genPLC(t)
				}
				respURI = fmt.Sprintf("at://%s/%s/%s", other, col, rkey)
			case 2: // wrong collection
				otherCol := "org.example.mismatch.a" + genTID(t)[:5]
				respURI = fmt.Sprintf("at://%s/%s/%s", repoDID, otherCol, rkey)
			case 3: // wrong rkey
				otherRkey := genTID(t)
				for otherRkey == rkey {
					otherRkey = genTID(t)
				}
				respURI = fmt.Sprintf("at://%s/%s/%s", repoDID, col, otherRkey)
			case 4: // malformed URI
				respURI = rapid.SampledFrom([]string{"", "not-an-aturi", "at://" + repoDID}).Draw(t, "bad_uri")
			}

			raw, _ := json.Marshal(RecordView{
				URI:   respURI,
				CID:   cidStr,
				Value: valJSON,
			})
			mode.Store(&serverMode{status: 200, body: raw, contentType: "application/json"})

			got, gerr := client.GetRecord(context.Background(), repoDID, col, rkey)
			if mismatch == 0 {
				if gerr != nil {
					t.Fatalf("GetRecord valid match failed: %v", gerr)
				}
				if got.URI != respURI || got.CID != cidStr || string(got.Value) != string(valJSON) {
					t.Fatalf("GetRecord returned unexpected view: %+v", got)
				}
			} else if gerr == nil {
				t.Fatalf("GetRecord accepted mismatched URI %q (mismatch=%d) for %s/%s/%s", respURI, mismatch, repoDID, col, rkey)
			}
		})
	})

	// Property 3: MaxResponseBytes boundary invariant (<= limit succeeds, > limit fails with ErrResponseTooLarge).
	t.Run("MaxResponseBytes", func(t *testing.T) {
		t.Parallel()
		srv, mode := newModeServer(t)
		rapid.Check(t, func(t *rapid.T) {
			padLen := rapid.IntRange(0, 256).Draw(t, "pad_len")
			payload, _ := json.Marshal(Receipt{
				URI:    "at://did:plc:abcdefghijklmnopqrstuvwx/org.tangled.feed.comment/3k2yihcrp6f2c",
				CID:    makeCIDFromBytes([]byte("x")),
				Change: strings.Repeat("a", padLen),
			})
			mode.Store(&serverMode{status: 200, body: payload, contentType: "application/json"})

			// Exact fit must succeed.
			exactClient, err := New(srv.URL, "secret-token", Options{
				AllowInsecureLoopback: true,
				MaxResponseBytes:      int64(len(payload)),
			})
			if err != nil {
				t.Fatalf("New exact: %v", err)
			}
			var got Receipt
			if err := exactClient.Procedure(context.Background(), "com.atproto.repo.createRecord", map[string]any{}, &got); err != nil {
				t.Fatalf("Procedure at exact MaxResponseBytes=%d failed: %v", len(payload), err)
			}

			// 1 byte smaller limit must fail with ErrResponseTooLarge.
			if len(payload) > 1 {
				smallClient, err := New(srv.URL, "secret-token", Options{
					AllowInsecureLoopback: true,
					MaxResponseBytes:      int64(len(payload) - 1),
				})
				if err != nil {
					t.Fatalf("New small: %v", err)
				}
				var got2 Receipt
				err = smallClient.Procedure(context.Background(), "com.atproto.repo.createRecord", map[string]any{}, &got2)
				if !errors.Is(err, ErrResponseTooLarge) {
					t.Fatalf("Procedure exceeding MaxResponseBytes=%d (len=%d) want ErrResponseTooLarge, got: %v", len(payload)-1, len(payload), err)
				}
			}
		})
	})
}

// TestPublicDestinationPolicy shows that without AllowInsecureLoopback, both
// knot.New and knot.NewPublic refuse loopback, mapped-IPv4, and local-name
// hosts before any request reaches the server.
func TestPublicDestinationPolicy(t *testing.T) {
	t.Parallel()
	var hits atomic.Int64
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"did":"did:plc:x","capabilities":["knot-social-writes"]}`))
	}))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))

	for _, host := range []string{
		srv.URL,
		"https://[::ffff:127.0.0.1]:" + port,
		"https://localhost:" + port,
		"https://[::1]:" + port,
		"http://127.0.0.1:" + port,
	} {
		opts := Options{HTTPClient: srv.Client()}
		if _, err := NewPublic(host, opts); !errors.Is(err, ErrDestinationBlocked) {
			t.Fatalf("NewPublic(%q): want ErrDestinationBlocked, got %v", host, err)
		}
		if _, err := New(host, "tok", opts); !errors.Is(err, ErrDestinationBlocked) {
			t.Fatalf("New(%q): want ErrDestinationBlocked, got %v", host, err)
		}
	}
	// The same server is reachable once the explicit test option is set.
	client, err := NewPublic(srv.URL, Options{HTTPClient: srv.Client(), AllowInsecureLoopback: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.DescribeKnot(context.Background()); err != nil {
		t.Fatalf("DescribeKnot with AllowInsecureLoopback: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("server hits=%d, want exactly the one permitted request", hits.Load())
	}
}

// TestPaddedResponsesRejected sends a valid JSON value plus padding past the
// cap plus a trailing value (Content-Length and chunked) through each public
// knot method and expects rejection.
func TestPaddedResponsesRejected(t *testing.T) {
	t.Parallel()
	const limit = 2048
	const repo = "did:plc:abcdefghijklmnopqrstuvwx"
	const col = "org.tangled.feed.comment"
	const rkey = "3k2yihcrp6f2c"
	recordJSON, err := json.Marshal(RecordView{URI: "at://" + repo + "/" + col + "/" + rkey, CID: makeCIDFromBytes([]byte("r")), Value: json.RawMessage(`{"a":1}`)})
	if err != nil {
		t.Fatal(err)
	}
	descJSON, err := json.Marshal(Description{DID: repo, Capabilities: []string{CapabilitySocialWrites}})
	if err != nil {
		t.Fatal(err)
	}
	receiptJSON, err := json.Marshal(Receipt{URI: "at://" + repo + "/" + col + "/" + rkey, CID: makeCIDFromBytes([]byte("r"))})
	if err != nil {
		t.Fatal(err)
	}

	var chunked atomic.Bool
	var padded atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body []byte
		switch {
		case strings.HasSuffix(r.URL.Path, "describeKnot"):
			body = descJSON
		case strings.HasSuffix(r.URL.Path, "getRecord"):
			body = recordJSON
		default:
			body = receiptJSON
		}
		body = append([]byte(nil), body...)
		if padded.Load() {
			body = append(append(body, strings.Repeat(" ", limit)...), "{}"...)
		} else {
			body = append(body, "{}"...)
		}
		w.Header().Set("Content-Type", "application/json")
		if !chunked.Load() {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			_, _ = w.Write(body)
			return
		}
		_, _ = w.Write(body[:len(body)/2])
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		_, _ = w.Write(body[len(body)/2:])
	}))
	defer srv.Close()

	client, err := New(srv.URL, "tok", Options{AllowInsecureLoopback: true, MaxResponseBytes: limit})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	calls := map[string]func() error{
		"DescribeKnot": func() error { _, err := client.DescribeKnot(ctx); return err },
		"GetRecord":    func() error { _, err := client.GetRecord(ctx, repo, col, rkey); return err },
		"Procedure": func() error {
			var rec Receipt
			return client.Procedure(ctx, "com.atproto.repo.createRecord", map[string]any{}, &rec)
		},
	}
	for _, isChunked := range []bool{false, true} {
		for _, isPadded := range []bool{false, true} {
			chunked.Store(isChunked)
			padded.Store(isPadded)
			for name, call := range calls {
				err := call()
				want := xrpcclient.ErrResponseDecode
				if isPadded {
					want = ErrResponseTooLarge
				}
				if !errors.Is(err, want) {
					t.Fatalf("%s chunked=%v padded=%v: want %v, got %v", name, isChunked, isPadded, want, err)
				}
			}
		}
	}
}
