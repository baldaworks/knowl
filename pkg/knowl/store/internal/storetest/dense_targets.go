package storetest

import (
	"database/sql"
	"testing"

	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

// RunDenseTargets exercises desired membership and retention of partial work
// across real lexical writes, store restarts and model changes.
func RunDenseTargets(t *testing.T, open func(model string) (*sql.DB, func(knowl.WorkspaceSnapshot) error, func() error)) {
	t.Helper()
	db, project, closeStore := open("model-a")
	defer func() { _ = closeStore() }()
	snapshot := knowl.WorkspaceSnapshot{Scope: "tourism", SchemaDigest: "schema", Pages: []knowl.PageSnapshot{
		{ID: "museum", Path: "wiki/museum.md", Digest: "one", Title: "Museum", Body: "Page body", WikiPaths: []string{"History"}},
		{ID: "empty", Path: "wiki/empty.md", Digest: "empty-content"},
		{ID: "catalog", Path: "wiki/index.md", Digest: "excluded"},
	}}
	write := func(s knowl.WorkspaceSnapshot) {
		t.Helper()
		if err := project(s); err != nil {
			t.Fatal(err)
		}
	}
	scalar := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(t.Context(), query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	revision := func() string {
		t.Helper()
		var r string
		if err := db.QueryRowContext(t.Context(), "SELECT revision FROM knowl_dense_pages WHERE scope='tourism' AND page_id='museum'").Scan(&r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	write(snapshot)
	id := revision()
	if n := scalar("SELECT count(*) FROM knowl_dense_pages WHERE scope='tourism'"); n != 2 {
		t.Fatalf("eligible pages=%d", n)
	}
	if _, err := db.ExecContext(t.Context(), "UPDATE knowl_dense_revisions SET claim_token='work', lease_until=17 WHERE scope='tourism' AND page_id='museum'"); err != nil {
		t.Fatal(err)
	}
	peer := snapshot
	peer.Scope = "other"
	write(peer)
	if err := closeStore(); err != nil {
		t.Fatal(err)
	}
	db, project, closeStore = open("model-a")
	if n := scalar("SELECT generation FROM knowl_dense_targets WHERE scope='tourism'"); n != 1 {
		t.Fatalf("reopened generation=%d", n)
	}
	snapshot.Pages = snapshot.Pages[:1]
	snapshot.Pages[0].Digest = "different-provenance"
	write(snapshot)
	if revision() != id || scalar("SELECT count(*) FROM knowl_dense_revisions WHERE scope='tourism' AND page_id='museum' AND claim_token='work'") != 1 {
		t.Fatal("unchanged semantic work was lost")
	}
	if scalar("SELECT count(*) FROM knowl_dense_pages WHERE scope='tourism' AND page_digest='different-provenance'") != 1 ||
		scalar("SELECT count(*) FROM knowl_dense_pages WHERE scope='tourism' AND page_id='empty'") != 0 ||
		scalar("SELECT count(*) FROM knowl_dense_pages WHERE scope='other'") != 2 {
		t.Fatal("wrong desired membership or evidence digest")
	}
	snapshot.Pages[0].WikiPaths = []string{"Geography"}
	write(snapshot)
	if revision() == id || scalar("SELECT count(*) FROM knowl_dense_revisions WHERE scope='tourism' AND page_id='museum'") != 2 {
		t.Fatal("catalog change must produce a new revision and retain old work")
	}
	if err := closeStore(); err != nil {
		t.Fatal(err)
	}
	db, project, closeStore = open("model-b")
	write(snapshot)
	if scalar("SELECT count(DISTINCT space) FROM knowl_dense_revisions WHERE scope='tourism' AND page_id='museum'") != 2 {
		t.Fatal("changed model reused incompatible work")
	}
	previous := scalar("SELECT generation FROM knowl_dense_targets WHERE scope='tourism'")
	if err := closeStore(); err != nil {
		t.Fatal(err)
	}
	db, project, closeStore = open("")
	write(snapshot)
	if scalar("SELECT count(*) FROM knowl_dense_targets WHERE scope='tourism' AND space='' AND NOT ready") != 1 || scalar("SELECT count(*) FROM knowl_dense_pages WHERE scope='tourism'") != 0 {
		t.Fatal("disabled target still has desired work")
	}
	if err := closeStore(); err != nil {
		t.Fatal(err)
	}
	db, project, closeStore = open("model-b")
	write(snapshot)
	if got := scalar("SELECT generation FROM knowl_dense_targets WHERE scope='tourism'"); got <= previous {
		t.Fatalf("target generation reused after re-enable: %d -> %d", previous, got)
	}
}
