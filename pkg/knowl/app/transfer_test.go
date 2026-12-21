package app

import (
	"github.com/baldaworks/knowl/pkg/knowl/internal/citation"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
	"testing"
)

func TestTransferFingerprint(t *testing.T) {
	old := knowl.SourceOwner{Adapter: knowl.SourceAdapterGit, SourceID: "transfer-first"}
	other := knowl.SourceOwner{Adapter: knowl.SourceAdapterGit, SourceID: "transfer-second"}
	versions := []citation.Version{{Predecessor: old, BindingGeneration: 1}, {Predecessor: other, BindingGeneration: 2}}
	page := CanonicalPageProvenance{ID: "page", Digest: "sample-digest", SourceRefs: []string{"one", "two"}}
	first := transferDescriptor("scope", page, versions)
	if !validRetirementPageDescriptor(first) {
		t.Fatal("valid transfer rejected")
	}
	versions[0].BindingGeneration++
	if transferDescriptor("scope", page, versions).RetirementGeneration == first.RetirementGeneration {
		t.Fatal("generation reused")
	}
	versions[0].BindingGeneration--
	page.SourceRefs[0], page.SourceRefs[1] = page.SourceRefs[1], page.SourceRefs[0]
	if transferDescriptor("scope", page, versions).RetirementGeneration == first.RetirementGeneration {
		t.Fatal("reordered citations reused")
	}
	first.Transfer.Owners[1] = old
	if validRetirementPageDescriptor(first) {
		t.Fatal("duplicate owner")
	}
}
