package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/hybrid"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/projectionmeta"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

// previousProjection is maintenance-only: it captures fully published current-
// format vectors and old lexical pages for authenticated reuse. Inference runs
// only after this read transaction has released its locks.
func (store *Store) previousProjection(ctx context.Context, snapshot knowl.WorkspaceSnapshot) (*hybrid.ProjectionState, []hybrid.Chunk, []knowl.PageSnapshot, error) {
	tx, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	lexical, err := projectionStatusUsing(ctx, tx, snapshot.Scope)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, nil, ctx.Err()
		}
		if errors.Is(err, ErrProjectionNotReady) {
			return nil, nil, nil, nil
		}
		return nil, nil, nil, err
	}
	healthy, err := lexicalProjectionHealthyTx(ctx, tx, lexical)
	if err != nil {
		return nil, nil, nil, err
	}
	if !healthy {
		return nil, nil, nil, nil
	}
	state, chunks, err := embeddingProjectionTx(ctx, tx, snapshot.Scope, store.embedding.Fingerprint, store.embedding.Space.Dimensions)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, nil, ctx.Err()
		}
		var failure *app.EmbeddingError
		if !errors.As(err, &failure) {
			return nil, nil, nil, err
		}
		return nil, nil, nil, nil
	}
	if state.Mode != knowl.RetrievalHybrid {
		return nil, nil, nil, nil
	}
	pages, err := previousPagesTx(ctx, tx, snapshot.Scope)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, nil, ctx.Err()
		}
		var failure *app.EmbeddingError
		if errors.As(err, &failure) {
			return nil, nil, nil, nil
		}
		return nil, nil, nil, err
	}
	return &state, chunks, pages, nil
}

func lexicalProjectionHealthyTx(ctx context.Context, tx *sql.Tx, state ProjectionState) (bool, error) {
	for _, check := range []struct {
		query string
		want  int
	}{
		{`SELECT COUNT(*) FROM knowl_pages WHERE scope=?`, state.PageCount},
		{`SELECT COUNT(*) FROM knowl_pages_fts WHERE scope=?`, state.PageCount},
		{`SELECT COUNT(*) FROM knowl_links WHERE scope=?`, state.LinkCount},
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
	rows, err := tx.QueryContext(ctx, `SELECT page_id,path,digest,title,body,format,okf_metadata,wiki_paths FROM knowl_pages WHERE scope=? ORDER BY page_id LIMIT ?`, scope, hybrid.MaxChunks+1)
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
	var nonce int64
	if err := store.rebuildLexicalChecked(ctx, snapshot, nil, &nonce); err != nil {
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
		return errors.Join(failure, store.publishEmbeddingsChecked(ctx, snapshot.Scope, state, nil, nonce))
	}
	return store.publishEmbeddingsChecked(ctx, snapshot.Scope, state, chunks, nonce)
}

func (store *Store) rebuildLegacy(ctx context.Context, snapshot knowl.WorkspaceSnapshot) error {
	if err := store.rebuildLegacyWithTimeout(ctx, snapshot, store.embedding.RebuildTimeout()); err != nil {
		return err
	}
	_, err := store.db.ExecContext(ctx, `DELETE FROM knowl_dense_targets WHERE scope=$1`, snapshot.Scope)
	return err
}
func nativeLegacySearchFixture(t *testing.T, pages []knowl.PageSnapshot) (*Store, knowl.WorkspaceSnapshot) {
	t.Helper()
	return nativeSearchFixtureForFormat(t, pages, true)
}
