package app

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"

	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/parser"
)

// TransferRevision pairs verified source texts for a page-level citation.
type TransferRevision struct {
	SourceRef string `json:"source_ref"`
	Previous  string `json:"previous"`
	Current   string `json:"current"`
}

func hasInlineTransferRef(d *transferDraft) bool {
	for ref := range d.changed {
		if strings.Contains(d.doc.Body, ref) {
			return true
		}
	}
	return false
}

func (p *RetirementPlanner) reviewMixed(ctx context.Context, reviewer transferReviewer, d *transferDraft, schema knowl.SchemaDocument) (string, error) {
	in := TransferReview{Path: d.page.Path, Digest: d.page.Digest, SchemaDigest: schema.Digest, Original: d.doc.Body, MaxBytes: p.requestBudget.MaxBytes}
	remaining := in.MaxBytes - len(in.Original)
	for _, ref := range d.page.SourceRefs {
		next, ok := d.changed[ref]
		if !ok {
			continue
		}
		rev := TransferRevision{SourceRef: SourceRefKey(next)}
		for i, s := range []knowl.AcceptedSource{d.originals[ref], next} {
			raw, err := p.content.ReadSource(ctx, s, p.readLimits)
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			if err != nil || digestHierarchyBytes(raw) != s.Version.Digest || !supportedRetirementEvidence(s.MediaType, raw) {
				return "", ErrRetirementEvidenceUnavailable
			}
			remaining -= len(raw)
			if remaining < 0 {
				return "", ErrRetirementRequestLimit
			}
			if i == 0 {
				rev.Previous = string(raw)
			} else {
				rev.Current = string(raw)
			}
		}
		in.Revisions = append(in.Revisions, rev)
	}
	encoded, err := json.Marshal(in)
	if err != nil || len(encoded) > in.MaxBytes {
		return "", ErrRetirementRequestLimit
	}
	result, err := reviewer.ReviewTransfer(ctx, in)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		return "", ErrRetirementMaintainerFailed
	}
	return applyMixedReview(in.Original, result, p.planLimits.MaxFileBytes)
}

type mixedReplacement struct {
	Before string `json:"before"`
	After  string `json:"after"`
	start  int
}

// Resolve offsets against the immutable input. Never let one edit create
// a match for another, or allow model output to replace a complete page.
func applyMixedReview(body, result string, limit int) (string, error) {
	if result == "KEEP" {
		return body, nil
	}
	var edits []mixedReplacement
	decoder := json.NewDecoder(strings.NewReader(result))
	decoder.DisallowUnknownFields()
	if len(result) > limit || !utf8.ValidString(result) || !json.Valid([]byte(result)) || decoder.Decode(&edits) != nil || len(edits) == 0 || len(edits) > maxRetirementEvidenceRefs {
		return "", ErrRetirementPlanInvalid
	}
	root := parser.New().Parse([]byte(body))
	for i := range edits {
		e := &edits[i]
		e.start = strings.Index(body, e.Before)
		if strings.TrimSpace(e.Before) == "" || strings.TrimSpace(e.After) == "" || strings.TrimSpace(body) == strings.TrimSpace(e.Before) {
			return "", ErrRetirementPlanInvalid
		}
		if e.start < 0 || strings.Contains(body[e.start+1:], e.Before) || !inParagraph(root, e.start, e.start+len(e.Before)) {
			return "", ErrRetirementPlanInvalid
		}
		if strings.ContainsAny(e.Before+e.After, "[]<>|\x60*_~\n\r\x00\\") || strings.Contains(e.After, "---") || strings.Contains(e.After, "source_refs:") {
			return "", ErrRetirementPlanInvalid
		}
	}
	slices.SortFunc(edits, func(a, b mixedReplacement) int { return a.start - b.start })
	var out strings.Builder
	pos := 0
	for i, e := range edits {
		if e.start < pos {
			return "", ErrRetirementPlanInvalid
		}
		out.WriteString(body[pos:e.start])
		edits[i].start = out.Len()
		out.WriteString(e.After)
		pos = e.start + len(e.Before)
	}
	out.WriteString(body[pos:])
	if out.Len() > limit {
		return "", ErrRetirementPlanInvalid
	}
	// Reject replacements that turn prose into headings or other markup.
	result = out.String()
	root = parser.New().Parse([]byte(result))
	for _, e := range edits {
		if !inParagraph(root, e.start, e.start+len(e.After)) {
			return "", ErrRetirementPlanInvalid
		}
	}
	return result, nil
}

func inParagraph(root ast.Node, start, end int) bool {
	found := false
	_ = ast.Walk(root, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		text, ok := n.(*ast.Text)
		if entering && ok && !text.Value.IsOwned() && text.Value.Index().Start <= start && end <= text.Value.Index().Stop {
			_, found = text.Parent().(*ast.Paragraph)
			return ast.WalkStop, nil
		}
		return ast.WalkContinue, nil
	})
	return found
}
