package postgres

import (
	"context"
	"database/sql"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/store/internal/dense"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

// CleanupDenseBatch reclaims one bounded batch of superseded projection work.
func (store *Store) CleanupDenseBatch(ctx context.Context, scope knowl.ScopeRef) (bool, error) {
	now := time.Now()
	due, err := dense.CleanupDue(ctx, store.db, scope, now)
	if err != nil || !due {
		return false, err
	}
	var changed bool
	err = store.withDenseWrite(ctx, scope, func(tx *sql.Tx) error {
		var err error
		changed, err = dense.Cleanup(ctx, tx, scope, now)
		return err
	})
	return changed && err == nil, err
}
