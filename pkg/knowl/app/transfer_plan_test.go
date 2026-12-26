package app

import (
	"context"
	"errors"
	"slices"
	"strings"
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
	for _, tc := range []struct {
		name    string
		extra   string
		invalid bool
	}{
		{"existing successor", want[0], false},
		{"two predecessors", "", false},
		{"duplicate input", refs[0], true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := page
			if tc.extra != "" {
				input.Content = strings.Replace(input.Content, "source_refs: [", "source_refs: ["+tc.extra+", ", 1)
			} else {
				old := f.manifests[refs[0]]
				old.Version.Version = "earlier"
				old.SourceDocument.Revision = "earlier"
				key := SourceRefKey(old)
				f.manifests[key], f.raw[key] = old, "body"
				input.Content = strings.Replace(input.Content, "source_refs: [", "source_refs: ["+key+", ", 1)
			}
			input.SourceRefs = wiki.SourceRefs(input.Content)
			input.Digest = digestHierarchyBytes([]byte(input.Content))
			draft, err := planTransfer(t.Context(), m, f, transferTestScope, input, owners)
			if tc.invalid {
				if !errors.Is(err, ErrRetirementPlanInvalid) {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			raw, err := draft.render(draft.doc.Body)
			if err != nil {
				t.Fatal(err)
			}
			meta, err := wiki.ParseFrontmatter(string(raw))
			if err != nil || !slices.Equal(meta.SourceRefs, want) {
				t.Fatal(meta.SourceRefs, err)
			}
		})
	}
	page.SourceRefs = wiki.SourceRefs(page.Content)
	page.Digest = digestHierarchyBytes([]byte(page.Content))
	d, err := planTransfer(t.Context(), m, f, transferTestScope, page, owners)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.counts, []citation.Counts{{Exact: 1}, {Rename: 1}, {Unresolved: 1}}) {
		t.Fatal(d.counts)
	}
	// Exact matches and unique renames require no configured model.
	body, err := (&RetirementPlanner{}).reviewTransfer(t.Context(), d, knowl.SchemaDocument{})
	if err != nil || body != d.doc.Body {
		t.Fatalf("direct review: %v", err)
	}
	raw, err := d.render(d.doc.Body)
	slices.Sort(want)
	if err != nil || !slices.Equal(wiki.SourceRefs(string(raw)), want) || d.doc.Body != "Body  \n" || len(d.changed) != 0 {
		t.Fatalf("%s %v", raw, err)
	}
	out := transferOutcomes{content: f}
	out.claim.Descriptor.OperationID = "transfer"
	out.claim.Descriptor.Schema.Scope = transferTestScope
	out.claim.Descriptor.RetirementPage = &knowl.RetirementPageExecutionDescriptor{PageID: page.ID, Transfer: &knowl.TransferPage{Owners: owners}}
	page.SourceRefs = wiki.SourceRefs(page.Content)
	commit := knowl.ContentCommit{OperationID: "transfer", Files: []string{page.Path}, Snapshot: knowl.WorkspaceSnapshot{Scope: transferTestScope, Pages: []knowl.PageSnapshot{page}}}
	commit.Snapshot.Pages[0].SourceRefs = want
	resolved, err := out.resolved(t.Context(), commit)
	if err != nil || !slices.Equal(resolved, owners[:2]) {
		t.Fatal(resolved, err)
	}
	commit.Snapshot.Pages[0].SourceRefs = append(slices.Clone(want), "unknown")
	if resolved, err = out.resolved(t.Context(), commit); err != nil || len(resolved) != 0 {
		t.Fatal(resolved, err)
	}
	if _, err := planTransfer(t.Context(), m, f, transferTestScope, page, owners[2:]); !errors.Is(err, ErrRetirementEvidenceUnavailable) {
		t.Fatal(err)
	}
}
