package knowl

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/store/sqlite"
	domain "github.com/baldaworks/knowl/pkg/knowl/types"
)

func TestLegacyFilesystemOwnership(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "history.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	content, err := newMaintenanceTestContent(root)
	if err != nil {
		t.Fatal(err)
	}
	if err = content.Init(); err != nil {
		t.Fatal(err)
	}
	schema, err := content.Schema(ctx, testScope)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("original source")
	source, err := content.AcceptSource(ctx, domain.SourceEnvelope{Scope: testScope, Source: domain.SourceRef{Adapter: "wiki-filesystem", ID: "oldwiki/guide.md"}, Version: domain.SourceVersion{Version: incidentRevision, Digest: digestBytes(data)}, MediaType: lifecycleMarkdownMediaType, Content: data})
	if err != nil {
		t.Fatal(err)
	}
	ref := app.SourceRefKey(source)
	before := mustReadHierarchyFile(t, content, source.ManifestRef)
	doc := domain.SourceDocument{SourceID: "oldwiki", DocumentID: "guide.md", Revision: incidentRevision, URI: "file:///oldwiki/guide.md"}
	reserve := func(generation string, document domain.SourceDocument) {
		t.Helper()
		accepted := source
		accepted.SourceDocument = document
		key := domain.OperationKey{Scope: testScope, Source: accepted.Source, Version: accepted.Version, MaintenanceGeneration: generation}
		if _, err := store.Reserve(ctx, key, domain.OperationMeta{Key: key, AcceptedSource: accepted, Schema: schema, SchemaDigest: schema.Digest, MaintenanceGeneration: generation}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(ok bool) {
		t.Helper()
		reopened, err := newMaintenanceTestContent(root)
		if err != nil {
			t.Fatal(err)
		}
		if err = reopened.RecoverLegacyOwners(ctx, testScope, store); err != nil {
			t.Fatal(err)
		}
		got, err := reopened.ResolveAcceptedSources(ctx, testScope, []string{ref})
		if ok {
			if err != nil || got[ref].SourceDocument != doc {
				t.Fatalf("owner: %+v %v", got, err)
			}
		} else if !errors.Is(err, app.ErrSourceInvalid) {
			t.Fatalf("invalid source accepted: %v %v", got, err)
		}
		if !bytes.Equal(before, mustReadHierarchyFile(t, reopened, source.ManifestRef)) {
			t.Fatal("manifest changed")
		}
	}
	check(false)
	reserve("", doc)
	reserve(strings.Repeat("a", 64), doc)
	check(true)
	path := filepath.Join(root, filepath.Dir(source.ManifestRef), "source")
	if err = os.WriteFile(path, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	check(false)
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	other := doc
	other.URI = "file:///other/guide.md"
	reserve(strings.Repeat("b", 64), other)
	check(false)
}

func TestLegacyGitSourceMatchesPreScopeIdentity(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Workspace = t.TempDir()
	raw := []domain.Source{gitSource("legacy-docs", "https://example.test/docs.git", "main", nil)}
	var err error
	cfg.Sources, err = NormalizeSources(cfg.Workspace, "", raw)
	if err != nil {
		t.Fatal(err)
	}
	want, err := NormalizeSources(cfg.Workspace, "", cfg.Sources)
	if err != nil {
		t.Fatal(err)
	}
	got, err := cfg.ResolveAuthorizedScope(t.Context(), "", app.OperationKind(""))
	if err != nil {
		t.Fatal(err)
	}
	if got.Sources[0].Config.Git.RepositoryID != want[0].Config.Git.RepositoryID {
		t.Fatal("legacy repository identity changed")
	}
}

type legacyStatusStore struct {
	app.SourceStateStore
	status domain.SourceStatus
}

func (s legacyStatusStore) SourceStatus(context.Context, domain.ScopeRef, domain.SourceID) (domain.SourceStatus, error) {
	return s.status, nil
}

func TestPreserveRecordedGitIdentity(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Workspace = t.TempDir()
	cfg.Sources = []domain.Source{gitSource("legacy-docs", "https://example.test/docs.git", "main", nil)}
	normalized, err := cfg.normalized()
	if err != nil {
		t.Fatal(err)
	}
	previous, err := normalizeSources(cfg.Workspace, "", normalized.Sources)
	if err != nil {
		t.Fatal(err)
	}
	old := previous[0]
	history := legacyStatusStore{status: domain.SourceStatus{Type: domain.SourceTypeGit, RepositoryIdentity: old.Config.Git.RepositoryID, ConfigDigest: old.ConfigDigest}}
	if err = normalized.preserveLegacyGitIdentity(t.Context(), history); err != nil {
		t.Fatal(err)
	}
	if normalized.scopeRegistry.Default().Sources[0].ConfigDigest != old.ConfigDigest || normalized.Sources[0].Config.Git.RepositoryID != old.Config.Git.RepositoryID {
		t.Fatal("lost stored v0.9.0 identity")
	}
	cfg.Sources[0].Config.Git.Remote = "https://example.test/different.git"
	changed, err := cfg.normalized()
	if err != nil {
		t.Fatal(err)
	}
	if err = changed.preserveLegacyGitIdentity(t.Context(), history); err != nil {
		t.Fatal(err)
	}
	if changed.Sources[0].Config.Git.RepositoryID == history.status.RepositoryIdentity {
		t.Fatal("rebound changed repository")
	}
}
