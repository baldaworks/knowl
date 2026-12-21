package storetest

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/internal/citation"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
	"gopkg.in/yaml.v3"
)

const damagedRaw = "raw"

type citationWorkspace interface {
	app.RetirementContentReader
	Init() error
	Root() string
	AcceptSource(ctx context.Context, envelope knowl.SourceEnvelope) (knowl.AcceptedSource, error)
}

type scanningContent struct {
	app.RetirementContentReader
	scan func()
}

func (c *scanningContent) ReadSource(ctx context.Context, source knowl.AcceptedSource, limits knowl.ReadLimits) ([]byte, error) {
	if c.scan != nil {
		scan := c.scan
		c.scan = nil
		scan()
	}
	return c.RetirementContentReader.ReadSource(ctx, source, limits)
}

func checkCitations(t *testing.T, h SourceLifecycleHarness) {
	ctx := t.Context()
	ws := h.Workspace
	root := ws.Root()
	if err := ws.Init(); err != nil {
		t.Fatal(err)
	}
	content := &scanningContent{RetirementContentReader: ws}
	scope := h.Scope + "_citations"
	old := knowl.SourceOwner{Adapter: knowl.SourceAdapterFilesystem, SourceID: "previous"}
	next := knowl.SourceOwner{Adapter: knowl.SourceAdapterFilesystem, SourceID: "current"}
	at := time.Unix(1850000000, 0).UTC()
	first := newContractRun(scope, next.SourceID, "first-match", at.Add(time.Minute))
	a := reconcileLifecycle(t, ctx, h.Store, app.SourceLifecycleReconcileRequest{Scope: scope, Desired: []app.DesiredSourceOwner{{Owner: old, ConfigDigest: first.ConfigDigest}}, UpdatedAt: at})
	reconcileLifecycle(t, ctx, h.Store, app.SourceLifecycleReconcileRequest{Scope: scope, ExpectedAuthorityEpoch: a.Epoch, Desired: []app.DesiredSourceOwner{{Owner: next, ConfigDigest: first.ConfigDigest, Supersedes: []knowl.SourceOwner{old}}}, UpdatedAt: at.Add(time.Second)})
	accept := func(owner knowl.SourceOwner, id knowl.DocumentID, revision, body string) knowl.AcceptedSource {
		d := contractDocumentState(scope, owner.SourceID, id, first.ID, revision, at)
		s, err := ws.AcceptSource(ctx, knowl.SourceEnvelope{Scope: scope, Source: d.AcceptedSource.Source, SourceDocument: d.AcceptedSource.SourceDocument, Version: knowl.SourceVersion{Version: revision, Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(body)))}, MediaType: testMarkdownMediaType, Content: []byte(body), ReceivedAt: at})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	const text = "original evidence"
	original := accept(old, "original.md", "r0", text)
	accept(next, "original.md", "historical", text)
	renamed := accept(next, "renamed.md", "renamed-revision", text)
	duplicate := accept(next, "another.md", "second-copy", text)
	scan := func(run knowl.SyncRun, sources ...knowl.AcceptedSource) {
		if _, _, err := h.Legacy.BeginSync(ctx, app.BeginSyncRequest{Run: run, Type: knowl.SourceTypeFilesystem}); err != nil {
			t.Fatal(err)
		}
		var docs []app.PreparedDocumentState
		for _, s := range sources {
			d := contractDocumentState(scope, next.SourceID, s.SourceDocument.DocumentID, run.ID, s.Version.Version, run.StartedAt)
			d.AcceptedSource = s
			key := knowl.OperationKey{Scope: scope, Source: s.Source, Version: s.Version, MaintenanceGeneration: d.MaintenanceGeneration}
			schema := knowl.SchemaDocument{Scope: scope, Content: []byte("# Schema"), Version: "v1"}
			schema.Digest = fmt.Sprintf("%x", sha256.Sum256(schema.Content))
			reserved, err := h.Store.(recoveryOperationReserver).Reserve(ctx, key, knowl.OperationMeta{Key: key, MaintenanceGeneration: key.MaintenanceGeneration, AcceptedSource: s, Schema: schema, SchemaDigest: schema.Digest, CreatedAt: at})
			if err != nil {
				t.Fatal(err)
			}
			d.MaintenanceOperationID = reserved.ID
			docs = append(docs, app.PreparedDocumentState{Action: app.SyncDocumentActive, State: d})
		}
		prepared := contractPreparedState(t, run.ID, scope, next.SourceID, string(run.ID), knowl.SyncCounts{Added: int64(len(docs))}, docs, run.StartedAt.Add(time.Second))
		finalizePreparedContract(t, ctx, h.Legacy, run, prepared, string(run.ID), prepared.PreparedAt)
	}
	scan(first, renamed)
	before := requireLifecycle(t, ctx, h.Store, scope, old)
	refs := []citation.Occurrence{{Page: "one", Ref: app.SourceRefKey(original)}, {Page: "two", Position: 3, Ref: app.SourceRefKey(original)}}
	classify := func(scope knowl.ScopeRef) (citation.Batch, error) {
		return app.ClassifyCitations(ctx, h.Store.(citation.Reader), content, scope, old, refs)
	}
	require := func(t *testing.T, scope knowl.ScopeRef, expected citation.Decision) citation.Batch {
		t.Helper()
		batch, err := classify(scope)
		if err != nil || len(batch.Decisions) != len(refs) {
			t.Fatalf("batch: %+v %v", batch, err)
		}
		for _, ref := range refs {
			if batch.Decisions[ref] != expected {
				t.Fatalf("decision: %+v want %+v", batch.Decisions[ref], expected)
			}
		}
		return batch
	}
	unique := citation.Decision{Outcome: citation.Rename, Selected: renamed}
	snapshot := func() map[string][32]byte {
		hashes := map[string][32]byte{}
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			hashes[path] = sha256.Sum256(data)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return hashes
	}
	files := snapshot()
	prior := require(t, scope, unique)
	blocked := citation.Decision{Outcome: citation.Blocked}
	require(t, "different", blocked)
	for _, s := range []knowl.AcceptedSource{original, renamed} {
		for _, field := range []string{"version", "adapter", "id", "invalid-yaml", damagedRaw} {
			t.Run(s.Source.ID+"/"+field, func(t *testing.T) {
				damageEvidence(t, root, s, field)
				require(t, scope, blocked)
			})
			require(t, scope, unique)
		}
	}
	if !maps.Equal(files, snapshot()) {
		t.Fatal("classification changed workspace")
	}
	if requireLifecycle(t, ctx, h.Store, scope, old) != before {
		t.Fatal("classification changed lifecycle")
	}
	content.scan = func() {
		scan(newContractRun(scope, next.SourceID, "second-match", at.Add(2*time.Minute)), renamed, duplicate)
	}
	stale, err := classify(scope)
	if !errors.Is(err, app.ErrSourceLifecycleConflict) || stale.Decisions != nil {
		t.Fatalf("stale classification: %+v %v", stale, err)
	}
	if err := h.CheckVersion(ctx, prior.Version); !errors.Is(err, app.ErrSourceLifecycleConflict) {
		t.Fatalf("stale consumer: %v", err)
	}
	require(t, scope, citation.Decision{Outcome: citation.Ambiguous})
}

func damageEvidence(t *testing.T, root string, s knowl.AcceptedSource, field string) {
	t.Helper()
	path := filepath.Join(root, s.ManifestRef)
	if field == damagedRaw {
		path = filepath.Join(filepath.Dir(path), "source")
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.WriteFile(path, saved, 0600); err != nil {
			t.Error(err)
		}
	})
	data := []byte("damaged")
	if field != damagedRaw && field != "invalid-yaml" {
		var doc map[string]any
		if err := yaml.Unmarshal(saved, &doc); err != nil {
			t.Fatal(err)
		}
		doc[field] = "mismatch"
		data, err = yaml.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}
