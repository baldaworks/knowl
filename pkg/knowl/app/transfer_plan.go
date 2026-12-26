package app

import (
	"context"
	"slices"
	"strings"

	"github.com/baldaworks/knowl/pkg/knowl/internal/citation"
	"github.com/baldaworks/knowl/pkg/knowl/okf"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
	"github.com/baldaworks/knowl/pkg/knowl/wiki"
)

type transferDraft struct {
	page         knowl.PageSnapshot
	doc          okf.Document
	refs         []string
	replacements map[string]knowl.AcceptedSource
	changed      map[string]knowl.AcceptedSource
	versions     []citation.Version
	counts       []citation.Counts
}

func planTransfer(ctx context.Context, reader citation.Reader, content RetirementContentReader, scope knowl.ScopeRef, page knowl.PageSnapshot, owners []knowl.SourceOwner) (*transferDraft, error) {
	if len(page.SourceRefs) > maxRetirementPageRefs || digestHierarchyBytes([]byte(page.Content)) != page.Digest {
		return nil, ErrRetirementPlanInvalid
	}
	doc, err := okf.ParseConcept(strings.TrimPrefix(page.Path, "wiki/"), []byte(page.Content), okf.DefaultLimits())
	if err != nil {
		return nil, ErrRetirementPlanInvalid
	}
	meta, err := wiki.FrontmatterFromMetadata(doc.Metadata)
	refs, dup := normalizedUniqueRefs(meta.SourceRefs)
	if err != nil || dup || !slices.Equal(refs, page.SourceRefs) {
		return nil, ErrRetirementPlanInvalid
	}
	sources, err := content.ResolveAcceptedSources(ctx, scope, refs)
	if err != nil {
		return nil, ErrRetirementEvidenceUnavailable
	}
	d := &transferDraft{page: page, doc: doc, replacements: map[string]knowl.AcceptedSource{}, changed: map[string]knowl.AcceptedSource{}}
	var batches []citation.Batch
	for _, o := range owners {
		var keys []citation.Occurrence
		for i, ref := range meta.SourceRefs {
			if citationOwner(sources[ref], scope, o) {
				keys = append(keys, citation.Occurrence{Page: page.ID, Position: i, Ref: ref})
			}
		}
		if len(keys) == 0 {
			return nil, ErrRetirementPageStale
		}
		batch, err := ClassifyCitations(ctx, reader, content, scope, o, keys)
		if err != nil {
			return nil, err
		}
		if batch.Version.CurrentRun == "" {
			return nil, ErrSourceLifecycleConflict
		}
		batches = append(batches, batch)
		d.versions = append(d.versions, batch.Version)
		counts := citation.Counts{Generation: batch.Version.BindingGeneration}
		for _, key := range keys {
			decision := batch.Decisions[key]
			switch decision.Outcome {
			case citation.Changed:
				counts.Changed++
				d.changed[key.Ref] = decision.Selected
			case citation.Rename:
				counts.Rename++
			case citation.Exact:
				counts.Exact++
			default:
				counts.Unresolved++
				continue
			}
			d.replacements[key.Ref] = decision.Selected
		}
		d.counts = append(d.counts, counts)
	}
	if len(d.replacements) == 0 {
		return d, ErrRetirementEvidenceUnavailable
	}
	// A rebuild must not mix older successor citations with the current
	// revision of the same document. Resolve moves before deduplication.
	if len(d.changed) > 0 {
		for _, batch := range batches {
			for _, ref := range refs {
				src := sources[ref]
				if !citationOwner(src, scope, batch.Version.Successor) {
					continue
				}
				head, ok := batch.Current[src.SourceDocument.DocumentID]
				if !ok {
					return d, ErrRetirementEvidenceUnavailable
				}
				if !SourceRefMatches(ref, head) {
					d.replacements[ref] = head
				}
			}
		}
	}
	fields := doc.Metadata.Extensions
	if !meta.Legacy {
		fields, _ = fields["knowl"].(map[string]any)
	}
	if fields == nil {
		return nil, ErrRetirementPlanInvalid
	}
	values := make([]any, 0, len(meta.SourceRefs))
	seen := map[string]bool{}
	for _, ref := range meta.SourceRefs {
		if s, ok := d.replacements[ref]; ok {
			if meta.SourceDocument != nil && *meta.SourceDocument == sources[ref].SourceDocument {
				v := s.SourceDocument
				fields["source_document"] = map[string]any{"source_id": string(v.SourceID), "document_id": string(v.DocumentID), "revision": v.Revision, "uri": v.URI}
			}
			ref = SourceRefKey(s)
		}
		if ref == "" {
			return nil, ErrRetirementPlanInvalid
		}
		// Several distinct citations can converge on one accepted revision.
		if !seen[ref] {
			seen[ref] = true
			values = append(values, ref)
			d.refs = append(d.refs, ref)
		}
	}
	fields["source_refs"] = values
	slices.Sort(d.refs)
	return d, nil
}

func (d *transferDraft) render(body string) ([]byte, error) {
	doc := d.doc
	doc.Body = body
	raw, err := okf.RenderConcept(strings.TrimPrefix(d.page.Path, "wiki/"), doc, okf.DefaultLimits())
	if err != nil {
		return nil, ErrRetirementPlanInvalid
	}
	return raw, nil
}
