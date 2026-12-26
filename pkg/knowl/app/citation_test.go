package app

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/baldaworks/knowl/pkg/knowl/internal/citation"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

type citationFixture struct {
	RetirementContentReader
	manifests map[string]knowl.AcceptedSource
	raw       map[string]string
	inventory citation.Inventory
	second    *citation.Inventory
	failure   error
}

func (f *citationFixture) SuccessorInventory(context.Context, knowl.ScopeRef, knowl.SourceOwner) (citation.Inventory, error) {
	result := f.inventory
	if f.second != nil {
		f.inventory = *f.second
	}
	return result, f.failure
}
func (f *citationFixture) ResolveAcceptedSources(context.Context, knowl.ScopeRef, []string) (map[string]knowl.AcceptedSource, error) {
	return f.manifests, nil
}
func (f *citationFixture) ReadSource(_ context.Context, s knowl.AcceptedSource, _ knowl.ReadLimits) ([]byte, error) {
	return []byte(f.raw[SourceRefKey(s)]), nil
}

func TestClassifyCitations(t *testing.T) {
	old := knowl.SourceOwner{Adapter: knowl.SourceAdapterFilesystem, SourceID: "previous-files"}
	next := knowl.SourceOwner{Adapter: knowl.SourceAdapterGit, SourceID: "repo"}
	v := citation.Version{Scope: "scope", Predecessor: old, Successor: next, CurrentRun: "latest", AcceptedRun: "first"}
	f := &citationFixture{inventory: citation.Inventory{Version: v}, manifests: map[string]knowl.AcceptedSource{}, raw: map[string]string{}}
	add := func(owner knowl.SourceOwner, id, body string) knowl.AcceptedSource {
		rev := "revision-" + string(owner.SourceID)
		a := knowl.AcceptedSource{Scope: v.Scope, Source: knowl.SourceRef{Adapter: string(owner.Adapter), ID: string(owner.SourceID) + "/" + id}, Version: knowl.SourceVersion{Version: rev, Digest: digestHierarchyBytes([]byte(body))}, SourceDocument: knowl.SourceDocument{SourceID: owner.SourceID, DocumentID: knowl.DocumentID(id), URI: "https://example.test/file", Revision: rev}, ManifestRef: "raw/manifest.json", MediaType: "text/plain; charset=utf-8"}
		if err := ValidateAcceptedSourceDescriptor(a); err != nil {
			t.Fatal(err)
		}
		f.manifests[SourceRefKey(a)] = a
		f.raw[SourceRefKey(a)] = body
		if owner == next {
			f.inventory.Heads = append(f.inventory.Heads, a)
		}
		return a
	}
	prefix := strings.Repeat("ы", 133)
	var inputs []citation.Occurrence
	want := map[citation.Occurrence]citation.Decision{}
	expect := func(id, body string, outcome citation.Outcome, selected knowl.AcceptedSource) {
		a := add(old, id, body)
		for _, page := range []knowl.PageID{"a", "b"} {
			key := citation.Occurrence{Page: page, Position: len(inputs), Ref: SourceRefKey(a)}
			inputs = append(inputs, key)
			want[key] = citation.Decision{Outcome: outcome, Selected: selected}
		}
	}
	empty := knowl.AcceptedSource{}
	expect(prefix+"a", "same", citation.Exact, add(next, prefix+"a", "same"))
	add(next, "copy", "same")
	expect(prefix+"b", "previous", citation.Changed, add(next, prefix+"b", "new"))
	add(next, "moved", "previous")
	expect("absent", "unique", citation.Rename, add(next, "renamed", "unique"))
	f.inventory.Renames = map[knowl.DocumentID]knowl.DocumentID{"former-id": "new", knowl.DocumentID(prefix + "b"): "moved", "gone": "missing"}
	expect("former-id", "previous", citation.Changed, add(next, "new", "rewritten"))
	expect("gone", "unique", citation.Missing, empty)
	expect("lost", "nothing", citation.Missing, empty)
	expect("multiple", "same", citation.Ambiguous, empty)
	broken := add(next, "broken", "bad")
	f.raw[SourceRefKey(broken)] = "tampered"
	add(next, "fallback", "bad")
	expect("broken", "bad", citation.Blocked, empty)
	expect("corrupt", "unique", citation.Blocked, empty)
	f.raw[inputs[len(inputs)-1].Ref] = "tampered"
	for range 2 {
		batch, err := ClassifyCitations(t.Context(), f, f, v.Scope, old, inputs)
		if err != nil || batch.Version != v || batch.Current["former-id"] != batch.Current["new"] || batch.Current[knowl.DocumentID(prefix+"b")].SourceDocument.DocumentID != knowl.DocumentID(prefix+"b") || !maps.Equal(batch.Decisions, want) {
			t.Fatalf("classification: %+v %v", batch, err)
		}
		slices.Reverse(inputs)
		slices.Reverse(f.inventory.Heads)
	}
	changed := f.inventory
	changed.Version.CurrentRun = "another"
	f.second = &changed
	requireFailure := func(ctx context.Context, wantErr error) {
		t.Helper()
		got, err := ClassifyCitations(ctx, f, f, v.Scope, old, inputs)
		if !errors.Is(err, wantErr) || got.Decisions != nil || got.Version != (citation.Version{}) {
			t.Fatalf("partial decisions on failure: %+v %v", got, err)
		}
	}
	requireFailure(t.Context(), ErrSourceLifecycleConflict)
	f.failure = ErrExecutionDescriptorUnavailable
	requireFailure(t.Context(), f.failure)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	requireFailure(ctx, context.Canceled)
}
