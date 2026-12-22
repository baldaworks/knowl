package storetest

import (
	"database/sql"
	"testing"

	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

// PendingBinding checks that a 00035 pending declaration survives upgrade unchanged.
func PendingBinding(t *testing.T, db *sql.DB, upgrade func()) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO knowl_source_supersession (scope, predecessor_adapter, predecessor_id, successor_adapter, successor_id, phase, generation, accepted_run_id) VALUES ('test','git','old','git','new','pending',7,NULL)`); err != nil {
		t.Fatal(err)
	}
	upgrade()
	var count int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM knowl_source_supersession WHERE scope='test' AND predecessor_adapter='git' AND predecessor_id='old' AND successor_adapter='git' AND successor_id='new' AND phase='pending' AND generation=7 AND accepted_run_id IS NULL AND NOT paused`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("pending binding count=%d err=%v", count, err)
	}
}

// SeedLegacyRun writes the pre-lifecycle columns used by migration fixtures.
// Current BeginSync requires the handoff tables added in versions 35 and 36.
func SeedLegacyRun(t *testing.T, db *sql.DB, run knowl.SyncRun, at any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO knowl_sources(scope,source_id,source_type,config_digest,last_attempt_run_id,status,created_at,updated_at)
 VALUES ($1,$2,'filesystem',$3,$4,$5,$6,$6)`, run.Scope, run.SourceID, run.ConfigDigest, run.ID, run.Status, at); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO knowl_sync_runs(run_id,scope,source_id,config_digest,status,started_at,updated_at)
 VALUES ($1,$2,$3,$4,$5,$6,$6)`, run.ID, run.Scope, run.SourceID, run.ConfigDigest, run.Status, at); err != nil {
		t.Fatal(err)
	}
}
