package scope

import (
	"context"
	"fmt"
	"strings"

	"github.com/alyraffauf/thimble/internal/atpref"
	"github.com/alyraffauf/thimble/internal/config"
)

// Resolver is the narrow lookup contract required for scope canonicalization.
type Resolver interface {
	ResolveAccount(ctx context.Context, handleOrDID string) (did string, handle string, err error)
}

// Resolve canonicalizes configured account and repo DIDs without
// performing SQLite cache writes or daemon startup policy. Account handles are
// rejected; only configured bot DIDs in mentions.accounts are looked up to
// discover their current handle for matching @handle mentions in comments.
func Resolve(ctx context.Context, cfg config.Config, resolver Resolver) (Resolved, error) {
	res := Resolved{
		OwnerDIDs:        make(map[string]struct{}),
		RepoDIDs:         make(map[string]struct{}),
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
		return Resolved{}, err
	}
	if err := addDIDList("scope.authors", cfg.Scope.Authors, res.AuthorDIDs); err != nil {
		return Resolved{}, err
	}
	if err := addDIDList("scope.ignore_authors", cfg.Scope.IgnoreAuthors, res.IgnoreAuthorDIDs); err != nil {
		return Resolved{}, err
	}
	if err := addDIDList("mentions.allowlist", cfg.Mentions.Allowlist, res.AllowlistDIDs); err != nil {
		return Resolved{}, err
	}

	for _, item := range cfg.Mentions.Accounts {
		raw := strings.TrimSpace(item)
		if raw == "" {
			continue
		}
		did, err := atpref.ParseDID(raw)
		if err != nil {
			return Resolved{}, fmt.Errorf("mentions.accounts: %w", err)
		}
		res.MentionDIDs[did] = struct{}{}
		if cfg.Mentions.Enabled {
			resolvedDID, handle, err := resolver.ResolveAccount(ctx, did)
			if err != nil {
				return Resolved{}, fmt.Errorf("resolve mentions.accounts %q: %w", did, err)
			}
			if resolvedDID != "" && resolvedDID != did {
				return Resolved{}, fmt.Errorf("resolve mentions.accounts %q: directory returned mismatched DID %q", did, resolvedDID)
			}
			if handle != "" {
				res.MentionHandles[normalizeHandle(handle)] = struct{}{}
			}
		}
	}

	if err := addDIDList("scope.repos", cfg.Scope.Repos, res.RepoDIDs); err != nil {
		return Resolved{}, err
	}

	return res, nil
}
