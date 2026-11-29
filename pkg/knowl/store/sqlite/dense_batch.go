package sqlite

import (
	"context"
	"database/sql"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/dense"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

// ProcessDenseBatch checkpoints at most one model batch for this scope.
func (store *Store) ProcessDenseBatch(ctx context.Context, scope knowl.ScopeRef) (bool, error) {
	if err := validateScope(scope); err != nil {
		return false, err
	}
	worker := dense.BatchWorker{DB: store.db, Engine: store.embedding, Write: store.withDenseWrite}
	return worker.Process(ctx, scope)
}
func (store *Store) withDenseWrite(ctx context.Context, scope knowl.ScopeRef, fn func(*sql.Tx) error) error {
	return dense.WithWrite(ctx, store.db, &store.mu, scope, lockDenseWriter, fn)
}

// Acquire a RESERVED writer lock before any scoped reads, including across
// independent connections to the same SQLite database.
func lockDenseWriter(ctx context.Context, tx *sql.Tx, scope knowl.ScopeRef) error {
	_, err := tx.ExecContext(ctx, `UPDATE knowl_dense_targets SET ready=ready WHERE scope=$1 AND FALSE`, scope)
	return err
}

// DenseTargetGeneration identifies the lexical commit observed by the reconciler.
func (store *Store) DenseTargetGeneration(ctx context.Context, scope knowl.ScopeRef) (int64, error) {
	if err := validateScope(scope); err != nil {
		return 0, err
	}
	if store.embedding == nil {
		return 0, nil
	}
	var generation int64
	err := store.db.QueryRowContext(ctx, `SELECT generation FROM knowl_dense_targets WHERE scope=$1 AND space=$2 AND dimensions=$3`, scope, store.embedding.Fingerprint, store.embedding.Space.Dimensions).Scan(&generation)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return generation, err
}

// PublishDenseTarget admits only the observed generation after all desired revisions complete.
func (store *Store) PublishDenseTarget(ctx context.Context, scope knowl.ScopeRef, generation int64) (bool, error) {
	if err := validateScope(scope); err != nil {
		return false, err
	}
	if store.embedding == nil || generation <= 0 {
		return false, nil
	}
	var ready bool
	err := store.withDenseWrite(ctx, scope, func(tx *sql.Tx) error {
		var err error
		ready, err = dense.Publish(ctx, tx, scope, generation, store.embedding.Fingerprint, store.embedding.Space.Dimensions)
		return err
	})
	return ready && err == nil, err
}
