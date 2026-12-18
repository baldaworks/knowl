//go:build integration

package reconcile

import (
	"testing"

	"github.com/baldaworks/knowl/pkg/knowl/store/postgres"
	"github.com/testcontainers/testcontainers-go"
	pgcontainer "github.com/testcontainers/testcontainers-go/modules/postgres"
)

func TestPostgresRetentionPreservesNextSync(t *testing.T) {
	ctx := t.Context()
	container, err := pgcontainer.Run(ctx, "pgvector/pgvector:0.8.2-pg16@sha256:00ba258a66dac104fd5171074a0084462a64a1369d8513f3d0a634e2f24d15bc", pgcontainer.WithDatabase("retention"), pgcontainer.WithUsername("knowl"), pgcontainer.WithPassword("knowl"), pgcontainer.BasicWaitStrategies(), pgcontainer.WithSQLDriver("pgx"))
	if err != nil {
		t.Fatal(err)
	}
	testcontainers.CleanupContainer(t, container)
	dsn, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	store, err := postgres.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	checkRetentionRecovery(t, func(prune bool) *verticalEnv {
		env := newVerticalEnv(t)
		if prune {
			env.scope = "pruned"
			env.runSequence = 100
		}
		env.state, env.search = store, store
		env.service.state, env.service.search = store, store
		return env
	})
}
