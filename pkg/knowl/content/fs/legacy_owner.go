package fs

import (
	"context"
	"fmt"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

type LegacySourceReader interface {
	LegacySourceDocument(ctx context.Context, source knowl.AcceptedSource) (knowl.SourceDocument, error)
}

// RecoverLegacyOwners overlays verified ownership in memory. Never change raw
// manifests, derive an owner from a path, or replace an explicit descriptor.
func (workspace *Workspace) RecoverLegacyOwners(ctx context.Context, scope knowl.ScopeRef, reader LegacySourceReader) error {
	unlock, err := workspace.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	records, err := workspace.inspectRawSourcesLocked(scope)
	if err != nil {
		return err
	}
	for _, record := range records {
		source := record.Source
		if !record.Valid || source.Scope != scope || source.Source.Adapter != string(knowl.SourceAdapterFilesystem) || source.SourceDocument != (knowl.SourceDocument{}) {
			continue
		}
		doc, err := reader.LegacySourceDocument(ctx, source)
		if err != nil {
			return fmt.Errorf("recover filesystem provenance: %w", err)
		}
		enriched := source
		enriched.SourceDocument = doc
		if app.ValidateAcceptedSourceDescriptor(enriched) == nil {
			if workspace.legacyOwners == nil {
				workspace.legacyOwners = make(map[knowl.AcceptedSource]knowl.SourceDocument)
			}
			workspace.legacyOwners[source] = doc
		}
	}
	return nil
}

func (workspace *Workspace) acceptedManifest(manifest sourceManifest) (knowl.AcceptedSource, error) {
	source, err := manifest.accepted()
	if doc, ok := workspace.legacyOwners[source]; ok {
		source.SourceDocument = doc
	}
	return source, err
}
