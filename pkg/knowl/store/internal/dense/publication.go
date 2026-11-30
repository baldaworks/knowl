package dense

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/hybrid"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

type rowReader interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// ReadPublication checks only the scalar publication marker within the caller's
// lexical snapshot. Completeness and integrity are established by Publish.
func ReadPublication(ctx context.Context, tx rowReader, scope knowl.ScopeRef, space string, dimensions int, serving bool) (hybrid.ProjectionState, bool, error) {
	var state hybrid.ProjectionState
	var ready, matching bool
	var retained int
	err := tx.QueryRowContext(ctx, `SELECT t.ready, t.ready_chunks, t.retained_chunks,
		CASE WHEN octet_length(t.snapshot_digest)=64 THEN t.snapshot_digest ELSE '' END,
		COALESCE(t.snapshot_digest=p.snapshot_digest AND t.space=$1 AND t.dimensions=$2,FALSE)
		FROM knowl_dense_targets t LEFT JOIN knowl_projection_state p ON p.scope=t.scope WHERE t.scope=$3`,
		space, dimensions, scope).Scan(&ready, &state.ChunkCount, &retained, &state.SnapshotDigest, &matching)
	if errors.Is(err, sql.ErrNoRows) {
		return state, false, nil
	}
	if err != nil {
		return state, false, err
	}
	_, digestErr := hex.DecodeString(state.SnapshotDigest)
	if !matching || len(state.SnapshotDigest) != 64 || digestErr != nil || state.ChunkCount < 0 || (!ready && state.ChunkCount != 0) {
		return state, false, &app.EmbeddingError{Code: knowl.RetrievalProjectionDrift}
	}
	// Retrieval may use unchanged memberships from the last successful publication.
	// Repair and readiness checks always require the entire new generation.
	if serving && !ready && retained > 0 {
		state.ChunkCount, ready = retained, true
	}
	if ready {
		state.Space = space
		state.Dimensions = dimensions
		state.Mode = knowl.RetrievalHybrid
	}
	return state, ready, nil
}

// PendingReason returns only allowlisted diagnostics of desired revisions.
func PendingReason(ctx context.Context, tx rowReader, scope knowl.ScopeRef, space string) error {
	var reason knowl.RetrievalFailure
	err := tx.QueryRowContext(ctx, `SELECT CASE WHEN octet_length(r.failure_reason)<=64 THEN r.failure_reason ELSE '' END
		FROM knowl_dense_revisions r JOIN knowl_dense_pages p USING(scope,space,page_id,revision)
		WHERE r.scope=$1 AND r.space=$2 AND r.complete=FALSE AND r.failure_reason<>'' ORDER BY r.lease_until DESC,r.page_id LIMIT 1`, scope, space).Scan(&reason)
	if errors.Is(err, sql.ErrNoRows) {
		reason = knowl.RetrievalProjectionNotReady
	} else if err != nil {
		return err
	}
	if !app.ValidRetrievalFailure(reason) {
		reason = knowl.RetrievalProjectionDrift
	}
	return &app.EmbeddingError{Code: reason}
}

// Publish runs inside the scope writer transaction. No vector leaves storage.
// The primary key ensures that n distinct nonnegative ordinals below n are contiguous.
func Publish(ctx context.Context, tx *sql.Tx, scope knowl.ScopeRef, generation int64, space string, dimensions int) (bool, error) {
	var already bool
	var pages int
	err := tx.QueryRowContext(ctx, `SELECT t.ready,p.page_count FROM knowl_dense_targets t JOIN knowl_projection_state p
		ON p.scope=t.scope AND p.snapshot_digest=t.snapshot_digest WHERE t.scope=$1 AND t.generation=$2 AND t.space=$3 AND t.dimensions=$4`,
		scope, generation, space, dimensions).Scan(&already, &pages)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || already {
		return already, err
	}
	var pending bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM knowl_dense_revisions r JOIN knowl_dense_pages d USING(scope,space,page_id,revision)
		WHERE r.scope=$1 AND r.space=$2 AND r.complete=FALSE)`, scope, space).Scan(&pending)
	if err != nil || pending {
		return false, err
	}
	var desired, matched, chunks int64
	err = tx.QueryRowContext(ctx, `SELECT count(*),count(p.page_id),coalesce(sum(r.next_ordinal),0)
		FROM knowl_dense_pages d LEFT JOIN knowl_dense_revisions r ON r.scope=d.scope AND r.space=d.space AND r.page_id=d.page_id AND r.revision=d.revision
		LEFT JOIN knowl_pages p ON p.scope=d.scope AND p.page_id=d.page_id AND p.digest=d.page_digest AND d.space=$1 AND r.complete=TRUE AND r.claim_token='' AND r.failure_reason=''
		WHERE d.scope=$2`, space, scope).Scan(&desired, &matched, &chunks)
	if err != nil {
		return false, err
	}
	if desired != int64(pages) || matched != desired {
		return false, &app.EmbeddingError{Code: knowl.RetrievalProjectionDrift}
	}
	var actual, invalid int64
	err = tx.QueryRowContext(ctx, `SELECT count(*),count(CASE WHEN c.ordinal<0 OR c.ordinal>=r.next_ordinal OR c.dimensions<>$1 THEN 1 END)
		FROM knowl_dense_pages d JOIN knowl_dense_revisions r USING(scope,space,page_id,revision)
		JOIN knowl_dense_chunks c USING(scope,space,page_id,revision) WHERE d.scope=$2 AND d.space=$3`, dimensions, scope, space).Scan(&actual, &invalid)
	if err != nil {
		return false, err
	}
	if actual != chunks || invalid != 0 {
		return false, &app.EmbeddingError{Code: knowl.RetrievalProjectionDrift}
	}
	_, err = tx.ExecContext(ctx, `UPDATE knowl_dense_pages AS d SET served_chunks=r.next_ordinal
              FROM knowl_dense_revisions r WHERE d.scope=$1 AND d.space=$2 AND r.scope=d.scope
              AND r.space=d.space AND r.page_id=d.page_id AND r.revision=d.revision AND d.served_chunks<>r.next_ordinal`, scope, space)
	if err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE knowl_dense_targets SET ready=TRUE, retained_chunks=0, ready_chunks=$1,gc_after=0 WHERE scope=$2 AND generation=$3 AND space=$4 AND dimensions=$5
		AND snapshot_digest=(SELECT snapshot_digest FROM knowl_projection_state WHERE scope=$2)`, chunks, scope, generation, space, dimensions)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// PendingState presents a committed but incomplete target through the existing
// degraded/strict policy machinery without admitting its staged rows.
func PendingState(ctx context.Context, tx *sql.Tx, scope knowl.ScopeRef, space string, dimensions int, state hybrid.ProjectionState) (hybrid.ProjectionState, error) {
	err := PendingReason(ctx, tx, scope, space)
	var classified *app.EmbeddingError
	if state.SnapshotDigest == "" || !errors.As(err, &classified) {
		return state, err
	}
	state.Space = space
	state.Dimensions = dimensions
	state.Mode = knowl.RetrievalDegraded
	state.Reason = classified.Code
	return state, nil
}
