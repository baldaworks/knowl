package app

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/baldaworks/knowl/pkg/knowl/internal/citation"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
	"github.com/baldaworks/knowl/pkg/knowl/wiki"
)

const transferTestScope = "transfer-test"

type transferInventories map[knowl.SourceOwner]citation.Inventory

func (m transferInventories) SuccessorInventory(_ context.Context, _ knowl.ScopeRef, o knowl.SourceOwner) (citation.Inventory, error) {
	return m[o], nil
}
func TestTransferPlan(t *testing.T) {
	f := &citationFixture{manifests: map[string]knowl.AcceptedSource{}, raw: map[string]string{}}
	m := transferInventories{}
	var owners []knowl.SourceOwner
	var refs, want []string
	for _, name := range []string{"a", "b", "c"} {
		old := knowl.SourceOwner{Adapter: knowl.SourceAdapterFilesystem, SourceID: knowl.SourceID(name)}
		next := knowl.SourceOwner{Adapter: knowl.SourceAdapterGit, SourceID: knowl.SourceID("repo" + name)}
		owners = append(owners, old)
		makeSource := func(o knowl.SourceOwner, id, body string) knowl.AcceptedSource {
			s := knowl.AcceptedSource{Scope: transferTestScope, Source: knowl.SourceRef{Adapter: string(o.Adapter), ID: string(o.SourceID) + "/" + id}, Version: knowl.SourceVersion{Version: "rev", Digest: digestHierarchyBytes([]byte(body))}, SourceDocument: knowl.SourceDocument{SourceID: o.SourceID, DocumentID: knowl.DocumentID(id), Revision: "rev", URI: "https://example.test/doc"}, ManifestRef: "raw/m.json", MediaType: "text/plain; charset=utf-8"}
			f.manifests[SourceRefKey(s)] = s
			f.raw[SourceRefKey(s)] = body
			return s
		}
		prior := makeSource(old, "doc", "body")
		refs = append(refs, SourceRefKey(prior))
		inv := citation.Inventory{Version: citation.Version{Scope: transferTestScope, Predecessor: old, Successor: next, CurrentRun: "run", AcceptedRun: "run"}}
		id := "doc"
		if name == "b" {
			id = "renamed"
		}
		if name != "c" {
			s := makeSource(next, id, "body")
			inv.Heads = []knowl.AcceptedSource{s}
			want = append(want, SourceRefKey(s))
		} else {
			want = append(want, SourceRefKey(prior))
		}
		m[old] = inv
	}
	page := knowl.PageSnapshot{ID: "test", Path: "wiki/test.md", Content: "---\ntype: concept\ntitle: Test\nknowl:\n  id: test\n  source_refs: [" + refs[0] + ", " + refs[1] + ", " + refs[2] + "]\n---\nBody  \n"}
	page.SourceRefs = wiki.SourceRefs(page.Content)
	page.Digest = digestHierarchyBytes([]byte(page.Content))
	d, err := planTransfer(t.Context(), m, f, transferTestScope, page, owners)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := d.render(d.doc.Body)
	slices.Sort(want)
	if err != nil || !slices.Equal(wiki.SourceRefs(string(raw)), want) || d.doc.Body != "Body  \n" || len(d.changed) != 0 {
		t.Fatalf("%s %v", raw, err)
	}
	if _, err := planTransfer(t.Context(), m, f, transferTestScope, page, owners[2:]); !errors.Is(err, ErrRetirementEvidenceUnavailable) {
		t.Fatal(err)
	}
}
