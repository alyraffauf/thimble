package atpauth

import (
	"context"
	"errors"
	"fmt"

	"github.com/bluesky-social/indigo/atproto/auth"
	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// ScopePutRecord is requested on new OAuth logins so thimble can update
// existing summary comments in place via com.atproto.repo.putRecord.
const ScopePutRecord = "rpc:com.atproto.repo.putRecord?aud=*"

// ErrOAuthScopeMismatch is returned when a stored OAuth session does not grant
// all permissions required by RequiredScopes.
var ErrOAuthScopeMismatch = errors.New("OAuth permissions changed")

// RequiredScopes are the baseline scopes required to resume an existing OAuth
// session without forcing re-login.
var RequiredScopes = []string{
	"atproto",
	"repo:org.tangled.graph.attestation",
	"rpc:com.atproto.repo.createRecord?aud=*",
}

// DefaultScopes are requested for a new thimble OAuth session, following tg's
// least-privilege granular scope model:
//   - atproto: core identity/session access
//   - repo:org.tangled.graph.attestation: writing PDS write-attestations
//   - rpc:com.atproto.repo.createRecord?aud=*: minting knot service-auth JWTs
//     to post org.tangled.feed.comment records on pull requests
//   - rpc:com.atproto.repo.putRecord?aud=*: minting knot service-auth JWTs
//     to update existing summary review comments in place
var DefaultScopes = []string{
	"atproto",
	"repo:org.tangled.graph.attestation",
	"rpc:com.atproto.repo.createRecord?aud=*",
	ScopePutRecord,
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

func validateOAuthScopes(ctx context.Context, account Account, granted []string, store oauth.ClientAuthStore) error {
	if hasOAuthScopes(granted, RequiredScopes) {
		return nil
	}
	identifier := account.Handle
	if identifier == "" {
		identifier = account.DID
	}
	if err := store.DeleteSession(ctx, syntax.DID(account.DID), ""); err != nil {
		return fmt.Errorf("%w for %s; could not clear saved credentials: %w", ErrOAuthScopeMismatch, identifier, err)
	}
	return fmt.Errorf("%w; signed out %s; run \"thimble auth login %s\" again", ErrOAuthScopeMismatch, identifier, identifier)
}
