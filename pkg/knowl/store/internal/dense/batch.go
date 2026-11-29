package dense

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/hybrid"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/projectionmeta"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

type BatchWorker struct {
	DB       *sql.DB
	Engine   *hybrid.Engine
	Postgres bool
	Write    func(context.Context, knowl.ScopeRef, func(*sql.Tx) error) error
}

type pageClaim struct {
	scope                  knowl.ScopeRef
	page                   knowl.PageID
	space, revision, token string
	cursor                 int
}

const claimDuration = time.Minute

var errMoreInputs = errors.New("more page inputs")
var errSuperseded = errors.New("dense claim superseded")

func (worker BatchWorker) Process(ctx context.Context, scope knowl.ScopeRef) (bool, error) {
	if worker.Engine == nil {
		return false, nil
	}
	claim, fields, err := worker.claim(ctx, scope)
	if err != nil || claim.token == "" {
		return false, err
	}
	batch, complete, err := nextBatch(ctx, fields, worker.Engine.Space, claim.cursor)
	invalidPage := err != nil && ctx.Err() == nil
	if err == nil {
		err = worker.embed(ctx, claim, batch)
	}
	if err == nil {
		err = worker.checkpoint(ctx, claim, batch, complete)
	}
	if errors.Is(err, errSuperseded) {
		return false, nil
	}
	if err == nil {
		return true, nil
	}
	// Expiring the claim also permits recovery when the DB is temporarily unwritable.
	// Cancelled foreground requests release their claim under an independent short deadline.
	release, cancel := context.WithTimeout(context.WithoutCancel(ctx), 150*time.Millisecond)
	defer cancel()
	report, _ := worker.Engine.Failure(ctx, worker.Engine.Report(), err)
	// A tokenizer may reject a page even when its UTF-8/rune bounds pass.
	// Stable input errors belong to this revision; provider outages remain retryable.
	invalidPage = invalidPage || report.Reason == knowl.RetrievalInputLimit || report.Reason == knowl.RetrievalInvalidInput
	releaseErr := worker.release(release, claim, report.Reason, invalidPage, ctx.Err() != nil)
	if errors.Is(releaseErr, errSuperseded) {
		return false, ctx.Err()
	}
	return false, errors.Join(err, releaseErr)
}

func (worker BatchWorker) claim(ctx context.Context, scope knowl.ScopeRef) (pageClaim, hybrid.SemanticFields, error) {
	claim := pageClaim{scope: scope, space: worker.Engine.Fingerprint}
	var fields hybrid.SemanticFields
	token := rand.Text()
	err := worker.Write(ctx, scope, func(tx *sql.Tx) error {
		now := time.Now()
		err := tx.QueryRowContext(ctx, `UPDATE knowl_dense_revisions SET claim_token=$1, lease_until=$2 WHERE
			(scope,space,page_id,revision)=(SELECT r.scope,r.space,r.page_id,r.revision FROM knowl_dense_revisions r
			JOIN knowl_dense_pages p ON p.scope=r.scope AND p.space=r.space AND p.page_id=r.page_id AND p.revision=r.revision
			WHERE r.scope=$3 AND r.space=$4 AND r.complete=FALSE AND r.lease_until<=$5
			ORDER BY r.lease_until,r.page_id,r.revision LIMIT 1)
			RETURNING page_id,revision,next_ordinal`, token, now.Add(claimDuration).UnixMilli(), scope, claim.space, now.UnixMilli()).Scan(&claim.page, &claim.revision, &claim.cursor)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		claim.token = token
		var metadata, paths []byte
		err = tx.QueryRowContext(ctx, `SELECT title,tags,description,body,format,okf_metadata,wiki_paths FROM knowl_pages WHERE scope=$1 AND page_id=$2`, scope, claim.page).Scan(&fields.Title, &fields.Tags, &fields.Description, &fields.Body, &fields.Format, &metadata, &paths)
		if err != nil {
			return err
		}
		fields.OKF, err = projectionmeta.Decode(fields.Format, metadata)
		if err != nil {
			return &app.EmbeddingError{Code: knowl.RetrievalProjectionDrift}
		}
		if err = json.Unmarshal(paths, &fields.WikiPaths); err != nil {
			return &app.EmbeddingError{Code: knowl.RetrievalProjectionDrift}
		}
		return nil
	})
	return claim, fields, err
}

type passage struct {
	input, hash string
	vector      any
}

func nextBatch(ctx context.Context, fields hybrid.SemanticFields, space app.EmbeddingSpace, cursor int) ([]passage, bool, error) {
	batch := make([]passage, 0, hybrid.EmbeddingBatchChunks)
	ordinal := 0
	err := hybrid.EmitPageFields(ctx, fields, space, func(input string, span hybrid.TextWindow) error {
		if span.Start < 0 || span.End < span.Start || span.End > len(fields.Body) {
			return &app.EmbeddingError{Code: knowl.RetrievalProjectionDrift}
		}
		if ordinal >= cursor {
			if len(batch) == cap(batch) {
				return errMoreInputs
			}
			hash := sha256.Sum256([]byte(input))
			batch = append(batch, passage{input: input, hash: hex.EncodeToString(hash[:])})
		}
		ordinal++
		return nil
	})
	if errors.Is(err, errMoreInputs) {
		return batch, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if ordinal < cursor {
		return nil, false, &app.EmbeddingError{Code: knowl.RetrievalProjectionDrift}
	}
	return batch, true, nil
}

func (worker BatchWorker) embed(ctx context.Context, claim pageClaim, batch []passage) error {
	inputs := make([]string, 0, len(batch))
	missing := make([]int, 0, len(batch))
	column := "vector"
	if worker.Postgres {
		column = "vector::text"
	}
	for i, p := range batch {
		var encoded []byte
		err := worker.DB.QueryRowContext(ctx, `SELECT `+column+` FROM knowl_dense_chunks
			WHERE scope=$1 AND space=$2 AND page_id=$3 AND content_hash=$4 AND dimensions=$5 LIMIT 1`,
			claim.scope, claim.space, claim.page, p.hash, worker.Engine.Space.Dimensions).Scan(&encoded)
		if errors.Is(err, sql.ErrNoRows) {
			inputs = append(inputs, p.input)
			missing = append(missing, i)
			continue
		}
		if err != nil {
			return err
		}
		if worker.Postgres {
			var vector []float32
			if err := json.Unmarshal(encoded, &vector); err != nil {
				return &app.EmbeddingError{Code: knowl.RetrievalProjectionDrift}
			}
			if err := hybrid.ValidateVector(vector, worker.Engine.Space.Dimensions); err != nil {
				return err
			}
			batch[i].vector = string(encoded)
		} else {
			if _, err := hybrid.DecodeVector(encoded, worker.Engine.Space.Dimensions); err != nil {
				return err
			}
			batch[i].vector = encoded
		}
	}
	if len(inputs) == 0 {
		return nil
	}
	call, cancel := context.WithTimeout(ctx, claimDuration/2)
	defer cancel()
	vectors, err := worker.Engine.Provider.Embed(call, inputs)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		report, _ := worker.Engine.Failure(call, worker.Engine.Report(), err)
		return &app.EmbeddingError{Code: report.Reason}
	}
	if err := call.Err(); err != nil {
		return err
	}
	if len(vectors) != len(inputs) {
		return &app.EmbeddingError{Code: knowl.RetrievalInvalidResponse}
	}
	for i, vector := range vectors {
		if worker.Postgres {
			if err := hybrid.ValidateVector(vector, worker.Engine.Space.Dimensions); err != nil {
				return err
			}
			data, err := json.Marshal(vector)
			if err != nil {
				return err
			}
			batch[missing[i]].vector = string(data)
		} else {
			data, err := hybrid.EncodeVector(vector, worker.Engine.Space.Dimensions)
			if err != nil {
				return err
			}
			batch[missing[i]].vector = data
		}
	}
	return nil
}

func (worker BatchWorker) checkpoint(ctx context.Context, claim pageClaim, batch []passage, complete bool) error {
	return worker.Write(ctx, claim.scope, func(tx *sql.Tx) error {
		now := time.Now().UnixMilli()
		result, err := tx.ExecContext(ctx, `UPDATE knowl_dense_revisions SET claim_token='',lease_until=$1,
			failure_reason='',next_ordinal=$2,complete=$3 WHERE scope=$4 AND space=$5 AND page_id=$6 AND revision=$7
			AND claim_token=$8 AND lease_until>$1 AND next_ordinal=$9 AND NOT complete AND EXISTS(
			SELECT 1 FROM knowl_dense_pages WHERE scope=$4 AND space=$5 AND page_id=$6 AND revision=$7)`,
			now, claim.cursor+len(batch), complete, claim.scope, claim.space, claim.page, claim.revision, claim.token, claim.cursor)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errSuperseded
		}
		for i, p := range batch {
			if _, err := tx.ExecContext(ctx, `INSERT INTO knowl_dense_chunks(scope,space,page_id,revision,ordinal,content_hash,dimensions,vector)
				VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, claim.scope, claim.space, claim.page, claim.revision, claim.cursor+i, p.hash, worker.Engine.Space.Dimensions, p.vector); err != nil {
				return fmt.Errorf("checkpoint dense passage: %w", err)
			}
		}
		if complete {
			var count, highest int
			err = tx.QueryRowContext(ctx, `SELECT count(*),coalesce(max(ordinal),-1) FROM knowl_dense_chunks
				WHERE scope=$1 AND space=$2 AND page_id=$3 AND revision=$4`, claim.scope, claim.space, claim.page, claim.revision).Scan(&count, &highest)
			if err != nil {
				return err
			}
			if count != claim.cursor+len(batch) || highest != count-1 {
				return &app.EmbeddingError{Code: knowl.RetrievalProjectionDrift}
			}
		}
		return nil
	})
}

func (worker BatchWorker) release(ctx context.Context, claim pageClaim, reason knowl.RetrievalFailure, invalidPage, cancelled bool) error {
	retry := time.Now().Add(time.Second).UnixMilli()
	if invalidPage {
		retry = math.MaxInt64
	}
	if cancelled {
		retry = 0
		reason = ""
	}
	return worker.Write(ctx, claim.scope, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE knowl_dense_revisions SET claim_token='',lease_until=$1,failure_reason=$2
			WHERE scope=$3 AND space=$4 AND page_id=$5 AND revision=$6 AND claim_token=$7 AND lease_until>$8
			AND EXISTS(SELECT 1 FROM knowl_dense_pages WHERE scope=$3 AND space=$4 AND page_id=$5 AND revision=$6)`, retry, reason, claim.scope, claim.space, claim.page, claim.revision, claim.token, time.Now().UnixMilli())
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err == nil && n == 0 {
			return errSuperseded
		}
		return err
	})
}
