package atpauth

import (
	"errors"
	"fmt"
	"slices"

	"github.com/bluesky-social/indigo/atproto/auth"
)

// ScopePutRecord is requested on new OAuth logins so thimble can update
// existing summary comments in place via com.atproto.repo.putRecord.
const ScopePutRecord = "rpc:com.atproto.repo.putRecord?aud=*"

// ErrOAuthScopeMismatch is returned when an OAuth session does not grant all
// permissions required by RequiredScopes.
var ErrOAuthScopeMismatch = errors.New("OAuth permissions changed")

var requiredScopes = []string{
	"atproto",
	"repo:org.tangled.graph.attestation",
	"rpc:com.atproto.repo.createRecord?aud=*",
}

// RequiredScopes returns a fresh copy of the baseline scopes required to resume
// an existing OAuth session without forcing re-login.
func RequiredScopes() []string {
	return slices.Clone(requiredScopes)
}

// DefaultScopes returns a fresh copy of the scopes requested for a new thimble
// OAuth session:
//   - atproto: core identity/session access
//   - repo:org.tangled.graph.attestation: writing PDS write-attestations
//   - rpc:com.atproto.repo.createRecord?aud=*: minting knot service-auth JWTs
//     to post org.tangled.feed.comment records on pull requests
//   - rpc:com.atproto.repo.putRecord?aud=*: minting knot service-auth JWTs
//     to update existing summary review comments in place
func DefaultScopes() []string {
	out := make([]string, 0, len(requiredScopes)+1)
	out = append(out, requiredScopes...)
	out = append(out, ScopePutRecord)
	return out
}

func hasOAuthScopes(granted, required []string) bool {
	scopes := make(map[string]bool, len(granted))
	for _, scope := range granted {
		scopes[normalizeOAuthScope(scope)] = true
	}
	for _, scope := range required {
		if !scopes[normalizeOAuthScope(scope)] {
			return false
		}
	}
	return true
}

func normalizeOAuthScope(scope string) string {
	// Servers may encode query parameters or use their named equivalents.
	if permission, err := auth.ParsePermissionString(scope); err == nil {
		return permission.ScopeString()
	}
	return scope
}

// checkOAuthScopes verifies granted scopes without mutating stored credentials.
func checkOAuthScopes(account Account, granted []string) error {
	if hasOAuthScopes(granted, requiredScopes) {
		return nil
	}
	identifier := account.Handle
	if identifier == "" {
		identifier = account.DID
	}
	return fmt.Errorf("%w for %s; run \"thimble auth login %s\" again", ErrOAuthScopeMismatch, identifier, identifier)
}
