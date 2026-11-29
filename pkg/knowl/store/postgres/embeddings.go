package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/hybrid"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

// The caller validates staged vectors before encoding. bitSize 32 preserves
// every float32 on PostgreSQL's full-precision vector input/output roundtrip.
func nativeVectorText(vector []float32) string {
	encoded := []byte{'['}
	for i, value := range vector {
		if i > 0 {
			encoded = append(encoded, ',')
		}
		encoded = strconv.AppendFloat(encoded, float64(value), 'g', -1, 32)
	}
	return string(append(encoded, ']'))
}

func embeddingPageSetTx(ctx context.Context, tx *sql.Tx, scope knowl.ScopeRef) ([]hybrid.PageCoverage, error) {
	var count, maxIDBytes, maxDigestBytes int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MAX(octet_length(page_id)),0),COALESCE(MAX(octet_length(digest)),0) FROM (SELECT page_id,digest FROM knowl_pages WHERE scope=$1 LIMIT $2) AS bounded_pages`, scope, hybrid.MaxChunks+1).Scan(&count, &maxIDBytes, &maxDigestBytes); err != nil {
		return nil, err
	}
	if count > hybrid.MaxChunks {
		return nil, embeddingFailure(knowl.RetrievalProjectionCapacity)
	}
	if maxIDBytes > 4096 || maxDigestBytes > 256 {
		return nil, embeddingFailure(knowl.RetrievalProjectionDrift)
	}
	rows, err := tx.QueryContext(ctx, `SELECT page_id,digest FROM knowl_pages WHERE scope=$1 ORDER BY page_id COLLATE "C" LIMIT $2`, scope, hybrid.MaxChunks+1)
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

// lockEmbeddingScope serializes lexical replacement and vector publication across
// processes. It is held only by a short SQL transaction, never model inference.
func lockEmbeddingScope(ctx context.Context, tx *sql.Tx, scope knowl.ScopeRef) error {
	var held any
	if err := tx.QueryRowContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('knowl:projection:' || $1,0))`, scope).Scan(&held); err != nil {
		return fmt.Errorf("lock projection scope: %w", err)
	}
	return nil
}
