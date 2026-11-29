package dense

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"

	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

// CleanupDue is a primary-key read, including when a ready scope stays idle.
func CleanupDue(ctx context.Context, db *sql.DB, scope knowl.ScopeRef, now time.Time) (bool, error) {
	var due bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM knowl_dense_targets WHERE scope=$1 AND gc_after<=$2)`, scope, now.UnixMilli()).Scan(&due)
	return due, err
}

// Cleanup removes at most one batch of unreachable vectors. The caller holds
// the same scoped write transaction used by commits and checkpoints. Retain
// one useful prior revision while a page replacement can reuse its passages.
func Cleanup(ctx context.Context, tx *sql.Tx, scope knowl.ScopeRef, now time.Time) (bool, error) {
	const batch = 64
	var space, page, revision string
	var next int
	err := tx.QueryRowContext(ctx, `SELECT r.space,r.page_id,r.revision,r.next_ordinal
		FROM knowl_dense_revisions r
		LEFT JOIN knowl_dense_pages p ON p.scope=r.scope AND p.space=r.space AND p.page_id=r.page_id
		LEFT JOIN knowl_dense_revisions pending ON pending.scope=p.scope AND pending.space=p.space
		  AND pending.page_id=p.page_id AND pending.revision=p.revision
		WHERE r.scope=$1 AND (r.claim_token='' OR r.lease_until <= $2) AND (p.revision IS NULL OR p.revision<>r.revision)
		  AND (p.revision IS NULL OR pending.complete OR r.next_ordinal=0 OR r.revision<>(
		    SELECT old.revision FROM knowl_dense_revisions old
		    WHERE old.scope=r.scope AND old.space=r.space AND old.page_id=r.page_id AND old.revision<>p.revision
		    ORDER BY old.next_ordinal DESC,old.revision LIMIT 1))
		ORDER BY r.space,r.page_id,r.revision LIMIT 1`, scope, now.UnixMilli()).Scan(&space, &page, &revision, &next)
	if errors.Is(err, sql.ErrNoRows) {
		// Commits and publication wake GC. Otherwise only an abandoned claim
		// reaching expiry can make another unreachable revision collectible.
		_, err = tx.ExecContext(ctx, `UPDATE knowl_dense_targets SET gc_after=coalesce((
    SELECT min(r.lease_until) FROM knowl_dense_revisions r WHERE r.scope=$1
    AND r.claim_token<>'' AND r.lease_until>$2 AND NOT EXISTS (
      SELECT 1 FROM knowl_dense_pages p WHERE p.scope=r.scope AND p.space=r.space
      AND p.page_id=r.page_id AND p.revision=r.revision)), $3) WHERE scope=$1`, scope, now.UnixMilli(), int64(math.MaxInt64))
		return false, err
	}
	if err != nil {
		return false, err
	}
	keep := max(0, next-batch)
	_, err = tx.ExecContext(ctx, `DELETE FROM knowl_dense_chunks WHERE scope=$1 AND space=$2 AND page_id=$3 AND revision=$4 AND ordinal >= $5`, scope, space, page, revision, keep)
	if err != nil {
		return false, err
	}
	if keep == 0 {
		_, err = tx.ExecContext(ctx, `DELETE FROM knowl_dense_revisions WHERE scope=$1 AND space=$2 AND page_id=$3 AND revision=$4`, scope, space, page, revision)
	} else {
		// A later canonical edit can make this exact revision current again.
		// The remaining contiguous prefix is a resumable checkpoint.
		_, err = tx.ExecContext(ctx, `UPDATE knowl_dense_revisions SET next_ordinal=$1,complete=FALSE,
		  claim_token='',lease_until=0,failure_reason='' WHERE scope=$2 AND space=$3 AND page_id=$4 AND revision=$5`,
			keep, scope, space, page, revision)
	}
	return err == nil, err
}
