//go:build integration

package postgres

import (
	"database/sql"
	"github.com/baldaworks/knowl/pkg/knowl/app"
	"testing"

	"github.com/baldaworks/knowl/pkg/knowl/store/internal/storetest"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

func TestPostgresDenseTargets(t *testing.T) {
	dsn := nativeOracleContainer(t)
	storetest.RunDenseTargets(t, func(model string) (*sql.DB, func(knowl.WorkspaceSnapshot) error, func() error) {
		var options []app.EmbeddingOptions
		if model != "" {
			option := nativeOptions()
			option.Space.Model = model
			options = []app.EmbeddingOptions{option}
		}
		store, err := Open(t.Context(), dsn, options...)
		if err != nil {
			t.Fatal(err)
		}
		return store.db, func(snapshot knowl.WorkspaceSnapshot) error {
			return store.rebuildLexicalChecked(t.Context(), snapshot, nil, nil)
		}, store.Close
	})
}

func TestPostgresDenseBatches(t *testing.T) {
	dsn := nativeOracleContainer(t)
	storetest.RunDenseBatches(t, func(provider app.EmbeddingProvider) storetest.DenseBatchStore {
		store, err := Open(t.Context(), dsn, app.EmbeddingOptions{Provider: provider, FailurePolicy: app.EmbeddingStrict, Space: app.EmbeddingSpace{Model: "checkpoint-model", Revision: "1", Dimensions: 2}})
		if err != nil {
			t.Fatal(err)
		}
		return storetest.DenseBatchStore{DB: store.db, Write: func(s knowl.WorkspaceSnapshot) error { return store.rebuildLexicalChecked(t.Context(), s, nil, nil) }, Step: store.ProcessDenseBatch, Close: store.Close}
	})
}

func TestDensePublication(t *testing.T) {
	store := nativeOpen(t, nativeOracleContainer(t), nativeOptions())
	write := func(snapshot knowl.WorkspaceSnapshot) error {
		return store.rebuildLexicalChecked(t.Context(), snapshot, nil, nil)
	}
	storetest.RunDenseRecoveryFence(t, store)
	storetest.RunDensePublication(t, store.db, store, write)
	reader := store.db
	const scope knowl.ScopeRef = "pinned-generation"
	ctx := t.Context()
	storetest.RunDenseReadSnapshot(t, store, write, func() error {
		changed, err := store.CleanupDenseBatch(ctx, scope)
		if !changed {
			t.Fatal("stale revision not reclaimed")
		}
		return err
	}, func() *sql.Tx {
		tx, err := reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}, func(tx *sql.Tx) error {
		pub, err := store.readDenseProjectionTx(ctx, tx, scope, store.embedding.Fingerprint, 2)
		if !pub.Revisioned {
			t.Fatal("read did not admit revision")
		}
		return err
	}, func(tx *sql.Tx) (string, error) {
		matches, err := store.rankDensePagesTx(ctx, tx, scope, store.embedding.Fingerprint, [][]float32{{1, 0}}, nil, 1, true)
		if len(matches) != 1 {
			t.Fatalf("matches=%+v err=%v", matches, err)
		}
		return matches[0].Evidence.PageDigest, err
	})
}
