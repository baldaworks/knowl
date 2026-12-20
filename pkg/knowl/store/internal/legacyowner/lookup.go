// Package legacyowner reads evidence recorded when a source was accepted.
package legacyowner

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

// Lookup requires all recorded maintenance generations to agree. Missing or
// inconsistent evidence leaves the manifest unowned for the normal validators.
func Lookup(ctx context.Context, db *sql.DB, source knowl.AcceptedSource) (knowl.SourceDocument, error) {
	var empty knowl.SourceDocument
	if source.Source.Adapter != string(knowl.SourceAdapterFilesystem) || source.SourceDocument != empty {
		return empty, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT source_digest, source_manifest_ref, accepted_media_type, accepted_source_document
 FROM knowl_operations WHERE scope=$1 AND source_adapter=$2 AND source_id=$3 AND source_version=$4
 AND accepted_source_document <> '' LIMIT 2`, source.Scope, source.Source.Adapter, source.Source.ID, source.Version.Version)
	if err != nil {
		return empty, fmt.Errorf("lookup legacy source: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var digest, ref, media, document string
		if err := rows.Scan(&digest, &ref, &media, &document); err != nil {
			return empty, fmt.Errorf("read legacy source: %w", err)
		}
		if source.SourceDocument != empty || digest != source.Version.Digest || ref != source.ManifestRef || media != source.MediaType ||
			json.Unmarshal([]byte(document), &source.SourceDocument) != nil || app.ValidateAcceptedSourceDescriptor(source) != nil {
			return empty, nil
		}
	}
	if err := rows.Err(); err != nil {
		return empty, fmt.Errorf("iterate legacy sources: %w", err)
	}
	return source.SourceDocument, nil
}
