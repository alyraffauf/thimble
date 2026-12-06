package atpref_test

import (
	"testing"

	"github.com/alyraffauf/thimble/internal/atpref"
)

func TestParseRepoRef(t *testing.T) {
	valid := []struct {
		in      string
		wantDID string
		wantOwn string
		wantSlg string
	}{
		{"did:plc:abcdef123456", "did:plc:abcdef123456", "", ""},
		{"alice.bsky.social/thimble", "", "alice.bsky.social", "thimble"},
		{"@Alice.Bsky.Social/thimble", "", "alice.bsky.social", "thimble"},
		{"did:plc:abcdef123456/thimble", "", "did:plc:abcdef123456", "thimble"},
	}
	for _, tc := range valid {
		got, err := atpref.ParseRepoRef(tc.in)
		if err != nil {
			t.Fatalf("ParseRepoRef(%q) unexpected error: %v", tc.in, err)
		}
		if got.DID != tc.wantDID || got.Owner != tc.wantOwn || got.Slug != tc.wantSlg {
			t.Fatalf("ParseRepoRef(%q) = %+v", tc.in, got)
		}
	}

	invalid := []string{
		"",
		"missing-slash",
		"alice.bsky.social/",
		"/slug",
		"alice.bsky.social/a/b",
		"alice.bsky.social/my repo",
		"did:invalid",
		"not a handle/slug",
	}
	for _, in := range invalid {
		if _, err := atpref.ParseRepoRef(in); err == nil {
			t.Fatalf("ParseRepoRef(%q) succeeded, want error", in)
		}
	}
}

func TestParseATURIWithCollection(t *testing.T) {
	u, err := atpref.ParseATURIWithCollection("at://did:plc:abc123/org.tangled.repo.patch/3k1234", "org.tangled.repo.patch")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if u.Authority != "did:plc:abc123" || u.RKey != "3k1234" {
		t.Fatalf("unexpected ATURI: %+v", u)
	}
	if _, err := atpref.ParseATURIWithCollection("at://did:plc:abc123/org.tangled.repo.issue/3k1234", "org.tangled.repo.patch"); err == nil {
		t.Fatal("expected collection mismatch error")
	}
	if _, err := atpref.ParseATURI("at://did:plc:abc123/org.tangled.repo.patch"); err == nil {
		t.Fatal("expected missing rkey error")
	}
}

func TestParseDID(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"did:plc:alice1234567890abcdefg", "did:plc:alice1234567890abcdefg"},
		{"  did:web:example.com  ", "did:web:example.com"},
	}
	for _, tc := range valid {
		got, err := atpref.ParseDID(tc.in)
		if err != nil {
			t.Fatalf("ParseDID(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("ParseDID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"",
		"   ",
		"alice.example.com",
		"@alice.example.com",
		"@did:plc:alice1234567890abcdefg",
		"did:invalid",
		"did:plc:abc def",
	}
	for _, in := range invalid {
		if _, err := atpref.ParseDID(in); err == nil {
			t.Fatalf("ParseDID(%q) succeeded, want error", in)
		}
	}
}

func TestParseDIDRepoRef(t *testing.T) {
	valid := []struct {
		in      string
		wantDID string
		wantOwn string
		wantSlg string
	}{
		{"did:plc:abcdef123456", "did:plc:abcdef123456", "", ""},
		{"did:plc:abcdef123456/thimble", "", "did:plc:abcdef123456", "thimble"},
		{"did:web:example.com/thimble", "", "did:web:example.com", "thimble"},
	}
	for _, tc := range valid {
		got, err := atpref.ParseDIDRepoRef(tc.in)
		if err != nil {
			t.Fatalf("ParseDIDRepoRef(%q) unexpected error: %v", tc.in, err)
		}
		if got.DID != tc.wantDID || got.Owner != tc.wantOwn || got.Slug != tc.wantSlg {
			t.Fatalf("ParseDIDRepoRef(%q) = %+v", tc.in, got)
		}
	}

	invalid := []string{
		"",
		"alice.bsky.social/thimble",
		"@alice.bsky.social/thimble",
		"@did:plc:abcdef123456/thimble",
		"did:invalid/thimble",
		"missing-slash",
	}
	for _, in := range invalid {
		if _, err := atpref.ParseDIDRepoRef(in); err == nil {
			t.Fatalf("ParseDIDRepoRef(%q) succeeded, want error", in)
		}
	}
}
