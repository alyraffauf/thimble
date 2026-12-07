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

// resolveScope canonicalizes configured account and repo DIDs for daemon
// startup.
func resolveScope(ctx context.Context, cfg config.Config, api TangledAPI, logger *slog.Logger) (scope.Resolved, error) {
	if logger == nil {
		logger = slog.Default()
	}

	return scope.Resolve(ctx, cfg, scopeResolverAdapter{api: api})
}
