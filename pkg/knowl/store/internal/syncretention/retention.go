// Package syncretention keeps the recovery and staging retention rules identical.
package syncretention

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

// PendingReady is the recoverable tail between finalization and source readiness.
const PendingReady = `(staging_state=0 AND maintenance_ready AND EXISTS (
 SELECT 1 FROM knowl_source_lifecycle AS lifecycle
 JOIN knowl_sources AS source ON source.scope = knowl_sync_runs.scope AND source.source_id = knowl_sync_runs.source_id
 WHERE lifecycle.scope = knowl_sync_runs.scope AND lifecycle.source_id = knowl_sync_runs.source_id
 AND lifecycle.adapter = CASE source.source_type WHEN 'filesystem' THEN 'wiki-filesystem' WHEN 'git' THEN 'git' WHEN 'llms-txt' THEN 'llms-txt' END
 AND lifecycle.state = 'active' AND lifecycle.config_digest = knowl_sync_runs.config_digest AND NOT lifecycle.ready
))`

const eligible = `scope=$1 AND staging_state < 2 AND status IN ('succeeded','failed')
 AND EXISTS (SELECT 1 FROM knowl_sources s WHERE s.scope=knowl_sync_runs.scope
 AND s.source_id=knowl_sync_runs.source_id AND s.last_success_run_id<>knowl_sync_runs.run_id
 AND s.source_type IN ('git','filesystem','llms-txt'))
 AND NOT (status='succeeded' AND ` + PendingReady + `)`

func Scopes(ctx context.Context, db *sql.DB) ([]knowl.ScopeRef, error) {
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT scope FROM knowl_sync_runs WHERE staging_state < 2 AND status IN ('succeeded','failed') ORDER BY scope`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var scopes []knowl.ScopeRef
	for rows.Next() {
		var s knowl.ScopeRef
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		scopes = append(scopes, s)
	}
	return scopes, rows.Err()
}

func CheckReadable(ctx context.Context, tx *sql.Tx, scope knowl.ScopeRef, id knowl.SyncRunID) error {
	var state int
	err := tx.QueryRowContext(ctx, `SELECT staging_state FROM knowl_sync_runs WHERE scope=$1 AND run_id=$2`, scope, id).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return app.ErrSyncRunNotFound
	}
	if err != nil {
		return err
	}
	if state != 0 {
		return app.ErrSyncStateTransition
	}
	return nil
}

type LockSource func(context.Context, *sql.Tx, knowl.ScopeRef, string) error

func Batch(ctx context.Context, db *sql.DB, scope knowl.ScopeRef, limit int, lock LockSource) (app.SyncPruneResult, error) {
	var zero app.SyncPruneResult
	if strings.TrimSpace(string(scope)) == "" || limit <= 0 {
		return zero, app.ErrSourceInvalid
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return zero, err
	}
	defer func() { _ = tx.Rollback() }()
	var id, source string
	err = tx.QueryRowContext(ctx, `SELECT run_id,source_id FROM knowl_sync_runs WHERE `+eligible+` ORDER BY staging_state DESC,run_id LIMIT 1`, scope).Scan(&id, &source)
	if errors.Is(err, sql.ErrNoRows) {
		return zero, nil
	}
	if err != nil {
		return zero, err
	}
	if lock != nil {
		if err = lock(ctx, tx, scope, source); err != nil {
			return zero, err
		}
	}
	// Revalidate after any wait. Mark and remove the first rows atomically.
	var claimed string
	err = tx.QueryRowContext(ctx, `UPDATE knowl_sync_runs SET staging_state=1 WHERE `+eligible+` AND run_id=$2 AND source_id=$3 RETURNING run_id`, scope, id, source).Scan(&claimed)
	if errors.Is(err, sql.ErrNoRows) {
		return app.SyncPruneResult{More: true}, nil
	}
	if err != nil {
		return zero, err
	}
	var removed int64
	for _, table := range []string{"knowl_sync_seen", "knowl_sync_candidates"} {
		remaining := int64(limit) - removed
		if remaining == 0 {
			break
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE run_id=$1 AND document_id IN
 (SELECT document_id FROM `+table+` WHERE run_id=$1 ORDER BY document_id LIMIT $2)`, id, remaining)
		if err != nil {
			return zero, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return zero, err
		}
		removed += n
	}
	if removed < int64(limit) {
		if _, err = tx.ExecContext(ctx, `UPDATE knowl_sync_runs SET staging_state=2 WHERE run_id=$1`, id); err != nil {
			return zero, err
		}
	}
	if err = tx.Commit(); err != nil {
		return zero, err
	}
	return app.SyncPruneResult{Removed: removed, More: true}, nil
}
