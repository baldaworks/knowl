package app

import (
	"context"
	"errors"
	"testing"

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
	const currentText = "updated"
	s := knowl.AcceptedSource{Source: knowl.SourceRef{Adapter: "git", ID: "repo/doc"}, Version: knowl.SourceVersion{Version: "new", Digest: digestHierarchyBytes([]byte(currentText))}, MediaType: "text/markdown"}
	key := SourceRefKey(s)
	other := s
	other.Source.ID = "repo/other"
	otherKey := SourceRefKey(other)
	f := &citationFixture{manifests: map[string]knowl.AcceptedSource{key: s, otherKey: other}, raw: map[string]string{key: currentText, otherKey: currentText}}
	const original = "# Title\n\nOld `Root` [old-ref]\nOther"
	const updated = "# Title\n\nNew `Device Root`\n\n- Other"
	changes := map[string]knowl.AcceptedSource{"old-ref": s}
	d := &transferDraft{page: knowl.PageSnapshot{Path: "wiki/p.md", Content: original}, refs: []string{key, otherKey}, changed: changes, replacements: changes}
	p := RetirementPlanner{content: f, readLimits: DefaultReadLimits(), planLimits: DefaultPlanLimits(), requestBudget: knowl.MaintenanceRequestBudget{MaxBytes: 1 << 20}}
	schema := knowl.SchemaDocument{Content: []byte("policy")}
	for _, out := range []string{updated, "", original, "---\ntitle: spoof\n---\nbody"} {
		p.maintainer = transferReviewerStub{review: func(in TransferReview) (string, error) {
			if in.Original != original || in.Schema != "policy" || len(in.Evidence) != 2 || in.Evidence[0].Source != s || in.Evidence[1].Source != other {
				t.Fatal(in)
			}
			return out, nil
		}}
		got, err := p.reviewTransfer(t.Context(), d, schema)
		if out == updated {
			if err != nil || got != out {
				t.Fatal(got, err)
			}
		} else if !errors.Is(err, ErrRetirementPlanInvalid) {
			t.Fatal(err)
		}
	}
	f.raw[otherKey] = "corrupt"
	if _, err := p.reviewTransfer(t.Context(), d, schema); !errors.Is(err, ErrRetirementEvidenceUnavailable) {
		t.Fatal(err)
	}
}
