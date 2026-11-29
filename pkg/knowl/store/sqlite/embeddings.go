package sqlite

import (
	"context"
	"database/sql"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/hybrid"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

func embeddingPageSetTx(ctx context.Context, tx *sql.Tx, scope knowl.ScopeRef) ([]hybrid.PageCoverage, error) {
	var count, maxIDBytes, maxDigestBytes int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MAX(length(CAST(page_id AS BLOB))),0),COALESCE(MAX(length(CAST(digest AS BLOB))),0) FROM (SELECT page_id,digest FROM knowl_pages WHERE scope=? LIMIT ?)`, scope, hybrid.MaxChunks+1).Scan(&count, &maxIDBytes, &maxDigestBytes); err != nil {
		return nil, err
	}
	if count > hybrid.MaxChunks {
		return nil, embeddingFailure(knowl.RetrievalProjectionCapacity)
	}
	if maxIDBytes > 4096 || maxDigestBytes > 256 {
		return nil, embeddingFailure(knowl.RetrievalProjectionDrift)
	}
	rows, err := tx.QueryContext(ctx, `SELECT page_id,digest FROM knowl_pages WHERE scope=? ORDER BY page_id LIMIT ?`, scope, hybrid.MaxChunks+1)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	pages := make([]hybrid.PageCoverage, 0)
	for rows.Next() {
		var page hybrid.PageCoverage
		if err := rows.Scan(&page.PageID, &page.PageDigest); err != nil {
			return nil, err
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

func embeddingFailure(code knowl.RetrievalFailure) error { return &app.EmbeddingError{Code: code} }
