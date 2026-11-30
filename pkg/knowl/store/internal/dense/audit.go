package dense

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"

	"github.com/baldaworks/knowl/pkg/knowl/store/internal/hybrid"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/projectionmeta"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

// AuditPage streams one revision or checkpointed prefix through the encoder before an explicit
// recovery rebuild can reuse it. A damaged page is requeued in the lexical transaction.
func AuditPage(ctx context.Context, tx *sql.Tx, engine *hybrid.Engine, scope knowl.ScopeRef, page knowl.PageSnapshot, values projectionmeta.Values, paths []string, postgres bool) error {
	var revision string
	var count int
	var complete bool
	err := tx.QueryRowContext(ctx, `SELECT r.revision,r.next_ordinal,r.complete FROM knowl_dense_pages p JOIN knowl_dense_revisions r USING(scope,space,page_id,revision)
  WHERE p.scope=$1 AND p.page_id=$2 AND r.space=$3 AND (r.complete=TRUE OR (r.next_ordinal>0 AND r.claim_token=''))`, scope, page.ID, engine.Fingerprint).Scan(&revision, &count, &complete)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	column := "vector"
	if postgres {
		column = "vector::text"
	}
	args := []any{scope, engine.Fingerprint, page.ID, revision}
	rows, err := tx.QueryContext(ctx, `SELECT ordinal,content_hash,dimensions,`+column+` FROM knowl_dense_chunks
 WHERE scope=$1 AND space=$2 AND page_id=$3 AND revision=$4 ORDER BY ordinal`, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	fields := hybrid.SemanticFields{Title: page.Title, WikiPaths: paths, Tags: values.Tags, Description: values.Description, Body: values.Body, Format: values.Format, OKF: page.OKF}
	index := 0
	prefixEnd := errors.New("end of checkpointed prefix")
	damaged := errors.New("damaged dense revision")
	err = hybrid.EmitPageFields(ctx, fields, engine.Space, func(input string, _ hybrid.TextWindow) error {
		if !complete && index == count {
			return prefixEnd
		}
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return err
			}
			return damaged
		}
		var ordinal, dimensions int
		var contentHash string
		var data []byte
		if err := rows.Scan(&ordinal, &contentHash, &dimensions, &data); err != nil {
			return err
		}
		hash := sha256.Sum256([]byte(input))
		if ordinal != index || dimensions != engine.Space.Dimensions || contentHash != hex.EncodeToString(hash[:]) {
			return damaged
		}
		if postgres {
			var v []float32
			if json.Unmarshal(data, &v) != nil || hybrid.ValidateVector(v, dimensions) != nil {
				return damaged
			}
		} else if _, err := hybrid.DecodeVector(data, dimensions); err != nil {
			return damaged
		}
		index++
		return nil
	})
	if errors.Is(err, prefixEnd) {
		err = nil
	}
	if err == nil && (rows.Next() || index != count) {
		err = damaged
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return rowsErr
	}
	if closeErr := rows.Close(); closeErr != nil {
		return closeErr
	}
	if !errors.Is(err, damaged) {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE knowl_dense_pages SET served_chunks=0 WHERE scope=$1 AND space=$2 AND page_id=$3 AND revision=$4`, args...); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM knowl_dense_chunks WHERE scope=$1 AND space=$2 AND page_id=$3 AND revision=$4`, args...); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE knowl_dense_revisions SET complete=FALSE,next_ordinal=0,claim_token='',lease_until=0,failure_reason='' WHERE scope=$1 AND space=$2 AND page_id=$3 AND revision=$4`, args...)
	return err
}

// RetryFailed allows an explicit rebuild to retry desired transient failures
// immediately. Permanent input errors keep their fence until the identity changes.
func RetryFailed(ctx context.Context, tx *sql.Tx, scope knowl.ScopeRef, space string) error {
	_, err := tx.ExecContext(ctx, `UPDATE knowl_dense_revisions SET lease_until=0 WHERE scope=$1 AND space=$2 AND complete=FALSE AND failure_reason<>'' AND claim_token='' AND lease_until<$3
 AND EXISTS(SELECT 1 FROM knowl_dense_pages p WHERE p.scope=knowl_dense_revisions.scope AND p.space=knowl_dense_revisions.space AND p.page_id=knowl_dense_revisions.page_id AND p.revision=knowl_dense_revisions.revision)`, scope, space, int64(math.MaxInt64))
	return err
}
