// Package dense persists the desired snapshot and resumable dense work for both SQL stores.
package dense

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/store/internal/hybrid"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/projectionmeta"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

// RecordDesiredPage binds the current citation digest to durable, reusable
// work. The revision covers exactly the page inputs that can change encoded
// passages. Page IDs and the model/preprocessing fingerprint scope each key.
func RecordDesiredPage(ctx context.Context, tx *sql.Tx, engine *hybrid.Engine, scope knowl.ScopeRef, page knowl.PageSnapshot, values projectionmeta.Values, wikiPaths []string) error {
	if engine == nil {
		return nil
	}
	var pageType string
	if page.OKF != nil {
		pageType = page.OKF.Type
	}
	tags := []string{values.Tags}
	if page.OKF != nil {
		tags = page.OKF.Tags
	}
	hash := sha256.New()
	fields := struct {
		Title, Format, Type, Description, Body string
		Tags, WikiPaths                        []string
	}{page.Title, values.Format, pageType, values.Description, values.Body, tags, wikiPaths}
	if err := json.NewEncoder(hash).Encode(fields); err != nil {
		return fmt.Errorf("identify semantic page: %w", err)
	}
	revision := hex.EncodeToString(hash.Sum(nil))
	if _, err := tx.ExecContext(ctx, `INSERT INTO knowl_dense_revisions(scope,space,page_id,revision,lease_until)
		VALUES ($1,$2,$3,$4,$5) ON CONFLICT(scope,space,page_id,revision) DO NOTHING`, scope, engine.Fingerprint, page.ID, revision, time.Now().UnixMilli()); err != nil {
		return fmt.Errorf("record dense revision: %w", err)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO knowl_dense_pages(scope,page_id,page_digest,revision,space) VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT(scope,page_id) DO UPDATE SET served_chunks=0,page_digest=excluded.page_digest,revision=excluded.revision,space=excluded.space
		WHERE knowl_dense_pages.page_digest<>excluded.page_digest OR knowl_dense_pages.revision<>excluded.revision OR knowl_dense_pages.space<>excluded.space`,
		scope, page.ID, page.Digest, revision, engine.Fingerprint)
	if err != nil {
		return fmt.Errorf("record dense membership: %w", err)
	}
	return nil
}

// RecordDesiredSnapshot runs after all eligible lexical pages have been
// replaced in the writer transaction. Unreferenced progress survives removal.
func RecordDesiredSnapshot(ctx context.Context, tx *sql.Tx, engine *hybrid.Engine, scope knowl.ScopeRef, snapshot string) error {
	if engine == nil {
		if _, err := tx.ExecContext(ctx, `DELETE FROM knowl_dense_pages WHERE scope=$1`, scope); err != nil {
			return err
		}
		// Keep the generation monotonic even across disabling and re-enabling
		// the same model. The inactive target has no desired memberships.
		_, err := tx.ExecContext(ctx, `UPDATE knowl_dense_targets SET generation=generation+1, snapshot_digest=$1,
			space='',dimensions=0,ready=FALSE,ready_chunks=0,retained_chunks=0 WHERE scope=$2`, snapshot, scope)
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM knowl_dense_pages WHERE scope=$1 AND NOT EXISTS
		(SELECT 1 FROM knowl_pages p WHERE p.scope=knowl_dense_pages.scope AND p.page_id=knowl_dense_pages.page_id)`, scope); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO knowl_dense_targets(scope,generation,snapshot_digest,space,dimensions)
		VALUES ($1,1,$2,$3,$4) ON CONFLICT(scope) DO UPDATE SET
		generation=knowl_dense_targets.generation+1, snapshot_digest=excluded.snapshot_digest,space=excluded.space,
		dimensions=excluded.dimensions,ready=FALSE,ready_chunks=0,gc_after=0,
		retained_chunks=(SELECT COALESCE(SUM(served_chunks),0) FROM knowl_dense_pages WHERE scope=$1 AND space=$3)`, scope, snapshot, engine.Fingerprint, engine.Space.Dimensions)
	return err
}
