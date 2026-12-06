package daemon

import (
	"context"
	"log/slog"

	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/scope"
)

type scopeResolverAdapter struct {
	api TangledAPI
}

func (a scopeResolverAdapter) ResolveAccount(ctx context.Context, handleOrDID string) (string, string, error) {
	return a.api.ResolveAccount(ctx, handleOrDID)
}

func (a scopeResolverAdapter) GetRepoByName(ctx context.Context, ownerDID, slug string) (scope.RepoMetadata, error) {
	meta, err := a.api.GetRepoByName(ctx, ownerDID, slug)
	if err != nil {
		return scope.RepoMetadata{}, err
	}
	return scope.RepoMetadata{
		RepoDID:    meta.RepoDID,
		OwnerDID:   meta.OwnerDID,
		Slug:       meta.Slug,
		Name:       meta.Name,
		KnotHost:   meta.KnotHost,
		Visibility: meta.Visibility,
	}, nil
}

// resolveScope canonicalizes configured DIDs and DID-pinned owner/repo entries
// for daemon startup.
func resolveScope(ctx context.Context, cfg config.Config, api TangledAPI, logger *slog.Logger) (scope.Resolved, error) {
	if logger == nil {
		logger = slog.Default()
	}

	resolved, err := scope.Resolve(ctx, cfg, scopeResolverAdapter{api: api})
	if err != nil {
		return scope.Resolved{}, err
	}
	for _, unresolved := range resolved.UnresolvedRepos {
		logger.Warn("could not pre-resolve repo DID; will match by owner/slug once observed", "repo", unresolved.Raw, "err", unresolved.Err)
	}
	return resolved.Scope, nil
}
