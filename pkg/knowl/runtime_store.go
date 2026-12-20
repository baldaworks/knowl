package knowl

import (
	"context"
	"fmt"
	"io"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	contentfs "github.com/baldaworks/knowl/pkg/knowl/content/fs"
	"github.com/baldaworks/knowl/pkg/knowl/provider"
	"github.com/baldaworks/knowl/pkg/knowl/store/postgres"
	"github.com/baldaworks/knowl/pkg/knowl/store/sqlite"
	domain "github.com/baldaworks/knowl/pkg/knowl/types"
)

type projectionChecker interface {
	CheckProjection(ctx context.Context, snapshot domain.WorkspaceSnapshot) error
}

type operationalStore struct {
	legacy     contentfs.LegacySourceReader
	operations app.OperationStore
	index      app.SearchIndex
	sources    app.SourceStateStore
	retention  app.SyncRetentionStore
	lifecycle  app.SourceLifecycleStore
	closer     io.Closer
	checker    projectionChecker
}

func openStore(ctx context.Context, config Config) (operationalStore, error) {
	return openStoreWithWake(ctx, config, nil, nil)
}

func openStoreWithWake(ctx context.Context, config Config, wake, retry func(domain.ScopeRef)) (operationalStore, error) {
	embedding, err := embeddingStoreOptions(config.Embeddings)
	if err != nil {
		return operationalStore{}, err
	}
	timeouts, err := config.Timeouts.Normalize()
	if err != nil {
		return operationalStore{}, err
	}
	for i := range embedding {
		embedding[i].RebuildTimeout = timeouts.ProjectionRebuild
		embedding[i].WakeProjection = wake
		embedding[i].RetryProjection = retry
	}
	switch config.StoreDriver {
	case StoreSQLite:
		store, err := sqlite.Open(ctx, config.StorePath, embedding...)
		if err != nil {
			return operationalStore{}, fmt.Errorf("open sqlite operational store: %w", err)
		}
		return operationalStore{
			operations: store,
			legacy:     store,
			index:      store,
			sources:    store,
			retention:  store,
			lifecycle:  store,
			closer:     store,
			checker:    store,
		}, nil
	case StorePostgres:
		store, err := postgres.Open(ctx, config.PostgresDSN, embedding...)
		if err != nil {
			return operationalStore{}, fmt.Errorf("open postgres operational store: %w", err)
		}
		return operationalStore{
			operations: store,
			legacy:     store,
			index:      store,
			sources:    store,
			retention:  store,
			lifecycle:  store,
			closer:     store,
			checker:    store,
		}, nil
	default:
		return operationalStore{}, fmt.Errorf("unsupported store driver %q", config.StoreDriver)
	}
}

// RebuildProjection replaces the configured rebuildable search projection from
// one canonical workspace snapshot without starting a Host.
func RebuildProjection(ctx context.Context, config Config, snapshot domain.WorkspaceSnapshot) error {
	store, err := openStore(ctx, config)
	if err != nil {
		return err
	}
	defer func() { _ = store.closer.Close() }()
	if err := store.index.Rebuild(ctx, snapshot); err != nil {
		return fmt.Errorf("rebuild search projection: %w", err)
	}
	return nil
}

func ensureProjection(ctx context.Context, index app.SearchIndex, checker projectionChecker, snapshot domain.WorkspaceSnapshot) error {
	if checker == nil {
		return fmt.Errorf("operational store does not expose projection readiness")
	}
	if err := checker.CheckProjection(ctx, snapshot); err == nil {
		return nil
	}
	if err := index.Rebuild(ctx, snapshot); err != nil {
		return fmt.Errorf("rebuild search projection: %w", err)
	}
	if err := checker.CheckProjection(ctx, snapshot); err != nil {
		return fmt.Errorf("verify search projection: %w", err)
	}
	return nil
}

func embeddingStoreOptions(config EmbeddingsConfig) ([]app.EmbeddingOptions, error) {
	normalized, err := config.Normalize()
	if err != nil {
		return nil, err
	}
	if !normalized.Enabled {
		return nil, nil
	}
	credential, err := normalized.Credential()
	if err != nil {
		return nil, err
	}
	client, err := provider.NewEmbeddingClient(provider.EmbeddingClientOptions{Endpoint: normalized.Endpoint, Space: normalized.Space(), APIKey: credential})
	if err != nil {
		return nil, err
	}
	return []app.EmbeddingOptions{{Provider: client, Space: normalized.Space(), FailurePolicy: normalized.FailurePolicy}}, nil
}
