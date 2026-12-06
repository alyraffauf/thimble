package scope

import (
	"context"
	"fmt"
	"strings"

	"github.com/alyraffauf/thimble/internal/atpref"
	"github.com/alyraffauf/thimble/internal/config"
)

// RepoMetadata is the minimal resolved repository information returned by
// Resolver.GetRepoByName so scope resolution stays decoupled from tangledclient
// and daemon storage.
type RepoMetadata struct {
	RepoDID    string
	OwnerDID   string
	Slug       string
	Name       string
	KnotHost   string
	Visibility string
}

// UnresolvedRepo records a configured owner/slug repo whose owner resolved but
// whose remote repo metadata lookup failed.
type UnresolvedRepo struct {
	Raw string
	Err error
}

// ResolveResult holds the canonicalized scope sets plus resolved and unresolved
// repository metadata so callers can choose whether to cache or fail.
type ResolveResult struct {
	Scope           Resolved
	ResolvedRepos   []RepoMetadata
	UnresolvedRepos []UnresolvedRepo
}

// Resolver is the narrow two-method lookup contract required for scope
// canonicalization.
type Resolver interface {
	ResolveAccount(ctx context.Context, handleOrDID string) (did string, handle string, err error)
	GetRepoByName(ctx context.Context, ownerDID, slug string) (RepoMetadata, error)
}

// Resolve canonicalizes configured DIDs and DID-pinned repo entries without
// performing SQLite cache writes or daemon startup policy. Account handles are
// rejected; only configured bot DIDs in mentions.accounts are looked up to
// discover their current handle for matching @handle mentions in comments.
func Resolve(ctx context.Context, cfg config.Config, resolver Resolver) (ResolveResult, error) {
	res := Resolved{
		OwnerDIDs:        make(map[string]struct{}),
		RepoDIDs:         make(map[string]struct{}),
		RepoOwnerSlugs:   make(map[string]struct{}),
		AuthorDIDs:       make(map[string]struct{}),
		IgnoreAuthorDIDs: make(map[string]struct{}),
		OnNewPR:          cfg.Triggers.OnNewPR,
		OnNewPatch:       cfg.Triggers.OnNewPatch,
		MentionsEnabled:  cfg.Mentions.Enabled,
		MentionDIDs:      make(map[string]struct{}),
		MentionHandles:   make(map[string]struct{}),
		MentionScope:     cfg.Mentions.Scope,
		AllowedCallers:   cfg.Mentions.AllowedCallers,
		AllowlistDIDs:    make(map[string]struct{}),
	}

	addDIDList := func(label string, items []string, dst map[string]struct{}) error {
		for _, item := range items {
			raw := strings.TrimSpace(item)
			if raw == "" {
				continue
			}
			did, err := atpref.ParseDID(raw)
			if err != nil {
				return fmt.Errorf("%s: %w", label, err)
			}
			dst[did] = struct{}{}
		}
		return nil
	}

	if err := addDIDList("scope.owners", cfg.Scope.Owners, res.OwnerDIDs); err != nil {
		return ResolveResult{}, err
	}
	if err := addDIDList("scope.authors", cfg.Scope.Authors, res.AuthorDIDs); err != nil {
		return ResolveResult{}, err
	}
	if err := addDIDList("scope.ignore_authors", cfg.Scope.IgnoreAuthors, res.IgnoreAuthorDIDs); err != nil {
		return ResolveResult{}, err
	}
	if err := addDIDList("mentions.allowlist", cfg.Mentions.Allowlist, res.AllowlistDIDs); err != nil {
		return ResolveResult{}, err
	}

	for _, item := range cfg.Mentions.Accounts {
		raw := strings.TrimSpace(item)
		if raw == "" {
			continue
		}
		did, err := atpref.ParseDID(raw)
		if err != nil {
			return ResolveResult{}, fmt.Errorf("mentions.accounts: %w", err)
		}
		res.MentionDIDs[did] = struct{}{}
		if cfg.Mentions.Enabled {
			resolvedDID, handle, err := resolver.ResolveAccount(ctx, did)
			if err != nil {
				return ResolveResult{}, fmt.Errorf("resolve mentions.accounts %q: %w", did, err)
			}
			if resolvedDID != "" && resolvedDID != did {
				return ResolveResult{}, fmt.Errorf("resolve mentions.accounts %q: directory returned mismatched DID %q", did, resolvedDID)
			}
			if handle != "" {
				res.MentionHandles[normalizeHandle(handle)] = struct{}{}
			}
		}
	}

	var resolvedRepos []RepoMetadata
	var unresolvedRepos []UnresolvedRepo

	for _, entry := range cfg.Scope.Repos {
		raw := strings.TrimSpace(entry)
		if raw == "" {
			continue
		}
		ref, err := atpref.ParseDIDRepoRef(raw)
		if err != nil {
			return ResolveResult{}, fmt.Errorf("scope.repos: %w", err)
		}
		if ref.IsDID() {
			res.RepoDIDs[ref.DID] = struct{}{}
			continue
		}
		ownerDID := ref.Owner
		res.RepoOwnerSlugs[RepoKey(ownerDID, ref.Slug)] = struct{}{}

		meta, err := resolver.GetRepoByName(ctx, ownerDID, ref.Slug)
		if err != nil {
			unresolvedRepos = append(unresolvedRepos, UnresolvedRepo{Raw: raw, Err: err})
			continue
		}
		res.RepoDIDs[meta.RepoDID] = struct{}{}
		resolvedRepos = append(resolvedRepos, meta)
	}

	return ResolveResult{
		Scope:           res,
		ResolvedRepos:   resolvedRepos,
		UnresolvedRepos: unresolvedRepos,
	}, nil
}
