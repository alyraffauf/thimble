package atpauth

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/secretstore"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"pgregory.net/rapid"
)

// independentNormalizeScope provides an independent differential oracle for
// ATProto OAuth scope canonicalization on the scope families used by thimble
// (plain tokens like "atproto", "repo:<collection>", and "rpc:<lxm>?aud=<aud>"),
// without calling normalizeOAuthScope or hasOAuthScopes.
func independentNormalizeScope(scope string) string {
	// Plain non-parameterized tokens and unknown strings stay literal unless
	// they are valid ATProto rpc/repo permission strings with query params.
	if strings.HasPrefix(scope, "rpc:") {
		rest := strings.TrimPrefix(scope, "rpc:")
		lxm, rawQuery, hasQ := strings.Cut(rest, "?")
		if hasQ && lxm != "" {
			q, err := url.ParseQuery(rawQuery)
			if err == nil && len(q) == 1 && len(q["aud"]) == 1 && q["aud"][0] != "" {
				aud := q["aud"][0]
				if aud == "*" || strings.HasPrefix(aud, "did:") {
					return "rpc:" + lxm + "?aud=" + aud
				}
			}
		}
	}
	if strings.HasPrefix(scope, "rpc?") {
		rawQuery := strings.TrimPrefix(scope, "rpc?")
		if q, err := url.ParseQuery(rawQuery); err == nil && len(q) == 2 && len(q["lxm"]) == 1 && len(q["aud"]) == 1 {
			lxm, aud := q["lxm"][0], q["aud"][0]
			if lxm != "" && (aud == "*" || strings.HasPrefix(aud, "did:")) {
				return "rpc:" + lxm + "?aud=" + aud
			}
		}
	}
	if strings.HasPrefix(scope, "repo:") {
		rest := strings.TrimPrefix(scope, "repo:")
		col, _, hasQ := strings.Cut(rest, "?")
		if !hasQ && col != "" {
			return "repo:" + col
		}
	}
	if strings.HasPrefix(scope, "repo?") {
		rawQuery := strings.TrimPrefix(scope, "repo?")
		if q, err := url.ParseQuery(rawQuery); err == nil && len(q) == 1 && len(q["collection"]) == 1 && q["collection"][0] != "" {
			return "repo:" + q["collection"][0]
		}
	}
	return scope
}

func independentHasRequiredScopes(granted []string) bool {
	want := []string{
		"atproto",
		"repo:org.tangled.graph.attestation",
		"rpc:com.atproto.repo.createRecord?aud=*",
	}
	have := make(map[string]bool, len(granted))
	for _, g := range granted {
		have[independentNormalizeScope(g)] = true
	}
	for _, w := range want {
		if !have[w] {
			return false
		}
	}
	return true
}

func TestOAuthScopesDifferentialOracle(t *testing.T) {
	t.Parallel()
	// Verify defensive copying of RequiredScopes and DefaultScopes.
	req1 := RequiredScopes()
	req1[0] = "mutated"
	if RequiredScopes()[0] != "atproto" {
		t.Fatalf("RequiredScopes did not return defensive copy")
	}
	def1 := DefaultScopes()
	def1[0] = "mutated"
	def2 := DefaultScopes()
	if def2[0] != "atproto" || !slices.Contains(def2, ScopePutRecord) {
		t.Fatalf("DefaultScopes corrupted or missing ScopePutRecord: %v", def2)
	}
	if !hasOAuthScopes(def2, RequiredScopes()) {
		t.Fatalf("DefaultScopes must satisfy RequiredScopes")
	}

	// Candidate pool includes equivalent encodings, partial permissions, and distractors.
	scopePool := []string{
		"atproto",
		"repo:org.tangled.graph.attestation",
		"repo?collection=org.tangled.graph.attestation",
		"repo:org.tangled.graph.attestation?action=create&action=update&action=delete",
		"repo:org.tangled.graph.attestation?action=create",
		"repo:org.tangled.other",
		"rpc:com.atproto.repo.createRecord?aud=*",
		"rpc:com.atproto.repo.createRecord?aud=%2A",
		"rpc?lxm=com.atproto.repo.createRecord&aud=*",
		"rpc?aud=%2A&lxm=com.atproto.repo.createRecord",
		"rpc:com.atproto.repo.createRecord?aud=did:web:example.com",
		ScopePutRecord,
		"rpc:com.atproto.repo.putRecord?aud=%2A",
		"transition:generic",
		"unknown:scope",
		"",
		"  atproto  ",
	}

	rapid.Check(t, func(rt *rapid.T) {
		granted := rapid.SliceOfN(rapid.SampledFrom(scopePool), 0, 12).Draw(rt, "granted")
		did := rapid.SampledFrom([]string{"did:plc:user1111user1111user1111", "did:plc:user2222user2222user2222"}).Draw(rt, "did")
		handle := rapid.SampledFrom([]string{"", "alice.example.com", "bob.example.com"}).Draw(rt, "handle")
		acc := Account{DID: did, Handle: handle}

		gotErr := checkOAuthScopes(acc, granted)
		wantOK := independentHasRequiredScopes(granted)

		if wantOK && gotErr != nil {
			rt.Fatalf("checkOAuthScopes(%v) = %v, want nil", granted, gotErr)
		}
		if !wantOK {
			if !errors.Is(gotErr, ErrOAuthScopeMismatch) {
				rt.Fatalf("checkOAuthScopes(%v) err = %v, want ErrOAuthScopeMismatch", granted, gotErr)
			}
			wantID := handle
			if wantID == "" {
				wantID = did
			}
			if !strings.Contains(gotErr.Error(), wantID) {
				rt.Fatalf("error %q does not identify account %q", gotErr.Error(), wantID)
			}
		}

		// Order & duplication invariance: reversing and duplicating granted must give identical decision.
		permuted := append(slices.Clone(granted), granted...)
		slices.Reverse(permuted)
		gotPermErr := checkOAuthScopes(acc, permuted)
		if (gotErr == nil) != (gotPermErr == nil) {
			rt.Fatalf("permutation/duplication changed result: %v vs %v", gotErr, gotPermErr)
		}

		// Monotonicity: appending extra scopes to a passing set must keep passing.
		if gotErr == nil {
			extra := rapid.SliceOfN(rapid.SampledFrom(scopePool), 1, 4).Draw(rt, "extra")
			if err := checkOAuthScopes(acc, append(slices.Clone(granted), extra...)); err != nil {
				rt.Fatalf("monotonicity violated when adding %v: %v", extra, err)
			}
		}

		// Completeness: appending all RequiredScopes() to ANY granted set must pass.
		completed := append(slices.Clone(granted), RequiredScopes()...)
		if err := checkOAuthScopes(acc, completed); err != nil {
			rt.Fatalf("appending RequiredScopes to %v still failed: %v", granted, err)
		}
	})
}

func FuzzCheckOAuthScopes(f *testing.F) {
	f.Add("atproto repo:org.tangled.graph.attestation rpc:com.atproto.repo.createRecord?aud=*", "alice.test", "did:plc:abc")
	f.Add("atproto repo:org.tangled.graph.attestation rpc?lxm=com.atproto.repo.createRecord&aud=%2A", "", "did:plc:abc")
	f.Add("", "", "did:plc:abc")
	f.Add("rpc:???&&&===%ZZ repo:", "h", "did:plc:xyz")

	f.Fuzz(func(t *testing.T, rawScopes, handle, did string) {
		granted := strings.Fields(rawScopes)
		acc := Account{DID: did, Handle: handle}

		err := checkOAuthScopes(acc, granted)
		if err != nil && !errors.Is(err, ErrOAuthScopeMismatch) {
			t.Fatalf("unexpected error type: %v", err)
		}

		// Consistency with hasOAuthScopes.
		ok := hasOAuthScopes(granted, RequiredScopes())
		if ok != (err == nil) {
			t.Fatalf("hasOAuthScopes=%v disagrees with checkOAuthScopes err=%v", ok, err)
		}

		// Adding RequiredScopes must always succeed.
		withReq := append(slices.Clone(granted), RequiredScopes()...)
		if err2 := checkOAuthScopes(acc, withReq); err2 != nil {
			t.Fatalf("checkOAuthScopes failed even with RequiredScopes appended: %v", err2)
		}
	})
}

func FuzzParseStateFile(f *testing.F) {
	// Valid credentials.json (password & oauth), valid cached session, gzipped keyring blob, corrupt & edge cases.
	f.Add([]byte(`{"handle":"alice.test","active":true,"session":{"access_token":"a","refresh_token":"r","account_did":"did:plc:fuzz1111fuzz1111fuzz1111","host":"https://pds.example"}}`))
	f.Add([]byte(`{"handle":"bob.test","oauth":{"account_did":"did:plc:fuzz1111fuzz1111fuzz1111","access_token":"a","refresh_token":"r","scopes":["atproto"]}}`))
	f.Add([]byte(`{"access_token":"a","refresh_token":"r","account_did":"did:plc:fuzz1111fuzz1111fuzz1111","host":"https://pds.example/"}`))
	f.Add([]byte(`{"handle":"no-session"}`))
	f.Add([]byte(`{`))
	f.Add([]byte{})

	// Add a valid gzip:-prefixed secret seed.
	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, _ = gzw.Write([]byte(`{"activeDid":"did:plc:fuzz1111fuzz1111fuzz1111","accounts":[]}`))
	_ = gzw.Close()
	f.Add([]byte(compressedSecretPrefix + base64.StdEncoding.EncodeToString(gzBuf.Bytes())))
	f.Add([]byte(compressedSecretPrefix + "!!!not-base64!!!"))

	did := syntax.DID("did:plc:fuzz1111fuzz1111fuzz1111")
	pdsHost := "https://pds.example"

	f.Fuzz(func(t *testing.T, data []byte) {
		tmp := t.TempDir()

		// 1. Fuzz insecureFileStore parsing.
		fs, err := newInsecureFileStore(tmp)
		if err != nil {
			t.Fatalf("newInsecureFileStore: %v", err)
		}
		if err := os.MkdirAll(filepath.Dir(fs.path), 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(fs.path, data, 0o600); err != nil {
			t.Fatalf("write creds: %v", err)
		}
		acc, found, _, findErr := fs.FindAccount()
		pw, _, pwErr := fs.GetPasswordSession()
		oa, oaErr := fs.GetSession(context.Background(), did, "")

		if len(data) > maxCredentialsFileBytes {
			if !errors.Is(findErr, errCredentialsCorrupt) {
				t.Fatalf("oversized credentials file not rejected as corrupt: err=%v", findErr)
			}
		}
		if findErr == nil && found {
			switch acc.Method {
			case AuthMethodPassword:
				if pwErr != nil || pw == nil {
					t.Fatalf("FindAccount returned password account but GetPasswordSession failed: %v", pwErr)
				}
				if !errors.Is(oaErr, secretstore.ErrNotFound) {
					t.Fatalf("password file returned OAuth session: (%+v, %v)", oa, oaErr)
				}
			case AuthMethodOAuth:
				if !errors.Is(pwErr, secretstore.ErrNotFound) {
					t.Fatalf("oauth file returned password session: (%+v, %v)", pw, pwErr)
				}
			}
		}

		// 2. Fuzz SessionManager cached session parsing.
		mgr, err := NewSessionManager(Options{DID: did.String(), StateDir: tmp})
		if err != nil {
			t.Fatalf("NewSessionManager: %v", err)
		}
		cachePath := mgr.sessionFilePathForDID(did.String())
		if err := os.MkdirAll(filepath.Dir(cachePath), 0o700); err != nil {
			t.Fatalf("mkdir sessions: %v", err)
		}
		if err := os.WriteFile(cachePath, data, 0o600); err != nil {
			t.Fatalf("write cache: %v", err)
		}
		cached, ok := mgr.loadCachedSessionLocked(pdsHost)
		if ok {
			if cached.AccountDID != did || strings.TrimRight(cached.Host, "/") != pdsHost || cached.AccessToken == "" || cached.RefreshToken == "" {
				t.Fatalf("loadCachedSessionLocked accepted invalid cached session: %+v", cached)
			}
			if len(data) > maxCachedSessionBytes {
				t.Fatalf("loadCachedSessionLocked accepted oversized file (%d bytes)", len(data))
			}
		}

		// 3. Fuzz KeyringStore secret decoding (raw JSON and gzip:-prefixed blobs).
		backend := newFaultBackend()
		_ = backend.Set(keyringService, "fuzz-key", string(data))
		ks := NewKeyringStore(backend)
		var decoded json.RawMessage
		_ = ks.getSecret("fuzz-key", &decoded)
	})
}
