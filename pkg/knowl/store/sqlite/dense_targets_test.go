package sqlite

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/searchtest"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/storetest"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

func TestSQLiteDenseTargets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "targets.db")
	storetest.RunDenseTargets(t, func(model string) (*sql.DB, func(knowl.WorkspaceSnapshot) error, func() error) {
		var options []app.EmbeddingOptions
		if model != "" {
			options = []app.EmbeddingOptions{{Provider: searchtest.NativeOracleProvider{Vector: []float32{1, 0}}, FailurePolicy: app.EmbeddingStrict, Space: app.EmbeddingSpace{Model: model, Revision: "1", Dimensions: 2}}}
		}
		store, err := Open(t.Context(), path, options...)
		if err != nil {
			t.Fatal(err)
		}
		return store.db, func(snapshot knowl.WorkspaceSnapshot) error { return store.rebuildLexical(t.Context(), snapshot) }, store.Close
	})
}

func TestSQLiteDenseBatches(t *testing.T) {
	path := filepath.Join(t.TempDir(), "batches.db")
	storetest.RunDenseBatches(t, func(provider app.EmbeddingProvider) storetest.DenseBatchStore {
		store, err := Open(t.Context(), path, app.EmbeddingOptions{Provider: provider, FailurePolicy: app.EmbeddingStrict, Space: app.EmbeddingSpace{Model: "checkpoint-model", Revision: "1", Dimensions: 2}})
		if err != nil {
			t.Fatal(err)
		}
		return storetest.DenseBatchStore{DB: store.db, Write: func(s knowl.WorkspaceSnapshot) error { return store.rebuildLexical(t.Context(), s) }, Step: store.ProcessDenseBatch, Close: store.Close}
	})
}

func TestDensePublication(t *testing.T) {
	store, err := Open(t.Context(), filepath.Join(t.TempDir(), "publication.db"), app.EmbeddingOptions{Provider: searchtest.NativeOracleProvider{Vector: []float32{1, 0}}, FailurePolicy: app.EmbeddingStrict, Space: app.EmbeddingSpace{Model: "publication-model", Dimensions: 2, Revision: "1"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	write := func(snapshot knowl.WorkspaceSnapshot) error { return store.rebuildLexical(t.Context(), snapshot) }
	storetest.RunDenseRecoveryFence(t, store)
	storetest.RunDensePublication(t, store.db, store, write)
	reader, err := sql.Open("sqlite", store.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	const scope knowl.ScopeRef = "pinned-generation"
	ctx := t.Context()
	storetest.RunDenseReadSnapshot(t, store, write, func() error {
		changed, err := store.CleanupDenseBatch(ctx, scope)
		if !changed {
			t.Fatal("stale revision not reclaimed")
		}
		return err
	}, func() *sql.Tx {
		tx, err := reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}, func(tx *sql.Tx) error {
		pub, err := readDenseProjectionTx(ctx, tx, scope, store.embedding.Fingerprint, 2)
		if !pub.Revisioned {
			t.Fatal("read did not admit revision")
		}
		return err
	}, func(tx *sql.Tx) (string, error) {
		matches, err := rankDensePagesTx(ctx, tx, scope, store.embedding.Fingerprint, [][]float32{{1, 0}}, nil, 1, true)
		if len(matches) != 1 {
			t.Fatalf("matches=%+v err=%v", matches, err)
		}
		return matches[0].Evidence.PageDigest, err
	})
}
