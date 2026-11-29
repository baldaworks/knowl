package storetest

import (
	"database/sql"
	"testing"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/store/internal/dense"
)

// RunDenseCleanup checks incremental reclamation against real migrated tables
// and a backend-native two-dimensional unit vector.
func RunDenseCleanup(t *testing.T, db *sql.DB, vector any) {
	t.Helper()
	ctx := t.Context()
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	const scope = "gc"
	exec(`INSERT INTO knowl_dense_targets(scope,generation,snapshot_digest,space,dimensions) VALUES ('gc',1,'fixture','',0)`)
	due := func(at int64, want bool) {
		t.Helper()
		got, err := dense.CleanupDue(ctx, db, scope, time.UnixMilli(at))
		if err != nil || got != want {
			t.Fatalf("GC admission at %d=%t, err=%v, want=%t", at, got, err, want)
		}
	}
	due(1000, true)
	const insertRev = `INSERT INTO knowl_dense_revisions(scope,space,page_id,revision,next_ordinal,complete,claim_token,lease_until) VALUES ('gc','model','page',$1,$2,$3,$4,$5)`
	exec(insertRev, "old", 80, true, "", 0)
	exec(insertRev, "new", 0, false, "", 0)
	exec(insertRev, "leased", 0, false, "work", 1001)
	exec(`INSERT INTO knowl_dense_pages(scope,space,page_id,revision,page_digest) VALUES ('gc','model','page','new','evidence')`)
	for i := range 80 {
		exec(`INSERT INTO knowl_dense_chunks(scope,space,page_id,revision,ordinal,content_hash,dimensions,vector)
		   VALUES ('gc','model','page','old',$1,'0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef',2,$2)`, i, vector)
	}
	clean := func(ms int64, want bool) {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		got, err := dense.Cleanup(ctx, tx, scope, time.UnixMilli(ms))
		if err != nil || got != want {
			t.Fatalf("cleanup at %d=%t, %v, want %t", ms, got, err, want)
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	clean(1000, false) // Current and prior reusable revisions and live claim all survive.
	due(1000, false)
	due(1001, true)
	exec(`UPDATE knowl_dense_revisions SET complete=TRUE WHERE scope='gc' AND revision='new'`)
	clean(1000, true)
	var count, cursor int
	var complete bool
	if err := db.QueryRowContext(ctx, `SELECT next_ordinal,complete,(SELECT count(*) FROM knowl_dense_chunks WHERE scope='gc' AND revision='old')
		FROM knowl_dense_revisions WHERE scope='gc' AND revision='old'`).Scan(&cursor, &complete, &count); err != nil || cursor != 16 || count != 16 || complete {
		t.Fatalf("resumable orphan cursor=%d chunks=%d complete=%t err=%v", cursor, count, complete, err)
	}
	// Restore original content before the next GC turn. The remaining prefix
	// is now reachable and can be reused rather than rescanned or discarded.
	exec(`UPDATE knowl_dense_pages SET revision='old' WHERE scope='gc'`)
	clean(1000, true) // Zero-chunk, superseded 'new' revision.
	clean(1000, false)
	clean(1001, true)
	clean(1002, false)
	due(1_000_000, false) // A healthy idle scope remains a primary-key read.
	exec(insertRev, "failed", 0, false, "", int64(1<<63-1))
	clean(1002, true) // A superseded permanent failure has no live worker.
}
