package knowl

import (
	"context"
	"errors"
	"fmt"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	domain "github.com/baldaworks/knowl/pkg/knowl/types"
)

// v0.9.0 normalized top-level Git sources twice. Keep that identity only
// when a stored source proves it used this exact configuration. Never grant
// a rebind or change the identity of an explicitly scoped source.
func (config *Config) preserveLegacyGitIdentity(ctx context.Context, store app.SourceStateStore) error {
	if !config.scopeRegistry.legacyLayout {
		return nil
	}
	changed := false
	for i, source := range config.Sources {
		if source.Type != domain.SourceTypeGit {
			continue
		}
		status, err := store.SourceStatus(ctx, config.Scope, source.ID)
		if errors.Is(err, app.ErrSourceNotFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read legacy git identity: %w", err)
		}
		if status.RepositoryIdentity == source.Config.Git.RepositoryID || status.Type != domain.SourceTypeGit {
			continue
		}
		previous, err := normalizeSources(config.Workspace, "", []domain.Source{source})
		if err != nil {
			return err
		}
		if previous[0].Config.Git.RepositoryID == status.RepositoryIdentity && previous[0].ConfigDigest == status.ConfigDigest {
			config.Sources[i] = previous[0]
			changed = true
		}
	}
	if changed {
		config.Scopes[0].Sources = cloneSources(config.Sources)
		scopes := config.scopeRegistry.All()
		scopes[0].Sources = cloneSources(config.Sources)
		config.scopeRegistry = newScopeRegistry(config.DefaultScopeName, scopes, true)
	}
	return nil
}
