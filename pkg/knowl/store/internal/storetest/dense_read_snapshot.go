package storetest

import (
	"database/sql"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
	"testing"
)

// RunDenseReadSnapshot interleaves a reader with target replacement and GC.
// The reader must still rank the exact revision it admitted before the writer.
func RunDenseReadSnapshot(t *testing.T, s PublicationStore, write func(knowl.WorkspaceSnapshot) error, cleanup func() error, begin func() *sql.Tx, read func(*sql.Tx) error, rank func(*sql.Tx) (string, error)) {
	t.Helper()
	ctx := t.Context()
	const scope knowl.ScopeRef = "pinned-generation"
	snapshot := knowl.WorkspaceSnapshot{Scope: scope, SchemaDigest: "pinned-schema", Pages: []knowl.PageSnapshot{{ID: "guide", Path: "wiki/guide.md", Digest: "pinned-page", Body: "Mountain route"}}}
	if err := write(snapshot); err != nil {
		t.Fatal(err)
	}
	n, err := s.DenseTargetGeneration(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.ProcessDenseBatch(ctx, scope); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.PublishDenseTarget(ctx, scope, n); err != nil || !ok {
		t.Fatalf("publish=%v %v", ok, err)
	}
	tx := begin()
	defer func() { _ = tx.Rollback() }()
	if err := read(tx); err != nil {
		t.Fatal(err)
	}
	snapshot.Pages = nil
	if err := write(snapshot); err != nil {
		t.Fatal(err)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	digest, err := rank(tx)
	if err != nil || digest != "pinned-page" {
		t.Fatalf("snapshot winner digest=%q err=%v", digest, err)
	}
}
