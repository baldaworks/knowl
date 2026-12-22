package supersession

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

func TestResolutionRequiresEveryExactBlocker(t *testing.T) {
	first := knowl.MaintenanceDiagnostic{Code: app.SourceLifecycleUnownedCode, Path: "wiki/a.md", Target: "git:docs"}
	second := knowl.MaintenanceDiagnostic{Code: app.SourceLifecycleUnownedCode, Path: "wiki/b.md", Target: "wiki-filesystem:old"}
	matches := map[knowl.MaintenanceDiagnostic]receipt{first: {Operation: "a", Commit: "one", Generation: 1}}
	encode := func(ds ...knowl.MaintenanceDiagnostic) string {
		t.Helper()
		s, err := app.EncodeMaintenanceDiagnostics(ds)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	all := encode(first, second)
	if resolutionKey(all, "a", matches) != "" {
		t.Fatal("partial resolution")
	}
	matches[second] = receipt{Operation: "b", Commit: "two", Generation: 2}
	key := resolutionKey(all, "b", matches)
	if key == "" || resolutionKey(encode(second, first, first), "a", matches) != key || resolutionKey(all, "other", matches) != "" {
		t.Fatal("unstable resolution identity")
	}
	for _, change := range []func(*knowl.MaintenanceDiagnostic){
		func(d *knowl.MaintenanceDiagnostic) { d.Code = knowl.DiagnosticLinkUnresolved },
		func(d *knowl.MaintenanceDiagnostic) { d.Target = "git:old" },
		func(d *knowl.MaintenanceDiagnostic) { d.Target = "" },
		func(d *knowl.MaintenanceDiagnostic) { d.Target += "/doc@version" },
		func(d *knowl.MaintenanceDiagnostic) { d.Path = "<plan>" },
		func(d *knowl.MaintenanceDiagnostic) { d.Path = first.Path },
	} {
		wrong := second
		change(&wrong)
		if resolutionKey(encode(first, wrong), "a", matches) != "" {
			t.Fatal("released unmatched blocker")
		}
	}
	for _, s := range []string{"", "[]", "bad", all + " "} {
		if resolutionKey(s, "a", matches) != "" {
			t.Fatal("released invalid diagnostics")
		}
	}
}

func TestCurrentRetryBinding(t *testing.T) {
	a := knowl.AcceptedSource{Scope: "local", Source: knowl.SourceRef{Adapter: "git", ID: "docs/doc"}, Version: knowl.SourceVersion{Version: "rev", Digest: strings.Repeat("a", 64)}, SourceDocument: knowl.SourceDocument{SourceID: "docs", DocumentID: "doc", Revision: "rev", URI: "https://example.test/doc"}, ManifestRef: "raw/m.json", MediaType: "text/plain; charset=utf-8"}
	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	c := retryCandidate{source: "docs", document: "doc", accepted: string(raw), key: knowl.OperationKey{Scope: a.Scope, Source: a.Source, Version: a.Version, MaintenanceGeneration: strings.Repeat("b", 64)}}
	c.id, err = app.SourceOperationID(c.key)
	if err != nil || !c.current() {
		t.Fatal("missing current reservation", err)
	}
	for _, change := range []func(*retryCandidate){
		func(d *retryCandidate) { d.key.Scope = "other" },
		func(d *retryCandidate) { d.id = "replaced" },
		func(d *retryCandidate) { d.key.MaintenanceGeneration = strings.Repeat("c", 64) },
		func(d *retryCandidate) { d.source = "another-source" },
		func(d *retryCandidate) { d.document = "another-document" },
		func(d *retryCandidate) { d.key.Version.Version = "new" },
		func(d *retryCandidate) { d.accepted = "null" },
	} {
		other := c
		change(&other)
		if other.current() {
			t.Fatal("stale binding")
		}
	}
}
