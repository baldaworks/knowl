package dense

import (
	"context"
	"database/sql"

	"github.com/baldaworks/knowl/pkg/knowl/store/internal/hybrid"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

// ReadStatistics uses the same snapshot/model admission as retrieval.
// The bool indicates whether the resumable projection supplied the status.
func ReadStatistics(ctx context.Context, tx *sql.Tx, engine *hybrid.Engine, scope knowl.ScopeRef, result *knowl.ProjectionStatistics) bool {
	state, ready, err := ReadPublication(ctx, tx, scope, engine.Fingerprint, engine.Space.Dimensions, false)
	if err != nil {
		result.EmbeddingStatus = knowl.ProjectionStatisticsInvalid
		return true
	}
	if !ready {
		var pending bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM knowl_dense_targets WHERE scope=$1)
			AND NOT EXISTS(SELECT 1 FROM knowl_embedding_state WHERE scope=$1)`, scope).Scan(&pending)
		if err != nil {
			result.EmbeddingStatus = knowl.ProjectionStatisticsInvalid
			return true
		}
		if pending {
			result.EmbeddingStatus = knowl.ProjectionStatisticsIncomplete
		}
		return pending
	}
	var embedded, chunks int64
	err = tx.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(r.next_ordinal),0)
		FROM knowl_dense_pages p JOIN knowl_dense_revisions r USING(scope,space,page_id,revision)
		WHERE p.scope=$1 AND p.space=$2 AND r.complete AND r.next_ordinal>0`, scope, engine.Fingerprint).Scan(&embedded, &chunks)
	if err != nil || chunks != int64(state.ChunkCount) {
		result.EmbeddingStatus = knowl.ProjectionStatisticsInvalid
		return true
	}
	result.EmbeddingStatus = knowl.ProjectionStatisticsReady
	result.EmbeddedPages = embedded
	result.Chunks = chunks
	return true
}
