package app

import (
	"context"
	"errors"
	"testing"

	"github.com/baldaworks/knowl/pkg/knowl/okf"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

type transferReviewerStub struct {
	RetirementMaintainer
	review func(TransferReview) (string, error)
}

func (r transferReviewerStub) ReviewTransfer(_ context.Context, in TransferReview) (string, error) {
	return r.review(in)
}
func TestReviewTransfer(t *testing.T) {
	const currentText, previousText = "updated", "previous"
	s := knowl.AcceptedSource{Source: knowl.SourceRef{Adapter: "git", ID: "repo/doc"}, Version: knowl.SourceVersion{Version: "new", Digest: digestHierarchyBytes([]byte(currentText))}, MediaType: "text/markdown; charset=UTF-8"}
	key := SourceRefKey(s)
	f := &citationFixture{raw: map[string]string{key: currentText}}
	const old = "filesystem:files/doc@old"
	d := &transferDraft{page: knowl.PageSnapshot{Path: "wiki/p.md", SourceRefs: []string{old, "unrelated-source"}}, doc: okf.Document{Body: "Claim [" + old + "]\nOther\n"}, changed: map[string]knowl.AcceptedSource{old: s}}
	p := RetirementPlanner{content: f, readLimits: DefaultReadLimits(), planLimits: DefaultPlanLimits(), requestBudget: knowl.MaintenanceRequestBudget{MaxBytes: 1 << 20}}
	for _, out := range []string{"Updated", "", "fake [ref]", "new\nOther", "---\nsource_refs: x"} {
		p.maintainer = transferReviewerStub{review: func(in TransferReview) (string, error) {
			if in.Original != "Claim" || in.Evidence.Text != currentText || in.Evidence.Source != s {
				t.Fatal(in)
			}
			return out, nil
		}}
		got, err := p.reviewTransfer(t.Context(), d, knowl.SchemaDocument{})
		if out == "Updated" {
			if err != nil || got != "Updated ["+key+"]\nOther\n" {
				t.Fatal(got, err)
			}
		} else if !errors.Is(err, ErrRetirementPlanInvalid) {
			t.Fatal(err)
		}
	}
	for _, bad := range []string{"<pre>\nClaim [" + old + "]\n</pre>", "Claim [" + old + "]\n=====", "# Heading [" + old + "]", "```\nClaim [" + old + "]\n```", "    code [" + old + "]"} {
		d.doc.Body = bad
		p.maintainer = transferReviewerStub{review: func(TransferReview) (string, error) { t.Fatal("reviewed structural markup"); return "", nil }}
		if _, err := p.reviewTransfer(t.Context(), d, knowl.SchemaDocument{}); !errors.Is(err, ErrRetirementPlanInvalid) {
			t.Fatal(err)
		}
	}
	d.doc.Body = "# Title\n\nPrevious claim. Unrelated text.\n"
	prior := s
	prior.Version.Version = previousText
	prior.Version.Digest = digestHierarchyBytes([]byte(previousText))
	f.raw[SourceRefKey(prior)] = previousText
	d.originals = map[string]knowl.AcceptedSource{old: prior}
	for _, tc := range []struct{ answer, want string }{
		{"KEEP", d.doc.Body},
		{`[{"before":"Previous claim","after":"Current claim"}]`, "# Title\n\nCurrent claim. Unrelated text.\n"},
		{"", ""}, {"Rewrite everything", ""},
		{`[{"before":"Title","after":"New"}]`, ""},
		{`[{"before":"Previous claim","after":"[link]"}]`, ""},
		{`[{"before":"Previous","after":"Current"},{"before":"Previous claim","after":"Another"}]`, ""},
	} {
		p.maintainer = transferReviewerStub{review: func(in TransferReview) (string, error) {
			if in.Original != d.doc.Body || len(in.Revisions) != 1 || in.Revisions[0] != (TransferRevision{SourceRef: key, Previous: previousText, Current: currentText}) {
				t.Fatal(in)
			}
			return tc.answer, nil
		}}
		got, err := p.reviewTransfer(t.Context(), d, knowl.SchemaDocument{})
		if got != tc.want || tc.want == "" && !errors.Is(err, ErrRetirementPlanInvalid) || tc.want != "" && err != nil {
			t.Fatal(tc.answer, got, err)
		}
	}
	for _, body := range []string{"Claim. Another Claim.", "    Claim", "[Claim](page)", "`Claim`"} {
		if _, err := applyMixedReview(body, `[{"before":"Claim","after":"Updated"}]`, 1024); !errors.Is(err, ErrRetirementPlanInvalid) {
			t.Fatal(body, err)
		}
	}
	f.raw[SourceRefKey(prior)] = "unexpected prior content"
	if _, err := p.reviewTransfer(t.Context(), d, knowl.SchemaDocument{}); !errors.Is(err, ErrRetirementEvidenceUnavailable) {
		t.Fatal(err)
	}
}
