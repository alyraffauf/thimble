package atpref

import (
	"fmt"
	"strings"
	"testing"
	"unicode"

	"pgregory.net/rapid"
)

// Independent constructive generators built from ATProto syntax rules without
// invoking atpref helpers.

func genOuterWS() *rapid.Generator[string] {
	return rapid.StringOfN(rapid.SampledFrom([]rune{' ', '\t', '\r', '\n'}), 0, 3, -1)
}

func genDIDPLC() *rapid.Generator[string] {
	// did:plc:<24 base32 chars [a-z2-7]>
	base32 := rapid.RuneFrom([]rune("abcdefghijklmnopqrstuvwxyz234567"))
	return rapid.Custom(func(t *rapid.T) string {
		return "did:plc:" + rapid.StringOfN(base32, 24, 24, -1).Draw(t, "plc_id")
	})
}

func genDIDWeb() *rapid.Generator[string] {
	return rapid.Custom(func(t *rapid.T) string {
		h := strings.ToLower(genValidHandle().Draw(t, "web_host"))
		if rapid.Bool().Draw(t, "with_port") {
			port := rapid.IntRange(1, 65535).Draw(t, "port")
			return fmt.Sprintf("did:web:%s%%3A%d", h, port)
		}
		return "did:web:" + h
	})
}

func genValidDID() *rapid.Generator[string] {
	return rapid.OneOf(genDIDPLC(), genDIDWeb())
}

func genHandleLabel(alphaStart bool) *rapid.Generator[string] {
	alpha := rapid.RuneFrom([]rune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"))
	alnum := rapid.RuneFrom([]rune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"))
	mid := rapid.RuneFrom([]rune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-"))
	return rapid.Custom(func(t *rapid.T) string {
		length := rapid.IntRange(2, 10).Draw(t, "label_len")
		var b strings.Builder
		b.Grow(length)
		if alphaStart {
			b.WriteRune(alpha.Draw(t, "first"))
		} else {
			b.WriteRune(alnum.Draw(t, "first"))
		}
		for i := 1; i < length-1; i++ {
			b.WriteRune(mid.Draw(t, "mid"))
		}
		b.WriteRune(alnum.Draw(t, "last"))
		return b.String()
	})
}

func genValidHandle() *rapid.Generator[string] {
	return rapid.Custom(func(t *rapid.T) string {
		n := rapid.IntRange(2, 4).Draw(t, "num_labels")
		parts := make([]string, n)
		for i := 0; i < n-1; i++ {
			parts[i] = genHandleLabel(false).Draw(t, fmt.Sprintf("lbl_%d", i))
		}
		// TLD must begin with an ASCII letter.
		parts[n-1] = genHandleLabel(true).Draw(t, "tld")
		return strings.Join(parts, ".")
	})
}

// genValidSlug draws a repository slug, which must be a valid record key.
func genValidSlug() *rapid.Generator[string] {
	return genValidRKey()
}

func genValidNSID() *rapid.Generator[string] {
	lowerAlpha := rapid.RuneFrom([]rune("abcdefghijklmnopqrstuvwxyz"))
	lowerAlnum := rapid.RuneFrom([]rune("abcdefghijklmnopqrstuvwxyz0123456789"))
	nameRune := rapid.RuneFrom([]rune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"))
	return rapid.Custom(func(t *rapid.T) string {
		// Authority segments (at least 2): lowercase domain labels (first starts with letter).
		domCount := rapid.IntRange(2, 3).Draw(t, "dom_count")
		parts := make([]string, domCount+1)
		for i := 0; i < domCount; i++ {
			segLen := rapid.IntRange(2, 8).Draw(t, fmt.Sprintf("dom_len_%d", i))
			var b strings.Builder
			if i == 0 {
				b.WriteRune(lowerAlpha.Draw(t, "tld_first"))
			} else {
				b.WriteRune(lowerAlnum.Draw(t, "dom_first"))
			}
			for j := 1; j < segLen; j++ {
				b.WriteRune(lowerAlnum.Draw(t, "dom_ch"))
			}
			parts[i] = b.String()
		}
		// Name segment: starts with ASCII letter, followed by ASCII alphanumerics.
		nameLen := rapid.IntRange(1, 10).Draw(t, "name_len")
		var nb strings.Builder
		nb.WriteRune(lowerAlpha.Draw(t, "name_first"))
		for j := 1; j < nameLen; j++ {
			nb.WriteRune(nameRune.Draw(t, "name_ch"))
		}
		parts[domCount] = nb.String()
		return strings.Join(parts, ".")
	})
}

func genValidRKey() *rapid.Generator[string] {
	rkeyRune := rapid.RuneFrom([]rune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._:~-"))
	return rapid.StringOfN(rkeyRune, 1, 24, -1).Filter(func(s string) bool {
		return s != "." && s != ".."
	})
}

// oracleIsRecordKey checks the ATProto record-key grammar: 1-512 characters
// from [A-Za-z0-9._:~-], excluding "." and "..".
func oracleIsRecordKey(s string) bool {
	if len(s) == 0 || len(s) > 512 || s == "." || s == ".." {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("._:~-", c) >= 0) {
			return false
		}
	}
	return true
}

func containsAnySpace(s string) bool {
	return strings.IndexFunc(s, unicode.IsSpace) >= 0
}

// --- Properties ---

func TestPropParseDID_ValidAndCanonical(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		did := genValidDID().Draw(t, "did")
		wsLead := genOuterWS().Draw(t, "ws_lead")
		wsTrail := genOuterWS().Draw(t, "ws_trail")

		got, err := ParseDID(wsLead + did + wsTrail)
		if err != nil {
			t.Fatalf("ParseDID(%q) failed: %v", wsLead+did+wsTrail, err)
		}
		if got != did {
			t.Fatalf("ParseDID = %q, want %q", got, did)
		}
		// Idempotency.
		got2, err := ParseDID(got)
		if err != nil || got2 != got {
			t.Fatalf("ParseDID not idempotent: (%q, %v)", got2, err)
		}
		// Consistent with ParseRepoRef and ParseDIDRepoRef.
		ref, err := ParseRepoRef(wsLead + did + wsTrail)
		if err != nil {
			t.Fatalf("ParseRepoRef(%q) failed: %v", did, err)
		}
		if !ref.IsDID() || ref.DID != did || ref.Owner != "" || ref.Slug != "" || ref.String() != did {
			t.Fatalf("ParseRepoRef(%q) = %#v", did, ref)
		}
		dref, err := ParseDIDRepoRef(wsLead + did + wsTrail)
		if err != nil || dref != ref {
			t.Fatalf("ParseDIDRepoRef(%q) = (%#v, %v), want %#v", did, dref, err, ref)
		}
	})
}

func TestPropParseDID_SingleDefectRejected(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		did := genValidDID().Draw(t, "did")
		handle := genValidHandle().Draw(t, "handle")
		defect := rapid.IntRange(0, 8).Draw(t, "defect")

		var bad string
		switch defect {
		case 0: // empty or whitespace-only
			bad = genOuterWS().Draw(t, "ws_only")
		case 1: // valid handle instead of DID
			bad = handle
		case 2: // @handle
			bad = "@" + handle
		case 3: // drop "did:" prefix
			bad = strings.TrimPrefix(did, "did:")
		case 4: // uppercase scheme/method
			bad = "DID:" + strings.TrimPrefix(did, "did:")
		case 5: // internal whitespace
			ws := rapid.SampledFrom([]string{" ", "\t", "\n", "\r", "\v", "\f"}).Draw(t, "ws")
			pos := rapid.IntRange(1, len(did)-1).Draw(t, "pos")
			bad = did[:pos] + ws + did[pos:]
		case 6: // trailing colon
			bad = did + ":"
		case 7: // slash appended (repo ref, not bare DID)
			bad = did + "/" + genValidSlug().Draw(t, "slug")
		case 8: // missing method-specific id
			bad = "did:plc:"
		}

		if got, err := ParseDID(bad); err == nil {
			t.Fatalf("ParseDID(%q) unexpectedly succeeded with %q (defect=%d)", bad, got, defect)
		}
	})
}

func TestPropParseRepoRef_ValidCanonicalAndIdempotent(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		wsLead := genOuterWS().Draw(t, "ws_lead")
		wsTrail := genOuterWS().Draw(t, "ws_trail")
		kind := rapid.IntRange(0, 2).Draw(t, "kind")

		var raw string
		var want RepoRef
		switch kind {
		case 0: // bare DID
			did := genValidDID().Draw(t, "did")
			raw = did
			want = RepoRef{DID: did}
		case 1: // [optional @] handle / slug
			handle := genValidHandle().Draw(t, "handle")
			slug := genValidSlug().Draw(t, "slug")
			prefix := ""
			if rapid.Bool().Draw(t, "at_prefix") {
				prefix = "@"
			}
			raw = prefix + handle + "/" + slug
			want = RepoRef{Owner: strings.ToLower(handle), Slug: slug}
		case 2: // [optional @] did / slug
			did := genValidDID().Draw(t, "did")
			slug := genValidSlug().Draw(t, "slug")
			prefix := ""
			if rapid.Bool().Draw(t, "at_prefix") {
				prefix = "@"
			}
			raw = prefix + did + "/" + slug
			want = RepoRef{Owner: did, Slug: slug}
		}

		got, err := ParseRepoRef(wsLead + raw + wsTrail)
		if err != nil {
			t.Fatalf("ParseRepoRef(%q) failed: %v", wsLead+raw+wsTrail, err)
		}
		if got != want {
			t.Fatalf("ParseRepoRef(%q) = %#v, want %#v", raw, got, want)
		}
		if got.IsDID() != (want.DID != "") {
			t.Fatalf("IsDID() mismatch for %#v", got)
		}

		// Canonical round-trip idempotency.
		canon := got.String()
		reparsed, err := ParseRepoRef(canon)
		if err != nil || reparsed != got {
			t.Fatalf("ParseRepoRef(%q) round-trip = (%#v, %v), want %#v", canon, reparsed, err, got)
		}
		if reparsed.String() != canon {
			t.Fatalf("canonical String() not stable: %q vs %q", reparsed.String(), canon)
		}

		// Outer whitespace invariance.
		noWS, err := ParseRepoRef(raw)
		if err != nil || noWS != got {
			t.Fatalf("outer whitespace changed result: %#v vs %#v (err=%v)", noWS, got, err)
		}
	})
}

func TestPropParseRepoRef_HandleCaseInvariance(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		handle := genValidHandle().Draw(t, "handle")
		slug := genValidSlug().Draw(t, "slug")

		rOrig, err1 := ParseRepoRef(handle + "/" + slug)
		rLower, err2 := ParseRepoRef(strings.ToLower(handle) + "/" + slug)
		rUpper, err3 := ParseRepoRef(strings.ToUpper(handle) + "/" + slug)
		if err1 != nil || err2 != nil || err3 != nil {
			t.Fatalf("unexpected errors: %v, %v, %v", err1, err2, err3)
		}
		if rOrig != rLower || rLower != rUpper {
			t.Fatalf("handle case not canonicalized: orig=%#v lower=%#v upper=%#v", rOrig, rLower, rUpper)
		}
	})
}

func TestPropParseRepoRef_SingleDefectRejected(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		handle := genValidHandle().Draw(t, "handle")
		did := genValidDID().Draw(t, "did")
		slug := genValidSlug().Draw(t, "slug")
		defect := rapid.IntRange(0, 12).Draw(t, "defect")

		var bad string
		switch defect {
		case 0: // empty / whitespace only
			bad = genOuterWS().Draw(t, "ws_only")
		case 1: // handle without /slug
			bad = handle
		case 2: // empty owner
			bad = "/" + slug
		case 3: // empty slug
			bad = handle + "/"
		case 4: // lone @ owner
			bad = "@/" + slug
		case 5: // double @@ owner
			bad = "@@" + handle + "/" + slug
		case 6: // extra slash in slug
			bad = handle + "/" + slug + "/" + genValidSlug().Draw(t, "extra")
		case 7: // internal whitespace in slug (ASCII + Unicode spaces)
			ws := rapid.SampledFrom([]string{" ", "\t", "\n", "\r", "\v", "\f", "\u00a0"}).Draw(t, "ws")
			bad = handle + "/" + slug + ws + "x"
		case 8: // internal whitespace before slash
			ws := rapid.SampledFrom([]string{" ", "\t", "\n", "\r", "\v", "\f", "\u00a0"}).Draw(t, "ws")
			bad = handle + ws + "/" + slug
		case 9: // invalid owner handle (numeric TLD)
			bad = "alice.123/" + slug
		case 10: // invalid owner DID
			bad = "did:bad/" + slug
		case 11: // leading whitespace inside slug after slash
			ws := rapid.SampledFrom([]string{" ", "\t", "\v", "\f", "\u00a0"}).Draw(t, "ws")
			bad = did + "/" + ws + slug
		case 12: // slug that is not a valid record key
			badSlug := rapid.SampledFrom([]string{
				".", "..", slug + "\x00", slug + "+x", "x@" + slug, "λ" + slug, strings.Repeat("a", 513),
			}).Draw(t, "bad_slug")
			bad = rapid.SampledFrom([]string{handle, did}).Draw(t, "owner") + "/" + badSlug
		}

		if got, err := ParseRepoRef(bad); err == nil {
			t.Fatalf("ParseRepoRef(%q) unexpectedly succeeded with %#v (defect=%d)", bad, got, defect)
		}
	})
}

func TestPropParseDIDRepoRef_DifferentialOracle(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		wsLead := genOuterWS().Draw(t, "ws_lead")
		wsTrail := genOuterWS().Draw(t, "ws_trail")
		kind := rapid.IntRange(0, 4).Draw(t, "kind")

		switch kind {
		case 0: // bare DID -> must accept
			did := genValidDID().Draw(t, "did")
			got, err := ParseDIDRepoRef(wsLead + did + wsTrail)
			if err != nil {
				t.Fatalf("ParseDIDRepoRef(%q) failed: %v", did, err)
			}
			if !got.IsDID() || got.DID != did {
				t.Fatalf("ParseDIDRepoRef(%q) = %#v", did, got)
			}
		case 1: // did/slug -> must accept
			did := genValidDID().Draw(t, "did")
			slug := genValidSlug().Draw(t, "slug")
			got, err := ParseDIDRepoRef(wsLead + did + "/" + slug + wsTrail)
			if err != nil {
				t.Fatalf("ParseDIDRepoRef(%q) failed: %v", did+"/"+slug, err)
			}
			if got.IsDID() || got.Owner != did || got.Slug != slug {
				t.Fatalf("ParseDIDRepoRef = %#v", got)
			}
		case 2: // handle/slug -> must reject
			handle := genValidHandle().Draw(t, "handle")
			slug := genValidSlug().Draw(t, "slug")
			if got, err := ParseDIDRepoRef(wsLead + handle + "/" + slug + wsTrail); err == nil {
				t.Fatalf("ParseDIDRepoRef accepted handle owner: %#v", got)
			}
		case 3: // @did/slug -> must reject
			did := genValidDID().Draw(t, "did")
			slug := genValidSlug().Draw(t, "slug")
			if got, err := ParseDIDRepoRef(wsLead + "@" + did + "/" + slug + wsTrail); err == nil {
				t.Fatalf("ParseDIDRepoRef accepted @-prefixed DID: %#v", got)
			}
		case 4: // arbitrary string -> relational oracle with ParseRepoRef
			raw := rapid.String().Draw(t, "raw")
			dref, derr := ParseDIDRepoRef(raw)
			rref, rerr := ParseRepoRef(raw)
			if derr == nil {
				if rerr != nil {
					t.Fatalf("ParseDIDRepoRef(%q) succeeded (%#v) while ParseRepoRef failed (%v)", raw, dref, rerr)
				}
				if dref != rref {
					t.Fatalf("ParseDIDRepoRef(%q) = %#v != ParseRepoRef = %#v", raw, dref, rref)
				}
				if strings.HasPrefix(strings.TrimSpace(raw), "@") {
					t.Fatalf("ParseDIDRepoRef(%q) accepted @-prefixed input", raw)
				}
				if !dref.IsDID() && !strings.HasPrefix(dref.Owner, "did:") {
					t.Fatalf("ParseDIDRepoRef(%q) returned non-DID owner: %#v", raw, dref)
				}
				// Idempotent.
				dref2, err2 := ParseDIDRepoRef(dref.String())
				if err2 != nil || dref2 != dref {
					t.Fatalf("ParseDIDRepoRef not idempotent on %q: (%#v, %v)", dref.String(), dref2, err2)
				}
			}
		}
	})
}

func TestPropParseATURI_ValidAndCollection(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		var auth string
		if rapid.Bool().Draw(t, "auth_is_did") {
			auth = genValidDID().Draw(t, "did")
		} else {
			auth = genValidHandle().Draw(t, "handle")
		}
		col := genValidNSID().Draw(t, "col")
		rkey := genValidRKey().Draw(t, "rkey")
		wsLead := genOuterWS().Draw(t, "ws_lead")
		wsTrail := genOuterWS().Draw(t, "ws_trail")

		raw := fmt.Sprintf("%sat://%s/%s/%s%s", wsLead, auth, col, rkey, wsTrail)
		u, err := ParseATURI(raw)
		if err != nil {
			t.Fatalf("ParseATURI(%q) failed: %v", raw, err)
		}
		if u.Collection != col || u.RKey != rkey {
			t.Fatalf("ParseATURI(%q) = %#v, want col=%q rkey=%q", raw, u, col, rkey)
		}
		// Round-trip on Raw.
		u2, err := ParseATURI(u.Raw)
		if err != nil || u2 != u {
			t.Fatalf("ParseATURI not idempotent: %#v vs (%#v, %v)", u, u2, err)
		}
		// ParseATURIWithCollection: matching and wildcard ("") succeed.
		if uc, err := ParseATURIWithCollection(raw, col); err != nil || uc != u {
			t.Fatalf("ParseATURIWithCollection matching failed: (%#v, %v)", uc, err)
		}
		if uc, err := ParseATURIWithCollection(raw, ""); err != nil || uc != u {
			t.Fatalf("ParseATURIWithCollection wildcard failed: (%#v, %v)", uc, err)
		}
		// Mismatched collection must fail.
		otherCol := genValidNSID().Filter(func(s string) bool { return s != col }).Draw(t, "other_col")
		if _, err := ParseATURIWithCollection(raw, otherCol); err == nil {
			t.Fatalf("ParseATURIWithCollection(%q, %q) unexpectedly succeeded", raw, otherCol)
		}
	})
}

func TestPropParseATURI_SingleDefectRejected(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		did := genValidDID().Draw(t, "did")
		col := genValidNSID().Draw(t, "col")
		rkey := genValidRKey().Draw(t, "rkey")
		defect := rapid.IntRange(0, 6).Draw(t, "defect")

		var bad string
		switch defect {
		case 0: // missing scheme
			bad = fmt.Sprintf("%s/%s/%s", did, col, rkey)
		case 1: // authority only (missing collection & rkey)
			bad = fmt.Sprintf("at://%s", did)
		case 2: // missing rkey
			bad = fmt.Sprintf("at://%s/%s", did, col)
		case 3: // invalid NSID (single segment)
			bad = fmt.Sprintf("at://%s/notansid/%s", did, rkey)
		case 4: // forbidden rkey "."
			bad = fmt.Sprintf("at://%s/%s/.", did, col)
		case 5: // forbidden rkey ".."
			bad = fmt.Sprintf("at://%s/%s/..", did, col)
		case 6: // extra path segment
			bad = fmt.Sprintf("at://%s/%s/%s/extra", did, col, rkey)
		}

		if u, err := ParseATURI(bad); err == nil {
			t.Fatalf("ParseATURI(%q) unexpectedly succeeded: %#v (defect=%d)", bad, u, defect)
		}
	})
}

// --- Native Go Fuzz Targets ---

func FuzzParseDID(f *testing.F) {
	seeds := []string{
		"",
		"   ",
		"did:plc:ewvi7nxzyoun6zhxrhs64oiz",
		"  did:plc:ewvi7nxzyoun6zhxrhs64oiz\n",
		"did:web:example.com",
		"did:web:example.com%3A8080",
		"alice.bsky.social",
		"@alice.bsky.social",
		"did:plc:ewvi7nxzyoun6zhxrhs64oiz/repo",
		"DID:plc:ewvi7nxzyoun6zhxrhs64oiz",
		"did:plc:abc def",
		"did:plc:abc\vdef",
		"did:plc:",
		"did:",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		got, err := ParseDID(raw)
		if err != nil {
			return
		}
		if got == "" || containsAnySpace(got) || !strings.HasPrefix(got, "did:") {
			t.Fatalf("ParseDID(%q) produced malformed DID %q", raw, got)
		}
		// Idempotency.
		got2, err := ParseDID(got)
		if err != nil || got2 != got {
			t.Fatalf("ParseDID(%q) -> %q not idempotent: (%q, %v)", raw, got, got2, err)
		}
		// Consistency with ParseDIDRepoRef.
		ref, err := ParseDIDRepoRef(got)
		if err != nil || !ref.IsDID() || ref.DID != got {
			t.Fatalf("ParseDIDRepoRef(%q) = (%#v, %v), want DID %q", got, ref, err, got)
		}
	})
}

func FuzzParseRepoRef(f *testing.F) {
	seeds := []string{
		"",
		" \t\n ",
		"did:plc:ewvi7nxzyoun6zhxrhs64oiz",
		"did:plc:ewvi7nxzyoun6zhxrhs64oiz/thimble",
		"@did:plc:ewvi7nxzyoun6zhxrhs64oiz/thimble",
		"alice.bsky.social/thimble",
		"@Alice.BSKY.Social/thimble",
		"  alice.bsky.social/thimble \r\n",
		"alice.bsky.social/a/b",
		"alice.bsky.social/",
		"/thimble",
		"@/thimble",
		"@@alice.bsky.social/thimble",
		"alice.bsky.social/foo bar",
		"alice.bsky.social/foo\vbar",
		"alice.bsky.social/\u00a0foo",
		"did:web:example.com/repo",
		"alice.bsky.social/.",
		"alice.bsky.social/..",
		"alice.bsky.social/a\x00b",
		"alice.bsky.social/a+b",
		"alice.bsky.social/a@b",
		"alice.bsky.social/" + strings.Repeat("a", 513),
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		ref, err := ParseRepoRef(raw)
		if err != nil {
			return
		}
		// Structural invariants.
		if ref.IsDID() {
			if ref.DID == "" || ref.Owner != "" || ref.Slug != "" {
				t.Fatalf("invalid DID RepoRef %#v from %q", ref, raw)
			}
			if strings.Contains(ref.DID, "/") || containsAnySpace(ref.DID) {
				t.Fatalf("DID contains slash/space: %#v from %q", ref, raw)
			}
		} else {
			if ref.DID != "" || ref.Owner == "" || ref.Slug == "" {
				t.Fatalf("invalid owner/slug RepoRef %#v from %q", ref, raw)
			}
			if strings.Contains(ref.Owner, "/") || strings.Contains(ref.Slug, "/") {
				t.Fatalf("owner/slug contains slash: %#v from %q", ref, raw)
			}
			if containsAnySpace(ref.Owner) || containsAnySpace(ref.Slug) {
				t.Fatalf("owner/slug contains whitespace: %#v from %q", ref, raw)
			}
			if strings.HasPrefix(ref.Owner, "@") {
				t.Fatalf("owner retained leading @: %#v from %q", ref, raw)
			}
			if !oracleIsRecordKey(ref.Slug) {
				t.Fatalf("slug is not a valid record key: %#v from %q", ref, raw)
			}
		}
		// Canonical round-trip idempotency.
		canon := ref.String()
		reparsed, err := ParseRepoRef(canon)
		if err != nil || reparsed != ref {
			t.Fatalf("ParseRepoRef(%q) -> %#v -> %q not idempotent: (%#v, %v)", raw, ref, canon, reparsed, err)
		}
		// Differential relation with ParseDIDRepoRef.
		trimmed := strings.TrimSpace(raw)
		wantDIDAccepted := !strings.HasPrefix(trimmed, "@") && (ref.IsDID() || strings.HasPrefix(ref.Owner, "did:"))
		dref, derr := ParseDIDRepoRef(raw)
		if wantDIDAccepted {
			if derr != nil || dref != ref {
				t.Fatalf("ParseDIDRepoRef(%q) = (%#v, %v), want %#v", raw, dref, derr, ref)
			}
		} else {
			if derr == nil {
				t.Fatalf("ParseDIDRepoRef(%q) unexpectedly succeeded with %#v", raw, dref)
			}
		}
	})
}

func FuzzParseDIDRepoRef(f *testing.F) {
	seeds := []string{
		"",
		"did:plc:ewvi7nxzyoun6zhxrhs64oiz",
		"did:plc:ewvi7nxzyoun6zhxrhs64oiz/thimble",
		"@did:plc:ewvi7nxzyoun6zhxrhs64oiz/thimble",
		"did:web:tangled.sh/core",
		"alice.bsky.social/thimble",
		"@alice.bsky.social/thimble",
		"  did:plc:ewvi7nxzyoun6zhxrhs64oiz/my-repo\n",
		"did:plc:ewvi7nxzyoun6zhxrhs64oiz/\vrepo",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		ref, err := ParseDIDRepoRef(raw)
		if err != nil {
			return
		}
		if strings.HasPrefix(strings.TrimSpace(raw), "@") {
			t.Fatalf("ParseDIDRepoRef(%q) accepted @-prefixed input: %#v", raw, ref)
		}
		if !ref.IsDID() && !strings.HasPrefix(ref.Owner, "did:") {
			t.Fatalf("ParseDIDRepoRef(%q) accepted non-DID owner: %#v", raw, ref)
		}
		if containsAnySpace(ref.String()) {
			t.Fatalf("ParseDIDRepoRef(%q) returned whitespace in %q", raw, ref.String())
		}
		// Must agree with ParseRepoRef and be idempotent.
		rref, rerr := ParseRepoRef(raw)
		if rerr != nil || rref != ref {
			t.Fatalf("ParseDIDRepoRef(%q) = %#v disagrees with ParseRepoRef = (%#v, %v)", raw, ref, rref, rerr)
		}
		reparsed, err := ParseDIDRepoRef(ref.String())
		if err != nil || reparsed != ref {
			t.Fatalf("ParseDIDRepoRef not idempotent on %q: (%#v, %v)", ref.String(), reparsed, err)
		}
	})
}

func FuzzParseATURI(f *testing.F) {
	seeds := []string{
		"",
		"at://did:plc:ewvi7nxzyoun6zhxrhs64oiz/sh.tangled.repo.pull/3k2yihcrp6f2c",
		"at://alice.bsky.social/app.bsky.feed.post/abc123",
		"at://did:plc:ewvi7nxzyoun6zhxrhs64oiz/sh.tangled.repo.pull",
		"at://did:plc:ewvi7nxzyoun6zhxrhs64oiz",
		"https://example.com/a/b",
		"  at://did:web:example.com/sh.tangled.repo/rkey-1 \n",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		u, err := ParseATURI(raw)
		if err != nil {
			return
		}
		if u.Authority == "" || u.Collection == "" || u.RKey == "" || !strings.HasPrefix(u.Raw, "at://") {
			t.Fatalf("ParseATURI(%q) returned incomplete ATURI %#v", raw, u)
		}
		u2, err := ParseATURI(u.Raw)
		if err != nil || u2 != u {
			t.Fatalf("ParseATURI(%q) -> %#v not idempotent: (%#v, %v)", raw, u, u2, err)
		}
		if u3, err := ParseATURIWithCollection(raw, u.Collection); err != nil || u3 != u {
			t.Fatalf("ParseATURIWithCollection(%q, %q) failed: (%#v, %v)", raw, u.Collection, u3, err)
		}
	})
}

func TestRegressionParseRepoRef_UnicodeWhitespaceRejected(t *testing.T) {
	cases := []string{
		"alice.bsky.social/foo\vbar",
		"alice.bsky.social/foo\fbar",
		"alice.bsky.social/\u00a0foo",
		"did:plc:ewvi7nxzyoun6zhxrhs64oiz/\vrepo",
	}
	for _, tc := range cases {
		if ref, err := ParseRepoRef(tc); err == nil {
			t.Errorf("ParseRepoRef(%q) = %#v, want error", tc, ref)
		}
		if ref, err := ParseDIDRepoRef(tc); err == nil {
			t.Errorf("ParseDIDRepoRef(%q) = %#v, want error", tc, ref)
		}
	}
}
