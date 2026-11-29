package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/store/internal/dense"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/hybrid"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/lexical"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/projectionmeta"
	"github.com/baldaworks/knowl/pkg/knowl/types"
)

// Project indexes a canonical content commit snapshot.
func (store *Store) Project(ctx context.Context, commit knowl.ContentCommit) error {
	return store.project(ctx, commit.Snapshot)
}

func (store *Store) writeDenseTarget(ctx context.Context, snapshot knowl.WorkspaceSnapshot, observed, published *lexicalObservation, generation *int64, audit bool) error {
	if err := validateScope(snapshot.Scope); err != nil {
		return err
	}
	if err := store.mu.LockContext(ctx); err != nil {
		return err
	}
	defer store.mu.Unlock()
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin projection rebuild: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := lockEmbeddingScope(ctx, tx, snapshot.Scope); err != nil {
		return err
	}
	if observed != nil {
		var current lexicalObservation
		err := tx.QueryRowContext(ctx, `SELECT snapshot_digest,xmin::text FROM knowl_projection_state WHERE scope=$1`, snapshot.Scope).Scan(&current.digest, &current.version)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if observed.exists {
				return embeddingFailure(knowl.RetrievalProjectionDrift)
			}
		case err != nil:
			return err
		case !observed.exists || observed.digest != current.digest || observed.version != current.version:
			return embeddingFailure(knowl.RetrievalProjectionDrift)
		}
	}
	for _, statement := range []string{
		"DELETE FROM knowl_links WHERE scope = $1",
		"DELETE FROM knowl_page_sources WHERE scope = $1",
		"DELETE FROM knowl_pages WHERE scope = $1",
		"DELETE FROM knowl_projection_state WHERE scope = $1",
	} {
		if _, err := tx.ExecContext(ctx, statement, snapshot.Scope); err != nil {
			return fmt.Errorf("clear projection: %w", err)
		}
	}
	now := snapshot.CapturedAt.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	semanticPages := make([]knowl.PageSnapshot, 0, len(snapshot.Pages))
	excludedPageIDs := make(map[knowl.PageID]struct{})
	for _, page := range snapshot.Pages {
		if !projectionmeta.SemanticPage(page) {
			excludedPageIDs[page.ID] = struct{}{}
			continue
		}
		semanticPages = append(semanticPages, page)
	}
	for _, page := range semanticPages {
		values, valuesErr := projectionmeta.ValuesForPage(page)
		if valuesErr != nil {
			return fmt.Errorf("project page %q: %w", page.Path, valuesErr)
		}
		encoded, encodeErr := lexical.EncodeFields(ctx, lexical.DocumentFields{Title: page.Title, Tags: values.Tags, Description: values.Description, Body: values.Body})
		if encodeErr != nil {
			return fmt.Errorf("project page %q: %w", page.Path, encodeErr)
		}
		wikiPaths, err := hybrid.NormalizeWikiPaths(page.WikiPaths)
		if err != nil {
			return err
		}
		encodedPaths, err := json.Marshal(wikiPaths)
		if err != nil {
			return err
		}
		updatedAt := page.UpdatedAt
		if updatedAt.IsZero() {
			updatedAt = now
		}
		sourceRefs, err := json.Marshal(page.SourceRefs)
		if err != nil {
			return fmt.Errorf("encode page source refs: %w", err)
		}
		documents := projectionmeta.SourceDocuments(page)
		encodedDocuments, encodeErr := json.Marshal(documents)
		if encodeErr != nil {
			return fmt.Errorf("encode page source documents: %w", encodeErr)
		}
		var sourceID any
		var sourceDocument any
		legacyDocument := page.SourceDocument
		if legacyDocument == nil && len(documents) > 0 {
			legacyDocument = &documents[0]
		}
		if legacyDocument != nil {
			sourceID = string(legacyDocument.SourceID)
			encodedDocument, encodeErr := json.Marshal(legacyDocument)
			if encodeErr != nil {
				return fmt.Errorf("encode page source document: %w", encodeErr)
			}
			sourceDocument = string(encodedDocument)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO knowl_pages (
				scope, page_id, path, title, tags, description, body, digest, source_refs, source_id, source_document, source_documents, format, okf_metadata, updated_at, wiki_paths, search_vector
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb, $10, $11::jsonb, $12::jsonb, $13, $14::jsonb, $15, $20::jsonb,
				setweight(to_tsvector('simple'::regconfig, $16), 'A') ||
				setweight(to_tsvector('simple'::regconfig, $17), 'B') ||
				setweight(to_tsvector('simple'::regconfig, $18), 'C') ||
				setweight(to_tsvector('simple'::regconfig, $19), 'D'))
			ON CONFLICT (scope, path) DO UPDATE SET
				page_id = EXCLUDED.page_id,
				title = EXCLUDED.title,
				tags = EXCLUDED.tags,
				description = EXCLUDED.description,
				body = EXCLUDED.body,
				digest = EXCLUDED.digest,
				source_refs = EXCLUDED.source_refs,
				source_id = EXCLUDED.source_id,
				source_document = EXCLUDED.source_document,
				source_documents = EXCLUDED.source_documents,
				format = EXCLUDED.format,
				okf_metadata = EXCLUDED.okf_metadata,
				updated_at = EXCLUDED.updated_at,
				wiki_paths = EXCLUDED.wiki_paths,
				search_vector = EXCLUDED.search_vector`,
			snapshot.Scope, page.ID, page.Path, page.Title, values.Tags, values.Description, values.Body, page.Digest,
			string(sourceRefs), sourceID, sourceDocument, string(encodedDocuments), values.Format, nullableJSON(values.Metadata), updatedAt.UTC(), encoded.Title, encoded.Tags, encoded.Description, encoded.Body, string(encodedPaths)); err != nil {
			return fmt.Errorf("project page %q: %w", page.Path, err)
		}
		if err := dense.RecordDesiredPage(ctx, tx, store.embedding, snapshot.Scope, page, values, wikiPaths); err != nil {
			return err
		}
		if audit && store.embedding != nil {
			if err := dense.AuditPage(ctx, tx, store.embedding, snapshot.Scope, page, values, wikiPaths, true); err != nil {
				return err
			}
		}
		for _, document := range documents {
			if _, err := tx.ExecContext(ctx, `INSERT INTO knowl_page_sources (scope, page_id, source_id, document_id, revision, uri) VALUES ($1, $2, $3, $4, $5, $6)`, snapshot.Scope, page.ID, document.SourceID, document.DocumentID, document.Revision, document.URI); err != nil {
				return fmt.Errorf("project page source %q: %w", page.Path, err)
			}
		}
	}
	projectedLinks := 0
	for _, link := range snapshot.Links {
		if _, excluded := excludedPageIDs[link.From]; excluded {
			continue
		}
		if _, excluded := excludedPageIDs[link.To]; excluded {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO knowl_links (scope, from_page, to_page, relation)
			VALUES ($1, $2, $3, $4)`,
			snapshot.Scope, link.From, link.To, link.Relation); err != nil {
			return fmt.Errorf("project link: %w", err)
		}
		projectedLinks++
	}
	digest := snapshotDigest(snapshot)
	if err := dense.RecordDesiredSnapshot(ctx, tx, store.embedding, snapshot.Scope, digest); err != nil {
		return fmt.Errorf("record dense target: %w", err)
	}
	if audit && store.embedding != nil {
		if err := dense.RetryFailed(ctx, tx, snapshot.Scope, store.embedding.Fingerprint); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO knowl_projection_state (
			scope, schema_digest, snapshot_digest, page_count, link_count, ready_at
		) VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (scope) DO UPDATE SET
			schema_digest = EXCLUDED.schema_digest,
			snapshot_digest = EXCLUDED.snapshot_digest,
			page_count = EXCLUDED.page_count,
			link_count = EXCLUDED.link_count,
			ready_at = EXCLUDED.ready_at`,
		snapshot.Scope, snapshot.SchemaDigest, digest,
		len(semanticPages), projectedLinks, now); err != nil {
		return fmt.Errorf("record projection readiness: %w", err)
	}
	var identity lexicalObservation
	if published != nil {
		identity.exists = true
		if err := tx.QueryRowContext(ctx, `SELECT snapshot_digest,xmin::text FROM knowl_projection_state WHERE scope=$1`, snapshot.Scope).Scan(&identity.digest, &identity.version); err != nil {
			return err
		}
	}
	if generation != nil && store.embedding != nil {
		if err := tx.QueryRowContext(ctx, `SELECT generation FROM knowl_dense_targets WHERE scope=$1`, snapshot.Scope).Scan(generation); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit projection rebuild: %w", err)
	}
	if published != nil {
		*published = identity
	}
	return nil
}

// ProjectionState describes the last canonical snapshot projected for a scope.
type ProjectionState struct {
	Scope          knowl.ScopeRef
	SchemaDigest   string
	SnapshotDigest string
	PageCount      int
	LinkCount      int
	ReadyAt        time.Time
}

// ProjectionStatus returns readiness metadata for a scope.
func (store *Store) ProjectionStatus(ctx context.Context, scope knowl.ScopeRef) (ProjectionState, error) {
	return projectionStatusUsing(ctx, store.db, scope)
}

func projectionStatusUsing(ctx context.Context, reader projectionReader, scope knowl.ScopeRef) (ProjectionState, error) {
	if err := validateScope(scope); err != nil {
		return ProjectionState{}, err
	}
	var state ProjectionState
	err := reader.QueryRowContext(ctx, `
		SELECT schema_digest, snapshot_digest, page_count, link_count, ready_at
		FROM knowl_projection_state
		WHERE scope = $1`, scope).
		Scan(&state.SchemaDigest, &state.SnapshotDigest, &state.PageCount, &state.LinkCount, &state.ReadyAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ProjectionState{}, ErrProjectionNotReady
	}
	if err != nil {
		return ProjectionState{}, fmt.Errorf("read projection status: %w", err)
	}
	state.Scope = scope
	return state, nil
}

// CheckProjection verifies that a projection represents the supplied snapshot.
func (store *Store) checkLexicalProjection(ctx context.Context, snapshot knowl.WorkspaceSnapshot) error {
	return checkLexicalProjectionUsing(ctx, store.db, snapshot)
}

func checkLexicalProjectionUsing(ctx context.Context, reader projectionReader, snapshot knowl.WorkspaceSnapshot) error {
	state, err := projectionStatusUsing(ctx, reader, snapshot.Scope)
	if err != nil {
		return err
	}
	if state.SchemaDigest != snapshot.SchemaDigest || state.SnapshotDigest != snapshotDigest(snapshot) {
		return ErrProjectionDrift
	}
	return nil
}

func snapshotDigest(snapshot knowl.WorkspaceSnapshot) string {
	type digestPage struct {
		ID              knowl.PageID
		Path            string
		Digest          string
		Title           string
		Format          string
		Tags            string
		Description     string
		Body            string
		WikiPaths       []string
		OKF             json.RawMessage
		SourceRefs      []string
		SourceDocument  *knowl.SourceDocument
		SourceDocuments []knowl.SourceDocument
		UpdatedAt       time.Time
	}
	type digestLink struct {
		From     knowl.PageID
		To       knowl.PageID
		Relation string
	}
	pages := make([]digestPage, 0, len(snapshot.Pages))
	for _, page := range snapshot.Pages {
		values, err := projectionmeta.ValuesForPage(page)
		if err != nil {
			return ""
		}
		wikiPaths, err := hybrid.NormalizeWikiPaths(page.WikiPaths)
		if err != nil {
			return ""
		}
		sourceRefs := append([]string(nil), page.SourceRefs...)
		sort.Strings(sourceRefs)
		pages = append(pages, digestPage{
			ID: page.ID, Path: page.Path, Digest: page.Digest, Title: page.Title, WikiPaths: wikiPaths,
			Format: values.Format, Tags: values.Tags, Description: values.Description, Body: values.Body, OKF: values.Metadata,
			SourceRefs: sourceRefs, SourceDocument: page.SourceDocument,
			SourceDocuments: projectionmeta.SourceDocuments(page),
			UpdatedAt:       page.UpdatedAt.UTC(),
		})
	}
	sort.Slice(pages, func(left, right int) bool {
		if pages[left].Path == pages[right].Path {
			return pages[left].ID < pages[right].ID
		}
		return pages[left].Path < pages[right].Path
	})
	links := make([]digestLink, 0, len(snapshot.Links))
	for _, link := range snapshot.Links {
		links = append(links, digestLink{From: link.From, To: link.To, Relation: link.Relation})
	}
	sort.Slice(links, func(left, right int) bool {
		if links[left].From == links[right].From {
			if links[left].To == links[right].To {
				return links[left].Relation < links[right].Relation
			}
			return links[left].To < links[right].To
		}
		return links[left].From < links[right].From
	})
	payload := struct {
		Scope        knowl.ScopeRef
		SchemaDigest string
		PageDigests  map[string]string
		Pages        []digestPage
		Links        []digestLink
	}{
		Scope: snapshot.Scope, SchemaDigest: snapshot.SchemaDigest,
		PageDigests: snapshot.PageDigests, Pages: pages, Links: links,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

func nullableJSON(value []byte) any {
	if len(value) == 0 {
		return nil
	}
	return string(value)
}
