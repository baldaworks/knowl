package app

import (
	"context"
	"encoding/json"
	"strings"
	"unicode/utf8"

	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
	"github.com/baldaworks/knowl/pkg/knowl/wiki"
)

// TransferReview provides the complete page and its post-transfer evidence.
type TransferReview struct {
	Path         string                     `json:"path"`
	Digest       string                     `json:"digest"`
	SchemaDigest string                     `json:"schema_digest"`
	Schema       string                     `json:"schema"`
	Original     string                     `json:"original"`
	Evidence     []knowl.RetirementEvidence `json:"evidence"`
	MaxBytes     int                        `json:"-"`
}

type transferReviewer interface {
	ReviewTransfer(ctx context.Context, input TransferReview) (string, error)
}

func (p *RetirementPlanner) reviewTransfer(ctx context.Context, d *transferDraft, schema knowl.SchemaDocument) (string, error) {
	if len(d.changed) == 0 {
		return d.doc.Body, nil
	}
	reviewer, ok := p.maintainer.(transferReviewer)
	if !ok {
		return "", ErrRetirementMaintainerUnavailable
	}
	if len(d.refs) > min(maxRetirementEvidenceRefs, p.planLimits.MaxSourceRefs) {
		return "", ErrRetirementEvidenceLimit
	}
	in := TransferReview{Path: d.page.Path, Digest: d.page.Digest, SchemaDigest: schema.Digest, Schema: string(schema.Content), Original: d.page.Content, MaxBytes: p.requestBudget.MaxBytes - p.requestBudget.ReservedBytes}
	sources, err := p.content.ResolveAcceptedSources(ctx, schema.Scope, d.refs)
	if err != nil {
		return "", ErrRetirementEvidenceUnavailable
	}
	remaining := MaxRetirementEvidenceBytes
	for _, ref := range d.refs {
		source, found := sources[ref]
		if !found || source.Scope != schema.Scope || !SourceRefMatches(ref, source) {
			return "", ErrRetirementEvidenceUnavailable
		}
		raw, err := p.content.ReadSource(ctx, source, p.readLimits)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err != nil || digestHierarchyBytes(raw) != source.Version.Digest {
			return "", ErrRetirementEvidenceUnavailable
		}
		if !supportedRetirementEvidence(source.MediaType, raw) {
			return "", ErrRetirementEvidenceUnsupported
		}
		remaining -= len(raw)
		if remaining < 0 {
			return "", ErrRetirementEvidenceLimit
		}
		in.Evidence = append(in.Evidence, knowl.RetirementEvidence{SourceRef: ref, Source: source, Text: string(raw)})
	}
	encoded, err := json.Marshal(in)
	if err != nil || len(encoded) > in.MaxBytes {
		return "", ErrRetirementRequestLimit
	}
	body, err := reviewer.ReviewTransfer(ctx, in)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		return "", ErrRetirementMaintainerFailed
	}
	if !utf8.ValidString(body) || strings.TrimSpace(body) == "" || len(body) > p.planLimits.MaxFileBytes || strings.ContainsRune(body, 0) || strings.HasPrefix(strings.TrimSpace(body), "---") || wiki.InspectNavigation(strings.TrimPrefix(d.page.Path, "wiki/"), body, 4096).Rule != "" {
		return "", ErrRetirementPlanInvalid
	}
	for ref := range d.replacements {
		if strings.Contains(body, ref) {
			return "", ErrRetirementPlanInvalid
		}
	}
	return body, nil
}
