package atpref

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/bluesky-social/indigo/atproto/syntax"
)

// RepoRef is a syntactically validated repository reference: either a bare DID
// or an owner/slug pair.
type RepoRef struct {
	DID   string
	Owner string
	Slug  string
}

// IsDID reports whether the reference is a bare DID.
func (r RepoRef) IsDID() bool {
	return r.DID != ""
}

// String returns the canonical string form of the reference.
func (r RepoRef) String() string {
	if r.DID != "" {
		return r.DID
	}
	return r.Owner + "/" + r.Slug
}

// ParseRepoRef parses either "did:..." or "owner/slug" without network calls.
// It trims surrounding whitespace, then rejects any whitespace within the
// reference, an empty owner or slug, and a slug that is not a valid record key.
// The slug keeps its original spelling.
func ParseRepoRef(raw string) (RepoRef, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return RepoRef{}, fmt.Errorf("repository reference is empty")
	}
	if strings.IndexFunc(trimmed, unicode.IsSpace) >= 0 {
		return RepoRef{}, fmt.Errorf("invalid repository reference %q: contains whitespace", raw)
	}
	if strings.HasPrefix(trimmed, "did:") && !strings.Contains(trimmed, "/") {
		did, err := syntax.ParseDID(trimmed)
		if err != nil {
			return RepoRef{}, fmt.Errorf("invalid repository DID %q: %w", raw, err)
		}
		return RepoRef{DID: did.String()}, nil
	}
	owner, slug, ok := strings.Cut(trimmed, "/")
	if !ok || owner == "" || slug == "" || strings.Contains(slug, "/") {
		return RepoRef{}, fmt.Errorf("invalid repository reference %q: expected owner/slug or did:...", raw)
	}
	owner = strings.TrimPrefix(owner, "@")
	if owner == "" {
		return RepoRef{}, fmt.Errorf("invalid repository reference %q: empty owner", raw)
	}
	if strings.HasPrefix(owner, "did:") {
		did, err := syntax.ParseDID(owner)
		if err != nil {
			return RepoRef{}, fmt.Errorf("invalid owner DID in %q: %w", raw, err)
		}
		owner = did.String()
	} else {
		handle, err := syntax.ParseHandle(owner)
		if err != nil {
			return RepoRef{}, fmt.Errorf("invalid owner handle in %q: %w", raw, err)
		}
		owner = handle.Normalize().String()
	}
	if _, err := syntax.ParseRecordKey(slug); err != nil {
		return RepoRef{}, fmt.Errorf("invalid repository slug in %q: %w", raw, err)
	}
	return RepoRef{Owner: owner, Slug: slug}, nil
}

// ParseDID validates an ATProto DID without network calls and rejects handles.
func ParseDID(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("account DID is empty")
	}
	if strings.IndexFunc(trimmed, unicode.IsSpace) >= 0 {
		return "", fmt.Errorf("invalid account DID %q: contains whitespace", raw)
	}
	did, err := syntax.ParseDID(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid account DID %q: handles are not allowed; use a DID (did:...): %w", raw, err)
	}
	return did.String(), nil
}

// ParseDIDRepoRef parses a repository reference pinned by DID: either a bare
// repository DID ("did:...") or "<owner-did>/<slug>". Owner handles are rejected.
func ParseDIDRepoRef(raw string) (RepoRef, error) {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "@") {
		return RepoRef{}, fmt.Errorf("invalid repository reference %q: owner handles are not allowed; use a DID (did:... or did:.../slug)", raw)
	}
	ref, err := ParseRepoRef(trimmed)
	if err != nil {
		return RepoRef{}, err
	}
	if !ref.IsDID() && !strings.HasPrefix(ref.Owner, "did:") {
		return RepoRef{}, fmt.Errorf("invalid repository reference %q: owner handles are not allowed; use a DID (did:... or did:.../slug)", raw)
	}
	return ref, nil
}

// ATURI is a syntactically validated AT-URI with explicit authority, collection,
// and record key components.
type ATURI struct {
	Raw        string
	Authority  string
	Collection string
	RKey       string
}

// ParseATURI parses and validates a full at://authority/collection/rkey URI.
func ParseATURI(raw string) (ATURI, error) {
	parsed, err := syntax.ParseATURI(strings.TrimSpace(raw))
	if err != nil {
		return ATURI{}, fmt.Errorf("invalid AT-URI %q: %w", raw, err)
	}
	col := parsed.Collection().String()
	rkey := parsed.RecordKey().String()
	if col == "" || rkey == "" {
		return ATURI{}, fmt.Errorf("AT-URI %q missing collection or record key", raw)
	}
	return ATURI{
		Raw:        parsed.String(),
		Authority:  parsed.Authority().String(),
		Collection: col,
		RKey:       rkey,
	}, nil
}

// ParseATURIWithCollection validates that raw is a complete AT-URI belonging to
// expectedCollection.
func ParseATURIWithCollection(raw, expectedCollection string) (ATURI, error) {
	u, err := ParseATURI(raw)
	if err != nil {
		return ATURI{}, err
	}
	if expectedCollection != "" && u.Collection != expectedCollection {
		return ATURI{}, fmt.Errorf("AT-URI %q has collection %q, want %q", raw, u.Collection, expectedCollection)
	}
	return u, nil
}
