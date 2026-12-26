package app

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/parser"
)

// TransferReview scopes reassessment to a cited span or a set of verified revision pairs.
type TransferReview struct {
	Path         string                   `json:"path"`
	Digest       string                   `json:"digest"`
	SchemaDigest string                   `json:"schema_digest"`
	Original     string                   `json:"original"`
	Evidence     knowl.RetirementEvidence `json:"evidence,omitzero"`
	Revisions    []TransferRevision       `json:"revisions,omitempty"`
	MaxBytes     int                      `json:"-"`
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
	if len(d.changed) > maxRetirementEvidenceRefs {
		return "", ErrRetirementEvidenceLimit
	}
	lines := strings.Split(d.doc.Body, "\n")
	originals := slices.Clone(lines)
	whole := len(d.page.SourceRefs) == 1
	var allowed map[int]bool
	if !whole {
		if !hasInlineTransferRef(d) {
			return p.reviewMixed(ctx, reviewer, d, schema)
		}
		allowed = plainParagraphLines(d.doc.Body)
	}
	remaining := p.requestBudget.MaxBytes
	for _, ref := range d.page.SourceRefs {
		s, changed := d.changed[ref]
		if !changed {
			continue
		}
		original := d.doc.Body
		index := -1
		if !whole {
			// Mixed pages require an explicit, unique end-of-line attribution.
			suffix := " [" + ref + "]"
			for i, line := range originals {
				if strings.HasSuffix(line, suffix) {
					if index != -1 {
						return "", ErrRetirementPlanInvalid
					}
					original = strings.TrimSuffix(line, suffix)
					index = i
				}
			}
			if index < 0 || !plainTransferClaim(original) || !allowed[index] || strings.Count(d.doc.Body, ref) != 1 {
				return "", ErrRetirementPlanInvalid
			}
		}
		raw, err := p.content.ReadSource(ctx, s, p.readLimits)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err != nil || digestHierarchyBytes(raw) != s.Version.Digest || !supportedRetirementEvidence(s.MediaType, raw) {
			return "", ErrRetirementEvidenceUnavailable
		}
		in := TransferReview{Path: d.page.Path, Digest: d.page.Digest, SchemaDigest: schema.Digest, Original: original, Evidence: knowl.RetirementEvidence{SourceRef: SourceRefKey(s), Source: s, Text: string(raw)}, MaxBytes: remaining}
		encoded, err := json.Marshal(in)
		if err != nil || len(encoded) > remaining {
			return "", ErrRetirementRequestLimit
		}
		remaining -= len(encoded)
		value, err := reviewer.ReviewTransfer(ctx, in)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err != nil {
			return "", ErrRetirementMaintainerFailed
		}
		if !utf8.ValidString(value) || strings.TrimSpace(value) == "" || len(value) > p.planLimits.MaxFileBytes || strings.ContainsAny(value, "[]<>\x00\r") || strings.Contains(value, "source_refs:") || strings.Contains(value, "---") || strings.Contains(value, ref) || (!whole && !plainTransferClaim(value)) {
			return "", ErrRetirementPlanInvalid
		}
		if whole {
			return value, nil
		}
		lines[index] = value + " [" + in.Evidence.SourceRef + "]"
	}
	return strings.Join(lines, "\n"), nil
}

// Mixed-source changes are limited to plain text, never structural Markdown.
func plainTransferClaim(text string) bool {
	first, _ := utf8.DecodeRuneInString(text)
	return unicode.IsLetter(first) && !strings.ContainsAny(text, "[]<>|`*_~\n\r")
}

// Only top-level paragraphs containing plain text can supply attributed lines.
// A matching suffix in a code block, HTML example or heading is not a claim.
func plainParagraphLines(body string) map[int]bool {
	offsets := map[int]int{0: 0}
	for i, b := range body {
		if b == '\n' {
			offsets[i+1] = len(offsets)
		}
	}
	root := parser.New().Parse([]byte(body))
	lines := map[int]bool{}
blocks:
	for child := root.FirstChild(); child != nil; child = child.NextSibling() {
		p, ok := child.(*ast.Paragraph)
		if !ok {
			continue
		}
		for n := p.FirstChild(); n != nil; n = n.NextSibling() {
			if _, plain := n.(*ast.Text); !plain {
				continue blocks
			}
		}
		for _, segment := range p.Source() {
			if line, ok := offsets[segment.Start]; ok {
				lines[line] = true
			}
		}
	}
	return lines
}
