package dense

import (
	"context"
	"database/sql"

	"github.com/baldaworks/knowl/pkg/knowl/store/internal/writelock"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

// WithWrite holds a backend writer transaction for scoped projection changes.
func WithWrite(ctx context.Context, db *sql.DB, mu *writelock.Mutex, scope knowl.ScopeRef, lockScope func(context.Context, *sql.Tx, knowl.ScopeRef) error, fn func(*sql.Tx) error) error {
	if err := mu.LockContext(ctx); err != nil {
		return err
	}
	defer mu.Unlock()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err = lockScope(ctx, tx, scope); err != nil {
		return err
	}
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
