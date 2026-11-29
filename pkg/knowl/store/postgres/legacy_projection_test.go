//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/hybrid"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/projectionmeta"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

type priorProjection struct {
	lexical lexicalObservation
	state   *hybrid.ProjectionState
	chunks  []hybrid.Chunk
	pages   []knowl.PageSnapshot
}

func (store *Store) previousProjection(ctx context.Context, scope knowl.ScopeRef) (priorProjection, error) {
	var prior priorProjection
	if err := store.verifyNativeVectors(ctx); err != nil {
		return prior, err
	}
	tx, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return prior, err
	}
	defer func() { _ = tx.Rollback() }()
	lexical, err := projectionStatusUsing(ctx, tx, scope)
	if err != nil {
		if ctx.Err() != nil {
			return prior, ctx.Err()
		}
		if errors.Is(err, ErrProjectionNotReady) {
			return prior, nil
		}
		return prior, err
	}
	prior.lexical = lexicalObservation{exists: true, digest: lexical.SnapshotDigest}
	if err := tx.QueryRowContext(ctx, `SELECT xmin::text FROM knowl_projection_state WHERE scope=$1`, scope).Scan(&prior.lexical.version); err != nil {
		return priorProjection{}, err
	}
	healthy, err := lexicalProjectionHealthyTx(ctx, tx, lexical)
	if err != nil {
		return priorProjection{}, err
	}
	if !healthy {
		return prior, nil
	}
	state, chunks, err := maintenanceEmbeddingProjectionTx(ctx, tx, scope, store.embedding.Fingerprint, store.embedding.Space.Dimensions)
	if err != nil {
		if ctx.Err() != nil {
			return priorProjection{}, ctx.Err()
		}
		var failure *app.EmbeddingError
		if errors.As(err, &failure) {
			return prior, nil
		}
		return priorProjection{}, err
	}
	if state.Mode != knowl.RetrievalHybrid {
		return prior, nil
	}
	pages, err := previousPagesTx(ctx, tx, scope)
	if err != nil {
		if ctx.Err() != nil {
			return priorProjection{}, ctx.Err()
		}
		var failure *app.EmbeddingError
		if errors.As(err, &failure) {
			return prior, nil
		}
		return priorProjection{}, err
	}
	prior.state, prior.chunks, prior.pages = &state, chunks, pages
	return prior, nil
}

func lexicalProjectionHealthyTx(ctx context.Context, tx *sql.Tx, state ProjectionState) (bool, error) {
	for _, check := range []struct {
		query string
		want  int
	}{
		{`SELECT COUNT(*) FROM knowl_pages WHERE scope=$1`, state.PageCount},
		{`SELECT COUNT(*) FROM knowl_links WHERE scope=$1`, state.LinkCount},
	} {
		var count int
		if err := tx.QueryRowContext(ctx, check.query, state.Scope).Scan(&count); err != nil {
			return false, err
		}
		if count != check.want {
			return false, nil
		}
	}
	return true, nil
}

func previousPagesTx(ctx context.Context, tx *sql.Tx, scope knowl.ScopeRef) ([]knowl.PageSnapshot, error) {
	rows, err := tx.QueryContext(ctx, `SELECT page_id,path,digest,title,body,format,okf_metadata,wiki_paths FROM knowl_pages WHERE scope=$1 ORDER BY page_id LIMIT $2`, scope, hybrid.MaxChunks+1)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	pages := make([]knowl.PageSnapshot, 0)
	for rows.Next() {
		var page knowl.PageSnapshot
		var format string
		var metadata, encodedPaths []byte
		if err := rows.Scan(&page.ID, &page.Path, &page.Digest, &page.Title, &page.Body, &format, &metadata, &encodedPaths); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(encodedPaths, &page.WikiPaths); err != nil {
			return nil, embeddingFailure(knowl.RetrievalProjectionDrift)
		}
		page.OKF, err = projectionmeta.Decode(format, metadata)
		if err != nil {
			return nil, embeddingFailure(knowl.RetrievalProjectionDrift)
		}
		pages = append(pages, page)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(pages) > hybrid.MaxChunks {
		return nil, embeddingFailure(knowl.RetrievalProjectionCapacity)
	}
	return pages, nil
}

func (store *Store) rebuildLegacyWithTimeout(ctx context.Context, snapshot knowl.WorkspaceSnapshot, timeout time.Duration) error {
	if store.embedding != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	var published lexicalObservation
	if err := store.rebuildLexicalChecked(ctx, snapshot, nil, &published); err != nil {
		return err
	}
	if store.embedding == nil {
		return nil
	}
	state, chunks, err := store.embedding.Build(ctx, snapshot, snapshotDigest(snapshot))
	if err != nil {
		report, failure := store.embedding.Failure(ctx, store.embedding.Report(), err)
		if ctx.Err() != nil || report.Reason == knowl.RetrievalInvalidInput || report.Reason == knowl.RetrievalInvalidConfiguration {
			return failure
		}
		state = hybrid.ProjectionState{Space: store.embedding.Fingerprint, SnapshotDigest: snapshotDigest(snapshot), Dimensions: store.embedding.Space.Dimensions, Mode: knowl.RetrievalDegraded, Reason: report.Reason}
		return errors.Join(failure, store.publishEmbeddingsChecked(ctx, snapshot.Scope, state, nil, &published))
	}
	return store.publishEmbeddingsChecked(ctx, snapshot.Scope, state, chunks, &published)
}

func (store *Store) rebuildLegacy(ctx context.Context, snapshot knowl.WorkspaceSnapshot) error {
	if err := store.rebuildLegacyWithTimeout(ctx, snapshot, store.embedding.RebuildTimeout()); err != nil {
		return err
	}
	_, err := store.db.ExecContext(ctx, `DELETE FROM knowl_dense_targets WHERE scope=$1`, snapshot.Scope)
	return err
}
func (store *Store) rebuildLexicalChecked(ctx context.Context, snapshot knowl.WorkspaceSnapshot, observed, published *lexicalObservation) error {
	return store.writeDenseTarget(ctx, snapshot, observed, published, nil, false)
}
