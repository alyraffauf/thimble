package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/scope"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// ResolveScope canonicalizes configured handles, DIDs, and owner/repo entries.
func ResolveScope(ctx context.Context, cfg config.Config, api TangledAPI, st *store.Store, logger *slog.Logger) (scope.Resolved, error) {
	if logger == nil {
		logger = slog.Default()
	}

	res := scope.Resolved{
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

	resolveList := func(label string, items []string, dstDID map[string]struct{}, dstHandle map[string]struct{}) error {
		for _, item := range items {
			raw := strings.TrimSpace(item)
			if raw == "" {
				continue
			}
			did, handle, err := api.ResolveAccount(ctx, raw)
			if err != nil {
				return fmt.Errorf("resolve %s %q: %w", label, raw, err)
			}
			dstDID[did] = struct{}{}
			if dstHandle != nil {
				if handle != "" {
					dstHandle[strings.ToLower(handle)] = struct{}{}
				}
				if !strings.HasPrefix(raw, "did:") {
					dstHandle[strings.ToLower(strings.TrimPrefix(raw, "@"))] = struct{}{}
				}
			}
		}
		return nil
	}

	if err := resolveList("scope.owners", cfg.Scope.Owners, res.OwnerDIDs, nil); err != nil {
		return scope.Resolved{}, err
	}
	if err := resolveList("scope.authors", cfg.Scope.Authors, res.AuthorDIDs, nil); err != nil {
		return scope.Resolved{}, err
	}
	if err := resolveList("scope.ignore_authors", cfg.Scope.IgnoreAuthors, res.IgnoreAuthorDIDs, nil); err != nil {
		return scope.Resolved{}, err
	}
	if err := resolveList("mentions.accounts", cfg.Mentions.Accounts, res.MentionDIDs, res.MentionHandles); err != nil {
		return scope.Resolved{}, err
	}
	if err := resolveList("mentions.allowlist", cfg.Mentions.Allowlist, res.AllowlistDIDs, nil); err != nil {
		return scope.Resolved{}, err
	}

	for _, entry := range cfg.Scope.Repos {
		raw := strings.TrimSpace(entry)
		if raw == "" {
			continue
		}
		if strings.HasPrefix(raw, "did:") {
			if _, err := syntax.ParseDID(raw); err != nil {
				return scope.Resolved{}, fmt.Errorf("invalid repo DID %q: %w", raw, err)
			}
			res.RepoDIDs[raw] = struct{}{}
			continue
		}
		ownerPart, slug, ok := strings.Cut(raw, "/")
		if !ok || ownerPart == "" || slug == "" {
			return scope.Resolved{}, fmt.Errorf("scope.repos entry %q must be a repo DID or owner/repo", raw)
		}
		ownerDID, _, err := api.ResolveAccount(ctx, ownerPart)
		if err != nil {
			return scope.Resolved{}, fmt.Errorf("resolve repo owner %q in %q: %w", ownerPart, raw, err)
		}
		res.RepoOwnerSlugs[scope.RepoKey(ownerDID, slug)] = struct{}{}

		meta, err := api.GetRepoByName(ctx, ownerDID, slug)
		if err != nil {
			logger.Warn("could not pre-resolve repo DID; will match by owner/slug once observed", "repo", raw, "err", err)
			continue
		}
		res.RepoDIDs[meta.RepoDID] = struct{}{}
		if st != nil {
			_ = st.UpsertRepo(ctx, store.RepoRecord{
				RepoDID:    meta.RepoDID,
				OwnerDID:   meta.OwnerDID,
				Slug:       meta.Slug,
				Name:       meta.Name,
				KnotHost:   meta.KnotHost,
				Visibility: meta.Visibility,
			})
		}
	}

	return res, nil
}
